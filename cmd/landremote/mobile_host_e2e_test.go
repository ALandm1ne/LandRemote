package main

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

type mobileSignal struct {
	*testSignal
	to                         *testSignal
	sender, recipient          *rendezvous.Identity
	seen                       sync.Map
	display, noDriver, dropBye bool
}

func (s *mobileSignal) SendRelay(_ string, e rendezvous.Envelope) error {
	verify := func() error {
		return rendezvous.VerifyEnvelope(e, s.sender.Public, s.sender.DeviceID, s.recipient.DeviceID, time.Now())
	}
	if err := verify(); err != nil {
		return err
	}
	h := mobileHello()
	h.Display = s.display
	full := rendezvous.MobileScope{OrdinaryOnly: true, Text: true, Display: s.display}
	var replacement any
	switch e.Kind {
	case rendezvous.KindBye:
		if s.dropBye {
			return nil
		}
	case rendezvous.KindHello:
		replacement = h
	case rendezvous.KindReady:
		var r rendezvous.VideoReady
		if rendezvous.DecodeVideoLeg(e.Payload, &r) != nil {
			return rendezvous.ErrMobileScope
		}
		if scope, err := rendezvous.MobileReadyScope(h, r); err != nil || scope != full {
			return rendezvous.ErrMobileScope
		}
		if s.display {
			// The test drives mobile DCEP itself after both path proofs.
			// Suppress the desktop viewer's pre-offer display channel.
			r.Display = false
			replacement = r
		}
	case rendezvous.KindOffer, rendezvous.KindAnswer:
		var p rendezvous.SDPPayload
		if err := rendezvous.DecodeVideoLeg(e.Payload, &p); err != nil {
			return err
		}
		if e.Kind == rendezvous.KindOffer {
			p.Caps = full.Caps()
			replacement = p
		} else {
			full.Display = s.display && !s.noDriver
			if !maps.Equal(p.Caps, full.Caps()) {
				return rendezvous.ErrMobileScope
			}
		}
	}
	if replacement != nil {
		var err error
		e, err = rendezvous.SignEnvelope(s.sender, s.recipient.DeviceID, e.Kind, e.SessionID, e.Epoch, e.Attempt, replacement, time.Now())
		if err != nil {
			return err
		}
		if err = verify(); err != nil {
			return err
		}
	}
	s.seen.Store(e.Kind, true)
	s.to.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
	return nil
}

func fakeFocus() wininput.FocusIdentity {
	return wininput.FocusIdentity{Logon: "user", Desktop: hostaccess.UserDesktop, Foreground: 10, Child: 11, PID: 12, Thread: 13, Created: 14}
}
func certified(wininput.FocusIdentity) bool { return true }

func TestMobileHostSignedControlLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc := &mobileSignal{testSignal: newTestSignal(), sender: host, recipient: viewer}
	vc := &mobileSignal{testSignal: newTestSignal(), sender: viewer, recipient: host}
	hc.to, vc.to = vc.testSignal, hc.testSignal
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	policy := tempPolicy(t)
	device := new(inputtest.Memory)
	clock := time.Now()
	var commits atomic.Int32
	var owner atomic.Pointer[pairedHostInput]
	var login atomic.Bool
	fixture := &videoFixture{testDevice: device, testRect: &input.Rect{Width: 640, Height: 480}, mobileSetup: func(m *mobileGeneration) {
		id := m.focus.Observe(clock, fakeFocus(), certified)
		m.matches = func(v uint64) bool { return id == v }
		m.unicode = func(b []byte, match func() bool) error {
			if string(b) != "hi" || !match() {
				return input.ErrDevice
			}
			commits.Add(1)
			return nil
		}
	}}
	source := func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
		if ctl.AllowLoginDesktop() || ctl.Geometry == nil {
			return errors.New("missing ordinary-only restrictions")
		}
		tick := time.NewTicker(30 * time.Millisecond)
		defer tick.Stop()
		var stamp uint32
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				tag, ok := ctl.Issue()
				if !ok {
					continue
				}
				g, ok := ctl.Geometry(tag)
				if !ok {
					continue
				}
				data, err := media.AttachSourceGeometry(pairedTestIDR(0x33), g)
				if err != nil {
					return err
				}
				data, err = media.AttachFrameTag(data, tag)
				if err != nil {
					return err
				}
				stamp += 2700
				if err := emit(winmedia.Sample{Data: data, Stamp: stamp}); err != nil {
					return err
				}
			}
		}
	}
	channel := make(chan *webrtc.DataChannel, 1)
	replies := make(chan inputwire.MobileGuard, 8)
	vf := &videoFixture{shown: func([]byte, bool, winmedia.FrameTag, bool) bool { return true }, mobileChannel: func(d *webrtc.DataChannel) {
		d.OnMessage(func(msg webrtc.DataChannelMessage) {
			if g, err := inputwire.DecodeMobileGuard(msg.IsString, msg.Data, inputwire.HostToController); err == nil {
				select {
				case replies <- g:
				case <-ctx.Done():
				}
			}
		})
		channel <- d
	}}
	sink := func(ctx context.Context, _ bool, q <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
		if err := ctl.Event(winmedia.ViewerEvent{Focused: true}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case s := <-q:
			clean, tag, ok, err := media.ExtractFrameTag(s.Data)
			if !ok || err != nil {
				return errors.New("frame tag")
			}
			_, g, ok, err := media.ExtractSourceGeometry(clean)
			if !ok || err != nil || g.CaptureW != 640 {
				return errors.New("source geometry")
			}
			if err = ctl.Frame(nil, true, tag, true); err != nil {
				return err
			}
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-q:
			}
		}
	}
	done := make(chan error, 2)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wg.Go(func() {
		done <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
			Identity: host, Store: hs, Client: hc, Source: "pattern", ControlMode: "desktop", Policy: policy, AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, DisableAudio: true, Fixture: fixture, RunSource: source, Now: func() time.Time { return clock },
			OnHostInput: func(h *pairedHostInput) {
				h.access.desktop = func() string {
					if login.Load() {
						return hostLoginScreen
					}
					return hostOrdinaryDesktop
				}
				owner.Store(h)
			}, OnRejected: func(s string) { t.Log(s) },
		})
	})
	wg.Go(func() {
		done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AllowLoopback: true, DisableAudio: true, Fixture: vf, RunSink: sink, VideoCodec: "h264",
		})
	})
	receive := func(op byte) inputwire.MobileGuard {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("ended before op %d: %v", op, err)
		case <-ctx.Done():
			t.Fatalf("timeout waiting for op %d", op)
		case r := <-replies:
			if r.Op != op || r.Status != 0 {
				t.Fatalf("op %d status %d", r.Op, r.Status)
			}
			return r
		}
		return inputwire.MobileGuard{}
	}
	challenge := receive(inputwire.OpForegroundChallenge)
	d := <-channel
	for _, s := range []*mobileSignal{hc, vc} {
		for _, kind := range []string{rendezvous.KindVideoPath, rendezvous.KindInputPath} {
			if _, ok := s.seen.Load(kind); !ok {
				t.Fatal("unverified path", kind)
			}
		}
	}
	send := func(b []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err = d.Send(b); err != nil {
			t.Fatal(err)
		}
	}
	guard := func(g inputwire.MobileGuard) { send(inputwire.EncodeMobileGuard(g, inputwire.ControllerToHost)) }
	guard(replyTo(challenge))
	click := inputwire.StampedEvent{Epoch: challenge.InputEpoch, Event: input.Event{Kind: input.Button, Code: 1, Down: true, X: 639, Y: 479}}
	send(inputwire.EncodeInput(click), nil)
	click.Event.Down = false
	send(inputwire.EncodeInput(click), nil)
	bind := inputwire.MobileGuard{Op: inputwire.OpBindTarget, RequestSeq: 1, InputEpoch: challenge.InputEpoch, FrameRef: challenge.FrameRef}
	guard(bind)
	bound := receive(inputwire.OpTargetBound)
	guard(inputwire.MobileGuard{Op: inputwire.OpPrepareText, InputEpoch: bind.InputEpoch, RequestSeq: 2, FrameRef: bind.FrameRef, TargetRef: bound.TargetRef, Serial: 9, ByteCount: 2, UnitCount: 2})
	ready := receive(inputwire.OpTextReady)
	send(inputwire.EncodeTextCommit(inputwire.TextCommit{InputEpoch: bind.InputEpoch, CommitSerial: ready.Serial, UTF8: []byte("hi")}))
	receive(inputwire.OpTextResult)
	state := device.State()
	if state.Applied != 3 || state.X != 65535 || state.Y != 65535 || !state.Neutral() || commits.Load() != 1 {
		t.Fatal("unexpected device state", state.Applied)
	}
	h := owner.Load()
	login.Store(true)
	h.refreshAccess()
	if h.controlAvailable() || h.loginInputAllowed() || device.State() != state {
		t.Fatal("login regrant")
	}
}
