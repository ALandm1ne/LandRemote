package main

// Generic gray-frame fixture exercises both desktop and future game mode.
import (
	"context"
	"encoding/binary"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
)

// RTP carries one complete 2x2 grayscale image and its frame receipt per
// packet. No system codec, capture, physical display or desktop is involved.
var simCodec = webrtc.RTPCodecCapability{MimeType: "video/X-LandRemote-Test-Gray", ClockRate: 90000}

type simFrame struct {
	Ref    input.Frame
	Pixels [4]byte
}

func simPixels(serial uint64) [4]byte { return [4]byte{0, byte(serial), ^byte(serial), 255} }

type simLeg struct{ video, data videoPath }
type inputLoop struct {
	ctx              context.Context
	host             *input.Host
	dev              *inputtest.Memory
	channel          *webrtc.DataChannel
	video            *webrtc.TrackLocalStaticRTP
	viewPC           *webrtc.PeerConnection
	frames           chan simFrame
	results          chan error // host observations, not a substitute transport for input
	closed           chan struct{}
	hostChannel      *webrtc.DataChannel
	bound            atomic.Pointer[webrtc.DataChannel]
	seq              uint16
	hostLeg, viewLeg simLeg
}

func simAwait[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("input fixture timed out")
	}
	var zero T
	return zero
}
func simPeer(t *testing.T, ep endpoint) *webrtc.PeerConnection {
	t.Helper()
	m := new(webrtc.MediaEngine)
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: simCodec, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	pc, closePeer, err := lanPeer(ep, webrtc.WithMediaEngine(m))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePeer)
	return pc
}
func simChannelOK(d *webrtc.DataChannel) bool {
	return d.Label() == inputwire.Label && d.Ordered() && d.MaxPacketLifeTime() == nil && d.MaxRetransmits() == nil
}
func simDataPath(t *testing.T, d *webrtc.DataChannel, ep endpoint) videoPath {
	t.Helper()
	if !simChannelOK(d) || d.Transport() == nil {
		t.Fatal(inputwire.ErrRoute)
	}
	o, err := observeTransport(d.Transport().Transport(), ep, ep.IP)
	if err != nil {
		t.Fatal(inputwire.ErrRoute)
	}
	return o.video()
}
func (f *inputLoop) bind(h, v simLeg) error {
	if h.video != h.data || v.video != v.data || h.data.Local != v.data.Remote || h.data.Remote != v.data.Local || !h.data.Local.IsValid() || !h.data.Remote.IsValid() {
		f.bound.Store(nil)
		f.host.Revoke()
		return inputwire.ErrRoute
	}
	f.bound.Store(f.hostChannel)
	return nil
}
func newInputLoop(t *testing.T) *inputLoop {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	f := &inputLoop{ctx: ctx, dev: new(inputtest.Memory), frames: make(chan simFrame, 4), results: make(chan error, 16), closed: make(chan struct{})}
	f.host = input.NewHost(f.dev, nil)
	t.Cleanup(f.host.Disconnect)
	ep := loopEndpoint(t)
	hostWire, viewWire, _ := localBridge(t, ctx, ep.IP)
	hsig, vsig := &logSignal{Signaling: hostWire}, &logSignal{Signaling: viewWire}
	hpc := simPeer(t, ep)
	f.viewPC = simPeer(t, ep)
	t.Cleanup(cancel)
	var once sync.Once
	disconnect := func() { once.Do(func() { f.host.Disconnect(); close(f.closed) }) }
	hpc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateClosed:
			disconnect()
		}
	})
	hOpen := make(chan *webrtc.DataChannel, 1)
	vOpen := make(chan struct{})
	var primary atomic.Bool
	hpc.OnDataChannel(func(d *webrtc.DataChannel) {
		d.OnMessage(func(m webrtc.DataChannelMessage) {
			err := inputwire.Dispatch(f.host, f.bound.Load() == d, true, m.IsString, m.Data)
			select {
			case f.results <- err:
			case <-ctx.Done():
			}
		})
		// Other channels never inherit the verified channel's authority, even
		// when the peer reuses the exact same label.
		if !simChannelOK(d) || !primary.CompareAndSwap(false, true) {
			return
		}
		d.OnClose(disconnect)
		d.OnOpen(func() {
			select {
			case hOpen <- d:
			case <-ctx.Done():
			}
		})
	})
	var err error
	f.channel, err = f.viewPC.CreateDataChannel(inputwire.Label, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.channel.OnOpen(func() { close(vOpen) })
	f.video, err = webrtc.NewTrackLocalStaticRTP(simCodec, "pattern", "input-test")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := hpc.AddTransceiverFromTrack(f.video, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		t.Fatal(err)
	}
	rx, err := f.viewPC.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		t.Fatal(err)
	}
	f.viewPC.OnTrack(func(track *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		if r != rx.Receiver() || track.Kind() != webrtc.RTPCodecTypeVideo || track.Codec().MimeType != simCodec.MimeType {
			return
		}
		for {
			pkt, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			var image simFrame
			n, err := binary.Decode(pkt.Payload, binary.BigEndian, &image)
			if err != nil || n != len(pkt.Payload) || !pkt.Marker || image.Pixels != simPixels(image.Ref.Serial) {
				return
			}
			select {
			case f.frames <- image:
			case <-ctx.Done():
				return
			}
		}
	})
	neg := make(chan error, 1)
	go func() { neg <- negotiate(ctx, hsig, hpc, false, ep.IP, ep.IP) }()
	if err = negotiate(ctx, vsig, f.viewPC, true, ep.IP, ep.IP); err != nil {
		t.Fatal(err)
	}
	if err = simAwait(t, ctx, neg); err != nil {
		t.Fatal(err)
	}
	f.hostChannel = simAwait(t, ctx, hOpen)
	simAwait(t, ctx, vOpen)
	// Use the same reciprocal video-path verification as P1, then observe
	// the separate SCTP transport from each actual open channel.
	type result struct {
		p   videoPath
		err error
	}
	hp := make(chan result, 1)
	go func() {
		p, e := verifyVideoPath(ctx, hsig, false, tx.Sender().Transport(), ep, ep.IP)
		hp <- result{p, e}
	}()
	vp, err := verifyVideoPath(ctx, vsig, true, rx.Receiver().Transport(), ep, ep.IP)
	if err != nil {
		t.Fatal(inputwire.ErrRoute)
	}
	hostPath := simAwait(t, ctx, hp)
	if hostPath.err != nil {
		t.Fatal(inputwire.ErrRoute)
	}
	f.hostLeg = simLeg{hostPath.p, simDataPath(t, f.hostChannel, ep)}
	f.viewLeg = simLeg{vp, simDataPath(t, f.channel, ep)}
	t.Cleanup(func() {
		if !reflect.DeepEqual(hsig.sent, []string{"answer", "video-path"}) || !reflect.DeepEqual(vsig.sent, []string{"connect", "offer", "video-path"}) {
			t.Error("unexpected signaling; input must stay on the data channel")
		}
	})
	return f
}
func (f *inputLoop) raw(t *testing.T, b []byte) error {
	t.Helper()
	if err := f.channel.Send(b); err != nil {
		t.Fatal("fixture send failed")
	}
	return simAwait(t, f.ctx, f.results)
}
func (f *inputLoop) frame(t *testing.T) input.Frame {
	t.Helper()
	issued, ok := f.host.IssueFrame()
	if !ok {
		t.Fatal("no presentable frame")
	}
	payload, err := binary.Append(nil, binary.BigEndian, simFrame{issued, simPixels(issued.Serial)})
	if err != nil {
		t.Fatal("frame encoding failed")
	}
	f.seq++
	err = f.video.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: f.seq, Timestamp: uint32(f.seq) * 3000, Marker: true}, Payload: payload})
	if err != nil {
		t.Fatal("fixture video send failed")
	}
	got := simAwait(t, f.ctx, f.frames)
	if got.Ref != issued {
		t.Fatal("RTP frame receipt changed")
	}
	return got.Ref
}

// Only the simulated presenter's success branch emits a receipt. The caller
// passes a reference decoded at the viewer, never the host's local issuance.
func (f *inputLoop) present(t *testing.T, ref input.Frame, shown bool) error {
	t.Helper()
	if !shown {
		return f.raw(t, inputwire.EncodeNotPresented(ref.Epoch))
	}
	return f.raw(t, inputwire.EncodePresented(ref))
}
