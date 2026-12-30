package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

type sessionGameMouse struct {
	inputtest.Memory
	before func()
}

func (*sessionGameMouse) GameInputHealthy() bool { return true }
func (d *sessionGameMouse) ApplyGameBatch(move, edge input.Event, claim func() bool) error {
	if d.before != nil {
		d.before()
	}
	if !claim() {
		return input.ErrPaused
	}
	for _, e := range []input.Event{move, edge} {
		if e.Kind != 0 {
			if err := d.Apply(e); err != nil {
				return err
			}
		}
	}
	return nil
}

type sessionTestPad struct {
	state           input.GamepadState
	neutral, closed int
	serial          uint64
	low, high       byte
}

func (d *sessionTestPad) Report(s input.GamepadState) error   { d.state = s; return nil }
func (d *sessionTestPad) Neutralize() error                   { d.neutral++; d.state = input.GamepadState{}; return nil }
func (d *sessionTestPad) Close() error                        { d.closed++; return nil }
func (d *sessionTestPad) Rumble() (uint64, byte, byte, error) { return d.serial, d.low, d.high, nil }

// Exercise the two serial readers over a copy-on-send loop. Each record uses
// the real binary codec, and both desktop and game receipts traverse the
// paired access gate. Nothing in the fixture can submit OS input.
type gameLoop struct {
	t                *testing.T
	h                *hostGame
	v                *viewerInput
	mouse            sessionGameMouse
	pad              sessionTestPad
	caps             qtGameCapabilities
	rumble           input.GamepadMotor
	toHost, toViewer [][]byte
	seq              uint64
	desktop          string
	opens            int
}

func newGameLoop(t *testing.T, available bool) *gameLoop {
	t.Helper()
	f := &gameLoop{t: t, desktop: hostOrdinaryDesktop}
	o := &pairedHostInput{dev: &f.mouse, access: pairedAccess{
		peer: "peer", instance: "logon", session: func() string { return "logon" },
		desktop: func() string { return f.desktop }, paired: func() bool { return true },
		policy: func() (policyRow, bool) { return policyRow{}, true },
	}}
	const epoch = 7
	h := input.NewHostAt(o.dev, nil, epoch<<32)
	o.activateEpoch(h)
	t.Cleanup(func() { o.endEpoch(h) })
	if err := o.selected(input.Rect{Width: 640, Height: 480}, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	f.h = newHostGame(epoch, o, h, new(gameHistory), func(b []byte) error { f.toViewer = append(f.toViewer, bytes.Clone(b)); return nil })
	f.h.probe = func() wininput.GamepadStatus {
		if available {
			return wininput.GamepadStatus{Available: true}
		}
		return wininput.GamepadStatus{Reason: wininput.ViGEmBusNotInstalled}
	}
	f.h.open = func() (input.GamepadDevice, error) { f.opens++; return &f.pad, nil }
	f.v = &viewerInput{transportEpoch: epoch, connected: func() bool { return true }, send: func(b []byte) error { f.toHost = append(f.toHost, bytes.Clone(b)); return nil }}
	f.v.game = newViewerGame(epoch, f.v.send, func(c qtGameCapabilities, m *input.GamepadMotor) {
		if m != nil {
			f.rumble = *m
		} else {
			f.caps = c
		}
	})
	f.event(winmedia.ViewerEvent{Focused: true})
	return f
}

func (f *gameLoop) pump() {
	f.t.Helper()
	for n := 0; len(f.toHost)+len(f.toViewer) != 0; n++ {
		if n > 100 {
			f.t.Fatal("game feedback loop")
		}
		if len(f.toHost) != 0 {
			b := f.toHost[0]
			f.toHost = f.toHost[1:]
			if err := f.h.dispatch(true, webrtc.DataChannelMessage{Data: b}); err != nil {
				f.t.Fatalf("host %x: %v", b[:min(len(b), 4)], err)
			}
		} else {
			b := f.toViewer[0]
			f.toViewer = f.toViewer[1:]
			if err := f.v.game.receive(webrtc.DataChannelMessage{Data: b}); err != nil {
				f.t.Fatalf("viewer %x: %v", b[:min(len(b), 4)], err)
			}
		}
	}
}

func (f *gameLoop) event(e winmedia.ViewerEvent) {
	f.t.Helper()
	if err := f.v.event(e); err != nil {
		f.t.Fatal(err)
	}
	f.pump()
}

func (f *gameLoop) frame() {
	f.t.Helper()
	tag, ok := f.h.owner.issue()
	if !ok {
		f.t.Fatal("no capture tag")
	}
	f.h.history.issued(tag, time.Now())
	f.h.history.sent(tag)
	f.seq++
	msg := qtPresentMsg{Shown: true, Active: true, Tagged: true, Seq: f.seq, configID: 2, epoch: f.v.transportEpoch}
	if err := f.v.presented(true, tag, true); err != nil {
		f.t.Fatal(err)
	}
	if err := f.v.gamePresented(msg, tag); err != nil {
		f.t.Fatal(err)
	}
	f.pump()
}

func (f *gameLoop) lock() {
	f.t.Helper()
	if err := f.v.game.mode(true); err != nil {
		f.t.Fatal(err)
	}
	f.pump()
	if f.caps.RelativeMouseActive || f.h.session == nil {
		f.t.Fatal("missing preparation barrier")
	}
	f.frame()
	if !f.caps.RelativeMouseActive {
		f.t.Fatal("missing game permit")
	}
}

func TestGameSessionHistory(t *testing.T) {
	var h gameHistory
	at := time.Now()
	tag := winmedia.FrameTag{Epoch: 3, Serial: 42, Proof: [16]byte{1, 2}}
	p := input.GameProof{TagSerial: tag.Serial, TagProof: tag.Proof}
	h.issued(tag, at)
	if _, ok := h.verify(tag.Epoch, p); ok {
		t.Fatal("unsent frame accepted")
	}
	h.sent(tag)
	if got, ok := h.verify(tag.Epoch, p); !ok || got != at {
		t.Fatal("send changed original frame time")
	}
	other := tag
	other.Epoch++
	h.issued(other, time.Now())
	h.sent(tag)
	if _, ok := h.verify(other.Epoch, p); ok {
		t.Fatal("delayed send validated newer epoch")
	}
}

func TestGameSessionRelativeMouseAndLegacy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGameLoop(t, false)
		if len(f.toViewer) != 0 || f.h.enabled {
			t.Fatal("unsolicited game bytes")
		}
		f.frame()
		if !f.caps.RelativeMouseSupported || f.caps.GamepadAvailable || f.caps.GamepadReason != wininput.ViGEmBusNotInstalled || f.opens != 0 {
			t.Fatalf("unexpected caps %+v", f.caps)
		}
		held := winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 4, Down: true}}
		f.event(held)
		if !f.mouse.State().Keys[4] {
			t.Fatal("desktop key lost")
		}
		f.lock()
		if !f.mouse.State().Neutral() {
			t.Fatal("desktop key survived mode change")
		}
		if err := f.v.game.delta(-1234, 601, 5, 120, -240); err != nil {
			t.Fatal(err)
		}
		f.pump()
		f.event(held)
		got := f.mouse.State()
		if got.X != -1234 || got.Y != 601 || !got.Buttons[1] || !got.Buttons[3] || got.WheelX != 120 || got.WheelY != -240 || !got.Keys[4] {
			t.Fatalf("missing atomic batch: %+v", got)
		}
		legacy := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: f.v.epoch, Event: input.Event{Kind: input.Absolute, X: 1, Y: 1}})
		if err := f.h.dispatch(true, webrtc.DataChannelMessage{Data: legacy}); !errors.Is(err, input.ErrPaused) {
			t.Fatalf("mixed input: %v", err)
		}
		time.Sleep(42 * time.Millisecond)
		if err := f.h.tick(); err != nil {
			t.Fatal(err)
		}
		f.pump()
		f.frame()
		if err := f.v.game.mode(false); err != nil {
			t.Fatal(err)
		}
		f.pump()
		if !f.mouse.State().Neutral() || f.caps.RelativeMouseActive {
			t.Fatal("escape left held input")
		}
		f.frame()
		f.event(held)
		if !f.mouse.State().Keys[4] {
			t.Fatal("legacy input did not resume")
		}
		f.event(winmedia.ViewerEvent{})
		if !f.mouse.State().Neutral() {
			t.Fatal("blur did not clear input")
		}
	})
}

func TestGameSessionPadAndRumble(t *testing.T) {
	for _, exit := range []string{"detach", "blur", "revoke", "disconnect", "expiry", "cancel", "driver-failure"} {
		t.Run(exit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newGameLoop(t, true)
				if exit == "driver-failure" {
					f.h.open = func() (input.GamepadDevice, error) { return nil, input.ErrDevice }
				}
				f.frame()
				pad := func(s input.GamepadState) {
					t.Helper()
					if err := f.v.game.padState(true, s); err != nil {
						t.Fatal(err)
					}
					f.pump()
				}
				s := input.GamepadState{Buttons: 0x1000, LT: 255, RT: 43, LX: -32768, RY: 32767}
				pad(s)
				if f.h.session != nil {
					t.Fatal("non-neutral pad acquired a root")
				}
				pad(input.GamepadState{})
				f.frame()
				if exit == "driver-failure" {
					if f.caps.GamepadAvailable || !f.caps.RelativeMouseSupported {
						t.Fatal("failure blocked mouse or left pad available")
					}
					f.frame()
					f.lock()
					return
				}
				if f.opens != 1 || f.pad.neutral == 0 || !f.v.game.armed {
					t.Fatal("missing neutral or feedback arm")
				}
				pad(s)
				s.LY = -99
				pad(s)
				s.ButtonRevision = 1
				if f.pad.state != s {
					t.Fatalf("pad got %+v", f.pad.state)
				}
				f.pad.serial, f.pad.low, f.pad.high = 1, 255, 3
				if err := f.h.tick(); err != nil {
					t.Fatal(err)
				}
				f.pump()
				if f.rumble.Low != 16383 || f.rumble.High != 771 || f.rumble.DurationMS != 150 {
					t.Fatalf("rumble %+v", f.rumble)
				}
				f.pad.serial, f.pad.low, f.pad.high = 2, 0, 0
				if err := f.h.tick(); err != nil {
					t.Fatal(err)
				}
				f.pump()
				if f.rumble.DurationMS != 0 || f.rumble.Seq != 2 {
					t.Fatal("missing motor stop")
				}
				switch exit {
				case "detach":
					if err := f.v.game.padState(false, input.GamepadState{}); err != nil {
						t.Fatal(err)
					}
					f.pump()
				case "blur":
					f.event(winmedia.ViewerEvent{})
				case "revoke":
					f.h.owner.deny()
				case "disconnect":
					f.h.owner.endEpoch(f.h.host)
				case "expiry":
					time.Sleep(151 * time.Millisecond)
					synctest.Wait()
				case "cancel":
					ctx, cancel := context.WithCancel(t.Context())
					go f.h.run(ctx, func() bool { return true })
					synctest.Wait()
					cancel()
					synctest.Wait()
				}
				if f.pad.closed != 1 || f.pad.neutral < 2 || f.pad.state != (input.GamepadState{}) {
					t.Fatalf("target retained: %+v", f.pad)
				}
			})
		})
	}
}

func TestGameSessionRevocationAndBadPackets(t *testing.T) {
	for _, exit := range []string{"revoked-before-commit", "unverified", "login", "stale-proof", "wrong-direction", "malformed"} {
		t.Run(exit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newGameLoop(t, false)
				f.frame()
				f.lock()
				if err := f.v.game.delta(1, 2, 1, 0, 0); err != nil {
					t.Fatal(err)
				}
				b := f.toHost[0]
				valid := true
				switch exit {
				case "revoked-before-commit":
					f.mouse.before = f.h.owner.deny
				case "unverified":
					valid = false
				case "login":
					f.desktop = hostLoginScreen
				case "stale-proof":
					time.Sleep(151 * time.Millisecond)
				case "wrong-direction":
					b[2] = byte(inputwire.GameChallenge & 255)
				case "malformed":
					b = b[:10]
				}
				m := webrtc.DataChannelMessage{Data: b}
				if err := dispatchDesktopInput(f.h.host, true, m); !errors.Is(err, inputwire.ErrWire) {
					t.Fatal("generic route accepted game traffic")
				}
				if err := f.h.dispatch(valid, m); err == nil {
					t.Fatal("unsafe game batch accepted")
				}
				if s := f.mouse.State(); !s.Neutral() || s.Applied != 0 {
					t.Fatalf("unsafe submission: %+v", s)
				}
			})
		})
	}
}

func TestGameSessionCombinedInput(t *testing.T) {
	for _, first := range []string{"pad", "mouse"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newGameLoop(t, true)
				g := f.v.game
				f.frame()
				mouse := func() error { return g.mode(true) }
				pad := func() error { return g.padState(true, input.GamepadState{}) }
				if first == "pad" {
					mouse, pad = pad, mouse
				}
				// The second request crosses the first Prepared. The old
				// lease must retire before a combined one can be issued.
				if mouse() != nil || pad() != nil {
					t.Fatal("could not request combined input")
				}
				f.pump()
				if g.id != 0 || f.h.session != nil || f.opens != 0 {
					t.Fatal("superseded lease still active")
				}
				f.frame()
				f.frame()
				if !g.armed || !f.caps.RelativeMouseActive || f.opens != 1 {
					t.Fatal("combined root was not ready")
				}
				if g.delta(10, -12, 1, 0, 0) != nil || g.padState(true, input.GamepadState{Buttons: 1}) != nil {
					t.Fatal("combined input rejected")
				}
				f.pump()
				if f.pad.state.Buttons != 1 || !f.mouse.State().Buttons[1] {
					t.Fatal("combined edges lost")
				}
				if g.padState(false, input.GamepadState{}) != nil {
					t.Fatal("detach failed")
				}
				f.pump()
				if f.pad.closed != 1 || !f.caps.RelativeMouseActive || !f.mouse.State().Buttons[1] {
					t.Fatal("pad detach disturbed mouse")
				}
				if g.mode(false) != nil {
					t.Fatal("escape failed")
				}
				f.pump()
				if !f.mouse.State().Neutral() || g.busy() {
					t.Fatal("escape left input active")
				}
			})
		})
	}
}

func TestGameSessionRejectsLatePermitAndInvalidCapability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGameLoop(t, false)
		f.frame()
		g := f.v.game
		for _, b := range [][]byte{
			{gameCapsKind, gameVersion, 4},
			{gameCapsKind, gameVersion, 1, 0xff},
			{gameCapsKind, gameVersion, 1, '\n'},
			{gameCapsKind, gameVersion, 3, 'x'},
		} {
			if err := g.receive(webrtc.DataChannelMessage{Data: b}); !errors.Is(err, inputwire.ErrWire) {
				t.Fatal("invalid capabilities accepted")
			}
		}
		if err := g.mode(true); err != nil {
			t.Fatal(err)
		}
		f.pump()
		// Delay delivery of the Permit, not the host's initial proof.
		send := f.h.send
		var delayed []byte
		f.h.send = func(b []byte) error { delayed = bytes.Clone(b); return nil }
		f.frame()
		f.h.send = send
		time.Sleep(input.GamepadIdle)
		if err := g.receive(webrtc.DataChannelMessage{Data: delayed}); err != nil {
			t.Fatal(err)
		}
		f.pump()
		if g.busy() || f.caps.RelativeMouseActive || f.mouse.State().Applied != 0 {
			t.Fatal("late permit reacquired input")
		}
	})
}

// The game profile must be selected by DCEP on the original input channel.
// Keep the desktop fixture's channel entirely separate.
func newGameInputLoop(t *testing.T, host *input.Host) *inputLoop {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ep := loopEndpoint(t)
	hs, vs, _ := localBridge(t, ctx, ep.IP)
	hpc, vpc := simPeer(t, ep), simPeer(t, ep)
	wire := &inputLoop{ctx: ctx, host: host, viewPC: vpc, frames: make(chan simFrame, 2)}
	opened := make(chan *webrtc.DataChannel, 1)
	hpc.OnDataChannel(func(d *webrtc.DataChannel) {
		d.OnOpen(func() { opened <- d })
	})
	var err error
	wire.channel, err = createInputChannel(vpc, true)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	wire.channel.OnOpen(func() { close(ready) })
	wire.video, err = webrtc.NewTrackLocalStaticRTP(simCodec, "pattern", "game-test")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := hpc.AddTransceiverFromTrack(wire.video, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		t.Fatal(err)
	}
	rx, err := vpc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		t.Fatal(err)
	}
	vpc.OnTrack(func(track *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		for r == rx.Receiver() && track.Codec().MimeType == simCodec.MimeType {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			var frame simFrame
			n, err := binary.Decode(packet.Payload, binary.BigEndian, &frame)
			if err != nil || n != len(packet.Payload) || !packet.Marker || frame.Pixels != simPixels(frame.Ref.Serial) {
				return
			}
			select {
			case wire.frames <- frame:
			case <-ctx.Done():
				return
			}
		}
	})
	neg := make(chan error, 1)
	go func() { neg <- negotiate(ctx, hs, hpc, false, ep.IP, ep.IP) }()
	if err := negotiate(ctx, vs, vpc, true, ep.IP, ep.IP); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, neg); err != nil {
		t.Fatal(err)
	}
	wire.hostChannel = simAwait(t, ctx, opened)
	simAwait(t, ctx, ready)
	if !gameChannel(wire.hostChannel) || !gameChannel(wire.channel) {
		t.Fatal("game profile was not negotiated on both ends of the ordered input channel")
	}
	leg := func(video *webrtc.DTLSTransport, d *webrtc.DataChannel) simLeg {
		t.Helper()
		o, err := observeTransport(video, ep, ep.IP)
		if err != nil {
			t.Fatal(err)
		}
		return simLeg{o.video(), simDataPath(t, d, ep)}
	}
	if err := wire.bind(leg(tx.Sender().Transport(), wire.hostChannel), leg(rx.Receiver().Transport(), wire.channel)); err != nil {
		t.Fatal(err)
	}
	return wire
}

func TestGameSessionWebRTCAdapters(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		wire := newInputLoop(t)
		if gameChannel(wire.hostChannel) || gameChannel(wire.channel) || newViewerInput(wire.channel, func() bool { return false }).gameChannel {
			t.Fatal("legacy ordered input channel opted into game traffic")
		}
	})
	f := newGameLoop(t, false)
	wire := newGameInputLoop(t, f.h.host)
	bound := func() bool { return wire.bound.Load() == wire.hostChannel }
	old := f.h
	f.h = old.owner.bindGame(old.epoch, old.host, old.history, wire.hostChannel, bound)
	if f.h == nil {
		t.Fatal("missing verified host adapter")
	}
	f.h.probe = old.probe
	type delivery struct {
		op  inputwire.GameOp
		err error
	}
	delivered := make(chan delivery, 16)
	wire.hostChannel.OnMessage(func(m webrtc.DataChannelMessage) {
		d := delivery{err: f.h.dispatch(bound(), m)}
		if len(m.Data) >= 3 && m.Data[0] == inputwire.MsgGamingControlV1 {
			d.op = inputwire.GameOp(m.Data[0])<<8 | inputwire.GameOp(m.Data[2])
		} else if d.err == nil {
			return // fast reports may precede the reliable fence
		}
		select {
		case delivered <- d:
		case <-wire.ctx.Done():
		}
	})
	expect := func(op inputwire.GameOp) {
		t.Helper()
		if got := simAwait(t, wire.ctx, delivered); got.err != nil || got.op != op {
			t.Fatalf("host got op %x, err %v, want %x", got.op, got.err, op)
		}
	}
	v := newViewerInput(wire.channel, bound)
	if !v.gameChannel {
		t.Fatal("viewer ignored negotiated game profile")
	}
	caps := make(chan qtGameCapabilities, 4)
	v.mu.Lock()
	v.transportEpoch = f.h.epoch
	v.game = newViewerGame(f.h.epoch, v.send, func(c qtGameCapabilities, motor *input.GamepadMotor) {
		if motor == nil {
			select {
			case caps <- c:
			case <-wire.ctx.Done():
			}
		}
	})
	v.mu.Unlock()
	send := func(fn func() error) {
		t.Helper()
		v.mu.Lock()
		err := fn()
		v.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := v.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	// Both receipts must come from images actually received over RTP.
	present := func() {
		t.Helper()
		acquired := time.Now()
		tag := winmedia.FrameTag(wire.frame(t))
		f.h.history.issued(tag, acquired)
		f.h.history.sent(tag)
		if err := v.presented(true, tag, true); err != nil {
			t.Fatal(err)
		}
		msg := qtPresentMsg{Shown: true, Active: true, Tagged: true, Seq: uint64(wire.seq), configID: 2, epoch: f.h.epoch}
		send(func() error { return v.gamePresented(msg, tag) })
	}
	present()
	if c := simAwait(t, wire.ctx, caps); !c.RelativeMouseSupported || c.RelativeMouseActive || c.GamepadAvailable || c.GamepadReason != wininput.ViGEmBusNotInstalled {
		t.Fatalf("bad capability advertisement: %+v", c)
	}
	send(func() error { return v.game.mode(true) })
	expect(inputwire.GameOpen)
	for {
		v.mu.Lock()
		ready := v.game.challenge != 0
		v.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-wire.ctx.Done():
			t.Fatal("viewer received no challenge")
		case <-time.After(time.Millisecond):
		}
	}
	present()
	expect(inputwire.GameProve)
	if !simAwait(t, wire.ctx, caps).RelativeMouseActive {
		t.Fatal("missing game permit")
	}
	send(func() error { return v.game.delta(-123, 45, 1, 0, 0) })
	expect(inputwire.GameMotionFence)
	held := f.mouse.State()
	if held.X != -123 || held.Y != 45 || !held.Buttons[1] {
		t.Fatalf("missing motion or button down: %+v", held)
	}
	send(func() error { return v.game.mode(false) })
	expect(inputwire.GameClose)
	if got := f.mouse.State(); !got.Neutral() || got.Releases != held.Releases+1 {
		t.Fatal("escape did not release held game input")
	}
}

// The virtual target responds only after receiving the requested button and axis.
type loopbackGamepad struct{ sessionTestPad }

func (d *loopbackGamepad) Report(s input.GamepadState) error {
	if s.Buttons == 4096 && s.LX == -1234 {
		d.serial, d.low, d.high = 1, 255, 3
	}
	return d.sessionTestPad.Report(s)
}

// Exercise the real paired offer, verified SCTP path, RTP sender and Qt sink.
// Only signaling, capture, the local Qt client and native devices are synthetic.
func TestPairedVideoGameQtLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc, vc := newTestSignal(), newTestSignal()
	hc.out, vc.out = vc.in, hc.in
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	caps := baselineVideoCaps()
	var mouse sessionGameMouse
	var pad loopbackGamepad
	var owner atomic.Pointer[pairedHostInput]
	h := PairedVideoHostConfig{
		Identity: host, Store: hs, Client: hc, Source: "pattern", ControlMode: "desktop", Policy: tempPolicy(t),
		AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, DisableAudio: true, LocalEncodeCaps: &caps,
		Fixture:     &videoFixture{testDevice: &mouse, testRect: &input.Rect{Width: 640, Height: 480}},
		OnHostInput: owner.Store,
		gameFixture: func(g *hostGame) {
			g.probe = func() wininput.GamepadStatus { return wininput.GamepadStatus{Available: true} }
			g.open = func() (input.GamepadDevice, error) { return &pad, nil }
		},
		RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
			tick := time.NewTicker(16 * time.Millisecond)
			defer tick.Stop()
			for stamp := uint32(0); ; stamp += 1440 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-tick.C:
					au := pairedTestIDR(0x33)
					if tag, ok := ctl.Issue(); ok {
						var err error
						if au, err = winmedia.AttachFrameTag(au, tag); err != nil {
							return err
						}
					}
					if err := emit(winmedia.Sample{Data: au, Stamp: stamp}); err != nil {
						return err
					}
				}
			}
		},
	}
	v := PairedVideoControllerConfig{
		Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, Visible: true,
		AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, DisableAudio: true,
	}
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: host.DeviceID})
	p.version, p.gamingInput, p.decodeCaps = 2, true, caps
	p.configure(&v, t.TempDir())
	done := make(chan error, 2)
	var workers sync.WaitGroup
	workers.Go(func() { done <- RunPairedVideoHost(ctx, h) })
	workers.Go(func() { done <- RunPairedVideoController(ctx, v) })
	defer func() { cancel(); workers.Wait() }()

	// Drive the Qt end of the pipe, acknowledging only AUs it actually read.
	// Poll the physical pad while waiting for feedback, including during attach.
	nextState := func(pollPad bool) []byte {
		t.Helper()
		for {
			f, _ := p.next()
			switch f.kind {
			case 0:
				select {
				case <-p.wake:
				case err := <-done:
					t.Fatalf("paired session ended early: %v", err)
				case <-ctx.Done():
					t.Fatal("timed out waiting for Qt game state")
				}
			case qtVideoConfig:
				p.in <- qtJSON(qtConfigAck, qtConfigAckMsg{ConfigID: 1, Epoch: 1, OK: true})
			case qtVideoAU2:
				au, err := decodeQtVideoAU2(f.data, 0)
				if err != nil {
					t.Fatal(err)
				}
				p.videoSent(au.Seq, time.Now())
				p.in <- qtJSON(qtPresent2, qtPresent2Msg{Epoch: au.Epoch, ConfigID: au.ConfigID, Seq: au.Seq,
					ReceivedNS: au.ReceivedNS, Shown: true, Active: true, Tagged: au.Flags&1 != 0, Width: 640, Height: 480})
				if pollPad {
					p.in <- qtFrame{kind: qtGamingInputBatch, data: []byte(`{"type":"gamepad_state","generation":1,"connected":true,"buttons":4096,"lt":0,"rt":0,"lx":-1234,"ly":0,"rx":0,"ry":0}`)}
				}
			case qtGamingInputState:
				return f.data
			}
		}
	}
	want := qtGameCapabilities{Type: "game_capabilities", Generation: 1, RelativeMouseSupported: true, GamepadAvailable: true}
	expectCaps := func() {
		t.Helper()
		data := nextState(false)
		var got qtGameCapabilities
		if decodeQtJSON(data, &got) != nil || got != want {
			t.Fatalf("capabilities %s, want %+v", data, want)
		}
	}
	expectCaps()
	p.in <- qtFrame{kind: qtGamingModeRequest, data: []byte(qtTestGameLock)}
	p.in <- qtFrame{kind: qtGamingInputBatch, data: []byte(qtTestGamePad)}
	want.RelativeMouseActive = true
	expectCaps()
	p.in <- qtFrame{kind: qtGamingInputBatch, data: []byte(`{"type":"relative_mouse_delta","generation":1,"dx":-123,"dy":45,"buttons":1}`)}
	var motor qtGameRumble
	if data := nextState(true); decodeQtJSON(data, &motor) != nil || motor.Type != "gamepad_rumble" ||
		motor.Generation != 1 || motor.Low != 16383 || motor.High != 771 || motor.DurationMS == 0 || motor.DurationMS > 150 {
		t.Fatalf("bad rumble: %s", data)
	}
	if got := mouse.State(); got.X != -123 || got.Y != 45 || !got.Buttons[1] {
		t.Fatalf("missing game motion: %+v", got)
	}

	// The local barrier must release both devices before any Qt acknowledgement.
	owner.Load().deny()
	if !mouse.State().Neutral() || pad.closed != 1 || pad.neutral < 2 || pad.state != (input.GamepadState{}) {
		t.Fatal("revocation failed to neutralize both devices")
	}
	if data := nextState(false); decodeQtJSON(data, &motor) != nil || motor != (qtGameRumble{Type: "gamepad_rumble", Generation: 1}) {
		t.Fatalf("missing motor stop: %s", data)
	}
	want.RelativeMouseActive = false
	expectCaps()
	want.RelativeMouseSupported, want.GamepadAvailable = false, false
	expectCaps()
}
