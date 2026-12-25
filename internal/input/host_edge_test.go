package input_test

import (
	"bytes"
	"math"
	"testing"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

func TestExpiredPresentationReleasesBeforeTimer(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	f.present(t)
	f.apply(t, backspace)
	f.apply(t, press)
	delayed := f.clock.timers[0].f
	f.clock.now = f.clock.now.Add(input.InputTimeout)
	if f.h.ActivePresentation(f.frame.Epoch) || !f.d.State().Neutral() || f.d.State().Releases != 1 {
		t.Fatal("observed expiry left held input while the callback was delayed")
	}
	f.present(t)
	f.apply(t, press)
	delayed()
	if !f.d.State().Buttons[1] || !f.h.ActivePresentation(f.frame.Epoch) {
		t.Fatal("stale timer interrupted the next drag")
	}
}

func TestEpochExhaustionFailsClosed(t *testing.T) {
	d := new(inputtest.Memory)
	h := input.NewHostAt(d, new(clock), math.MaxUint64-3)
	defer h.Disconnect()
	h.CaptureChanged(picture)
	h.SetView(input.ViewState{Focused: true})
	h.Grant()
	last, ok := h.IssueFrame()
	if !ok || last.Epoch != math.MaxUint64 || h.Presented(last) != nil ||
		h.Input(last.Epoch, press) != nil || h.SyncLockKeys(last.Epoch, input.NumLock) != nil {
		t.Fatal("failed to use final nonzero generation")
	}
	h.CaptureChanged(picture)
	h.Grant()
	if _, ok := h.IssueFrame(); ok || h.Presented(last) == nil || h.Input(0, press) == nil ||
		!d.State().Neutral() || d.State().Locks != 0 {
		t.Fatal("epoch wrapped or retained input")
	}
}

func FuzzHostTransitions(f *testing.F) {
	for _, seq := range [][]byte{
		{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		{0, 8, 16, 24, 32, 1, 9, 17, 25, 33, 49, 65, 81, 97, 113, 129, 145},
		{0, 1, 2, 5, 0, 1, 2, 6, 0, 1, 2, 7},
		{0, 1, 2, 8, 9, 10, 11, 12, 13, 14, 15, 255},
	} {
		f.Add(seq)
	}
	f.Fuzz(func(t *testing.T, seq []byte) {
		fx := newFixture(t)
		fx.h.Grant()
		fx.present(t)
		h := fx.h
		for _, op := range seq[:min(len(seq), 512)] {
			old := fx.frame
			before := fx.d.State()
			var err error
			switch op & 15 {
			case 0, 1, 2, 3:
				e := input.Event{Kind: input.Key, Code: 0xe0 + uint16(op>>5), Down: op&2 == 0}
				if op&1 != 0 {
					e = press
					e.Code = uint16(op>>4)%5 + 1
					e.Down = op&2 == 0
				}
				err = h.Input(old.Epoch, e)
			case 4:
				err = h.SyncLockKeys(old.Epoch, input.LockKeys(op>>4))
			case 5:
				err = h.Input(old.Epoch-1, backspace)
				if err != input.ErrFrame {
					t.Fatal("stale epoch accepted")
				}
			case 6:
				err = h.Heartbeat(old.Epoch)
			case 7:
				err = h.Input(old.Epoch, input.Event{Kind: input.Button, Code: math.MaxUint16, Down: true})
			default:
				switch op & 15 {
				case 8:
					h.SetView(input.ViewState{})
				case 9:
					h.CaptureChanged(picture)
				case 10:
					h.Revoke()
				case 11:
					h.NotPresented(old.Epoch)
				case 12:
					fx.clock.advance(input.InputTimeout)
				case 13:
					h.SwitchDevice(fx.d)
				case 14:
					h.CaptureChanged(input.Rect{})
				case 15:
					h.Disconnect()
				}
				if !fx.d.State().Neutral() || h.Input(old.Epoch, press) == nil ||
					h.Presented(old) == nil || h.Heartbeat(old.Epoch) == nil || h.SyncLockKeys(old.Epoch, 0) == nil {
					t.Fatal("barrier retained a held control or accepted stale traffic")
				}
				if op&15 == 15 {
					if fx.d.State().Locks != 0 {
						t.Fatal("disconnect retained locks")
					}
					return
				}
				h.SetView(input.ViewState{Focused: true})
				if op&15 == 14 {
					h.CaptureChanged(picture)
				}
				h.Grant()
				fx.present(t)
				if fx.frame.Epoch <= old.Epoch {
					t.Fatal("epoch reused")
				}
				continue
			}
			if err != nil && fx.d.State() != before {
				t.Fatal("invalid input changed the device")
			}
		}
		h.Disconnect()
		if state := fx.d.State(); !state.Neutral() || state.Locks != 0 {
			t.Fatal("disconnect left input active")
		}
	})
}

func FuzzLockKeysWire(f *testing.F) {
	f.Add(input.EncodeLockKeys(math.MaxUint64, input.CapsLock|input.NumLock|input.ScrollLock))
	f.Add(input.EncodeLockKeys(1, 0xff))
	f.Add([]byte{})
	f.Add(make([]byte, 10))
	f.Fuzz(func(t *testing.T, b []byte) {
		epoch, k, err := input.DecodeLockKeys(b)
		valid := len(b) == 10 && b[0] == input.MsgLockKeys && b[9] <= 7
		if valid != (err == nil) {
			t.Fatal("lock record validity mismatch")
		}
		if err == nil && (!k.Valid() || !bytes.Equal(input.EncodeLockKeys(epoch, k), b)) {
			t.Fatal("lock record did not round trip")
		}
	})
}
