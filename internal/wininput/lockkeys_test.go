package wininput

import (
	"landremote/internal/input"
	"testing"
)

func TestLockDiffAndRestore(t *testing.T) {
	state := input.NumLock
	var writes int
	d := NewSendInputWithSubmit(func(a []Action) error {
		if len(a) != 2 || a[0].Flags&keyUp != 0 || a[1].Flags != a[0].Flags|keyUp || a[0].Scan != a[1].Scan {
			t.Fatal("not a toggle pair")
		}
		switch a[0].Scan {
		case 0x45:
			state ^= input.NumLock
		case 0x3a:
			state ^= input.CapsLock
		case 0x46:
			state ^= input.ScrollLock
		default:
			t.Fatal("unexpected lock")
		}
		writes++
		return nil
	})
	d.readLocks = func() (input.LockKeys, error) { return state, nil }
	if err := d.SyncLockKeys(input.CapsLock | input.NumLock); err != nil || state != 3 || writes != 1 {
		t.Fatal(state, writes, err)
	}
	d.SyncLockKeys(3)
	if writes != 1 {
		t.Fatal("duplicate toggle")
	}
	d.SyncLockKeys(input.ScrollLock)
	if state != 4 || writes != 4 {
		t.Fatal("diff")
	}
	d.RestoreLockKeys()
	d.RestoreLockKeys()
	if state != input.NumLock || writes != 6 {
		t.Fatal("restore", state, writes)
	}
}

func TestNumLockLaggingWorkerSnapshot(t *testing.T) {
	var observed input.LockKeys // worker queue does not reflect the last SendInput immediately
	var writes int
	d := NewSendInputWithSubmit(func([]Action) error { writes++; return nil })
	d.readLocks = func() (input.LockKeys, error) { return observed, nil }
	syncNum := func(want int) {
		t.Helper()
		if err := d.SyncLockKeys(input.NumLock); err != nil || writes != want {
			t.Fatalf("writes=%d, want %d: %v", writes, want, err)
		}
	}
	syncNum(1)
	syncNum(1) // stale zero is not an instruction to toggle off
	if err := d.RestoreLockKeys(); err != nil || writes != 2 {
		t.Fatalf("restore before observation: %d, %v", writes, err)
	}
	syncNum(3) // a new session snapshots afresh
	observed = input.NumLock
	syncNum(3) // observed our down/up pair
	observed = 0
	syncNum(4) // a later local host change is not permanently masked
}
