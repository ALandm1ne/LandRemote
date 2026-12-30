package input_test

import (
	"testing"
	"time"

	"landremote/internal/hid"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

type gameDevice struct {
	inputtest.Memory
	batches       [][2]input.Event
	before, after func()
	fail, crash   bool
}

func (*gameDevice) GameInputHealthy() bool { return true }

func (d *gameDevice) ApplyGameBatch(move, edge input.Event, claim func() bool) error {
	if d.before != nil {
		d.before()
	}
	if !claim() {
		return input.ErrPaused
	}
	if d.after != nil {
		d.after()
	}
	batch := [2]input.Event{move, edge}
	d.batches = append(d.batches, batch)
	for _, e := range batch {
		if e.Kind != 0 {
			if err := d.Apply(e); err != nil {
				return err
			}
		}
	}
	if d.crash {
		panic("native submission failed")
	}
	if d.fail {
		return input.ErrDevice
	}
	return nil
}

type gameFixture struct {
	*fixture
	dev      *gameDevice
	session  *input.GameSession
	ref      input.GameRef
	acquired time.Time
	valid    bool
}

var unitGain = input.GameGain{X: 65536, Y: 65536}
var gameDown = input.Event{Kind: input.Button, Code: 1, Down: true}

func prepareGame(t *testing.T, gain input.GameGain) *gameFixture {
	t.Helper()
	f := &gameFixture{fixture: newFixture(t), dev: new(gameDevice), valid: true}
	f.h.SwitchDevice(f.dev)
	f.h.Grant()
	f.present(t)
	f.apply(t, backspace)
	f.start(t, gain, nil)
	if !f.dev.State().Neutral() {
		t.Fatal("old desktop key survived preparation")
	}
	return f
}

func (f *gameFixture) start(t *testing.T, gain input.GameGain, pads *input.GamepadManager) {
	t.Helper()
	o := input.GameOptions{MouseHz: 500, Gain: gain, Gamepads: pads, Verify: func(epoch uint64, p input.GameProof) (time.Time, bool) {
		return f.acquired, f.valid && p == f.ref.Proof && epoch == f.frame.Epoch
	}}
	if gain == (input.GameGain{}) {
		o.MouseHz = 0
	}
	var err error
	f.session, err = f.h.PrepareGame(o)
	if err != nil {
		t.Fatal(err)
	}
	id, gen, epoch := f.session.Identity()
	if id == 0 || gen == 0 || epoch == f.frame.Epoch || f.h.ActivePresentation(f.frame.Epoch) {
		t.Fatal("missing barrier")
	}
	if err = f.session.Challenge(3); err != nil {
		t.Fatal(err)
	}
	f.present(t)
	if f.frame.Epoch != epoch {
		t.Fatal("wrong tag epoch")
	}
	f.acquired = f.clock.Now()
	f.ref = input.GameRef{LeaseID: id, Generation: gen, Q: 3, Proof: input.GameProof{
		PresentID: 1, AUSeq: 2, TagSerial: f.frame.Serial, TagProof: f.frame.Proof,
	}}
}

func newActiveGame(t *testing.T, gain input.GameGain) *gameFixture {
	t.Helper()
	f := prepareGame(t, gain)
	if err := f.session.Prove(f.ref); err != nil {
		t.Fatal(err)
	}
	return f
}

func fast(seg uint32, seq uint64, dx, dy int32) input.MouseReport {
	return input.MouseReport{Motion: input.GameMotion{Segment: seg, CumX: uint32(dx), CumY: uint32(dy)}, FastSeq: seq}
}

func fence(seg uint32, seq uint64, dx, dy int32, edge input.Event) input.MouseReport {
	r := fast(seg, seq, dx, dy)
	r.NextSegment, r.Edge = seg+1, edge
	return r
}

func (f *gameFixture) queue(t *testing.T, reports ...input.MouseReport) {
	t.Helper()
	for _, r := range reports {
		if err := f.session.QueueMouse(f.ref, r); err != nil {
			t.Fatalf("queue %+v: %v", r, err)
		}
	}
}

func (f *gameFixture) tick(t *testing.T) {
	t.Helper()
	if err := f.session.Tick(); err != nil {
		t.Fatal(err)
	}
}

func TestGameAdmissionAndProofExpiry(t *testing.T) {
	f := prepareGame(t, unitGain)
	s, r := f.session, f.ref
	if f.h.Input(f.frame.Epoch, press) == nil || f.h.Input(f.frame.Epoch, backspace) == nil ||
		f.h.SyncLockKeys(f.frame.Epoch, 1) == nil || f.h.SetView(input.ViewState{Mode: input.Game, Focused: true}) == nil {
		t.Fatal("legacy injection during arming")
	}
	if s.QueueMouse(r, fast(1, 1, 2, 0)) == nil || s.Tick() == nil {
		t.Fatal("ordinary presentation granted input")
	}
	bad := r
	bad.Proof.TagProof[0] ^= 1
	if s.Prove(bad) == nil || s.Challenge(3) == nil {
		t.Fatal("bad proof or duplicate challenge accepted")
	}
	f.clock.advance(35 * time.Millisecond)
	if s.Prove(r) != nil || s.Prove(r) == nil || s.GamepadAllowed(r.LeaseID) {
		t.Fatal("incorrect permit")
	}
	f.queue(t, fence(1, 0, 0, 0, gameDown))
	f.tick(t)
	f.clock.advance(55 * time.Millisecond)
	if f.h.Heartbeat(f.frame.Epoch) != nil || s.Challenge(5) != nil {
		t.Fatal("heartbeat/challenge")
	}
	r.Q = 5
	if s.Prove(r) != nil {
		t.Fatal("reliable renewal")
	}
	// A new challenge does not refresh the original acquisition time.
	f.clock.now = f.clock.now.Add(60 * time.Millisecond)
	if s.Challenge(6) == nil || !f.dev.State().Neutral() || f.h.ActivePresentation(f.frame.Epoch) {
		t.Fatal("late timer allowed revival")
	}
}

func TestGameModeBarriers(t *testing.T) {
	for name, stop := range map[string]func(*gameFixture){
		"escape":     func(f *gameFixture) { f.session.Close() },
		"blur":       func(f *gameFixture) { f.h.SetView(input.ViewState{}) },
		"capture":    func(f *gameFixture) { f.h.CaptureChanged(picture) },
		"loss":       func(f *gameFixture) { f.h.NotPresented(f.frame.Epoch) },
		"revoke":     func(f *gameFixture) { f.h.Revoke() },
		"disconnect": func(f *gameFixture) { f.h.Disconnect() },
		"device":     func(f *gameFixture) { f.h.SwitchDevice(new(gameDevice)) },
		"expiry":     func(f *gameFixture) { f.clock.advance(150 * time.Millisecond) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newActiveGame(t, unitGain)
			f.queue(t, fence(1, 1, 3, 4, backspace), fence(2, 0, 0, 0, gameDown))
			f.tick(t)
			f.tick(t)
			f.queue(t, fast(3, 1, 88, 88))
			if !f.dev.State().Buttons[1] || !f.dev.State().Keys[backspace.Code] {
				t.Fatal("not held")
			}
			stop(f)
			if !f.dev.State().Neutral() || f.session.Tick() == nil || len(f.dev.batches) != 2 ||
				f.h.Input(f.frame.Epoch, press) == nil || f.dev.State().Releases != 2 {
				t.Fatal("barrier leaked held or queued state")
			}
		})
	}
}

func TestGamePreparationNeedsCurrentOutput(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		f := newFixture(t)
		f.h.SwitchDevice(new(gameDevice))
		f.h.Grant()
		f.present(t)
		o := input.GameOptions{MouseHz: 500, Gain: unitGain,
			Verify: func(uint64, input.GameProof) (time.Time, bool) { return f.clock.Now(), true }}
		s, err := f.h.PrepareGame(o)
		if err != nil {
			t.Fatal(err)
		}
		_, _, epoch := s.Identity()
		if hidden {
			if err := f.h.NotPresented(epoch); err != nil {
				t.Fatal(err)
			}
		} else {
			f.clock.advance(2 * time.Second)
		}
		if s.Challenge(1) == nil {
			t.Fatal("prepared lease survived timeout or loss of output")
		}
		f.present(t)
		f.apply(t, press)
	}
}

func TestGameProofRecheckedAtCommit(t *testing.T) {
	f := newActiveGame(t, unitGain)
	f.queue(t, fence(1, 0, 0, 0, gameDown))
	f.tick(t)
	f.queue(t, fence(2, 1, 20, 0, input.Event{Kind: input.Button, Code: 1}))
	f.valid = false
	if f.session.Tick() != input.ErrFrame || len(f.dev.batches) != 1 || !f.dev.State().Neutral() {
		t.Fatal("queued action ran or left held state after losing evidence")
	}
}

func TestGameExitAndStaleRoot(t *testing.T) {
	f := newActiveGame(t, unitGain)
	old, ref := f.session, f.ref
	old.Close()
	if f.h.Input(f.frame.Epoch, press) == nil {
		t.Fatal("no desktop barrier")
	}
	f.present(t)
	f.apply(t, press)
	f.start(t, unitGain, nil)
	if f.session.Prove(f.ref) != nil {
		t.Fatal("second permit")
	}
	f.queue(t, fence(1, 0, 0, 0, gameDown))
	f.tick(t)
	old.Close()
	up := fence(2, 0, 0, 0, input.Event{Kind: input.Button, Code: 1})
	if old.QueueMouse(ref, up) == nil || f.session.QueueMouse(ref, up) == nil || !f.dev.State().Buttons[1] {
		t.Fatal("stale root released a new Down")
	}
}

func TestGameInFlightRevoke(t *testing.T) {
	for _, before := range []bool{true, false} {
		f := newActiveGame(t, unitGain)
		f.queue(t, fence(1, 1, 7, -2, gameDown))
		entered, release := make(chan struct{}), make(chan struct{})
		pause := func() { close(entered); <-release }
		if before {
			f.dev.before = pause
		} else {
			f.dev.after = pause
		}
		result := make(chan error, 1)
		go func() { result <- f.session.Tick() }()
		<-entered
		f.h.Revoke()
		f.h.Grant()
		if _, ok := f.h.IssueFrame(); ok {
			t.Fatal("reentered while device busy")
		}
		close(release)
		if <-result == nil || !f.dev.State().Neutral() || (len(f.dev.batches) == 0) != before {
			t.Fatalf("pre-claim=%v batches=%v", before, f.dev.batches)
		}
		f.present(t)
		f.apply(t, press)
	}
}

func TestGameShortWriteAndPanic(t *testing.T) {
	for _, crash := range []bool{false, true} {
		f := newActiveGame(t, unitGain)
		f.dev.fail, f.dev.crash = true, crash
		f.queue(t, fence(1, 1, 5, 0, gameDown))
		if f.session.Tick() != input.ErrDevice || f.session.Tick() == nil || !f.dev.State().Neutral() ||
			!f.h.Observation().DeviceFailed || len(f.dev.batches) != 1 {
			t.Fatal("failed submission replayed or left held")
		}
		if _, ok := f.h.IssueFrame(); ok {
			t.Fatal("device failure did not latch")
		}
	}
}

func TestGameKeyboardShortcut(t *testing.T) {
	for _, tc := range []struct {
		key   uint16
		altGr bool
		want  input.GameKeyAction
	}{
		{hid.KeyEscape, false, input.KeyEscapeGame}, {hid.KeyM, false, input.KeyToggleGame},
		{hid.KeyEscape, true, input.KeyForward}, {hid.KeyTab, false, input.KeyLocal}, {hid.KeyLeftGUI, false, input.KeyLocal},
	} {
		f := newActiveGame(t, unitGain)
		k := input.GameKeys{Release: f.session.Close}
		for i, code := range []uint16{hid.KeyRightCtrl, hid.KeyLeftShift, hid.KeyRightAlt} {
			e := input.Event{Kind: input.Key, Code: code, Down: true}
			if k.Filter(e, tc.altGr) != input.KeyForward {
				t.Fatal("modifier")
			}
			f.queue(t, fence(uint32(i+1), 0, 0, 0, e))
			f.tick(t)
		}
		e := input.Event{Kind: input.Key, Code: tc.key, Down: true}
		if k.Filter(e, tc.altGr) != tc.want || f.dev.State().Neutral() != (tc.want != input.KeyForward) {
			t.Fatalf("shortcut %#x, AltGr=%v", tc.key, tc.altGr)
		}
		if k.Filter(e, tc.altGr) == input.KeyForward {
			t.Fatal("repeat forwarded")
		}
		e.Down = false
		if (k.Filter(e, tc.altGr) == input.KeyForward) != (tc.want == input.KeyForward) {
			t.Fatal("orphan Up")
		}
	}
	k := input.GameKeys{Release: func() { t.Fatal("unexpected escape") }}
	if k.Filter(input.Event{Kind: input.Key, Code: hid.KeyEscape, Down: true}, false) != input.KeyForward {
		t.Fatal("single Escape must reach game")
	}
}

func TestGameRootRevokesPad(t *testing.T) {
	f := &gameFixture{fixture: newFixture(t), dev: new(gameDevice), valid: true}
	f.h.Grant()
	f.present(t)
	manager := input.NewGamepadManager(f.clock)
	f.start(t, input.GameGain{}, manager)
	s, r := f.session, f.ref
	if s.GamepadAllowed(r.LeaseID) || s.Prove(r) != nil || s.QueueMouse(r, fast(1, 1, 4, 0)) == nil {
		t.Fatal("pad-only admission")
	}
	until, err := s.CheckGamepad(r.LeaseID, r.Q, r.Proof)
	if err != nil {
		t.Fatal(err)
	}
	lease := input.GamepadLease{Root: s, LeaseID: r.LeaseID, Generation: 1, ConnectionGen: 4}
	pad := new(padTarget)
	if manager.Attach(lease, until, pad.open) != nil || manager.Report(lease, 1, input.GamepadState{}, until) != nil ||
		manager.Tick(0) != nil || manager.Edge(lease, input.GamepadState{Buttons: 16, ButtonRevision: 1, LY: 212}, until) != nil {
		t.Fatal("pad initialization")
	}
	f.h.Revoke()
	if s.GamepadAllowed(r.LeaseID) || pad.state != (input.GamepadState{}) || pad.closes != 1 {
		t.Fatal("root revocation did not retire pad")
	}
}
