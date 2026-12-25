package input_test

import (
	"slices"
	"sync"
	"testing"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/wininput"
)

func TestModifierSidesIndependent(t *testing.T) {
	for i, name := range []string{"Ctrl", "Shift", "Alt", "Win"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Grant()
			f.present(t)
			left, right := uint16(0xe0+i), uint16(0xe4+i)
			for range 2 {
				a := input.Event{Kind: input.Key, Code: left, Down: true}
				b := input.Event{Kind: input.Key, Code: right, Down: true}
				f.apply(t, a)
				f.apply(t, b)
				f.deny(t, f.frame.Epoch, a)
				a.Down = false
				f.apply(t, a)
				f.deny(t, f.frame.Epoch, a)
				if keys := f.d.State().Keys; keys[left] || !keys[right] {
					t.Fatalf("release of %x affected %x", left, right)
				}
				b.Down = false
				f.apply(t, b)
				if !f.d.State().Neutral() {
					t.Fatal("modifier still held")
				}
				left, right = right, left
			}
		})
	}
}

func TestNeutralReleaseOrder(t *testing.T) {
	// ReleaseAll batches the button ups, ordinary key ups, then both sides
	// of Ctrl, Shift, Alt and Win. Only the portable action encoder runs.
	want := []wininput.Action{
		{Flags: 4}, {Flags: 16}, {Flags: 64}, {Flags: 256, Data: 1}, {Flags: 256, Data: 2},
		{Type: 1, Flags: 10, Scan: 0x1e}, {Type: 1, Flags: 10, Scan: 0x0e},
		{Type: 1, Flags: 10, Scan: 0x1d}, {Type: 1, Flags: 10, Scan: 0x2a},
		{Type: 1, Flags: 10, Scan: 0x38}, {Type: 1, Flags: 11, Scan: 0x5b},
		{Type: 1, Flags: 11, Scan: 0x1d}, {Type: 1, Flags: 10, Scan: 0x36},
		{Type: 1, Flags: 11, Scan: 0x38}, {Type: 1, Flags: 11, Scan: 0x5c},
	}
	for name, stop := range map[string]func(*fixture){
		"focus":        func(f *fixture) { f.h.SetView(input.ViewState{}) },
		"capture":      func(f *fixture) { f.h.CaptureChanged(picture) },
		"hidden":       func(f *fixture) { f.h.NotPresented(f.frame.Epoch) },
		"revoke":       func(f *fixture) { f.h.Revoke() },
		"disconnect":   func(f *fixture) { f.h.Disconnect() },
		"lost channel": func(f *fixture) { f.clock.advance(input.InputTimeout) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var batches [][]wininput.Action
			f.h.SwitchDevice(wininput.NewSendInputWithSubmit(func(actions []wininput.Action) error {
				batches = append(batches, slices.Clone(actions))
				return nil
			}))
			f.h.Grant()
			f.present(t)
			for _, code := range []uint16{0xe7, 0xe6, 0xe5, 0xe4, 0xe3, 0xe2, 0xe1, 0xe0, 0x2a, 0x04} {
				f.apply(t, input.Event{Kind: input.Key, Code: code, Down: true})
			}
			for n := uint16(5); n > 0; n-- {
				e := press
				e.Code = n
				f.apply(t, e)
			}
			batches = nil
			stop(f)
			if len(batches) != 1 || !slices.Equal(batches[0], want) {
				t.Fatalf("neutralization batches = %+v, want one batch %+v", batches, want)
			}
			if f.h.Presented(f.frame) == nil || f.h.Input(f.frame.Epoch, press) == nil {
				t.Fatal("stale presentation or button accepted")
			}
			f.h.Disconnect()
			if len(batches) != 1 {
				t.Fatal("replayed releases during teardown")
			}
		})
	}
}

type trackedLocks struct {
	inputtest.Memory
	restores                  int
	restoredWhileHeld, refuse bool
}

func (d *trackedLocks) RestoreLockKeys() error {
	d.restores++
	d.restoredWhileHeld = d.restoredWhileHeld || !d.State().Neutral()
	if d.refuse {
		return input.ErrDevice
	}
	return d.Memory.RestoreLockKeys()
}

func TestLockRestoreOwnership(t *testing.T) {
	d := new(trackedLocks)
	open := func() *fixture {
		f := newFixture(t)
		f.h.SwitchDevice(d)
		f.h.Grant()
		f.present(t)
		return f
	}
	first := open()
	all := input.CapsLock | input.NumLock | input.ScrollLock
	for _, target := range []input.LockKeys{all, all, 0, input.ScrollLock} {
		if err := first.h.SyncLockKeys(first.frame.Epoch, target); err != nil || d.State().Locks != target {
			t.Fatalf("lock target %d, state %d, error %v", target, d.State().Locks, err)
		}
	}
	for _, invalid := range []input.LockKeys{8, 0xff} {
		if first.h.SyncLockKeys(first.frame.Epoch, invalid) != input.ErrEvent || d.State().Locks != input.ScrollLock {
			t.Fatal("invalid target changed lock state")
		}
	}
	first.apply(t, backspace)
	first.apply(t, press)
	first.h.Revoke()
	if d.restoredWhileHeld || d.restores != 1 || d.State().Locks != 0 {
		t.Fatal("revoke must release before restoring locks exactly once")
	}

	second := open()
	if err := second.h.SyncLockKeys(second.frame.Epoch, input.NumLock); err != nil {
		t.Fatal(err)
	}
	second.apply(t, press)
	first.h.Disconnect() // late teardown on the same device after reconnect
	if d.restores != 1 || d.State().Locks != input.NumLock || !d.State().Buttons[1] {
		t.Fatal("old connection disturbed the new session")
	}
	second.h.SwitchDevice(new(inputtest.Memory))
	if d.restoredWhileHeld || d.restores != 2 || d.State().Locks != 0 || !d.State().Neutral() {
		t.Fatal("device replacement leaked the previous state")
	}
}

func TestLockRestoreFailureIsSticky(t *testing.T) {
	f := newFixture(t)
	d := &trackedLocks{refuse: true}
	f.h.SwitchDevice(d)
	f.h.Grant()
	f.present(t)
	if err := f.h.SyncLockKeys(f.frame.Epoch, input.CapsLock); err != nil {
		t.Fatal(err)
	}
	f.apply(t, backspace)
	f.h.Revoke()
	f.h.Disconnect()
	if !f.h.Observation().DeviceFailed || d.restores != 1 || d.restoredWhileHeld || !d.State().Neutral() {
		t.Fatal("restore refusal lost, retried, or left input held")
	}
}

func TestConcurrentInputAndBarriers(t *testing.T) {
	f := newFixture(t)
	d := new(trackedLocks)
	f.h.SwitchDevice(d)
	f.h.Grant()
	f.present(t)
	epoch := f.frame.Epoch
	f.apply(t, backspace)
	f.apply(t, press)
	if err := f.h.SyncLockKeys(epoch, input.ScrollLock); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, run := range []func(){
		func() { f.h.SetView(input.ViewState{}) },
		func() { f.h.CaptureChanged(picture) },
		func() { f.h.Revoke() },
		func() { f.h.Disconnect() },
		func() {
			for i := range 128 {
				f.h.SyncLockKeys(epoch, input.LockKeys(i%8))
				f.h.Heartbeat(epoch)
			}
		},
		func() {
			for i := range 128 {
				f.h.Input(epoch, input.Event{Kind: input.Key, Code: 0xe4, Down: i%2 == 0})
				f.h.Observation()
			}
		},
		func() {
			for i := range 128 {
				e := press
				e.Code, e.Down = 5, i%2 == 0
				f.h.Input(epoch, e)
			}
		},
	} {
		wg.Go(func() {
			<-start
			run()
		})
	}
	close(start)
	wg.Wait()
	s := d.State()
	if !s.Neutral() || s.Releases != 1 || s.Locks != 0 || d.restores != 1 || d.restoredWhileHeld {
		t.Fatalf("teardown left neutral=%t, releases=%d, locks=%d, restores=%d", s.Neutral(), s.Releases, s.Locks, d.restores)
	}
	if f.h.SyncLockKeys(epoch, input.NumLock) == nil || f.h.Input(epoch, press) == nil || d.State() != s {
		t.Fatal("stale input reached the device after concurrent teardown")
	}
}
