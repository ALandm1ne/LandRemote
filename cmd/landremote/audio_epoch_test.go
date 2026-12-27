package main

import (
	"context"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/thesyncim/gopus"
	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

// Measure after SRTP, on the same UDP4 socket used by the peer's ICE mux.
// Keep only sequence and length, never a copy of the datagram.
type audioDatagram struct {
	seq   uint16
	bytes int
}

type audioTestSocket struct {
	net.PacketConn
	sent chan audioDatagram
}

func (s *audioTestSocket) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := s.PacketConn.WriteTo(b, addr)
	if err == nil && n >= 12 && b[0]>>6 == 2 && b[1]&0x7f == 111 {
		s.sent <- audioDatagram{binary.BigEndian.Uint16(b[2:4]), n + 28} // IP + UDP
	}
	return n, err
}

func TestEpochAudioPairedOpusRTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	wire := &audioTestSocket{udp, make(chan audioDatagram, 512)}
	host, closeHost, err := newVideoPeerForCodec(func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
		return peerOnBoundSocket(ep, wire, opts...)
	}, ep, "h264")
	if err != nil {
		t.Fatal(err)
	}
	closeHost = sync.OnceFunc(closeHost)
	t.Cleanup(closeHost)
	viewer, closeViewer, err := newVideoPeerForCodec(loopbackVideoPeerFactory(), ep, "h264")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeViewer)
	track, err := newAudioTrack()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := host.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		t.Fatal(err)
	}
	rx, err := viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		t.Fatal(err)
	}
	incoming := make(chan *webrtc.TrackRemote, 1)
	viewer.OnTrack(func(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		if receiver == rx.Receiver() {
			incoming <- remote
		}
	})
	forConnected := make(chan struct{}, 2)
	for _, pc := range []*webrtc.PeerConnection{host, viewer} {
		connected := sync.OnceFunc(func() { forConnected <- struct{}{} })
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			if st == webrtc.PeerConnectionStateConnected {
				connected()
			}
		})
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	negotiated := make(chan error, 1)
	go func() { negotiated <- negotiate(ctx, newWire(ctx, left, left), host, false, ep.IP, ep.IP) }()
	if err := negotiate(ctx, newWire(ctx, right, right), viewer, true, ep.IP, ep.IP); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, negotiated); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		simAwait(t, ctx, forConnected)
	}
	enc := tx.Sender().GetParameters().Encodings
	if len(enc) != 1 || enc[0].SSRC == 0 {
		t.Fatal("missing negotiated audio sender")
	}
	decoder, err := audio.NewDecoder()
	if err != nil {
		t.Fatal(err)
	}
	s := newEpochAudioSender(ctx, 1)
	var bps atomic.Uint32
	ready := make(chan winaudio.CaptureHooks, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(track, func(c context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
			ready <- cfg.Hooks
			<-c.Done()
			return winaudio.CaptureStats{}, c.Err()
		}, &bps, func(msg string) { t.Error(msg) })
	}()
	defer func() {
		s.revoke()
		closeHost()
		<-done
	}()
	h := simAwait(t, ctx, ready)
	var remote *webrtc.TrackRemote
	var pcm, decoded [audio.FrameFloats]float32
	var initialTS, elapsed uint32
	var initialSeq, packets uint16
	send := func(silent bool) (payload, datagram int) {
		t.Helper()
		if err := h.OnSamples(pcm[:], silent); err != nil {
			t.Fatal(err)
		}
		clear(pcm[:])
		if remote == nil {
			remote = simAwait(t, ctx, incoming)
			if remote.Codec().MimeType != webrtc.MimeTypeOpus || remote.SSRC() != enc[0].SSRC {
				t.Fatal("unexpected remote codec or SSRC")
			}
			deadline, _ := ctx.Deadline()
			if err := remote.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
		}
		p, _, err := remote.ReadRTP()
		if err != nil {
			t.Fatal(err)
		}
		if packets == 0 {
			initialTS, initialSeq = p.Timestamp, p.SequenceNumber
		}
		if p.PayloadType != 111 || p.SSRC != uint32(enc[0].SSRC) || p.SequenceNumber != initialSeq+packets || p.Timestamp != initialTS+elapsed {
			t.Fatalf("unexpected RTP header at packet %d, PT=%d SSRC=%d seq delta=%d timestamp delta=%d (want %d)", packets, p.PayloadType, p.SSRC, p.SequenceNumber-initialSeq, p.Timestamp-initialTS, elapsed)
		}
		d := simAwait(t, ctx, wire.sent)
		if d.seq != p.SequenceNumber || d.bytes > videoMTU || d.bytes <= p.MarshalSize()+28 || len(p.Payload) > opusPayloadBudget {
			t.Fatalf("SRTP seq=%d datagram=%d RTP=%d payload=%d", d.seq, d.bytes, p.MarshalSize(), len(p.Payload))
		}
		info, err := gopus.ParsePacket(p.Payload)
		if err != nil || info.FrameCount != 1 || info.TOC.FrameSize != audio.FrameSamples {
			t.Fatalf("expected one 20 ms Opus frame, got %+v err=%v", info, err)
		}
		if n, err := decoder.Decode(p.Payload, decoded[:]); err != nil || n != audio.FrameSamples {
			t.Fatalf("decode samples=%d err=%v", n, err)
		}
		elapsed += audio.FrameSamples
		packets++
		return len(p.Payload), d.bytes
	}
	for range 5 {
		send(true)
	}
	// The sixth silent frame and a gap spanning a timestamp wrap consume
	// no sequence numbers. Both advances must precede the next real frame.
	if err := h.OnSamples(pcm[:], true); err != nil {
		t.Fatal(err)
	}
	gap := uint64(math.MaxUint32/audio.FrameSamples + 100)
	if err := h.OnGap(gap); err != nil {
		t.Fatal(err)
	}
	elapsed += uint32((gap + 1) * audio.FrameSamples)
	rng := rand.New(rand.NewPCG(31, 57))
	for _, rate := range []uint32{128000, 256000, 320000, 510000} {
		bps.Store(rate)
		var sizes [100]int
		maxDatagram := 0
		for i := range sizes {
			for k := range pcm {
				pcm[k] = rng.Float32() - .5
			}
			payload, datagram := send(false)
			sizes[i] = payload
			maxDatagram = max(maxDatagram, datagram)
		}
		slices.Sort(sizes[:])
		t.Logf("%d bps, Opus payload bytes p50=%d p95=%d p99=%d max=%d, maximum IPv4 datagram=%d B", rate, sizes[49], sizes[94], sizes[98], sizes[99], maxDatagram)
	}
}
