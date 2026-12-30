package input_test

import (
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
)

type padRoot struct{ revoked atomic.Bool }

func (r *padRoot) GamepadAllowed(id uint64) bool { return id == 7 && !r.revoked.Load() }

type padTarget struct {
	state                 input.GamepadState
	writes, zeros, closes int
	crash, fail, dirty    bool
	low, high             uint8
	serial                uint64
}

func (p *padTarget) open() (input.GamepadDevice, error) { return p, nil }
func (p *padTarget) Report(state input.GamepadState) error {
	p.state = state
	p.writes++
	if p.crash {
		panic("driver panic")
	}
	if p.fail {
		return input.ErrDevice
	}
	return nil
}
func (p *padTarget) Neutralize() error {
	p.zeros++
	p.state = input.GamepadState{}
	if p.dirty {
		panic("neutral failure")
	}
	return nil
}
func (p *padTarget) Close() error { p.closes++; return nil }
func (p *padTarget) Rumble() (uint64, uint8, uint8, error) {
	return p.serial, p.low, p.high, nil
}

type padFixture struct {
	*input.GamepadManager
	*padTarget
	l   input.GamepadLease
	c   *clock
	due time.Time
}

func newPad(t *testing.T, active bool) *padFixture {
	t.Helper()
	c := new(clock)
	f := &padFixture{
		GamepadManager: input.NewGamepadManager(c), padTarget: new(padTarget), c: c,
		l:   input.GamepadLease{Slot: 0, LeaseID: 7, Generation: 3, ConnectionGen: 42, Root: new(padRoot)},
		due: c.Now().Add(time.Second),
	}
	t.Cleanup(func() { f.Revoke() })
	if err := f.Attach(f.l, f.due, f.open); err != nil || f.zeros != 1 {
		t.Fatalf("attach %v, neutrals %d", err, f.zeros)
	}
	if active {
		if f.GamepadManager.Report(f.l, 1, input.GamepadState{}, f.due) != nil || f.Tick(0) != nil {
			t.Fatal("no neutral handshake")
		}
	}
	return f
}

func (f *padFixture) retired(t *testing.T) {
	t.Helper()
	if f.state != (input.GamepadState{}) || f.closes != 1 || f.zeros < 2 || f.Tick(0) == nil {
		t.Fatalf("not retired %+v", f.padTarget)
	}
}

func TestGamepadStateAndBadTransitions(t *testing.T) {
	for _, buttons := range []uint16{3, 12, 0x400, 0x800, 0xffff} {
		if (input.GamepadState{Buttons: buttons}).Valid() {
			t.Fatalf("illegal buttons %x", buttons)
		}
	}
	for _, tc := range []struct {
		active, edge bool
		s            input.GamepadState
	}{
		{false, false, input.GamepadState{LX: 1}},
		{false, true, input.GamepadState{Buttons: 1, ButtonRevision: 1}},
		{true, false, input.GamepadState{Buttons: 1}},
		{true, false, input.GamepadState{Buttons: 3, ButtonRevision: 1}},
		{true, true, input.GamepadState{Buttons: 1, ButtonRevision: 2}},
		{true, true, input.GamepadState{ButtonRevision: 1}},
	} {
		f := newPad(t, tc.active)
		var err error
		if tc.edge {
			err = f.Edge(f.l, tc.s, f.due)
		} else {
			err = f.GamepadManager.Report(f.l, 2, tc.s, f.due)
		}
		if err != input.ErrEvent {
			t.Fatalf("invalid transition %+v got %v", tc, err)
		}
		f.retired(t)
	}
}

func TestGamepadReportCoalescingAndReliableButtons(t *testing.T) {
	f := newPad(t, true)
	m := f.GamepadManager
	for i := uint64(2); i <= 100; i++ {
		if err := m.Report(f.l, i, input.GamepadState{RX: int16(i)}, f.due); err != nil {
			t.Fatal(err)
		}
	}
	if m.Report(f.l, 20, input.GamepadState{}, f.due) != nil || f.writes != 1 ||
		f.Tick(0) != nil || f.Tick(0) != nil || f.writes != 2 || f.state.RX != 100 {
		t.Fatal("late sample won or tick replayed a report")
	}
	down := input.GamepadState{Buttons: 0xf3f5, LT: 255, RT: 13, LX: -32768, LY: 32767, ButtonRevision: 1}
	future := down
	future.LT = 11
	if m.Report(f.l, 101, future, f.due) != nil || f.Tick(0) != nil || f.state.Buttons != 0 {
		t.Fatal("future state created an edge")
	}
	if f.Edge(f.l, down, f.due) != nil || f.state != down || f.writes != 3 ||
		f.Tick(0) != nil || f.state != future || f.writes != 4 {
		t.Fatal("edge and later sample order")
	}
	up := input.GamepadState{ButtonRevision: 2}
	if f.Edge(f.l, up, f.due) != nil || m.Report(f.l, 101, future, f.due) != nil ||
		f.Tick(0) != nil || f.state != up {
		t.Fatal("old sample revived buttons")
	}
	if m.Report(f.l, 102, up, f.due) != nil || m.Report(f.l, 102, input.GamepadState{}, f.due) != input.ErrEvent {
		t.Fatal("conflicting sequence")
	}
	f.retired(t)
}

func TestGamepadExpiryAndGap(t *testing.T) {
	f := newPad(t, true)
	f.c.advance(100 * time.Millisecond)
	held := input.GamepadState{Buttons: 1, LT: 9, RX: 32767, ButtonRevision: 1}
	if f.Edge(f.l, held, f.due) != nil {
		t.Fatal("edge")
	}
	f.c.advance(input.GamepadIdle - time.Millisecond)
	if f.closes != 0 {
		t.Fatal("old timer closed renewed lease")
	}
	f.c.advance(time.Millisecond)
	f.retired(t)

	f = newPad(t, true)
	for seq := uint64(2); seq <= 5; seq++ {
		if err := f.GamepadManager.Report(f.l, seq, held, f.due); err != nil {
			t.Fatal(err)
		}
		f.c.advance(10 * time.Millisecond)
	}
	f.retired(t)

	f = newPad(t, true)
	if err := f.GamepadManager.Report(f.l, 2, input.GamepadState{LX: 1}, f.c.Now().Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	f.c.now = f.c.now.Add(time.Millisecond) // timer deliberately delayed
	if f.Tick(0) == nil || f.writes != 1 {
		t.Fatal("stale queued report")
	}
	f.retired(t)
}

func TestGamepadDisconnectAndRevocation(t *testing.T) {
	for _, stop := range []string{"detach", "revoke", "root", "panic", "error"} {
		t.Run(stop, func(t *testing.T) {
			f := newPad(t, true)
			if f.Edge(f.l, input.GamepadState{Buttons: 32, ButtonRevision: 1, RT: 5, RX: 11}, f.due) != nil {
				t.Fatal("edge")
			}
			switch stop {
			case "detach":
				if f.Detach(f.l) != nil {
					t.Fatal("detach")
				}
			case "revoke":
				if f.Revoke() != nil {
					t.Fatal("revoke")
				}
			case "root":
				f.l.Root.(*padRoot).revoked.Store(true)
			case "panic":
				f.crash = true
			case "error":
				f.fail = true
			}
			if f.Edge(f.l, input.GamepadState{ButtonRevision: 2}, f.due) == nil {
				t.Fatal("late edge applied")
			}
			if f.writes != 2 && !f.fail && !f.crash {
				t.Fatal("late call reached device")
			}
			f.retired(t)
			if f.Revoke() != nil || f.closes != 1 {
				t.Fatal("repeat teardown")
			}
			f.l.Generation++
			if f.Attach(f.l, f.due, f.open) == nil {
				t.Fatal("revocation bypassed")
			}
		})
	}
}

func TestGamepadPendingOpenAndQuarantine(t *testing.T) {
	f := newPad(t, true)
	if f.Detach(f.l) != nil || f.Attach(f.l, f.due, f.open) == nil {
		t.Fatal("generation reused")
	}
	f.l.Generation++
	entered, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	p := new(padTarget)
	go func() {
		result <- f.Attach(f.l, f.due, func() (input.GamepadDevice, error) {
			close(entered)
			<-release
			return p, nil
		})
	}()
	<-entered
	f.Revoke()
	close(release)
	if <-result == nil || p.closes != 1 || p.zeros == 0 || p.writes != 0 {
		t.Fatal("late creation not removed")
	}
	f = newPad(t, true)
	f.dirty = true
	if f.Detach(f.l) != input.ErrDevice || f.closes != 1 {
		t.Fatal("neutral panic skipped close")
	}
	f.l.Generation++
	if f.Attach(f.l, f.due, f.open) == nil || f.Revoke() != input.ErrDevice {
		t.Fatal("unconfirmed cleanup reused")
	}
}

type stagedPad struct {
	padTarget
	entered, release chan struct{}
}

func (p *stagedPad) ReportIf(state input.GamepadState, claim func() bool) error {
	close(p.entered)
	<-p.release
	if !claim() {
		return input.ErrPaused
	}
	return p.Report(state)
}

func TestGamepadFinalAdmission(t *testing.T) {
	c := new(clock)
	m := input.NewGamepadManager(c)
	t.Cleanup(func() { m.Close() })
	root := new(padRoot)
	p := &stagedPad{entered: make(chan struct{}), release: make(chan struct{})}
	l := input.GamepadLease{Slot: 2, LeaseID: 7, Generation: 10, ConnectionGen: 1, Root: root}
	due := c.Now().Add(time.Second)
	if m.Attach(l, due, func() (input.GamepadDevice, error) { return p, nil }) != nil ||
		m.Report(l, 1, input.GamepadState{}, due) != nil {
		t.Fatal("prepare")
	}
	result := make(chan error, 1)
	go func() { result <- m.Tick(l.Slot) }()
	<-p.entered
	root.revoked.Store(true)
	close(p.release)
	if <-result != input.ErrPaused || p.writes != 0 || p.closes != 1 || p.zeros != 2 {
		t.Fatal("late native call or lost cleanup")
	}
}

func TestGamepadSlotIdentity(t *testing.T) {
	f := newPad(t, true)
	stale := f.l
	stale.ConnectionGen++
	if f.Detach(stale) == nil || f.closes != 0 || f.Attach(f.l, f.due, f.open) == nil {
		t.Fatal("slot ownership")
	}
	for slot := uint8(1); slot <= 4; slot++ {
		l := f.l
		l.Slot = slot
		p := new(padTarget)
		if err := f.Attach(l, f.due, p.open); (err == nil) != (slot < 4) {
			t.Fatalf("slot %d, %v", slot, err)
		}
	}
}

func TestGamepadFeedbackArmAndStop(t *testing.T) {
	f := newPad(t, true)
	f.serial, f.high = 1, 99
	if f.ArmFeedback(f.l, 5) != nil {
		t.Fatal("arm")
	}
	if _, ok, err := f.PollFeedback(f.l, 5); err != nil || ok {
		t.Fatal("old feedback replayed")
	}
	f.serial, f.low = 2, 3
	if v, ok, err := f.PollFeedback(f.l, 5); err != nil || !ok || v != (input.GamepadMotor{Seq: 1, Low: 771, High: 16383, DurationMS: 150}) {
		t.Fatalf("bad motor %+v %v", v, err)
	}
	f.c.advance(40 * time.Millisecond)
	if v, ok, _ := f.PollFeedback(f.l, 5); !ok || v.Seq != 2 {
		t.Fatal("no refresh")
	}
	f.serial, f.low, f.high = 3, 0, 0
	if v, ok, _ := f.PollFeedback(f.l, 5); !ok || v != (input.GamepadMotor{Seq: 3}) {
		t.Fatal("stop lost")
	}
	if f.DisarmFeedback(f.l, 4) == nil || f.DisarmFeedback(f.l, 5) != nil || f.ArmFeedback(f.l, 5) == nil {
		t.Fatal("generation reuse")
	}
	if _, ok, err := f.PollFeedback(f.l, 5); err == nil || ok {
		t.Fatal("revived")
	}
}
