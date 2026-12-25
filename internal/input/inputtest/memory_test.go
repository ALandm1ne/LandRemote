package inputtest

import (
	"testing"

	"landremote/internal/input"
)

func TestMemoryBoundsAndRestoration(t *testing.T) {
	m := &Memory{state: State{Locks: input.NumLock}}
	initial := m.State()
	for _, e := range []input.Event{
		{Kind: input.Key}, {Kind: input.Key, Code: 256}, {Kind: input.Button}, {Kind: input.Button, Code: 6}, {Kind: 255},
	} {
		if m.Apply(e) != input.ErrEvent || m.State() != initial {
			t.Fatal("invalid event changed state")
		}
	}
	for _, e := range []input.Event{
		{Kind: input.Key, Code: 255, Down: true}, {Kind: input.Button, Code: 5, Down: true},
		{Kind: input.Absolute, X: 65535, Y: 0}, {Kind: input.Relative, X: -1, Y: 2}, {Kind: input.Wheel, X: -3, Y: 4},
	} {
		if err := m.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	m.SyncLockKeys(input.CapsLock)
	m.SyncLockKeys(input.ScrollLock)
	if s := m.State(); s.Neutral() || s.Locks != input.ScrollLock || !s.Buttons[5] || !s.Keys[255] {
		t.Fatal("missing held state")
	}
	m.ReleaseAll()
	m.RestoreLockKeys()
	m.RestoreLockKeys()
	if s := m.State(); !s.Neutral() || s.Locks != initial.Locks || s.X != 65534 || s.Y != 2 || s.WheelX != -3 || s.WheelY != 4 {
		t.Fatal("bad restored state")
	}
}
