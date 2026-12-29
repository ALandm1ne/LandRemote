// Package inputtest provides an in-memory device for tests; it never emits OS input.
package inputtest

import (
	"sync"

	"landremote/internal/input"
)

type State struct {
	Keys                 [256]bool
	Buttons              [6]bool // entries 1..5
	X, Y, WheelX, WheelY int64
	Applied, Releases    int
	Locks                input.LockKeys
}

func (s State) Neutral() bool { return s.Keys == [256]bool{} && s.Buttons == [6]bool{} }

type Memory struct {
	mu      sync.Mutex
	state   State
	initial input.LockKeys
	syncing bool
}

func (m *Memory) State() State { m.mu.Lock(); defer m.mu.Unlock(); return m.state }
func (m *Memory) Apply(e input.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.apply(e)
}
func (m *Memory) ApplyAtomicMoveAndButtonDown(pos input.Event, button uint16) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.apply(pos); err != nil {
		return err
	}
	return m.apply(input.Event{Kind: input.Button, Code: button, Down: true})
}
func (m *Memory) ApplyButtonUp(button uint16) error {
	return m.Apply(input.Event{Kind: input.Button, Code: button})
}
func (m *Memory) apply(e input.Event) error {
	s := &m.state
	switch e.Kind {
	case input.Key:
		if e.Code == 0 || int(e.Code) >= len(s.Keys) {
			return input.ErrEvent
		}
		s.Keys[e.Code] = e.Down
	case input.Button:
		if e.Code == 0 || int(e.Code) >= len(s.Buttons) {
			return input.ErrEvent
		}
		s.Buttons[e.Code] = e.Down
	case input.Absolute:
		s.X, s.Y = int64(e.X), int64(e.Y)
	case input.Relative:
		s.X += int64(e.X)
		s.Y += int64(e.Y)
	case input.Wheel:
		s.WheelX += int64(e.X)
		s.WheelY += int64(e.Y)
	default:
		return input.ErrEvent
	}
	s.Applied++
	return nil
}
func (m *Memory) ReleaseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Keys, m.state.Buttons = [256]bool{}, [6]bool{}
	m.state.Releases++
}

func (m *Memory) SyncLockKeys(k input.LockKeys) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.syncing {
		m.initial = m.state.Locks
		m.syncing = true
	}
	m.state.Locks = k
	return nil
}
func (m *Memory) RestoreLockKeys() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.syncing {
		m.state.Locks = m.initial
		m.syncing = false
	}
	return nil
}
