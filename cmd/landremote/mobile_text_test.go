package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/wininput"
)

type mobileHarness struct {
	h       *pairedHostInput
	ih      *input.Host
	m       *mobileGeneration
	desktop string
	now     time.Time
	device  *inputtest.Memory
	fixture *videoFixture
	frame   input.Frame
	reply   inputwire.MobileGuard
}

func newMobileHarness(t *testing.T, device input.Device) *mobileHarness {
	return newMobileHarnessWithDisplay(t, device, false)
}

func newMobileHarnessWithDisplay(t *testing.T, device input.Device, display bool) *mobileHarness {
	x := &mobileHarness{desktop: hostOrdinaryDesktop, now: time.Now(), device: new(inputtest.Memory), fixture: new(videoFixture)}
	if device == nil {
		device = x.device
	}
	x.h = &pairedHostInput{scope: rendezvous.MobileScope{OrdinaryOnly: true, Text: true, Display: display}, dev: device, now: func() time.Time { return x.now }, access: pairedAccess{
		peer: "peer", instance: "session", session: func() string { return "session" }, paired: func() bool { return true }, desktop: func() string { return x.desktop }, policy: func() (policyRow, bool) { return policyRow{}, true },
	}}
	x.ih = input.NewHostAt(device, nil, 1<<32)
	x.m = x.h.newMobileGeneration(t.Context(), PairedVideoHostConfig{Fixture: x.fixture}, 1, func(b []byte) error {
		var err error
		x.reply, err = inputwire.DecodeMobileGuard(false, b, inputwire.HostToController)
		return err
	}, func() bool { return true })
	x.h.activateWithMobile(x.ih, x.m)
	t.Cleanup(func() { x.h.endEpoch(x.ih) })
	gen := x.m.focus.Observe(x.now, fakeFocus(), certified)
	x.m.matches = func(v uint64) bool { return gen == v }
	x.send(t, inputwire.EncodeView(input.ViewState{Focused: true}))
	if err := x.h.selected(input.Rect{Width: 10, Height: 10}, input.CursorSeparate); err != nil {
		t.Fatal(err)
	}
	tag, ok := x.h.issue()
	if !ok {
		t.Fatal("tag")
	}
	x.frame = input.Frame(tag)
	x.send(t, inputwire.EncodePresented(x.frame))
	return x
}
func (x *mobileHarness) dispatch(b []byte) error {
	return x.h.dispatch(x.ih, true, webrtc.DataChannelMessage{Data: b})
}
func (x *mobileHarness) send(t *testing.T, b []byte) {
	t.Helper()
	if err := x.dispatch(b); err != nil {
		t.Fatal(err)
	}
}
func (x *mobileHarness) guard(t *testing.T, g inputwire.MobileGuard) {
	t.Helper()
	b, err := inputwire.EncodeMobileGuard(g, inputwire.ControllerToHost)
	if err != nil {
		t.Fatal(err)
	}
	x.send(t, b)
}
func (x *mobileHarness) prepare(t *testing.T) []byte {
	c := x.reply
	x.guard(t, replyTo(c))
	c.Op, c.RequestSeq = inputwire.OpBindTarget, 1
	x.guard(t, c)
	c.Op, c.RequestSeq, c.Serial, c.TargetRef, c.ByteCount, c.UnitCount = inputwire.OpPrepareText, 2, 5, x.reply.TargetRef, 2, 2
	x.guard(t, c)
	if x.reply.Op != inputwire.OpTextReady || x.reply.Status != inputwire.StatusOK {
		t.Fatal("prepare")
	}
	b, err := inputwire.EncodeTextCommit(inputwire.TextCommit{InputEpoch: c.InputEpoch, CommitSerial: 5, UTF8: []byte("ok")})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func (x *mobileHarness) edge(down bool) []byte {
	return inputwire.EncodeInput(inputwire.StampedEvent{Epoch: x.frame.Epoch, Event: input.Event{Kind: input.Button, Code: 1, Down: down, X: 9, Y: 9}})
}
func TestMobileOrdinaryOnlyRejectsLoginDespitePolicy(t *testing.T) {
	x := newMobileHarness(t, nil)
	if !(policyRow{}).loginAllowed() || x.h.loginInputAllowed() {
		t.Fatal("policy")
	}
	x.desktop = hostLoginScreen
	if x.h.selectedDesktop(hostaccess.LoginScreen, input.Rect{Width: 1, Height: 1}, input.CursorSeparate) == nil || x.h.needsSelection() {
		t.Fatal("login selected")
	}
}
func TestMobileOrdinaryOnlyRevokesOnDesktopSwitch(t *testing.T) {
	x := newMobileHarness(t, nil)
	x.guard(t, replyTo(x.reply))
	x.desktop = hostLoginScreen
	if x.dispatch(x.edge(true)) == nil || !x.m.execution.Closed() || x.device.State().Applied != 0 {
		t.Fatal("late click")
	}
}
func TestMobileUnauthorizedFrames(t *testing.T) {
	for i := range 11 {
		x := newMobileHarness(t, nil)
		epoch := x.frame.Epoch
		challenge, _ := inputwire.EncodeMobileGuard(x.reply, inputwire.HostToController)
		if i != 0 {
			x.guard(t, replyTo(x.reply))
		}
		b := [][]byte{x.edge(true), inputwire.EncodeSAS(epoch), input.EncodeLockKeys(epoch, 0), {12}, challenge, {13, 1}, {11}, {7}, inputwire.EncodeInput(inputwire.StampedEvent{Epoch: epoch, Event: input.Event{Kind: input.Relative, X: 1}}), inputwire.EncodeNotPresented(epoch), inputwire.EncodeView(input.ViewState{})}[i]
		if x.dispatch(b) == nil || !x.m.execution.Closed() || x.dispatch(x.edge(true)) == nil || x.device.State().Applied != 0 {
			t.Fatal("unauthorized", i)
		}
	}
}
func TestMobilePointerMoveAndDownSingleBatch(t *testing.T) {
	var batches [][]wininput.Action
	d := wininput.NewSendInputWithSubmit(func(a []wininput.Action) error { batches = append(batches, a); return nil })
	x := newMobileHarness(t, d)
	x.guard(t, replyTo(x.reply))
	x.send(t, x.edge(true))
	x.send(t, x.edge(false))
	if len(batches) != 2 || len(batches[0]) != 2 || batches[0][0].X != 65535 || batches[0][1].Flags != 2 || len(batches[1]) != 1 || batches[1][0].Flags != 4 {
		t.Fatal(batches)
	}
}
func TestMobileNeutralizationBlocksRegrant(t *testing.T) {
	var calls atomic.Int32
	d := wininput.NewSendInputWithSubmit(func(a []wininput.Action) error {
		if calls.Add(1) == 2 {
			return input.ErrDevice
		}
		return nil
	})
	x := newMobileHarness(t, d)
	x.guard(t, replyTo(x.reply))
	x.send(t, x.edge(true))
	x.h.deny()
	if !x.fixture.mobileSlot.Busy() {
		t.Fatal("premature grant")
	}
	deadline := time.Now().Add(time.Second)
	for x.fixture.mobileSlot.Busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if x.fixture.mobileSlot.Busy() || calls.Load() != 3 {
		t.Fatal("missing retry")
	}
}
func TestTargetGuardFocusABA(t *testing.T) {
	x := newMobileHarness(t, nil)
	b := x.prepare(t)
	other := fakeFocus()
	other.Child++
	x.m.focus.Observe(x.now, other, certified)
	x.m.focus.Observe(x.now, fakeFocus(), certified)
	x.m.unicode = func([]byte, func() bool) error { t.Fatal("ABA"); return nil }
	x.send(t, b)
	if x.reply.Status != inputwire.StatusTargetChanged {
		t.Fatal(x.reply.Status)
	}
}
func TestTargetGuardObservationExpired(t *testing.T) {
	x := newMobileHarness(t, nil)
	x.now = x.now.Add(250 * time.Millisecond)
	if x.m.focus.Target(x.now, x.frame.Epoch, 1) != 0 {
		t.Fatal("stale target")
	}
}
func TestTextCommitPartialSendRevokes(t *testing.T) {
	x := newMobileHarness(t, nil)
	b := x.prepare(t)
	calls := 0
	x.m.unicode = func([]byte, func() bool) error { calls++; return wininput.ErrUncertain }
	if x.dispatch(b) != input.ErrDevice || x.reply.Status != inputwire.StatusUnknown || x.dispatch(b) == nil || calls != 1 || !x.fixture.mobileSlot.Busy() {
		t.Fatal("uncertain write")
	}
}
func TestTextCommitRaceRevoke(t *testing.T) {
	x := newMobileHarness(t, nil)
	b := x.prepare(t)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	x.m.unicode = func([]byte, func() bool) error { close(entered); <-release; return nil }
	go func() { defer close(done); _ = x.dispatch(b) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no claim")
	}
	x.h.deny()
	if !x.fixture.mobileSlot.Busy() || x.dispatch(b) == nil {
		t.Fatal("second claim")
	}
	close(release)
	<-done
	y := newMobileHarness(t, nil)
	b = y.prepare(t)
	y.h.deny()
	y.m.unicode = func([]byte, func() bool) error { t.Fatal("revoke lost"); return nil }
	if y.dispatch(b) == nil {
		t.Fatal("accepted revoked commit")
	}
}
func TestTextCommitNoReplayAfterReconnect(t *testing.T) {
	x := newMobileHarness(t, nil)
	b := x.prepare(t)
	x.m.unicode = func([]byte, func() bool) error { return nil }
	x.send(t, b)
	x.h.endEpoch(x.ih)
	next := input.NewHostAt(x.device, nil, 2<<32)
	defer x.h.endEpoch(next)
	m := x.h.newMobileGeneration(t.Context(), PairedVideoHostConfig{Fixture: x.fixture}, 2, x.m.send, func() bool { return true })
	x.h.activateWithMobile(next, m)
	if x.h.dispatch(next, true, webrtc.DataChannelMessage{Data: b}) == nil {
		t.Fatal("replay")
	}
}
func TestTextCommitRateLimit(t *testing.T) {
	var l input.TextLimit
	now := time.Now()
	for i := range 5 {
		if l.Allow(now, 4) != (i < 4) {
			t.Fatal(i)
		}
	}
	if !l.Allow(now.Add(time.Second), 4) {
		t.Fatal("window")
	}
}
