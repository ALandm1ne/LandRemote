package wininput

import (
	"errors"
	"landremote/internal/input"
	"reflect"
	"testing"
)

func TestSubmissionAndCleanup(t *testing.T) {
	var batches [][]Action
	d := NewSendInputWithSubmit(func(a []Action) error { batches = append(batches, a); return nil })
	check := func(e input.Event, want ...Action) {
		t.Helper()
		before := len(batches)
		if d.Apply(e) != nil || len(batches) != before+1 || !reflect.DeepEqual(batches[before], want) {
			t.Fatal("incorrect input record")
		}
	}
	check(input.Event{Kind: input.Absolute, X: 65535, Y: 1}, Action{Flags: 0x8001, X: 65535, Y: 1})
	check(input.Event{Kind: input.Key, Code: 0xe4, Down: true}, Action{Type: 1, Flags: 9, Scan: 0x1d})
	check(input.Event{Kind: input.Key, Code: 0x48, Down: true}, Action{Type: 1, VK: 0x13})
	var cleanup []Action
	for i := 1; i <= 5; i++ {
		ms := [5]uint32{2, 8, 32, 128, 128}
		a := Action{Flags: ms[i-1]}
		if i >= 4 {
			a.Data = uint32(i - 3)
		}
		check(input.Event{Kind: input.Button, Code: uint16(i), Down: true}, a)
		a.Flags <<= 1
		cleanup = append(cleanup, a)
	}
	check(input.Event{Kind: input.Wheel, X: -120, Y: 120}, Action{Flags: 0x800, Data: 120}, Action{Flags: 0x1000, Data: 0xffffff88})
	cleanup = append(cleanup, Action{Type: 1, Flags: 2, VK: 0x13}, Action{Type: 1, Flags: 11, Scan: 0x1d})
	d.ReleaseAll()
	if !reflect.DeepEqual(batches[len(batches)-1], cleanup) {
		t.Fatal("wrong release batch")
	}
	before := len(batches)
	d.ReleaseAll()
	for _, e := range []input.Event{{Kind: input.Relative}, {Kind: input.Button, Code: 6}, {Kind: input.Key, Code: 0xff}, {Kind: input.Absolute, X: -1}} {
		if d.Apply(e) != input.ErrEvent {
			t.Fatal("unsupported event accepted")
		}
	}
	if len(batches) != before {
		t.Fatal("unexpected submission")
	}
}
func TestFailedSubmitRedactsAndReleases(t *testing.T) {
	n := 0
	d := NewSendInputWithSubmit(func(a []Action) error {
		n++
		if n == 2 && (len(a) != 1 || a[0].Flags != 10) {
			t.Fatal("missing key-up")
		}
		return errors.New("private OS information")
	})
	if d.Apply(input.Event{Kind: input.Key, Code: 4, Down: true}) != input.ErrDevice {
		t.Fatal("native error leaked")
	}
	d.ReleaseAll()
	d.ReleaseAll()
	if n != 2 {
		t.Fatal("failed release not idempotent")
	}
}

func TestBlockedCleanupPrecedesNextAuthorizedSubmission(t *testing.T) {
	var blocked bool
	var batches [][]Action
	d := NewSendInputWithSubmit(func(a []Action) error {
		batches = append(batches, append([]Action(nil), a...))
		if blocked {
			return input.ErrDevice
		}
		return nil
	})
	modifier := input.Event{Kind: input.Key, Code: 0xe0, Down: true}
	if err := d.Apply(modifier); err != nil {
		t.Fatal(err)
	}
	blocked = true
	d.ReleaseAll() // desktop has already switched
	d.ReleaseAll()
	if len(batches) != 2 {
		t.Fatal("duplicate cleanup at suspension")
	}
	down := input.Event{Kind: input.Button, Code: 1, Down: true}
	if err := d.Apply(down); err != input.ErrDevice {
		t.Fatal("accepted new down with outstanding releases")
	}
	blocked = false
	if err := d.Apply(down); err != nil {
		t.Fatal(err)
	}
	if len(batches) != 5 {
		t.Fatalf("submission count = %d, want 5", len(batches))
	}
	up, _ := keyAction(modifier.Code, false)
	for _, n := range []int{1, 2, 3} {
		if len(batches[n]) != 1 || batches[n][0] != up {
			t.Fatal("replayed input while clearing rejected release")
		}
	}
	if len(batches[4]) != 1 || batches[4][0] != buttonAction(1, true) {
		t.Fatal("fresh button down did not follow recovered cleanup")
	}
}

func TestRejectedLockPairRetriesOnlyKeyUpAtNextAuthorizedSync(t *testing.T) {
	blocked := true
	var batches [][]Action
	d := NewSendInputWithSubmit(func(actions []Action) error {
		batches = append(batches, append([]Action(nil), actions...))
		if blocked {
			return input.ErrDevice
		}
		return nil
	})
	d.readLocks = func() (input.LockKeys, error) { return 0, nil }
	if err := d.SyncLockKeys(input.CapsLock); err != input.ErrDevice || len(batches) != 2 {
		t.Fatal("short lock pair missed immediate cleanup")
	}
	blocked = false
	if err := d.RestoreLockKeys(); err != input.ErrDevice || len(batches) != 2 {
		t.Fatal("replayed a queued submission at revocation")
	}
	if err := d.SyncLockKeys(input.NumLock); err != nil || len(batches) != 4 {
		t.Fatal("fresh lock target failed")
	}
	up, _ := keyAction(0x39, false)
	if len(batches[2]) != 1 || batches[2][0] != up || len(batches[3]) != 2 || batches[3][0].VK != vkNumLock {
		t.Fatal("wrong cleanup or fresh lock target")
	}
}
