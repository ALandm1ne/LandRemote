package wininput

import (
	"landremote/internal/input"
	"testing"
	"unsafe"
)

// Exercise the production lock diff and wire-to-INPUT conversion, never USER32.
func TestNumLockNativeINPUT(t *testing.T) {
	var batch []nativeInput
	d := NewSendInputWithSubmit(func(as []Action) error { batch = nativeRecords(as); return nil })
	d.readLocks = func() (input.LockKeys, error) { return 0, nil }
	if err := d.SyncLockKeys(input.NumLock); err != nil || len(batch) != 2 {
		t.Fatalf("Num Lock toggle: %d records, %v", len(batch), err)
	}
	for i, flags := range []uint32{extendedKey, extendedKey | keyUp} {
		k := *(*keyboardInput)(unsafe.Pointer(&batch[i].Union))
		if batch[i].Type != keyboard || k != (keyboardInput{VK: vkNumLock, Scan: 0x45, Flags: flags}) {
			t.Fatalf("record %d: type=%d KEYBDINPUT=%+v", i, batch[i].Type, k)
		}
	}
}

func TestNativeINPUTInMemory(t *testing.T) {
	var r nativeInput
	ptr := unsafe.Sizeof(uintptr(0))
	if unsafe.Sizeof(r) != 16+3*ptr || unsafe.Offsetof(r.Union) != ptr {
		t.Fatal("wrong INPUT ABI")
	}
	d := NewSendInputWithSubmit(func(as []Action) error {
		in := nativeRecords(as)
		if in[0].Type == keyboard {
			k := (*keyboardInput)(unsafe.Pointer(&in[0].Union))
			if k.VK != 0 || k.Scan != 0x1d || k.Flags != 9 || k.Time != 0 || k.Extra != 0 {
				t.Fatal("bad KEYBDINPUT")
			}
		} else if in[0].Union != (mouseInput{Flags: 0x80, Data: 2}) {
			t.Fatal("bad MOUSEINPUT")
		}
		return nil
	})
	if d.Apply(input.Event{Kind: input.Key, Code: 0xe4, Down: true}) != nil || d.Apply(input.Event{Kind: input.Button, Code: 5, Down: true}) != nil {
		t.Fatal("in-memory submit failed")
	}
}
