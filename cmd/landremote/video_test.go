//go:build windows && cgo

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"landremote/internal/netadapt"
	"landremote/internal/winmedia"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type videoPeerFactory = func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error)

func connectTestVideo(t *testing.T, ctx context.Context, senderFactory videoPeerFactory) (*videoTrack, *webrtc.RTPSender, *webrtc.PeerConnection, <-chan *webrtc.TrackRemote) {
	t.Helper()
	return connectTestVideoForCodec(t, ctx, senderFactory, "h264")
}

func connectTestVideoForCodec(t *testing.T, ctx context.Context, senderFactory videoPeerFactory, codec string) (*videoTrack, *webrtc.RTPSender, *webrtc.PeerConnection, <-chan *webrtc.TrackRemote) {
	t.Helper()
	return connectTestVideoPeers(t, ctx, senderFactory, loopbackVideoPeerFactory(), codec)
}

func connectTestVideoPeers(t *testing.T, ctx context.Context, senderFactory, receiverFactory videoPeerFactory, codec string) (*videoTrack, *webrtc.RTPSender, *webrtc.PeerConnection, <-chan *webrtc.TrackRemote) {
	t.Helper()
	ep := loopEndpoint(t)
	newPeer := func(factory videoPeerFactory) *webrtc.PeerConnection {
		t.Helper()
		pc, close, err := newVideoPeerForCodec(factory, ep, codec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(close)
		return pc
	}
	tx, rx := newPeer(senderFactory), newPeer(receiverFactory)
	track, err := newVideoTrackForCodec(codec)
	if err != nil {
		t.Fatal(err)
	}
	bound := make(chan struct{})
	tx.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			select {
			case <-bound:
			default:
				close(bound)
			}
		}
	})
	sender, err := tx.AddTrack(track)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rx.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	incoming := make(chan *webrtc.TrackRemote, 1)
	rx.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { incoming <- tr })
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() { done <- negotiate(ctx, newWire(ctx, a, a), tx, false, ep.IP, ep.IP) }()
	if err := negotiate(ctx, newWire(ctx, b, b), rx, true, ep.IP, ep.IP); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-bound:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return track, sender, rx, incoming
}

func TestTWCCSendObserverOnWire(t *testing.T) {
	for _, mode := range []string{"negotiated", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			type sentPacket struct {
				seq  uint16
				size int
				at   time.Time
			}
			sent := make(chan sentPacket, 2)
			sender := func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
				pc, closePeer, err := loopbackVideoPeerFactory()(ep, opts...)
				if err == nil && !setTWCCSendObserver(pc.ID(), func(seq uint16, size int, at time.Time) {
					select {
					case sent <- sentPacket{seq, size, at}:
					default:
					}
				}) {
					t.Error("missing per-peer send observer before negotiation")
				}
				return pc, closePeer, err
			}
			receiver := loopbackVideoPeerFactory()
			if mode == "legacy" {
				receiver = func(ep endpoint, _ ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
					m := new(webrtc.MediaEngine)
					if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: h264, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil {
						return nil, nil, err
					}
					return loopbackVideoPeerFactory()(ep, webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(new(interceptor.Registry)))
				}
			}
			track, tx, _, incoming := connectTestVideoPeers(t, ctx, sender, receiver, "h264")
			var id uint8
			for _, ext := range tx.GetParameters().HeaderExtensions {
				if ext.URI == sdp.TransportCCURI {
					id = uint8(ext.ID)
				}
			}
			for i := range 2 {
				if err := track.write(winmedia.Sample{Data: []byte{0, 0, 1, 0x65, 0x55}, Stamp: 1500 * uint32(i)}); err != nil {
					t.Fatal(err)
				}
			}
			tr := simAwait(t, ctx, incoming)
			deadline, _ := ctx.Deadline()
			tr.SetReadDeadline(deadline)
			var prev uint16
			for i := range 2 {
				p, _, err := tr.ReadRTP()
				if err != nil {
					t.Fatal(err)
				}
				if mode == "legacy" {
					if id != 0 || p.Extension || len(sent) != 0 {
						t.Fatal("TWCC enabled without negotiation")
					}
					continue
				}
				got := simAwait(t, ctx, sent)
				ext := p.GetExtension(id)
				if id == 0 || len(ext) != 2 || binary.BigEndian.Uint16(ext) != got.seq || got.size != p.MarshalSize() || got.at.IsZero() || i > 0 && got.seq != prev+1 {
					t.Fatalf("TWCC id=%d ext=%x observed=%+v packet size=%d", id, ext, got, p.MarshalSize())
				}
				prev = got.seq
			}
			if mode == "legacy" {
				return
			}
			// Check that Pion returns the observed sequence through the
			// validated host feedback path, including its wire padding.
			d := rtcpDemux{ssrc: uint32(tr.SSRC()), direction: rtcpToHost, epoch: 1, feedback: make(chan rtcp.Packet, 4)}
			if err := tx.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, maxRTCPBytes)
			for {
				n, _, err := tx.Read(buf)
				if err != nil {
					t.Fatal("waiting for TWCC feedback", err)
				}
				if err := d.Dispatch(buf[:n], d.epoch); err != nil {
					t.Fatal(err)
				}
				for len(d.feedback) > 0 {
					if p, ok := (<-d.feedback).(*rtcp.TransportLayerCC); ok && prev-p.BaseSequenceNumber < p.PacketStatusCount {
						return
					}
				}
			}
		})
	}
}

func TestTWCCSendObserverLifecycle(t *testing.T) {
	o, err := (twccSendObserverFactory{}).NewInterceptor(t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	var calls int
	setTWCCSendObserver(t.Name(), func(uint16, int, time.Time) { calls++ })
	info := &interceptor.StreamInfo{RTPHeaderExtensions: []interceptor.RTPHeaderExtension{{ID: 7, URI: sdp.TransportCCURI}}}
	var writeErr error
	writer := o.BindLocalStream(info, interceptor.RTPWriterFunc(func(*rtp.Header, []byte, interceptor.Attributes) (int, error) {
		return 22, writeErr
	}))
	header := &rtp.Header{}
	if err := header.SetExtension(7, []byte{0xff, 0xff}); err != nil {
		t.Fatal(err)
	}
	write := func() { _, _ = writer.Write(header, nil, nil) }
	if allocs := testing.AllocsPerRun(100, write); allocs != 0 || calls == 0 {
		t.Fatalf("allocs=%v callbacks=%d", allocs, calls)
	}
	before := calls
	writeErr = errors.New("dropped")
	write()
	writeErr = nil
	setTWCCSendObserver(t.Name(), nil)
	write()
	o.Close()
	if before != calls || setTWCCSendObserver(t.Name(), nil) {
		t.Fatal("failed write, detached callback, or retired peer reported a send")
	}
}

func TestVideoRecoveryAV1(t *testing.T) {
	v := &videoRecoveryStream{peerID: t.Name()}
	defer v.Close()
	v.BindRemoteStream(&interceptor.StreamInfo{MimeType: webrtc.MimeTypeAV1}, nil)
	if recoveryForPeer(t.Name()) != v {
		t.Fatal("AV1 receiver has no recovery stream")
	}
}

func TestRTPCaptureTimestampsOnWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	track, _, _, incoming := connectTestVideo(t, ctx, loopbackVideoPeerFactory())
	times := []uint32{0, 17, 217, 234, 917, 934}
	for _, ms := range times {
		if err := track.write(winmedia.Sample{Data: []byte{0, 0, 1, 0x65, 0x55}, Stamp: ms * 90}); err != nil {
			t.Fatal(err)
		}
	}
	var tr *webrtc.TrackRemote
	select {
	case tr = <-incoming:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	deadline, _ := ctx.Deadline()
	tr.SetReadDeadline(deadline)
	var base uint32
	for i, ms := range times {
		p, _, err := tr.ReadRTP()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			base = p.Timestamp
		}
		if p.Timestamp-base != ms*90 || !p.Marker || p.SSRC != uint32(tr.SSRC()) || p.PayloadType != uint8(tr.PayloadType()) {
			t.Fatalf("packet %d: %+v, want timestamp offset %d", i, p.Header, ms*90)
		}
	}
}
func TestVideoSenderReferenceChain(t *testing.T) {
	for _, tc := range []struct {
		name          string
		queued        string // each letter is the next encoded picture after the blocked write
		fail, replace bool
		want          []uint32
		drops         uint64
	}{
		{"overflow", "IPPP", false, false, []uint32{1, 2, 6, 7}, 3},
		{"restart already queued", "PPIP", false, false, []uint32{1, 4, 5, 6, 7}, 2},
		{"all independent", "IIIP", false, false, []uint32{1, 2, 3, 4, 6, 7}, 1},
		{"write failure", "PP", true, false, []uint32{1, 6, 7}, 2},
		{"write failure before restart", "PIP", true, false, []uint32{1, 3, 4, 6, 7}, 1},
		{"old write failure", "PP", true, true, []uint32{1, 6, 7}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var active atomic.Pointer[videoTrack]
				var force atomic.Bool
				active.Store(new(videoTrack))
				s := asyncVideoSender{active: &active, forceKey: &force, wake: make(chan struct{}, 1)}
				release := make(chan struct{})
				var written []uint32
				go s.run(ctx, func(track *videoTrack, sample winmedia.Sample) error {
					written = append(written, sample.Stamp)
					if sample.Data[len(sample.Data)-1] != byte(sample.Stamp) || track != active.Load() {
						t.Error("stale track or aliased encoder buffer")
					}
					if sample.Stamp == 1 {
						select {
						case <-ctx.Done():
						case <-release:
						}
						if tc.fail {
							return errors.New("write failed")
						}
					}
					return nil
				}, func(string) {})
				put := func(stamp uint32, key bool) {
					data := []byte{0, 0, 1, 0x41, 0}
					if key {
						data = videoTestIDR(1)
					}
					data[len(data)-1] = byte(stamp)
					_ = s.enqueue(winmedia.Sample{Data: data, Stamp: stamp})
					data[len(data)-1] = 0xff
				}
				put(1, true)
				synctest.Wait()
				for i, kind := range tc.queued {
					put(uint32(i+2), kind == 'I')
				}
				if !tc.fail && !force.Load() {
					t.Fatal("overflow did not immediately request an IDR")
				}
				if tc.replace {
					active.Store(new(videoTrack))
					put(6, true)
					put(7, false)
				}
				close(release)
				synctest.Wait()
				if force.Load() == tc.replace || s.queueDrops.Load() != tc.drops || (s.writeErrors.Load() == 1) != tc.fail {
					t.Fatalf("force=%t drops=%d errors=%d", force.Load(), s.queueDrops.Load(), s.writeErrors.Load())
				}
				if !tc.replace {
					if tc.name == "overflow" || tc.name == "write failure" {
						_ = s.enqueue(winmedia.Sample{Data: []byte{0, 0, 1, 0x65, 8}, Stamp: 8})
						put(9, false)
						synctest.Wait()
					}
					put(6, true)
					put(7, false)
					synctest.Wait()
				}
				if !reflect.DeepEqual(written, tc.want) || s.queuedBytes != 0 {
					t.Fatalf("sent %v, want %v, remaining queue bytes=%d", written, tc.want, s.queuedBytes)
				}
			})
		})
	}
}

func TestAsyncVideoSenderDebt(t *testing.T) {
	var active atomic.Pointer[videoTrack]
	var force atomic.Bool
	track := &videoTrack{codec: "h264"}
	track.setTargetBitrate(1_000_000)
	active.Store(track)
	s := asyncVideoSender{active: &active, forceKey: &force, wake: make(chan struct{}, 1)}
	put := func(data []byte) {
		t.Helper()
		if err := s.enqueue(winmedia.Sample{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	delta := append([]byte{0, 0, 1, 0x41}, bytes.Repeat([]byte{0x55}, 70<<10)...)
	put(delta)
	put(delta)
	if !force.Swap(false) || !s.waitIDR || len(s.queue) != 1 || s.queuedBytes != len(delta) || s.queueDrops.Load() != 1 {
		t.Fatalf("did not preserve intact prefix and request IDR, bytes=%d drops=%d", s.queuedBytes, s.queueDrops.Load())
	}
	put(delta[:5]) // fits, but depends on the rejected picture
	key := videoTestIDR(160 << 10)
	put(key)
	if force.Load() || s.waitIDR || len(s.queue) != 2 || s.queuedBytes != len(delta)+len(key) || s.queueDrops.Load() != 2 {
		t.Fatalf("bad restart, bytes=%d drops=%d", s.queuedBytes, s.queueDrops.Load())
	}
	active.Store(new(videoTrack)) // fresh uncapped epoch
	put(delta)
	put(delta)
	if s.queuedBytes != 2*len(delta) || len(s.queue) != 2 || force.Load() {
		t.Fatal("stale queue debt or unexpected admission limit in new epoch")
	}
}

func TestLargeLosslessIDR(t *testing.T) {
	au := videoTestIDR(3 << 20)
	p := rtp.NewPacketizer(videoMTU, 0, 0, &codecs.H264Payloader{}, rtp.NewRandomSequencer(), 90000)
	var sb videoFrameAssembler
	packets := p.Packetize(au, 1500)
	if len(packets) <= 2048 {
		t.Fatal("test did not span old budget")
	}
	for _, packet := range packets {
		sb.Push(packet)
	}
	got := sb.Pop()
	if got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, au) {
		t.Fatal("lossless large IDR was dropped or corrupted")
	}
}

func videoPacket(seq uint16, stamp uint32, marker bool, payload ...byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: stamp, Marker: marker}, Payload: payload}
}

func TestVideoFrameAssemblerMarkerImmediate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payloads [][]byte
		want     []byte
	}{
		{"single delta", [][]byte{{0x41, 0x11}}, []byte{0, 0, 0, 1, 0x41, 0x11}},
		{"STAP-A", [][]byte{{0x78, 0, 2, 0x67, 0x11, 0, 2, 0x68, 0x22}}, []byte{0, 0, 0, 1, 0x67, 0x11, 0, 0, 0, 1, 0x68, 0x22}},
		{"FU-A", [][]byte{{0x7c, 0x81, 0x11}, {0x7c, 0x01, 0x22}, {0x7c, 0x41, 0x33}}, []byte{0, 0, 0, 1, 0x61, 0x11, 0x22, 0x33}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a videoFrameAssembler
			for i, payload := range tc.payloads {
				marker := i == len(tc.payloads)-1
				a.Push(videoPacket(uint16(i), 123, marker, payload...))
				got := a.Pop()
				if !marker {
					if got != nil {
						t.Fatal("released before marker", got)
					}
					continue
				}
				if got == nil || got.PrevDroppedPackets != 0 || got.PacketTimestamp != 123 || !bytes.Equal(got.Data, tc.want) {
					t.Fatalf("marker returned %+v, want %x", got, tc.want)
				}
				if a.Pop() != nil {
					t.Fatal("frame released twice")
				}
			}
		})
	}
}

func TestVideoFrameAssemblerParameterSetsAndIDR(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate=%v", separate), func(t *testing.T) {
			au := videoTestIDR(3 * videoMTU)
			p := rtp.NewPacketizer(videoMTU, 0, 0, &codecs.H264Payloader{DisableStapA: separate}, rtp.NewFixedSequencer(65534), 90000)
			packets := p.Packetize(au, 1500)
			if len(packets) < 4 {
				t.Fatal("expected parameter sets followed by fragmented IDR")
			}
			var a videoFrameAssembler
			for i, packet := range packets {
				a.Push(packet)
				if i != len(packets)-1 && a.Pop() != nil {
					t.Fatal("split AU before marker")
				}
			}
			got := a.Pop()
			if got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, au) || !winmedia.Keyframe(got.Data) {
				t.Fatal("parameter sets and IDR did not form one immediate Annex-B keyframe")
			}
		})
	}
}

func TestVideoStartupRequiresParameterPacket(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			track, _, rx, incoming := connectTestVideo(t, ctx, loopbackVideoPeerFactory())
			au, err := winmedia.AttachFrameTag(videoTestIDR(3*videoMTU), winmedia.FrameTag{Serial: 1})
			if err != nil {
				t.Fatal(err)
			}
			packets := track.packets.Packetize(au, 1500)
			if len(packets) < 5 || packets[0].Payload[0]&31 != 24 || packets[1].Payload[0]&31 != 6 || packets[2].Payload[0]&31 != 28 {
				t.Fatal("expected STAP-A, SEI, and FU-A packets")
			}
			for _, p := range packets[1:] {
				if err := track.WriteRTP(p); err != nil {
					t.Fatal(err)
				}
			}
			var tr *webrtc.TrackRemote
			select {
			case tr = <-incoming:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			q := make(chan winmedia.Sample, 1)
			var v videoRecovery
			var reset atomic.Bool
			request := newVideoPLI(rx, tr)
			feedback := make(chan struct{}, 8)
			pli := func(d time.Duration) {
				request(d)
				feedback <- struct{}{}
			}
			done := make(chan error, 1)
			go func() {
				done <- readVideoMapped(ctx, pli, rx.ID(), tr, q, new(videoCounters), new(rtpTimestampMapper), &v.lastRTPNano, &v.firstSampleAt, &reset)
			}()
			defer func() {
				cancel()
				_ = rx.Close()
				<-done
				if _, ok := videoRecoveryStreams.Load(rx.ID()); ok {
					t.Error("closed epoch retained recovery state")
				}
			}()
			awaitPLI := func() {
				t.Helper()
				select {
				case <-feedback:
				case <-q:
					t.Fatal("IDR without parameter sets was delivered")
				case <-ctx.Done():
					t.Fatal("missing PLI", ctx.Err())
				}
			}
			awaitPLI()
			if late {
				if err := track.WriteRTP(packets[0]); err != nil {
					t.Fatal(err)
				}
			}
			write := func(data []byte) {
				t.Helper()
				for _, p := range track.packets.Packetize(data, 1500) {
					if err := track.WriteRTP(p); err != nil {
						t.Fatal(err)
					}
				}
			}
			write([]byte{0, 0, 1, 0x41, 2})
			awaitPLI()
			if v.firstSampleAt.Load() != 0 || len(q) != 0 {
				t.Fatal("partial IDR or following delta satisfied startup")
			}
			deliver := func(data []byte) {
				t.Helper()
				write(data)
				select {
				case got := <-q:
					if !bytes.Equal(got.Data, data) {
						t.Fatal("delivered the wrong AU")
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			good := videoTestIDR(3 * videoMTU)
			deliver(good)
			reset.Store(true)
			write([]byte{0, 0, 1, 0x65, 3})
			awaitPLI() // decoder reset
			awaitPLI() // bare IDR rejected even after a successful first frame
			if v.firstSampleAt.Load() == 0 || len(q) != 0 {
				t.Fatal("bad reset handling")
			}
			raw, ok := videoRecoveryStreams.Load(rx.ID())
			if !ok {
				t.Fatal("missing H.264 recovery interceptor")
			}
			stream := raw.(*videoRecoveryStream)
			since := stream.since.Load()
			if since == nil {
				t.Fatal("mapped reader did not start recovery after decoder reset")
			}
			q <- winmedia.Sample{} // block the next handoff
			write(good)
			select {
			case <-feedback:
			case <-ctx.Done():
				t.Fatal("full handoff did not request a replacement")
			}
			<-q
			write([]byte{0, 0, 1, 0x41, 4})
			awaitPLI()
			if stream.since.Load() != since {
				t.Fatal("unqueued IDR reset the recovery deadline")
			}
			deliver(good)
			deliver([]byte{0, 0, 0, 1, 0x41, 5})
			if stream.since.Load() != nil {
				t.Fatal("queued IDR did not end recovery")
			}
		})
	}
}

func TestVideoStandaloneIDRTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &videoRecoveryStream{peerID: t.Name()}
		defer v.Close()
		reader := v.BindRemoteStream(&interceptor.StreamInfo{MimeType: webrtc.MimeTypeH264},
			interceptor.RTPReaderFunc(func(b []byte, attrs interceptor.Attributes) (int, interceptor.Attributes, error) {
				n, err := videoPacket(1, 0, true, 0x41, 1).MarshalTo(b)
				return n, attrs, err
			}))
		v.startStandalone(time.Now())
		buf := make([]byte, videoMTU)
		time.Sleep(defaultVideoRxTimeout - time.Millisecond)
		v.request(time.Now())
		if _, _, err := reader.Read(buf, nil); err != nil {
			t.Fatal("early timeout", err)
		}
		time.Sleep(time.Millisecond)
		if _, _, err := reader.Read(buf, nil); err == nil {
			t.Fatal("standalone startup extended by a repeated PLI")
		}
	})
}

func TestVideoBoundedIDRRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		recover, switching, full bool
	}{
		{"continuous damage with copied payloads", false, false, false},
		{"full handoff", false, false, true},
		{"recovered before deadline", true, false, false},
		{"display grace", false, true, false},
		{"IDR after silent display switch", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := &videoRecoveryStream{peerID: t.Name()}
				defer stream.Close()
				empty := errors.New("no more input")
				var input *rtp.Packet
				reader := stream.BindRemoteStream(&interceptor.StreamInfo{MimeType: webrtc.MimeTypeH264}, interceptor.RTPReaderFunc(func(b []byte, attrs interceptor.Attributes) (int, interceptor.Attributes, error) {
					if input == nil {
						return 0, nil, empty
					}
					n, err := input.MarshalTo(b)
					input = nil
					return n, attrs, err
				}))
				a := videoFrameAssembler{recovery: recoveryForPeer(stream.peerID)}
				now := time.Now()
				v := videoRecovery{verifiedAt: now}
				pli := func(time.Duration) { stream.request(time.Now()) }
				// Mirror readVideoMapped's nonblocking handoff, including
				// its separate requests for packet loss and a full queue.
				feed := func(packet *rtp.Packet, full bool) {
					t.Helper()
					input = packet
					b := make([]byte, videoMTU)
					n, _, err := reader.Read(b, nil)
					if err == empty {
						return
					}
					var p rtp.Packet
					if err != nil || p.Unmarshal(b[:n]) != nil {
						t.Fatal("bad RTP", err)
					}
					v.lastRTPNano.Store(time.Now().UnixNano())
					// Pion may copy any packet, including the initial IDR.
					p.Payload = bytes.Clone(p.Payload)
					a.Push(&p)
					for s := a.Pop(); s != nil; s = a.Pop() {
						if s.PrevDroppedPackets != 0 {
							pli(videoPLICooldown)
						}
						if len(s.Data) == 0 {
							continue
						}
						if full || (stream.since.Load() != nil && !winmedia.Keyframe(s.Data)) {
							pli(videoPLICooldown)
							continue
						}
						v.firstSampleAt.CompareAndSwap(0, time.Now().UnixNano())
					}
				}
				p := rtp.NewPacketizer(videoMTU, 96, 123, &codecs.H264Payloader{}, rtp.NewFixedSequencer(65530), 90000)
				idr := videoTestIDR(3 * videoMTU)
				delta := []byte{0, 0, 1, 0x41, 1}
				for _, packet := range p.Packetize(idr, 18000) {
					feed(packet, false)
				}
				if !stream.started || v.firstSampleAt.Load() == 0 {
					t.Fatal("missing initial handoff")
				}
				start := time.Now()
				var resumeBy int64
				if tc.switching {
					resumeBy = start.Add(captureReleaseTimeout + superScreenTimeout).UnixNano()
				}
				recoverAt := 59
				if tc.switching {
					recoverAt = 150
				}
				rebuilds := 0
				for i := 0; i <= 180; i++ {
					if i == 150 && tc.switching {
						resumeBy = time.Now().Add(2 * time.Second).UnixNano()
					}
					switch {
					case tc.switching && tc.recover && i > 0 && i < recoverAt:
						// No RTP during the deliberate capture pause.
					case i < recoverAt || !tc.recover:
						for j, packet := range p.Packetize(idr, 18000) {
							if j != 2 || tc.full {
								feed(packet, tc.full)
							}
						}
						feed(p.Packetize(delta, 18000)[0], tc.full)
						if since := stream.since.Load(); since == nil || *since != start {
							t.Fatalf("at %d: recovery start moved to %v", i, since)
						}
						pli(0)
						pli(videoPLICooldown)
					case i == recoverAt:
						for _, packet := range p.Packetize(idr, 18000) {
							feed(packet, false)
						}
						if stream.since.Load() != nil {
							t.Fatal("successful handoff did not end recovery")
						}
					default:
						feed(p.Packetize(delta, 18000)[0], false)
					}
					if reason := v.check(time.Now(), defaultVideoRxTimeout, resumeBy, false, pli); reason != "" {
						if reason != "rtp_timeout" || time.Now().UnixNano() < resumeBy || i < 119 || (!tc.switching && i > 120) {
							t.Fatalf("at %d: unexpected teardown %q", i, reason)
						}
						rebuilds++
						break // the epoch watchdog exits on its first timeout
					}
					time.Sleep(100 * time.Millisecond)
				}
				if (rebuilds == 1) == tc.recover {
					t.Fatalf("rebuilds=%d", rebuilds)
				}
			})
		})
	}
}

func TestVideoFrameAssemblerReorderAndWrap(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {2, 1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			var a videoFrameAssembler
			packets := []*rtp.Packet{
				videoPacket(65534, 90, false, 0x7c, 0x81, 1),
				videoPacket(65535, 90, false, 0x7c, 0x01, 2),
				videoPacket(0, 90, true, 0x7c, 0x41, 3),
			}
			for i, index := range order {
				a.Push(packets[index])
				a.Push(packets[index]) // repeat while buffered
				if i != 2 && a.Pop() != nil {
					t.Fatal("released with missing fragment")
				}
			}
			got := a.Pop()
			if got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, []byte{0, 0, 0, 1, 0x61, 1, 2, 3}) {
				t.Fatalf("repaired marker returned %+v", got)
			}
			a.Push(packets[1]) // late repair after release
			a.Push(videoPacket(1, 180, true, 0x41, 4))
			if got := a.Pop(); got == nil || got.PacketTimestamp != 180 || got.PrevDroppedPackets != 0 {
				t.Fatalf("sequence 1 after wrap returned %+v", got)
			}
		})
	}
}

func TestVideoFrameAssemblerMissingHead(t *testing.T) {
	var a videoFrameAssembler
	a.Push(videoPacket(40, 0, true, 0x41, 1))
	if a.Pop() == nil {
		t.Fatal("missing first frame")
	}
	a.Push(videoPacket(42, 1500, true, 0x65, 0x55))
	if a.Pop() != nil {
		t.Fatal("accepted a marker before its expected head")
	}
	a.Push(videoPacket(41, 1500, false, 0x78, 0, 4, 0x67, 0x64, 0, 0x34, 0, 2, 0x68, 0x22))
	if got := a.Pop(); got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, videoTestIDR(1)) {
		t.Fatalf("expected repaired head, got %+v", got)
	}
}

func TestVideoFrameAssemblerLossRecovery(t *testing.T) {
	var a videoFrameAssembler
	// Keep the NACK window open through exactly 150 ms, even at clock wrap.
	const stamp uint32 = 0xfffffff0
	a.Push(videoPacket(10, stamp, false, 0x7c, 0x85, 1))
	a.Push(videoPacket(12, stamp, true, 0x7c, 0x45, 3))
	next := stamp
	next += 13500
	a.Push(videoPacket(13, next, true, 0x78, 0, 4, 0x67, 0x64, 0, 0x34, 0, 2, 0x68, 0x22, 0, 2, 0x65, 0x55))
	if a.Pop() != nil {
		t.Fatal("gave up on a repair too early")
	}
	a.Push(videoPacket(14, next+1, true, 0x41, 5))
	got := a.Pop()
	if got == nil || got.PrevDroppedPackets != 3 || got.PacketTimestamp != next || !bytes.Equal(got.Data, videoTestIDR(1)) {
		t.Fatalf("corrupt or unreported loss, got %+v", got)
	}
	if got := a.Pop(); got == nil || got.PacketTimestamp != next+1 || got.PrevDroppedPackets != 0 {
		t.Fatalf("did not drain buffered delta after recovery: %+v", got)
	}
}

func TestVideoFrameAssemblerCapacityAndMalformedFU(t *testing.T) {
	var a videoFrameAssembler
	for i := range maxSamplePackets {
		a.Push(videoPacket(uint16(i), 0, false, 0x41, 1))
		if a.Pop() != nil {
			t.Fatal("evicted within packet budget")
		}
	}
	a.Push(videoPacket(maxSamplePackets, 0, true, 0x65, 2))
	if got := a.Pop(); got == nil || got.PrevDroppedPackets == 0 || len(got.Data) != 0 {
		t.Fatalf("emitted partial oversize AU or missed loss: %+v", got)
	}
	a.Push(videoPacket(maxSamplePackets+1, 90, false, 0x67, 1))
	a.Push(videoPacket(maxSamplePackets+2, 90, true, 0x7c, 0x85, 2))
	if got := a.Pop(); got == nil || got.PrevDroppedPackets == 0 || len(got.Data) != 0 {
		t.Fatalf("accepted an unfinished FU-A: %+v", got)
	}
	a.Push(videoPacket(maxSamplePackets+3, 180, true, 0x78, 0, 4, 0x67, 0x64, 0, 0x34, 0, 2, 0x68, 0x22, 0, 2, 0x65, 0x55))
	if got := a.Pop(); got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, videoTestIDR(1)) {
		t.Fatalf("damaged AU contaminated next IDR: %+v", got)
	}
}

func TestVideoFrameAssemblerRejectsInconsistentFragments(t *testing.T) {
	for name, fragments := range map[string][][]byte{
		"delta to IDR":  {{0x7c, 0x81, 1}, {0x7c, 0x45, 2}},
		"NRI changed":   {{0x7c, 0x85, 1}, {0x5c, 0x45, 2}},
		"start and end": {{0x7c, 0xc5, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var a videoFrameAssembler
			for i, payload := range fragments {
				a.Push(videoPacket(uint16(i), 90, i == len(fragments)-1, payload...))
			}
			if got := a.Pop(); got == nil || got.PrevDroppedPackets == 0 || len(got.Data) != 0 {
				t.Fatalf("accepted malformed FU-A: %+v", got)
			}
		})
	}
}

func TestViewerRenderFailure(t *testing.T) {
	removed := errors.New("DXGI_ERROR_DEVICE_REMOVED")
	reason, err := viewerExit(removed)
	if reason != "render_error" || !errors.Is(err, removed) || reasonFor(err) != endFault {
		t.Fatalf("reason=%s err=%v", reason, err)
	}
	if reason, err := viewerExit(winmedia.ErrWindowClosed); reason != "local_close" || err != nil {
		t.Fatal(reason, err)
	}
}

func TestVideoTrackLoopback(t *testing.T) {
	ep := loopEndpoint(t)
	ctx, stop := context.WithTimeout(context.Background(), 14*time.Second)
	defer stop()
	vctx, closeView := context.WithCancel(ctx)
	defer closeView()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	h := &logSignal{Signaling: newWire(ctx, a, a)}
	v := &logSignal{Signaling: newWire(ctx, b, b)}
	var appliedRate atomic.Bool
	errHost := make(chan error, 1)
	go func() {
		errHost <- runVideo(ctx, h, ep, ep.IP, videoOptions{source: "pattern", redact: true, log: func(s string) {
			t.Log(s)
			if (strings.HasPrefix(s, "encoder:") || strings.HasPrefix(s, "encoder reconfigured:")) && strings.Contains(s, "14.0 Mbps") {
				appliedRate.Store(true)
			}
		}})
	}()
	seen := map[uint32]bool{}
	gotPath := false
	errView := runVideo(vctx, v, ep, ep.IP, videoOptions{bitrate: 14 * winmedia.Mbps, viewer: true, redact: true, frame: func(p []byte, _ bool) {
		if n, ok := winmedia.ReadCounter(p); ok {
			seen[n] = true
		}
		if len(seen) >= 12 && appliedRate.Load() {
			closeView()
		}
	}, log: func(s string) {
		t.Log(s)
		if strings.HasPrefix(s, "video path verified") {
			gotPath = true
			if strings.Contains(s, ep.IP.String()) {
				t.Error("unredacted address")
			}
		}
	}})
	he := <-errHost
	if he != nil || !errors.Is(errView, context.Canceled) || len(seen) < 12 || !gotPath || !appliedRate.Load() {
		t.Fatalf("decoded=%v viewer=%v host=%v", seen, errView, he)
	}
	if !reflect.DeepEqual(h.sent, []string{"answer", "video-path"}) || !reflect.DeepEqual(v.sent, []string{"connect", "offer", "video-path", "close"}) {
		t.Fatalf("unexpected signaling: %v / %v", h.sent, v.sent)
	}
}

type watchPeerClose struct {
	Signaling
	received chan context.Context
}

func (s watchPeerClose) Receive(ctx context.Context) (signal, error) {
	m, err := s.Signaling.Receive(ctx)
	if err == nil && m.Kind == string(endStopped) {
		s.received <- ctx
	}
	return m, err
}

// Hold a real decoder callback until the viewer cancels its playback scope.
// Logging before teardown would always report while this callback is blocked;
// no sleeps or guesses about decoder speed are needed.
func TestFinalViewerReportJoinsDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	a, b := net.Pipe()
	host := newWire(ctx, a, a)
	viewer := watchPeerClose{newWire(ctx, b, b), make(chan context.Context, 1)}
	hostDone := make(chan error, 1)
	go func() { hostDone <- runVideo(ctx, host, ep, ep.IP, videoOptions{source: "pattern"}) }()
	defer func() { cancel(); a.Close(); b.Close(); <-hostDone }()
	var callbackFinished atomic.Bool
	finalAfterCallback := false
	err := runVideo(ctx, viewer, ep, ep.IP, videoOptions{viewer: true, frame: func(_ []byte, _ bool) {
		if callbackFinished.Load() {
			return
		}
		if err := host.Send(signal{Kind: string(endStopped)}); err != nil {
			t.Error(err)
			return
		}
		select {
		case playback := <-viewer.received:
			<-playback.Done()
			callbackFinished.Store(true)
		case <-ctx.Done():
		}
	}, log: func(s string) {
		if strings.HasPrefix(s, "viewer elapsed=") {
			finalAfterCallback = callbackFinished.Load()
		}
	}})
	if err != nil || !finalAfterCallback {
		t.Fatalf("viewer=%v, final stats after callback=%v", err, finalAfterCallback)
	}
}
func TestVideoNoUDP(t *testing.T) {
	ep := loopEndpoint(t)
	sink, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	defer sink.Close()
	port := sink.LocalAddr().(*net.UDPAddr).Port
	ctx, end := context.WithTimeout(context.Background(), 8*time.Second)
	defer end()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	h := &logSignal{Signaling: newWire(ctx, a, a), dropPort: port}
	v := &logSignal{Signaling: newWire(ctx, b, b), dropPort: port}
	ch := make(chan error, 1)
	go func() { ch <- runVideo(ctx, h, ep, ep.IP, videoOptions{source: "pattern", timeout: 2 * time.Second}) }()
	ve := runVideo(ctx, v, ep, ep.IP, videoOptions{viewer: true, timeout: 2 * time.Second})
	he := <-ch
	if ve == nil || he == nil || !strings.Contains(ve.Error(), "direct video connection") || !strings.Contains(he.Error(), "direct video connection") {
		t.Fatalf("viewer %v host %v", ve, he)
	}
	if !reflect.DeepEqual(h.sent, []string{"answer"}) || !reflect.DeepEqual(v.sent, []string{"connect", "offer"}) {
		t.Fatal("signaling must not carry media", h.sent, v.sent)
	}
}

// Optional human-visible soak on this machine only. Default go test never
// opens a window and never opens a capture picker. The window does not activate.
func TestVisibleVideoSoak(t *testing.T) {
	if os.Getenv("LANDREMOTE_VISIBLE_SOAK") != "1" {
		t.Skip("set LANDREMOTE_VISIBLE_SOAK=1 for 60s of synthetic D3D11 playback")
	}
	ctx, end := context.WithTimeout(context.Background(), 80*time.Second)
	defer end()
	ep := loopEndpoint(t)
	host, view, bridgeEnd := localBridge(t, ctx, ep.IP)
	vc, closeView := context.WithCancel(ctx)
	defer closeView()
	he := make(chan error, 1)
	go func() {
		he <- runVideo(ctx, host, ep, ep.IP, videoOptions{source: "pattern", redact: true, log: func(s string) { t.Log(s) }})
	}()
	var first time.Time
	var n int
	var last uint32
	var bad bool
	ve := runVideo(vc, view, ep, ep.IP, videoOptions{viewer: true, visible: true, redact: true, log: func(s string) { t.Log(s) }, frame: func(b []byte, shown bool) {
		if !shown {
			return
		}
		v, ok := winmedia.ReadCounter(b)
		if !ok || (n > 0 && v <= last) {
			bad = true
		}
		last = v
		n++
		if first.IsZero() {
			first = time.Now()
		}
		if time.Since(first) >= time.Minute {
			closeView()
		}
	}})
	hostErr := <-he
	be := <-bridgeEnd
	if !errors.Is(ve, context.Canceled) || hostErr != nil || be != nil || n < 60 || bad {
		t.Fatalf("presented=%d last=%d bad=%v viewer=%v host=%v bridge=%v", n, last, bad, ve, hostErr, be)
	}
	t.Logf("60-second local pixel-checked presentation: %d frames, last counter %d", n, last)
}

type mismatchedPath struct{ Signaling }

func (s mismatchedPath) Send(m signal) error {
	if m.Path != nil {
		p := *m.Path
		p.Remote = p.Local
		m.Path = &p
	}
	return s.Signaling.Send(m)
}
func TestVideoRejectsMismatchedPath(t *testing.T) {
	ep := loopEndpoint(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ch := make(chan error, 1)
	go func() { ch <- runVideo(ctx, mismatchedPath{newWire(ctx, b, b)}, ep, ep.IP, videoOptions{viewer: true}) }()
	e := runVideo(ctx, newWire(ctx, a, a), ep, ep.IP, videoOptions{source: "pattern"})
	a.Close()
	<-ch
	if e == nil || !strings.Contains(e.Error(), "disagree on selected RTP path") {
		t.Fatal("expected rejection before capture", e)
	}
}

// SRTP leaves the sequence number and payload type visible. Drop exactly the
// second H.264 datagram; never interfere with DTLS, ICE or RTCP.
type dropVideoPacket struct {
	net.PacketConn
	mu            sync.Mutex
	sent, retries int
	seq           uint16
	dropped       []byte
	changed       bool
}

func (c *dropVideoPacket) WriteTo(p []byte, addr net.Addr) (int, error) {
	if len(p) >= 12 && p[0]>>6 == 2 && p[1]&0x7f == 96 {
		c.mu.Lock()
		c.sent++
		seq := binary.BigEndian.Uint16(p[2:4])
		if c.sent == 2 {
			c.seq = seq
			c.dropped = bytes.Clone(p)
			c.mu.Unlock()
			return len(p), nil
		}
		if c.sent > 2 && seq == c.seq {
			c.retries++
			c.changed = c.changed || !bytes.Equal(c.dropped, p)
		}
		c.mu.Unlock()
	}
	return c.PacketConn.WriteTo(p, addr)
}
func TestReadVideoMappedDecoderPLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	track, tx, rx, incoming := connectTestVideo(t, ctx, loopbackVideoPeerFactory())
	writeIDR := func(stamp uint32) {
		t.Helper()
		if err := track.write(winmedia.Sample{Data: videoTestIDR(1), Stamp: stamp}); err != nil {
			t.Fatal(err)
		}
	}
	// A complete delta updates transport activity but cannot open the decoder.
	if err := track.write(winmedia.Sample{Data: []byte{0, 0, 0, 1, 0x41, 0x55}}); err != nil {
		t.Fatal(err)
	}
	var tr *webrtc.TrackRemote
	select {
	case tr = <-incoming:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	done := make(chan struct{})
	q := make(chan winmedia.Sample, videoHandoffDepth)
	var lastRTP, firstSample atomic.Int64
	var decoderNeedsKey atomic.Bool
	go func() {
		defer close(done)
		_ = readVideoMapped(ctx, newVideoPLI(rx, tr), rx.ID(), tr, q, new(videoCounters), new(rtpTimestampMapper), &lastRTP, &firstSample, &decoderNeedsKey)
	}()
	var first int64
	defer func() {
		cancel()
		rx.Close()
		<-done
		if firstSample.Load() != first {
			t.Error("subsequent IDR changed the first-sample time")
		}
	}()

	readPLI := func() {
		t.Helper()
		if err := tx.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for {
			packets, _, err := tx.ReadRTCP()
			if err != nil {
				t.Fatal("waiting for decoder PLI:", err)
			}
			for _, packet := range packets {
				if pli, ok := packet.(*rtcp.PictureLossIndication); ok && pli.MediaSSRC == uint32(tr.SSRC()) {
					return
				}
			}
		}
	}
	readPLI()
	if lastRTP.Load() == 0 || firstSample.Load() != 0 || len(q) != 0 {
		t.Fatal("delta did not count exclusively as transport activity")
	}
	readIDR := func() {
		t.Helper()
		select {
		case sample := <-q:
			if !winmedia.Keyframe(sample.Data) {
				t.Fatal("expected an IDR")
			}
		case <-ctx.Done():
			t.Fatal("IDR was not released immediately")
		}
	}
	writeIDR(750)
	readIDR()
	// The receiver publishes the timestamp immediately after queueing.
	for first = firstSample.Load(); first == 0; first = firstSample.Load() {
		select {
		case <-ctx.Done():
			t.Fatal("first IDR was not recorded")
		case <-time.After(time.Millisecond):
		}
	}
	decoderNeedsKey.Store(true)
	// A decoder resync overrides the cooldown on the previous PLI.
	writeIDR(1500)
	readPLI()
	readIDR()
}

func TestVideoNACKRepairedBurstHandoff(t *testing.T) {
	for _, fps := range []int{120, 240} {
		t.Run(fmt.Sprint(fps), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			track, _, rx, incoming := connectTestVideo(t, ctx, loopbackVideoPeerFactory())
			step := uint32(90000 / fps)
			deltas := fps * 150 / 1000
			write := func(p *rtp.Packet) {
				t.Helper()
				if err := track.WriteRTP(p); err != nil {
					t.Fatal(err)
				}
			}
			// Withhold one IDR fragment until exactly 150 ms of RTP time has
			// accumulated. This controls repair timing independently of RTCP.
			idr := track.packets.Packetize(videoTestIDR(3*videoMTU), step)
			if len(idr) < 4 {
				t.Fatal("expected a fragmented IDR")
			}
			for i, p := range idr {
				if i != 2 {
					write(p)
				}
			}
			var tr *webrtc.TrackRemote
			select {
			case tr = <-incoming:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			q := make(chan winmedia.Sample, videoHandoffDepth)
			var stats videoCounters
			var plis atomic.Int64
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = readVideoMapped(ctx, func(time.Duration) { plis.Add(1) }, rx.ID(), tr, q, &stats,
					new(rtpTimestampMapper), new(atomic.Int64), new(atomic.Int64), new(atomic.Bool))
			}()
			defer func() { cancel(); rx.Close(); <-done }()
			for i := range deltas {
				for _, p := range track.packets.Packetize([]byte{0, 0, 1, 0x41, byte(i + 1)}, step) {
					write(p)
				}
			}
			write(idr[2])
			// Keep the sink idle until the assembler drains the entire burst.
			sharingWait(t, "repaired burst", func() bool { return len(q) == deltas+1 || plis.Load() != 0 })
			if plis.Load() != 0 || stats.skippedAUs.Load() != 0 || stats.discardedRTPPackets.Load() != 0 {
				t.Fatalf("queued=%d PLIs=%d skipped=%d discarded=%d", len(q), plis.Load(), stats.skippedAUs.Load(), stats.discardedRTPPackets.Load())
			}
			for i := range deltas + 1 {
				s := <-q
				if s.Stamp != idr[0].Timestamp+uint32(i)*step || winmedia.Keyframe(s.Data) != (i == 0) {
					t.Fatalf("out-of-order AU %d at timestamp %d", i, s.Stamp)
				}
			}
		})
	}
}

func TestVideoNACKRepairsWireLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wire := new(dropVideoPacket)
	track, tx, rx, incoming := connectTestVideo(t, ctx, func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(ep.IP.AsSlice())})
		if err != nil {
			return nil, nil, err
		}
		configureUDPBuffers(c)
		wire.PacketConn = c
		return peerOnBoundSocket(ep, wire, opts...)
	})
	// More than the default 64-packet SRTP replay window behind the tail.
	idr := videoTestIDR(128 << 10)
	if err := track.write(winmedia.Sample{Data: idr}); err != nil {
		t.Fatal(err)
	}
	// Leave the track silent: the retransmission alone must release the IDR.
	var tr *webrtc.TrackRemote
	select {
	case tr = <-incoming:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stats := new(videoCounters)
	q := make(chan winmedia.Sample, 2)
	done := make(chan error, 1)
	go func() { done <- readVideo(ctx, rx, tr, q, stats, new(atomic.Bool)) }()
	defer func() { cancel(); rx.Close(); <-done }()
	deadline, _ := ctx.Deadline()
	if err := tx.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	wire.mu.Lock()
	lost := wire.seq
	wire.mu.Unlock()
	// As in the host, reading RTCP drives the responder. Check the actual NACK.
	var requested bool
	for !requested {
		packets, _, err := tx.ReadRTCP()
		if err != nil {
			t.Fatal("waiting for NACK:", err)
		}
		for _, p := range packets {
			if n, ok := p.(*rtcp.TransportLayerNack); ok {
				for _, pair := range n.Nacks {
					pair.Range(func(seq uint16) bool { requested = requested || seq == lost; return !requested })
				}
			}
		}
	}
	select {
	case sample := <-q:
		if !bytes.Equal(sample.Data, idr) {
			t.Fatal("reassembled AU does not match the original")
		}
	case <-ctx.Done():
		t.Fatal("no repaired AU:", ctx.Err())
	}
	wire.mu.Lock()
	retries, changed := wire.retries, wire.changed
	wire.mu.Unlock()
	if changed {
		t.Fatal("NACK repair changed an authenticated packet at the same RTP sequence")
	}
	if retries == 0 || stats.discardedRTPPackets.Load() != 0 || stats.skippedAUs.Load() != 0 {
		t.Fatalf("retransmissions=%d discarded=%d skipped=%d", retries, stats.discardedRTPPackets.Load(), stats.skippedAUs.Load())
	}
	ssrc := uint32(tr.SSRC())
	err := rx.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}, &rtcp.FullIntraRequest{MediaSSRC: ssrc, FIR: []rtcp.FIREntry{{SSRC: ssrc}}}})
	if err != nil {
		t.Fatal(err)
	}
	var pli, fir bool
	for !pli || !fir {
		pkts, _, err := tx.ReadRTCP()
		if err != nil {
			t.Fatal("waiting for PLI/FIR:", err)
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication:
				pli = true
			case *rtcp.FullIntraRequest:
				fir = true
			}
		}
	}
}

func TestConfigureUDPBuffers(t *testing.T) {
	ep := loopEndpoint(t)
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(ep.IP.AsSlice())})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	configureUDPBuffers(c)
	if _, err := c.WriteTo([]byte{1}, c.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, _, err := c.ReadFrom(b[:]); err != nil || n != 1 || b[0] != 1 {
		t.Fatalf("buffered socket read: n=%d payload=%v err=%v", n, b, err)
	}
}
func TestReconnectTimestampStep(t *testing.T) {
	var m rtpTimestampMapper
	m.Map(1000)
	last := m.Map(1375)
	m.ResetEpoch()
	if got := m.Map(12); got != last+375 {
		t.Fatal(got)
	}
	if got := m.Map(12); got != last+750 {
		t.Fatal(got)
	}
}
func TestLevelAndPacing(t *testing.T) {
	for _, v := range []struct {
		id         string
		level, fps int
	}{{"640034", 52, 240}, {"640033", 51, 120}} {
		remote := webrtc.SessionDescription{SDP: "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=video 9 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=fmtp:96 packetization-mode=1;profile-level-id=" + v.id + "\r\n"}
		level := negotiatedH264Level(&remote)
		if level != v.level || winmedia.EffectiveCaptureFPSForLevel(1920, 1080, 240, level) != v.fps {
			t.Fatal(v, level)
		}
	}
	for _, fps := range []int{0, 60, 120, 240} {
		for gaps, want := range map[int]time.Duration{0: 0, 1: 500 * time.Microsecond, 2: time.Millisecond, 3: 2400 * time.Microsecond, 13: 10400 * time.Microsecond, 32: 12 * time.Millisecond} {
			if got := netadapt.PacingWindow(8*gaps+1, 0, fps, 0); got != want {
				t.Fatalf("%d gaps at %d fps paced over %s, want %s", gaps, fps, got, want)
			}
		}
	}
}
func TestVideoBurstPacing(t *testing.T) {
	for _, count := range []int{1, 8, 9, 16, 17, 24, 25, 32, 33, 108, 350} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			track, err := newVideoTrack()
			if err != nil {
				t.Fatal(err)
			}
			const fps = 120
			track.setFPS(fps)
			// One NAL header, then count full-sized FU-A fragments.
			data := bytes.Repeat([]byte{0x55}, 1+count*(videoMTU-14))
			data[0] = 0x65
			now := time.Unix(1, 0)
			start := now
			writes, pauses := 0, 0
			gaps := (count - 1) / 8
			budget := netadapt.PacingWindow(count, len(data), fps, 0)
			track.now = func() time.Time { return now }
			track.pace = func(d time.Duration) {
				pauses++
				now = now.Add(d)
				if writes != 8*pauses || now.Sub(start) != budget*time.Duration(pauses)/time.Duration(gaps) {
					t.Fatalf("unexpected pause %d at packet %d, elapsed %s", pauses, writes, now.Sub(start))
				}
			}
			var seq uint16
			var stamp uint32
			err = track.writePackets(winmedia.Sample{Data: data, Stamp: 1500}, func(p *rtp.Packet) error {
				if writes != 0 && (p.SequenceNumber != seq+1 || p.Timestamp != stamp) {
					t.Fatal("packet order/timestamp changed")
				}
				seq, stamp = p.SequenceNumber, p.Timestamp
				writes++
				return nil
			})
			if err != nil || writes != count || pauses != gaps || now.Sub(start) != budget {
				t.Fatalf("writes=%d pauses=%d elapsed=%s err=%v", writes, pauses, now.Sub(start), err)
			}
		})
	}
}

func TestVideoWeakNetworkPacing(t *testing.T) {
	for _, count := range []int{6, 27} {
		track, err := newVideoTrack()
		if err != nil {
			t.Fatal(err)
		}
		track.setFPS(60)
		track.setTargetBitrate(2_000_000)
		data := bytes.Repeat([]byte{0x55}, 1+count*(videoMTU-14))
		data[0] = 0x65
		start := time.Unix(1, 0)
		now := start
		track.now = func() time.Time { return now }
		track.pace = func(d time.Duration) { now = now.Add(d) }
		window := min(60*time.Millisecond, time.Duration(len(data))*8*time.Second/3_000_000)
		writes := 0
		err = track.writePackets(winmedia.Sample{Data: data}, func(*rtp.Packet) error {
			want := window * time.Duration(writes/4) / time.Duration((count-1)/4)
			if elapsed := now.Sub(start); elapsed != want {
				t.Fatalf("packet %d of %d at %v, want %v", writes, count, elapsed, want)
			}
			writes++
			return nil
		})
		if err != nil || writes != count || now.Sub(start) != window {
			t.Fatalf("writes=%d elapsed=%v want %v err=%v", writes, now.Sub(start), window, err)
		}
	}
}

func TestVideoAutoBitrateEncoder(t *testing.T) {
	// A synthetic 720p60 capture restarts with an existing cap, then gets a
	// second PLI and switches to manual and back to Auto at constant FPS.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	now := time.Unix(100, 0)
	c := autoBitrateController{now: func() time.Time { return now }}
	c.ResetEpoch(now, testVideoSSRC)
	c.OnMediaStatus(winmedia.ActiveMediaStatus{Width: winmedia.Width, Height: winmedia.Height, EffectiveFPS: winmedia.FPS})
	pli := &rtcp.PictureLossIndication{MediaSSRC: testVideoSSRC}
	now = now.Add(2 * time.Second)
	c.OnRTCP(now, pli)

	var fps, manual atomic.Uint32
	fps.Store(winmedia.FPS)
	var rates []uint32
	var opened, reconfigured int
	var nvenc bool
	ctl := winmedia.SourceControl{
		FPSCap: &fps, Bitrate: manual.Load, AutoBitrateCap: c.EncoderCap,
		OnMediaStatus: func(s winmedia.ActiveMediaStatus) {
			c.OnMediaStatus(s)
			rates = append(rates, s.BitrateBps)
			switch len(rates) {
			case 1:
				nvenc = strings.Contains(s.EncoderName, "NVENC")
				now = now.Add(2 * time.Second)
				c.OnRTCP(now, pli)
			case 2:
				manual.Store(winmedia.Mbps)
				c.SetManual(true)
			case 3:
				manual.Store(0)
				c.SetManual(false)
			}
		},
	}
	err := winmedia.SourceWithControl(ctx, "pattern", new(atomic.Bool), func(winmedia.Sample) error {
		if len(rates) >= 4 {
			return context.Canceled
		}
		return nil
	}, func(line string) {
		t.Log(line)
		if strings.HasPrefix(line, "encoder:") {
			opened++
		}
		if strings.HasPrefix(line, "encoder reconfigured:") {
			reconfigured++
		}
	}, ctl)
	want := []uint32{6 * winmedia.Mbps, 4 * winmedia.Mbps, winmedia.Mbps, 8 * winmedia.Mbps}
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(rates, want) {
		t.Fatalf("applied rates %v, want %v, err=%v", rates, want, err)
	}
	if nvenc && (opened != 1 || reconfigured != 3) {
		t.Fatalf("NVENC opened %d times, reconfigured %d times", opened, reconfigured)
	}
}

func TestViewerIntervalRates(t *testing.T) {
	var c videoCounters
	start := time.Unix(1, 0)
	c.presented.Store(120)
	c.bytes.Store(2_000_000)
	if s := c.reportAt(start, start.Add(2*time.Second)); !strings.Contains(s, "fps=60.0 (avg=60.0) RTP-payload=8.00 Mbit/s (avg=8.00)") {
		t.Fatal(s)
	}
	c.presented.Add(10)
	c.bytes.Add(250_000)
	if s := c.reportAt(start, start.Add(4*time.Second)); !strings.Contains(s, "fps=5.0 (avg=32.5) RTP-payload=1.00 Mbit/s (avg=4.50)") {
		t.Fatal(s)
	}
	for _, now := range []time.Time{start.Add(4 * time.Second), start, start.Add(-time.Second)} {
		if s := c.reportAt(start, now); strings.Contains(s, "NaN") || strings.Contains(s, "Inf") {
			t.Fatal(s)
		}
	}
}

func TestH265AnnexBRoundTrip(t *testing.T) {
	tr, err := newVideoTrackForCodec("hevc")
	if err != nil {
		t.Fatal(err)
	}
	tag := winmedia.FrameTag{Epoch: 1<<32 | 3, Serial: 22, Proof: [16]byte{1, 0, 0, 1, 2, 3}}
	key := hevcTestKey(19, 4*videoMTU)
	tagged, err := winmedia.AttachFrameTagForCodec("hevc", key, tag)
	if err != nil {
		t.Fatal(err)
	}
	a := videoFrameAssembler{codec: tr.codec}
	delta := []byte{0, 0, 0, 1, 2, 1, 0xaa}
	for i, au := range [][]byte{delta, tagged, hevcTestKey(21, 5)} {
		packets := tr.packets.Packetize(au, 1500)
		if i == 0 && len(packets) != 1 {
			t.Fatal("expected single NAL")
		}
		if i == 1 {
			if len(packets) < 7 || packets[3].Payload[0]>>1 != 39 || packets[4].Payload[0]>>1 != 49 {
				t.Fatal("missing prefix SEI or FU")
			}
			packets[4], packets[5] = packets[5], packets[4] // NACK repair before the marker
		}
		for j, p := range packets {
			if len(p.Payload) > videoMTU-12 || p.Marker != (j == len(packets)-1) {
				t.Fatal("MTU or marker")
			}
			a.Push(p)
			got := a.Pop()
			if !p.Marker {
				if got != nil {
					t.Fatal("premature AU")
				}
				continue
			}
			if got == nil || got.PrevDroppedPackets != 0 || !bytes.Equal(got.Data, au) || got.PacketTimestamp != p.Timestamp || usableKeyFrame("hevc", got.Data) != (i != 0) {
				t.Fatalf("incorrect AU %d", i)
			}
			if i == 1 {
				clean, proof, ok, err := winmedia.ExtractFrameTagForCodec("hevc", got.Data)
				if err != nil || !ok || proof != tag || !bytes.Equal(clean, key) {
					t.Fatal("receipt changed", err)
				}
			}
		}
	}
}

func TestH265AggregationAndMalformedFragments(t *testing.T) {
	ap := []byte{48 << 1, 1}
	for _, k := range []byte{32, 33, 34, 19} {
		ap = append(ap, 0, 3, k<<1, 1, 0x88)
	}
	a := videoFrameAssembler{codec: "hevc"}
	a.Push(videoPacket(65535, 1, true, ap...))
	if got := a.Pop(); got == nil || !bytes.Equal(got.Data, hevcTestKey(19, 0)) {
		t.Fatal("AP lost NALs")
	}
	for i, parts := range [][][]byte{
		{ap[:len(ap)-1]}, {{98, 1, 0xc1, 1}}, {{98, 1, 0x81, 1}}, {{98, 1, 0x41, 1}},
		{{98, 1, 0x81, 1}, {98, 1, 0x53, 1}}, {{98, 1, 0x81, 1}, {98, 2, 0x41, 2}},
		{{98, 1, 0x81, 1}, {2, 1, 2}}, {{98, 1, 0x81, 1}, {98, 1, 0x41}}, {{100, 1, 1}},
	} {
		for j, p := range parts {
			a.Push(videoPacket(a.next+uint16(j), uint32(i+2), j == len(parts)-1, p...))
		}
		if got := a.Pop(); got == nil || len(got.Data) != 0 || got.PrevDroppedPackets == 0 {
			t.Fatalf("accepted malformed payload %d", i)
		}
	}
}

func TestH265MaxAU(t *testing.T) {
	tr, err := newVideoTrackForCodec("hevc")
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{winmedia.MaxAU, winmedia.MaxAU + 1} {
		au := hevcTestKey(19, size-len(hevcTestKey(19, 0)))
		a := videoFrameAssembler{codec: "hevc"}
		for _, p := range tr.packets.Packetize(au, 1500) {
			a.Push(p)
		}
		got := a.Pop()
		if got == nil || len(a.packets) != 0 {
			t.Fatal("AU not consumed")
		}
		if size == winmedia.MaxAU {
			if !bytes.Equal(got.Data, au) {
				t.Fatal("rejected maximum AU")
			}
		} else {
			if len(got.Data) != 0 || got.PrevDroppedPackets == 0 {
				t.Fatal("oversized AU survived")
			}
			if tr.writePackets(winmedia.Sample{Data: au}, func(*rtp.Packet) error { t.Fatal("sent oversized AU"); return nil }) == nil {
				t.Fatal("no sender error")
			}
		}
	}
}

func TestAV1RTPRoundTrip(t *testing.T) {
	if _, err := newVideoAPIOptionsForCodec("av1"); err != nil {
		t.Fatal(err)
	}
	tr, err := newVideoTrackForCodec("av1")
	if err != nil {
		t.Fatal(err)
	}
	a := videoFrameAssembler{codec: tr.codec}
	tag := winmedia.FrameTag{Epoch: 1<<32 | 3, Serial: 22, Proof: [16]byte{1, 0, 0, 1, 2, 3}}
	for _, size := range []int{1, 5 * videoMTU} {
		key := av1TestKey(size)
		tagged, err := winmedia.AttachFrameTagForCodec("av1", key, tag)
		if err != nil {
			t.Fatal(err)
		}
		// Pion removes temporal delimiters, padding, and OBU size fields.
		// Sequence header, T.35, and frame share the first packet (W=3).
		tu := append([]byte{0x12, 0}, tagged...)
		packets := tr.packets.Packetize(append(tu, 0x7a, 1, 0), 1500)
		if len(packets) == 0 || packets[0].Payload[0]&0x38 != 0x38 || packets[0].Payload[2] != 0x08 {
			t.Fatal("expected a new AV1 sequence with no in-band OBU size")
		}
		if size == 1 {
			if len(packets) != 1 {
				t.Fatal("small TU did not fit one packet")
			}
		} else {
			if len(packets) < 4 || packets[0].Payload[0]&0x40 == 0 || packets[1].Payload[0]&0xc0 != 0xc0 {
				t.Fatal("missing AV1 fragmentation flags")
			}
			packets[1], packets[2] = packets[2], packets[1] // repaired before the marker
		}
		for i, p := range packets {
			if len(p.Payload) > videoMTU-12 || p.Marker != (i == len(packets)-1) {
				t.Fatal("MTU or marker")
			}
			a.Push(p)
			if !p.Marker && a.Pop() != nil {
				t.Fatal("released partial AV1 frame")
			}
		}
		got := a.Pop()
		if got == nil || got.PrevDroppedPackets != 0 || got.PacketTimestamp != packets[0].Timestamp ||
			!bytes.Equal(got.Data, tagged) || !usableKeyFrame("av1", got.Data) {
			t.Fatalf("incorrect AV1 TU for frame size %d", size)
		}
		clean, proof, ok, err := winmedia.ExtractFrameTagForCodec("av1", got.Data)
		if err != nil || !ok || proof != tag || !bytes.Equal(clean, key) {
			t.Fatal("AV1 receipt changed", err)
		}
	}
}

func TestAV1RTPNVENC(t *testing.T) {
	hw, err := winmedia.ProbeHardwareCapabilities()
	if err != nil || !strings.Contains(hw.Codecs[winmedia.CodecAV1].BackendName, "NVENC") || !hw.EncodeFormats()["av1"].NV12 {
		t.Skip("AV1 NVENC unavailable")
	}
	tr, err := newVideoTrackForCodec("av1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var fps atomic.Uint32
	fps.Store(60)
	tag := winmedia.FrameTag{Epoch: 1<<32 | 1, Proof: [16]byte{7}}
	ctl := winmedia.SourceControl{
		VideoCodec: "av1", FPSCap: &fps,
		AutoBitrateCap: func() uint32 { return 600_000 },
		Issue: func() (winmedia.FrameTag, bool) {
			tag.Serial++
			return tag, true
		},
	}
	a := videoFrameAssembler{codec: "av1"}
	frames := 0
	err = winmedia.SourceWithControl(ctx, "pattern", new(atomic.Bool), func(s winmedia.Sample) error {
		if err := tr.writePackets(s, func(p *rtp.Packet) error {
			a.Push(p)
			return nil
		}); err != nil {
			return err
		}
		got := a.Pop()
		if got == nil || got.PrevDroppedPackets != 0 || len(got.Data) == 0 {
			t.Fatalf("NVENC frame %d lost in RTP", frames)
		}
		clean, proof, ok, err := winmedia.ExtractFrameTagForCodec("av1", got.Data)
		key := usableKeyFrame("av1", clean)
		if err != nil || !ok || proof != tag || key != usableKeyFrame("av1", s.Data) || frames == 0 && !key {
			t.Fatalf("NVENC frame %d changed key or proof: %v", frames, err)
		}
		frames++
		if frames == 4 {
			return context.Canceled
		}
		return nil
	}, func(line string) { t.Log(line) }, ctl)
	if !errors.Is(err, context.Canceled) || frames != 4 {
		t.Fatalf("NVENC emitted %d frames: %v", frames, err)
	}
}

func TestAV1RTPMalformedFragments(t *testing.T) {
	a := videoFrameAssembler{codec: "av1"}
	if a.partitionHead(nil) || a.partitionHead([]byte{0x10}) || a.partitionHead([]byte{0x90, 1}) {
		t.Fatal("short payload or continuation accepted as a head")
	}
	// W=0 with two explicit lengths, followed by a fragmented extension
	// header crossing the sequence wrap. The result is a valid delta.
	a.Push(videoPacket(65535, 1, false, 0x40, 2, 0x28, 1, 1, 0x34))
	a.Push(videoPacket(0, 1, true, 0x90, 0x20, 0x30))
	if got := a.Pop(); got == nil || !bytes.Equal(got.Data, []byte{0x2a, 1, 1, 0x36, 0x20, 1, 0x30}) {
		t.Fatal("lost length-prefixed or extended OBU")
	}
	for i, parts := range [][][]byte{
		{nil}, {{0x10}}, {{0x90, 0x30, 0x30}}, {{0x50, 0x30, 0x30}}, // short, orphan, unfinished
		{{0x50, 0x30}, {0x10, 0x30, 0x30}}, // missing Z
		{{0x10, 0x28, 1}, {0x90, 0x30}},    // missing Y
		{{0x50, 0x30}, {0x98, 0x30}},       // N and Z
		{{0x18, 0x30, 0x30}},               // N on a delta
		{{0x11, 0x30, 0x30}},               // reserved bit
		{{0x20, 2, 0x30, 0x30}},            // missing Wth element
		{{0, 0, 2, 0x30, 0x30}}, {{0, 3, 0x30, 0x30}}, {{0, 0xff}},
		{{0x10, 0x32, 1, 0x30, 0x30}},                              // in-band size disagrees with RTP
		{{0x10, 0x34}}, {{0x10, 0x31, 0x30}}, {{0x10, 0x30, 0x10}}, // short extension, bad OBU, bare key
	} {
		for j, p := range parts {
			a.Push(videoPacket(a.next+uint16(j), uint32(i+2), j == len(parts)-1, p...))
		}
		if got := a.Pop(); got == nil || len(got.Data) != 0 || got.PrevDroppedPackets == 0 {
			t.Fatalf("accepted damaged AV1 payloads %x", parts)
		}
	}
}

func TestAV1RTPStartupLoss(t *testing.T) {
	tr, err := newVideoTrackForCodec("av1")
	if err != nil {
		t.Fatal(err)
	}
	packets := tr.packets.Packetize(av1TestKey(3*videoMTU), 18000)
	delta := []byte{0x32, 1, 0x30}
	next := tr.packets.Packetize(delta, 1500)[0]
	for _, missing := range []int{0, 1} {
		a := videoFrameAssembler{codec: "av1"}
		for i, p := range packets {
			if i != missing {
				a.Push(p)
			}
		}
		if a.Pop() != nil {
			t.Fatal("released incomplete frame during NACK window")
		}
		a.Push(next) // beyond the repair window
		if got := a.Pop(); got == nil || got.PrevDroppedPackets == 0 || !bytes.Equal(got.Data, delta) {
			t.Fatalf("missing fragment %d did not discard the entire keyframe", missing)
		}
	}
}

func TestAV1RTPMaxAU(t *testing.T) {
	tr, err := newVideoTrackForCodec("av1")
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{winmedia.MaxAU, winmedia.MaxAU + 1} {
		// One frame header byte and four bytes of LEB128 payload size.
		tu := binary.AppendUvarint([]byte{0x32}, uint64(size-5))
		tu = append(tu, bytes.Repeat([]byte{0x30}, size-5)...)
		a := videoFrameAssembler{codec: "av1"}
		for _, p := range tr.packets.Packetize(tu, 1500) {
			a.Push(p)
		}
		got := a.Pop()
		if got == nil || len(a.packets) != 0 {
			t.Fatal("TU not consumed")
		}
		if size == winmedia.MaxAU {
			if !bytes.Equal(got.Data, tu) {
				t.Fatal("rejected maximum TU")
			}
		} else if len(got.Data) != 0 || got.PrevDroppedPackets == 0 {
			t.Fatal("restoring OBU size exceeded MaxAU")
		}
	}
}

func TestAV1LiveRTPFrameProofAndLoss(t *testing.T) {
	testLiveRTPFrameProofAndLoss(t, "av1", webrtc.MimeTypeAV1, 100, av1TestKey(4*videoMTU), []byte{0x32, 1, 0x30}, 2)
}

func TestHEVCLiveRTPFrameProofAndLoss(t *testing.T) {
	testLiveRTPFrameProofAndLoss(t, "hevc", webrtc.MimeTypeH265, 98, hevcTestKey(19, 4*videoMTU), []byte{0, 0, 0, 1, 2, 1, 0xaa}, 6)
}

func testLiveRTPFrameProofAndLoss(t *testing.T, codec, mime string, pt webrtc.PayloadType, key, delta []byte, missing int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tr, _, rx, incoming := connectTestVideoForCodec(t, ctx, loopbackVideoPeerFactory(), codec)
	tag := winmedia.FrameTag{Epoch: 1<<32 | 1, Serial: 3, Proof: [16]byte{42}}
	data, err := winmedia.AttachFrameTagForCodec(codec, key, tag)
	if err != nil {
		t.Fatal(err)
	}
	send := func(au []byte, stamp uint32, missing int) {
		t.Helper()
		index := 0
		err := tr.writePackets(winmedia.Sample{Data: au, Stamp: stamp}, func(p *rtp.Packet) error {
			index++
			if index == missing {
				return nil
			}
			return tr.WriteRTP(p)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	send(data, 0, 0)
	remote := simAwait(t, ctx, incoming)
	if !strings.EqualFold(remote.Codec().MimeType, mime) || remote.PayloadType() != pt || recoveryForPeer(rx.ID()) == nil {
		t.Fatal("wrong track or no recovery interceptor")
	}
	q := make(chan winmedia.Sample, 4)
	stats := new(videoCounters)
	done := make(chan error, 1)
	go func() {
		done <- readVideoMapped(ctx, newVideoPLI(rx, remote), rx.ID(), remote, q, stats, new(rtpTimestampMapper), new(atomic.Int64), new(atomic.Int64), new(atomic.Bool))
	}()
	check := func() {
		t.Helper()
		sample := simAwait(t, ctx, q)
		clean, proof, ok, err := winmedia.ExtractFrameTagForCodec(codec, sample.Data)
		if err != nil || !ok || proof != tag || !bytes.Equal(clean, key) {
			t.Fatal("missing exact frame receipt", err)
		}
	}
	check()
	send(key, 1500, missing)
	send(delta, 18000, 0)
	send(data, 19500, 0)
	check()
	if stats.discardedRTPPackets.Load() == 0 || stats.skippedAUs.Load() == 0 {
		t.Fatal("loss did not gate the delta")
	}
	cancel()
	_ = remote.SetReadDeadline(time.Now())
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader did not stop")
	}
}

func TestHEVCSenderChainRecovery(t *testing.T) {
	var active atomic.Pointer[videoTrack]
	var force atomic.Bool
	tr := &videoTrack{codec: "hevc"}
	active.Store(tr)
	sender := asyncVideoSender{active: &active, forceKey: &force, wake: make(chan struct{}, 1)}
	delta := []byte{0, 0, 0, 1, 2, 1, 0xaa}
	for _, data := range [][]byte{delta, delta, hevcTestKey(21, 1), delta} {
		if err := sender.enqueue(winmedia.Sample{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	if !force.Load() || sender.queueDrops.Load() != 2 || len(sender.queue) != 2 || !usableKeyFrame("hevc", sender.queue[0].sample.Data) {
		t.Fatal("overflow failed to preserve the HEVC restart")
	}
}
