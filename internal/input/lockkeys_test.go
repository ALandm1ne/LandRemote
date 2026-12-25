package input_test

import (
	"errors"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"testing"
)

func TestLockKeysGateAndRestore(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	if !errors.Is(f.h.SyncLockKeys(0, 3), input.ErrPaused) {
		t.Fatal("sync before presentation")
	}
	f.present(t)
	for k := input.LockKeys(0); k <= 7; k++ {
		b := input.EncodeLockKeys(f.frame.Epoch, k)
		epoch, target, err := input.DecodeLockKeys(b)
		if err != nil || len(b) != 10 || target != k || epoch != f.frame.Epoch {
			t.Fatal("wire")
		}
		if err := f.h.SyncLockKeys(epoch, target); err != nil || f.d.State().Locks != k {
			t.Fatal(err)
		}
	}
	if !errors.Is(f.h.SyncLockKeys(f.frame.Epoch+1, 0), input.ErrFrame) {
		t.Fatal("stale epoch")
	}
	for _, b := range [][]byte{nil, input.EncodeLockKeys(1, 8), input.EncodeLockKeys(1, 0)[:9], make([]byte, 10)} {
		if _, _, err := input.DecodeLockKeys(b); err == nil {
			t.Fatal("malformed lock record")
		}
	}
	f.h.Disconnect()
	if f.d.State().Locks != 0 {
		t.Fatal("did not restore")
	}
}

type rejectingLocks struct {
	inputtest.Memory
	block bool
}

func (d *rejectingLocks) SyncLockKeys(k input.LockKeys) error {
	if d.block {
		return input.ErrDevice
	}
	return d.Memory.SyncLockKeys(k)
}

func TestRejectedLockSubmissionRequiresNewGrantAndPresentation(t *testing.T) {
	f := newFixture(t)
	d := new(rejectingLocks)
	f.h.SwitchDevice(d)
	f.h.Grant()
	f.present(t)
	old := f.frame
	f.apply(t, backspace)
	if err := f.h.SyncLockKeys(old.Epoch, input.NumLock); err != nil {
		t.Fatal(err)
	}
	d.block = true
	if err := f.h.SyncLockKeys(old.Epoch, 0); err != input.ErrDevice {
		t.Fatal(err)
	}
	if state := d.State(); !state.Neutral() || state.Locks != 0 || state.Releases != 1 || !f.h.Observation().DeviceFailed {
		t.Fatal("rejected lock submission retained device state or missed diagnostics")
	}
	if _, ok := f.h.IssueFrame(); ok {
		t.Fatal("issued a frame before reauthorization")
	}
	d.block = false
	f.h.Grant()
	if f.h.Presented(old) == nil || f.h.Input(old.Epoch, backspace) == nil {
		t.Fatal("old receipt survived recovery")
	}
	f.present(t)
	if old.Epoch >= f.frame.Epoch {
		t.Fatal("reused rejected epoch")
	}
	f.apply(t, backspace)
}
