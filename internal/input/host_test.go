package input_test

import (
	"errors"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

// A deterministic, single-threaded clock. Advancing without firing simulates
// the scheduler delivering a heartbeat before an already-due timer callback.
type timer struct {
	due     time.Time
	f       func()
	stopped bool
}

func (t *timer) Stop() bool { running := !t.stopped; t.stopped = true; return running }

type clock struct {
	now    time.Time
	timers []*timer
}

func (c *clock) Now() time.Time { return c.now }
func (c *clock) AfterFunc(d time.Duration, f func()) input.Timer {
	t := &timer{due: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}
func (c *clock) advance(d time.Duration) {
	c.now = c.now.Add(d)
	for _, t := range c.timers {
		if !t.stopped && !c.now.Before(t.due) {
			t.Stop()
			t.f()
		}
	}
}

type fixture struct {
	h     *input.Host
	d     *inputtest.Memory
	clock *clock
	frame input.Frame
}

var picture = input.Rect{X: 160, Y: 8, Width: 960, Height: 704}
var backspace = input.Event{Kind: input.Key, Code: 0x2a, Down: true}
var press = input.Event{Kind: input.Button, Code: 1, Down: true, X: 405, Y: 89}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{d: new(inputtest.Memory), clock: new(clock)}
	f.h = input.NewHost(f.d, f.clock)
	t.Cleanup(f.h.Disconnect)
	f.h.CaptureChanged(picture)
	f.h.SetView(input.ViewState{Focused: true})
	return f
}
func (f *fixture) present(t *testing.T) {
	t.Helper()
	frame, ok := f.h.IssueFrame()
	if !ok || f.h.Presented(frame) != nil {
		t.Fatal("fresh frame did not open gate")
	}
	f.frame = frame
}
func (f *fixture) apply(t *testing.T, e input.Event) {
	t.Helper()
	if err := f.h.Input(f.frame.Epoch, e); err != nil {
		t.Fatal(err)
	}
}
func (f *fixture) deny(t *testing.T, epoch uint64, e input.Event) {
	t.Helper()
	before := f.d.State()
	if f.h.Input(epoch, e) == nil || f.d.State() != before {
		t.Fatal("rejected input reached device")
	}
}

func TestActivePresentation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixture) uint64
		want   bool
	}{
		{"valid", func(f *fixture) uint64 { return f.frame.Epoch }, true},
		{"zero", func(*fixture) uint64 { return 0 }, false},
		{"wrong epoch", func(f *fixture) uint64 { return f.frame.Epoch + 1 }, false},
		{"expired", func(f *fixture) uint64 {
			f.clock.now = f.clock.now.Add(input.InputTimeout) // timer has not fired
			return f.frame.Epoch
		}, false},
		{"unfocused", func(f *fixture) uint64 {
			f.h.SetView(input.ViewState{})
			return f.frame.Epoch
		}, false},
		{"revoked", func(f *fixture) uint64 { f.h.Revoke(); return f.frame.Epoch }, false},
		{"closed", func(f *fixture) uint64 { f.h.Disconnect(); return f.frame.Epoch }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Grant()
			frame, ok := f.h.IssueFrame()
			if !ok || f.h.ActivePresentation(frame.Epoch) {
				t.Fatal("issuance alone changed presentation")
			}
			f.present(t)
			if got := f.h.ActivePresentation(tc.change(f)); got != tc.want {
				t.Fatalf("ActivePresentation = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestConsentAndIssuedFrame(t *testing.T) {
	f := newFixture(t)
	f.deny(t, 0, backspace)
	if _, ok := f.h.IssueFrame(); ok || f.h.Presented(input.Frame{}) == nil {
		t.Fatal("issued control receipt without authorization")
	}
	f.h.Grant()
	a, _ := f.h.IssueFrame()
	b, _ := f.h.IssueFrame()
	f.deny(t, a.Epoch, backspace)
	for _, alter := range []func(*input.Frame){func(r *input.Frame) { r.Serial = 0 }, func(r *input.Frame) { r.Serial = b.Serial + 1 }, func(r *input.Frame) { r.Proof[0] ^= 1 }, func(r *input.Frame) { r.Epoch-- }} {
		bad := a
		alter(&bad)
		if f.h.Presented(bad) == nil {
			t.Fatal("acknowledged unissued frame")
		}
		f.deny(t, a.Epoch, backspace)
	}
	if f.h.Presented(a) != nil {
		t.Fatal("viewer must be allowed to present an earlier issued frame in the same epoch")
	}
	f.frame = a
	f.apply(t, backspace)
	f.h.CaptureChanged(picture)
	if !f.d.State().Neutral() || f.h.Presented(a) == nil {
		t.Fatal("same-size capture replacement reused gate")
	}
	f.deny(t, a.Epoch, press)
	f.present(t)
	f.deny(t, a.Epoch, press)
	f.apply(t, press)
	f.h.CaptureChanged(input.Rect{})
	if _, ok := f.h.IssueFrame(); ok || !f.d.State().Neutral() {
		t.Fatal("unknown target became controllable")
	}
}

func TestLossOfPresentationIsNotFocusLoss(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	f.apply(t, backspace)
	old := f.frame
	if f.h.NotPresented(old.Epoch) != nil || !f.d.State().Neutral() {
		t.Fatal("hidden viewer retained input")
	}
	f.deny(t, old.Epoch, backspace)
	if f.h.Presented(old) == nil || f.h.Heartbeat(old.Epoch) == nil {
		t.Fatal("hidden viewer reused old frame or heartbeat")
	}
	f.present(t)
	f.apply(t, press)
	if f.h.NotPresented(old.Epoch) != input.ErrFrame || !f.d.State().Buttons[1] {
		t.Fatal("stale visibility loss affected the current generation")
	}
}

func TestDesktopGeometryAndDragWheel(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	for _, p := range [][2]int32{{159, 8}, {1120, 8}, {160, 7}, {160, 712}} {
		for _, kind := range []input.Kind{input.Absolute, input.Button} {
			e := input.Event{Kind: kind, X: p[0], Y: p[1]}
			if kind == input.Button {
				e.Code, e.Down = 1, true
			}
			f.deny(t, f.frame.Epoch, e)
		}
	}
	for _, p := range [][3]int32{{160, 8, 0}, {1119, 711, 65535}} {
		f.apply(t, input.Event{Kind: input.Absolute, X: p[0], Y: p[1]})
		s := f.d.State()
		if s.X != int64(p[2]) || s.Y != int64(p[2]) {
			t.Fatal("incorrect edge mapping")
		}
	}
	f.apply(t, press)
	f.apply(t, input.Event{Kind: input.Absolute, X: 810, Y: 460})
	drag := f.d.State()
	f.apply(t, input.Event{Kind: input.Wheel, X: -1, Y: 3})
	scroll := f.d.State()
	if !drag.Buttons[1] || !scroll.Buttons[1] || scroll.X != drag.X || scroll.Y != drag.Y || scroll.WheelX != -1 || scroll.WheelY != 3 || scroll.Releases != drag.Releases {
		t.Fatal("wheel interrupted drag or warped cursor")
	}
	f.apply(t, input.Event{Kind: input.Button, Code: 1, X: -10, Y: 900})
	up := f.d.State()
	if !up.Neutral() || up.X != drag.X || up.Y != drag.Y {
		t.Fatal("off-picture release warped or stuck")
	}
	for i := uint16(1); i <= 5; i++ {
		e := press
		e.Code = i
		f.apply(t, e)
		if !f.d.State().Buttons[i] {
			t.Fatal("missing absolute button")
		}
		e.Down = false
		f.apply(t, e)
	}
	f.h.CaptureChanged(input.Rect{X: 1, Y: 1, Width: 1, Height: 1})
	f.present(t)
	f.apply(t, input.Event{Kind: input.Absolute, X: 1, Y: 1})
	if s := f.d.State(); s.X != 0 || s.Y != 0 {
		t.Fatal("invalid single-pixel mapping")
	}
}
func TestRelativeAndLocalEscape(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	f.apply(t, press)
	captured := false
	p := input.NewPointer(func(on bool) { captured = on })
	p.Focus(true)
	f.h.SetView(p.Relative(true))
	if !captured || !f.d.State().Neutral() {
		t.Fatal("mode switch did not release")
	}
	f.present(t)
	start := f.d.State()
	for i := 0; i < 8; i++ {
		f.apply(t, input.Event{Kind: input.Relative, X: 1200, Y: -650})
	}
	if s := f.d.State(); s.X != start.X+8*1200 || s.Y != start.Y-8*650 {
		t.Fatal("relative movement was clipped")
	}
	for i := uint16(1); i <= 5; i++ {
		f.apply(t, input.Event{Kind: input.Button, Code: i, Down: true})
		if !f.d.State().Buttons[i] {
			t.Fatal("missing relative button")
		}
	}
	f.apply(t, input.Event{Kind: input.Wheel, X: 4, Y: -1})
	f.apply(t, backspace)
	before := f.d.State()
	next := p.Relative(false) // no remote call, even with keys/buttons held
	if captured || f.d.State() != before || next.Mode != input.Desktop {
		t.Fatal("exit waited for peer or emitted keyboard input")
	}
	f.h.SetView(next)
	if !f.d.State().Neutral() {
		t.Fatal("mode switch left input held")
	}
	p.Relative(true)
	next = p.Focus(false)
	if captured || next.Focused {
		t.Fatal("focus loss left cursor captured")
	}
	p.Focus(true)
	p.Relative(true)
	p.Disconnect()
	if captured {
		t.Fatal("disconnect left cursor captured")
	}
}
func TestReleaseBoundaries(t *testing.T) {
	cases := map[string]func(*fixture){"focus": func(f *fixture) { f.h.SetView(input.ViewState{}) }, "backend": func(f *fixture) { f.h.SwitchDevice(new(inputtest.Memory)) }, "capture": func(f *fixture) { f.h.CaptureChanged(picture) }, "revocation": func(f *fixture) { f.h.Revoke() }, "disconnect": func(f *fixture) { f.h.Disconnect() }}
	for name, trigger := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Grant()
			f.present(t)
			f.apply(t, backspace)
			f.apply(t, press)
			trigger(f)
			if s := f.d.State(); !s.Neutral() || s.Releases != 1 {
				t.Fatal("old device not released")
			}
			f.deny(t, f.frame.Epoch, backspace)
			if f.h.Presented(f.frame) == nil {
				t.Fatal("stale receipt opened gate")
			}
			if name == "disconnect" {
				f.h.Grant()
				if _, ok := f.h.IssueFrame(); ok {
					t.Fatal("closed session reauthorized")
				}
				newSession := newFixture(t)
				newSession.deny(t, f.frame.Epoch, backspace)
				if _, ok := newSession.h.IssueFrame(); ok {
					t.Fatal("new session inherited authorization")
				}
			}
		})
	}
}
func TestHeartbeatDeadline(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	f.apply(t, backspace)
	f.apply(t, press)
	if input.HeartbeatInterval != 500*time.Millisecond || input.InputTimeout != 3*time.Second {
		t.Fatal("wrong heartbeat policy")
	}
	for i := 0; i < 8; i++ {
		f.clock.advance(input.HeartbeatInterval)
		if f.h.Heartbeat(f.frame.Epoch) != nil {
			t.Fatal("healthy lease expired")
		}
	}
	f.clock.advance(input.InputTimeout - time.Nanosecond)
	if f.d.State().Neutral() {
		t.Fatal("early timeout")
	}
	f.clock.advance(time.Nanosecond)
	if !f.d.State().Neutral() || f.h.Heartbeat(f.frame.Epoch) == nil || f.h.Presented(f.frame) == nil {
		t.Fatal("idle timer did not release or old traffic resumed input")
	}
	f.deny(t, f.frame.Epoch, backspace)
	f.present(t)
	f.apply(t, backspace)
	stale := f.clock.timers[len(f.clock.timers)-1].f
	f.clock.now = f.clock.now.Add(input.InputTimeout) // simulate a delayed timer callback
	if f.h.Heartbeat(f.frame.Epoch) == nil || !f.d.State().Neutral() {
		t.Fatal("late heartbeat revived expired lease")
	}
	f.present(t)
	f.apply(t, backspace)
	stale()
	if f.d.State().Neutral() {
		t.Fatal("stale timeout disturbed new gate")
	}
}

type failingDevice struct{ inputtest.Memory }

func (d *failingDevice) Apply(input.Event) error { return errors.New("secret backend input dump") }
func TestBackendErrorAndInvalidEventsAreRedacted(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	for _, e := range []input.Event{{Kind: 250, Code: 65535}, {Kind: input.Key, Code: 999}, {Kind: input.Button, Code: 6, Down: true}, {Kind: input.Wheel, Down: true}, {Kind: input.Key, Code: 5, X: 1234}, {Kind: input.Relative, X: 5}} {
		if err := f.h.Input(f.frame.Epoch, e); err != input.ErrEvent {
			t.Fatal("unexpected non-redacted result")
		}
	}
	if f.d.State().Applied != 0 {
		t.Fatal("invalid event touched device")
	}
	d := new(failingDevice)
	f.h.SwitchDevice(d)
	f.present(t)
	if err := f.h.Input(f.frame.Epoch, backspace); err != input.ErrDevice || d.State().Releases != 1 {
		t.Fatal("backend error exposed or device not neutralized")
	}
	if _, ok := f.h.IssueFrame(); ok {
		t.Fatal("failed backend kept grant")
	}
}
