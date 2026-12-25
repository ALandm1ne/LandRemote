//go:build windows && cgo

package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

// The only substitutions for the production session are the source geometry,
// the OS device, and the visibility of a *decoded* synthetic image. Neither
// a signaling message nor a test-side call issues or invents a frame receipt.
func TestInputNativeVideo(t *testing.T) {
	for _, finish := range []string{"revoke", "disconnect"} {
		t.Run(finish, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
			defer cancel()
			ep := loopEndpoint(t)
			hwire, vwire, _ := localBridgeMode(t, ctx, ep.IP, "sim")
			dev := new(inputtest.Memory)
			rect := input.Rect{X: 160, Y: 0, Width: 960, Height: 720}
			policy := tempPolicy(t)
			viewReady := make(chan *viewerInput, 1)
			hostReady := make(chan *hostInput, 1)
			peer := make(chan *webrtc.PeerConnection, 1)
			edges := make(chan error, 32)
			notShown := make(chan error, 4)
			stale := make(chan error, 8)
			receipt := make(chan struct{}, 1)
			beat := make(chan struct{}, 1)
			tags := make(chan input.Frame, 1)
			var pixels atomic.Int64
			var visible atomic.Bool
			visible.Store(true)
			record := func(kind byte, err error) {
				switch kind {
				case inputwire.MsgInput:
					edges <- err
				case inputwire.MsgNotPresented:
					select {
					case notShown <- err:
					default:
					}
				case inputwire.MsgPresented:
					if err != nil {
						select {
						case stale <- err:
						default:
						}
					} else {
						select {
						case receipt <- struct{}{}:
						default:
						}
					}
				case inputwire.MsgHeartbeat:
					if err == nil {
						select {
						case beat <- struct{}{}:
						default:
						}
					}
				}
			}
			hostDone, viewDone := make(chan error, 1), make(chan error, 1)
			summary := make(chan string, 1)
			go func() {
				hostDone <- runVideo(ctx, hwire, ep, ep.IP, videoOptions{ControlMode: "sim", source: "pattern", policy: policy, test: &videoFixture{testRect: &rect, testDevice: dev, observed: record, host: func(h *hostInput) { hostReady <- h }}, log: func(s string) {
					if strings.HasPrefix(s, "input-sim summary:") {
						summary <- s
					}
				}})
			}()
			go func() {
				viewDone <- runVideo(ctx, vwire, ep, ep.IP, videoOptions{ControlMode: "sim", viewer: true, test: &videoFixture{viewer: func(v *viewerInput) { viewReady <- v }, peer: func(pc *webrtc.PeerConnection) { peer <- pc }, shown: func(raw []byte, real bool, f winmedia.FrameTag, tagged bool) bool {
					if real {
						t.Error("headless decoder reported D3D presentation")
					}
					if _, ok := winmedia.ReadCounter(raw); !ok {
						return false
					}
					pixels.Add(1)
					if tagged {
						select {
						case tags <- input.Frame(f):
						default:
						}
					}
					return visible.Load()
				}}})
			}()
			defer func() {
				cancel()
				<-viewDone
				<-hostDone
				select {
				case s := <-summary:
					if !strings.HasSuffix(s, "neutral=true") {
						t.Error("non-neutral sim summary")
					}
				default:
					t.Error("no sim summary")
				}
			}()
			h, v := simAwait(t, ctx, hostReady), simAwait(t, ctx, viewReady)
			if err := v.event(winmedia.ViewerEvent{Focused: true}); err != nil {
				t.Fatal(err)
			}
			first := simAwait(t, ctx, tags)
			simAwait(t, ctx, receipt)
			simAwait(t, ctx, beat)
			send := func(e input.Event) {
				t.Helper()
				if err := v.event(winmedia.ViewerEvent{Event: e}); err != nil {
					t.Fatal(err)
				}
			}
			edge := func(e input.Event, want error) {
				t.Helper()
				send(e)
				if got := simAwait(t, ctx, edges); got != want {
					t.Fatalf("dispatch: got %v want %v", got, want)
				}
			}
			key := input.Event{Kind: input.Key, Code: 0x2a, Down: true}
			left := input.Event{Kind: input.Button, Code: 1, Down: true, X: 270, Y: 400}
			for i := 0; i < 10; i++ {
				k := key
				k.Down = i%2 == 0
				send(k)
			}
			for range 10 {
				if err := simAwait(t, ctx, edges); err != nil {
					t.Fatal("key burst reordered")
				}
			}
			if s := dev.State(); s.Applied != 10 || !s.Neutral() {
				t.Fatal("key burst incomplete")
			}
			before := dev.State()
			bar := left
			bar.X = 1
			edge(bar, input.ErrOutside)
			if before != dev.State() {
				t.Fatal("black bar caused an action")
			}
			for i := uint16(1); i <= 5; i++ {
				b := left
				b.Code = i
				edge(b, nil)
				if !dev.State().Buttons[i] {
					t.Fatal("missing button down")
				}
				b.Down = false
				b.X = -2
				pos := dev.State()
				edge(b, nil)
				if s := dev.State(); s.Buttons[i] || s.X != pos.X || s.Y != pos.Y {
					t.Fatal("off-picture release moved or stuck")
				}
			}
			edge(key, nil)
			edge(left, nil)
			edge(input.Event{Kind: input.Absolute, X: rect.X + rect.Width - 1, Y: 719}, nil)
			edge(input.Event{Kind: input.Wheel, X: -120, Y: 240}, nil)
			s := dev.State()
			if s.WheelX != -120 || s.WheelY != 240 || !s.Buttons[1] || !s.Keys[key.Code] || s.X != 65535 || s.Y != 65535 {
				t.Fatal("normalized drag or wheel changed held state")
			}
			// No focus transition, key-up, heartbeat injection, or local event here:
			// the decoded-frame visibility signal alone must neutralize the host.
			visible.Store(false)
			if err := simAwait(t, ctx, notShown); err != nil || !dev.State().Neutral() || dev.State().Releases != s.Releases+1 {
				t.Fatal("occlusion did not release controls")
			}
			v.mu.Lock()
			focused, activeEpoch := v.focused, v.epoch
			v.mu.Unlock()
			if !focused || activeEpoch != 0 {
				t.Fatal("focused viewer did not invalidate receipt on NotPresented")
			}
			if err := v.send(inputwire.EncodePresented(first)); err != nil {
				t.Fatal(err)
			}
			if simAwait(t, ctx, stale) != input.ErrFrame {
				t.Fatal("old receipt accepted")
			}
			if err := v.send(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: first.Epoch, Event: key})); err != nil {
				t.Fatal(err)
			}
			if simAwait(t, ctx, edges) != input.ErrPaused {
				t.Fatal("input after visibility loss")
			}
			// Wait for *presentation* in the replacement epoch, not merely an issued tag.
			select {
			case <-receipt:
			default:
			}
			visible.Store(true)
			simAwait(t, ctx, receipt)
			edge(key, nil)
			edge(left, nil)
			s = dev.State()
			if !s.Keys[key.Code] || !s.Buttons[1] {
				t.Fatal("disconnect/revocation precondition")
			}
			if finish == "revoke" {
				if err := h.localRevoke(); err != nil {
					t.Fatal(err)
				}
				if policy.check() != errRevoked {
					t.Fatal("revoke not persisted")
				}
				if err := v.send(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: first.Epoch, Event: key})); err != nil {
					t.Fatal(err)
				}
				if simAwait(t, ctx, edges) != input.ErrPaused {
					t.Fatal("revocation did not mute channel")
				}
				n := pixels.Load()
				for pixels.Load() == n && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
				if pixels.Load() == n {
					t.Fatal("video stopped on revoke")
				}
			} else {
				if err := simAwait(t, ctx, peer).Close(); err != nil {
					t.Fatal(err)
				}
				for !dev.State().Neutral() && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
			}
			if end := dev.State(); !end.Neutral() || end.Releases != s.Releases+1 {
				t.Fatal("held Backspace/button not released exactly once")
			}
		})
	}
}

func TestInputReadOnlyRefusesRogueChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	dev := new(inputtest.Memory)
	view := make(chan error, 1)
	go func() {
		view <- runVideo(ctx, newWire(ctx, b, b), ep, ep.IP, videoOptions{viewer: true, test: &videoFixture{peer: func(pc *webrtc.PeerConnection) {
			if _, e := pc.CreateDataChannel(inputwire.Label, nil); e != nil {
				t.Error(e)
			}
		}}})
	}()
	err := runVideo(ctx, newWire(ctx, a, a), ep, ep.IP, videoOptions{source: "pattern", test: &videoFixture{testDevice: dev}})
	cancel()
	a.Close()
	<-view
	if err == nil || !strings.Contains(err.Error(), "read-only video does not accept data channels") || dev.State() != (inputtest.State{}) {
		t.Fatal("read-only session accepted SCTP or touched device", err)
	}
}

type wrongInputPath struct{ Signaling }

func (w wrongInputPath) Send(m signal) error {
	if m.Kind == "input-path" {
		p := *m.Path
		p.Local = p.Remote
		m.Path = &p
	}
	return w.Signaling.Send(m)
}
func TestInputNativeRefusesWrongPath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	dev := new(inputtest.Memory)
	v := make(chan error, 1)
	go func() {
		v <- runVideo(ctx, wrongInputPath{newWire(ctx, b, b)}, ep, ep.IP, videoOptions{viewer: true, ControlMode: "sim"})
	}()
	e := runVideo(ctx, newWire(ctx, a, a), ep, ep.IP, videoOptions{source: "pattern", ControlMode: "sim", policy: tempPolicy(t), test: &videoFixture{testDevice: dev, testRect: &input.Rect{Width: 8, Height: 8}, host: func(*hostInput) { t.Error("capture grant before path verification") }}})
	cancel()
	a.Close()
	<-v
	if !errors.Is(e, inputwire.ErrRoute) || dev.State() != (inputtest.State{}) {
		t.Fatal("mismatched data path", e)
	}
}

// Exercise the desktop backend wiring without ever constructing its OS submitter.
func TestInputNativeMockDesktop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ep := loopEndpoint(t)
	hwire, vwire, _ := localBridgeMode(t, ctx, ep.IP, "desktop")
	records := make(chan []wininput.Action, 4)
	var rejectOnce atomic.Bool
	dev := wininput.NewSendInputWithSubmit(func(a []wininput.Action) error {
		if rejectOnce.Swap(false) {
			return input.ErrDevice
		}
		records <- a
		return nil
	})
	edges := make(chan error, 4)
	policy := tempPolicy(t)
	h, v := make(chan error, 1), make(chan error, 1)
	ready := make(chan *viewerInput, 1)
	presented := make(chan struct{}, 1)
	go func() {
		h <- runVideo(ctx, hwire, ep, ep.IP, videoOptions{source: "pattern", ControlMode: "desktop", policy: policy, test: &videoFixture{testDevice: dev, testRect: &input.Rect{Width: 1280, Height: 720}, observed: func(k byte, e error) {
			if k == inputwire.MsgInput {
				edges <- e
			}
			if k == inputwire.MsgPresented && e == nil {
				select {
				case presented <- struct{}{}:
				default:
				}
			}
		}}})
	}()
	go func() {
		v <- runVideo(ctx, vwire, ep, ep.IP, videoOptions{viewer: true, ControlMode: "desktop", test: &videoFixture{viewer: func(x *viewerInput) { ready <- x }, shown: func(b []byte, _ bool, _ winmedia.FrameTag, _ bool) bool { _, ok := winmedia.ReadCounter(b); return ok }}})
	}()
	defer func() { cancel(); <-v; <-h }()
	peer := simAwait(t, ctx, ready)
	if err := peer.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	simAwait(t, ctx, presented)
	if err := peer.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 0xe4, Down: true}}); err != nil {
		t.Fatal(err)
	}
	down := simAwait(t, ctx, records)
	if len(down) != 1 || down[0] != (wininput.Action{Type: 1, Scan: 0x1d, Flags: 9}) {
		t.Fatal("unexpected in-memory KEYBDINPUT")
	}
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	oldEpoch := peer.epoch
	peer.mu.Unlock()
	rejectOnce.Store(true)
	if err := peer.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Wheel, Y: 120}}); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, edges); !errors.Is(err, input.ErrDevice) {
		t.Fatal("expected device rejection", err)
	}
	if release := simAwait(t, ctx, records); len(release) != 1 || release[0].Flags != 11 {
		t.Fatal("device rejection retained held key")
	}
	for {
		simAwait(t, ctx, presented)
		peer.mu.Lock()
		resumed := peer.epoch > oldEpoch
		peer.mu.Unlock()
		if resumed {
			break
		}
	}
	if err := peer.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 0xe4, Down: true}}); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatal("replacement receipt failed", err)
	}
	if accepted := simAwait(t, ctx, records); len(accepted) != 1 || accepted[0] != down[0] {
		t.Fatal("submission did not recover")
	}
	// External host-side --revoke also affects a running grant; no peer command
	// can restore it, even if the operator later allows a *new* connection.
	if err := policy.set(true); err != nil {
		t.Fatal(err)
	}
	up := simAwait(t, ctx, records)
	if len(up) != 1 || up[0] != (wininput.Action{Type: 1, Scan: 0x1d, Flags: 11}) {
		t.Fatal("revocation lost extended-key release")
	}
}

type delayedCloseSignaling struct {
	Signaling
	delay time.Duration
}

func (d delayedCloseSignaling) Send(m signal) error {
	if m.Kind == string(endStopped) {
		time.Sleep(d.delay)
	}
	return d.Signaling.Send(m)
}

// Regression test for P2A viewer-first close race: when viewer closes its window,
// SCTP DataChannel teardown over LAN UDP can beat the signaling "close" frame.
// Host must still release held controls fail-closed AND exit cleanly (nil).
func TestInputNativeViewerFirstGracefulClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	viewCtx, viewCancel := context.WithCancel(ctx)
	defer viewCancel()

	ep := loopEndpoint(t)
	hwire, vwire, _ := localBridgeMode(t, ctx, ep.IP, "sim")
	dev := new(inputtest.Memory)
	rect := input.Rect{Width: 1280, Height: 720}
	policy := tempPolicy(t)
	viewReady := make(chan *viewerInput, 1)
	viewPeer := make(chan *webrtc.PeerConnection, 1)
	edges := make(chan error, 8)
	receipt := make(chan struct{}, 1)

	hostDone, viewDone := make(chan error, 1), make(chan error, 1)
	go func() {
		hostDone <- runVideo(ctx, hwire, ep, ep.IP, videoOptions{
			ControlMode: "sim",
			source:      "pattern",
			policy:      policy,
			test: &videoFixture{
				testRect:   &rect,
				testDevice: dev,
				observed: func(kind byte, err error) {
					if kind == inputwire.MsgPresented && err == nil {
						select {
						case receipt <- struct{}{}:
						default:
						}
					} else if kind == inputwire.MsgInput {
						edges <- err
					}
				},
			},
		})
	}()
	go func() {
		// Delay signaling "close" by 40ms so SCTP OnClose definitely fires on Host first.
		viewDone <- runVideo(viewCtx, delayedCloseSignaling{Signaling: vwire, delay: 40 * time.Millisecond}, ep, ep.IP, videoOptions{
			ControlMode: "sim",
			viewer:      true,
			test: &videoFixture{
				viewer: func(v *viewerInput) { viewReady <- v },
				peer:   func(pc *webrtc.PeerConnection) { viewPeer <- pc },
				shown: func(b []byte, _ bool, _ winmedia.FrameTag, _ bool) bool {
					_, ok := winmedia.ReadCounter(b)
					return ok
				},
			},
		})
	}()

	v := simAwait(t, ctx, viewReady)
	vp := simAwait(t, ctx, viewPeer)
	if err := v.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	simAwait(t, ctx, receipt)
	if err := v.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 0x04, Down: true}}); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatalf("key down failed: %v", err)
	}
	before := dev.State()
	if !before.Keys[0x04] {
		t.Fatal("expected key 0x04 held before viewer close")
	}

	// Simulate the real two-machine race: viewer closes (sending "close" after 40ms)
	// while SCTP tears down over LAN UDP immediately.
	viewCancel()
	_ = vp.Close()

	hostErr := simAwait(t, ctx, hostDone)
	<-viewDone
	if hostErr != nil {
		t.Fatalf("expected host to exit cleanly on viewer-first close, got: %v", hostErr)
	}
	end := dev.State()
	if !end.Neutral() || end.Releases != before.Releases+1 {
		t.Fatalf("expected fail-closed key release on viewer-first close: %+v", end)
	}
}
