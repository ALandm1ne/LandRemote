package main

import (
	"context"
	"errors"
	"landremote/internal/inputwire"
	"testing"

	"landremote/internal/input"
)

func TestInputWebRTCLoopback(t *testing.T) {
	f := newInputLoop(t)
	if err := f.bind(f.hostLeg, f.viewLeg); err != nil {
		t.Fatal(err)
	}
	desktop := input.ViewState{Focused: true, Mode: input.Desktop}
	if f.raw(t, inputwire.EncodeView(desktop)) != nil {
		t.Fatal("viewer focus rejected")
	}
	area := input.Rect{X: 160, Y: 0, Width: 960, Height: 720}
	f.host.CaptureChanged(area)
	key := input.Event{Kind: input.Key, Code: 0x2a, Down: true}
	left := input.Event{Kind: input.Button, Code: 1, Down: true, X: 400, Y: 300}
	denied := func(epoch uint64, event input.Event, want error) {
		t.Helper()
		before := f.dev.State()
		err := f.raw(t, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: epoch, Event: event}))
		if err != want || before != f.dev.State() {
			t.Fatal("rejected input touched device or exposed unexpected result")
		}
	}
	accept := func(epoch uint64, event input.Event) {
		t.Helper()
		if err := f.raw(t, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: epoch, Event: event})); err != nil {
			t.Fatal(err)
		}
	}
	denied(0, key, input.ErrPaused)
	f.host.Grant()
	first := f.frame(t)
	if f.present(t, first, false) != nil {
		t.Fatal("simulated occlusion failed")
	}
	denied(first.Epoch, key, input.ErrPaused)
	if err := f.present(t, first, true); err != nil {
		t.Fatal(err)
	}
	// Run an actual viewer tick down the reliable channel; exact timeout
	// boundaries including total silence are checked with a fake clock.
	ctx, stop := context.WithCancel(f.ctx)
	defer stop()
	err := input.RunHeartbeats(ctx, func() error { err := f.raw(t, inputwire.EncodeHeartbeat(first.Epoch)); stop(); return err })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("heartbeat did not traverse verified channel")
	}
	// Queue alternating edges without waiting for per-event observations.
	// An up before its down is rejected by the host, not silently replayed.
	beforeBurst := f.dev.State()
	for i := 0; i < 6; i++ {
		edge := key
		edge.Down = i%2 == 0
		b := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: first.Epoch, Event: edge})
		if f.channel.Send(b) != nil {
			t.Fatal("ordered input burst failed to send")
		}
	}
	for i := 0; i < 6; i++ {
		if simAwait(t, f.ctx, f.results) != nil {
			t.Fatal("key edges arrived out of order")
		}
	}
	if s := f.dev.State(); !s.Neutral() || s.Applied != beforeBurst.Applied+6 {
		t.Fatal("key burst incomplete")
	}
	bar := left
	bar.X = 10
	denied(first.Epoch, bar, input.ErrOutside)
	for i := uint16(1); i <= 5; i++ {
		b := left
		b.Code = i
		accept(first.Epoch, b)
		if !f.dev.State().Buttons[i] {
			t.Fatal("button did not arrive")
		}
		b.Down = false
		b.X = -1
		accept(first.Epoch, b)
	}
	accept(first.Epoch, key)
	accept(first.Epoch, left)
	accept(first.Epoch, input.Event{Kind: input.Absolute, X: 680, Y: 400})
	drag := f.dev.State()
	accept(first.Epoch, input.Event{Kind: input.Wheel, X: -1, Y: 2})
	s := f.dev.State()
	if !s.Buttons[1] || !s.Keys[key.Code] || s.X != drag.X || s.Y != drag.Y || s.WheelX != -1 || s.WheelY != 2 {
		t.Fatal("wheel interrupted drag")
	}
	// Occlusion can happen without losing focus; a late negative report or
	// receipt from that image must not control the replacement generation.
	if f.present(t, first, false) != nil || !f.dev.State().Neutral() || f.present(t, first, true) != input.ErrFrame {
		t.Fatal("loss of visible output did not revoke stale frame")
	}
	denied(first.Epoch, key, input.ErrPaused)
	f.host.CaptureChanged(area)
	second := f.frame(t)
	if !f.dev.State().Neutral() || f.present(t, first, true) != input.ErrFrame {
		t.Fatal("stale receipt reopened changed capture")
	}
	denied(first.Epoch, key, input.ErrPaused)
	if err := f.present(t, second, true); err != nil {
		t.Fatal(err)
	}
	denied(first.Epoch, key, input.ErrFrame)
	if err := f.raw(t, inputwire.EncodeView(input.ViewState{Focused: true, Mode: input.Game})); err != nil {
		t.Fatal(err)
	}
	game := f.frame(t)
	if err := f.present(t, game, true); err != nil {
		t.Fatal(err)
	}
	start := f.dev.State()
	for i := 0; i < 5; i++ {
		accept(game.Epoch, input.Event{Kind: input.Relative, X: -1400, Y: 600})
	}
	if s = f.dev.State(); s.X != start.X-7000 || s.Y != start.Y+3000 {
		t.Fatal("relative deltas were clipped")
	}
	accept(game.Epoch, key)
	accept(game.Epoch, input.Event{Kind: input.Button, Code: 5, Down: true})
	f.host.Revoke()
	denied(game.Epoch, key, input.ErrPaused)
	if !f.dev.State().Neutral() {
		t.Fatal("revocation left held controls")
	}
	f.host.Grant()
	last := f.frame(t)
	if f.present(t, game, true) != input.ErrFrame {
		t.Fatal("new grant accepted previous receipt")
	}
	if err := f.present(t, last, true); err != nil {
		t.Fatal(err)
	}
	accept(last.Epoch, key)
	accept(last.Epoch, input.Event{Kind: input.Button, Code: 1, Down: true})
	heldAtClose := f.dev.State()
	if !heldAtClose.Keys[key.Code] || !heldAtClose.Buttons[1] {
		t.Fatal("disconnect test did not hold both controls")
	}
	if err := f.viewPC.Close(); err != nil {
		t.Fatal("viewer close failed")
	}
	simAwait(t, f.ctx, f.closed)
	if s := f.dev.State(); !s.Neutral() || s.Releases != heldAtClose.Releases+1 {
		t.Fatal("transport close did not release Backspace and mouse")
	}
}
func TestInputWebRTCRejectsPathAndMalformedData(t *testing.T) {
	f := newInputLoop(t)
	if err := f.bind(f.hostLeg, f.viewLeg); err != nil {
		t.Fatal(err)
	}
	f.host.Grant()
	f.host.CaptureChanged(input.Rect{Width: 10, Height: 8})
	if f.raw(t, inputwire.EncodeView(input.ViewState{Focused: true})) != nil {
		t.Fatal("focus failed")
	}
	frame := f.frame(t)
	if f.present(t, frame, true) != nil {
		t.Fatal("presentation failed")
	}
	before := f.dev.State()
	// A second reliable, ordered channel with the right label on the very
	// same connection must not borrow the verified channel's authorization.
	other, err := f.viewPC.CreateDataChannel(inputwire.Label, nil)
	if err != nil {
		t.Fatal("duplicate channel setup failed")
	}
	opened := make(chan struct{})
	other.OnOpen(func() { close(opened) })
	simAwait(t, f.ctx, opened)
	b := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if other.Send(b) != nil || simAwait(t, f.ctx, f.results) != inputwire.ErrRoute || before != f.dev.State() {
		t.Fatal("duplicate channel acquired control")
	}
	if other.Close() != nil {
		t.Fatal("duplicate channel close failed")
	}
	if f.channel.SendText("private fixture text") != nil || simAwait(t, f.ctx, f.results) != inputwire.ErrWire || before != f.dev.State() {
		t.Fatal("text frame accepted or disclosed")
	}
	for _, bytes := range [][]byte{nil, []byte("private-input: key/text/coordinates"), {inputwire.MsgPresented, 12}, {inputwire.MsgView, 2, 0}, make([]byte, 300)} {
		if err := f.raw(t, bytes); err != inputwire.ErrWire || err.Error() != "input: malformed message" || f.dev.State() != before {
			t.Fatal("invalid record leaked content or touched device")
		}
	}
	if f.raw(t, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})) != nil {
		t.Fatal("verified path did not apply input")
	}
	// Disturb one actual report, keeping it a valid loopback host endpoint.
	wrong := f.viewLeg
	wrong.data.Remote = wrong.data.Local
	if f.bind(f.hostLeg, wrong) != inputwire.ErrRoute || !f.dev.State().Neutral() {
		t.Fatal("mismatched path was accepted or kept held input")
	}
	before = f.dev.State()
	if err := f.raw(t, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: frame.Epoch, Event: input.Event{Kind: input.Key, Code: 7, Down: true}})); err != inputwire.ErrRoute || f.dev.State() != before {
		t.Fatal("unverified data path reached device")
	}
}
