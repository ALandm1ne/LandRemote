package input

import (
	"sync/atomic"
	"time"

	"landremote/internal/hid"
	"landremote/internal/media"
)

type MobilePointerDevice interface {
	ApplyAtomicMoveAndButtonDown(position Event, button uint16) error
	ApplyButtonUp(button uint16) error
}

// A slot belongs to one physical input context, across reconnects. The old
// generation keeps exclusive ownership through cleanup and all retries.
type MobileSlot struct {
	owner atomic.Pointer[MobileExecution]
}

func (s *MobileSlot) Busy() bool { return s.owner.Load() != nil }

type MobileExecution struct {
	gate       MobileGate
	slot       *MobileSlot
	device     Device
	foreground func(uint64) bool
	pinned     func() bool
	geometry   func() media.SourceGeometry
	held       map[control]bool // touched only by a claim or its terminal cleanup
	uncertain  atomic.Bool
}

func (s *MobileSlot) Open(device Device, foreground func(uint64) bool, pinned func() bool, geometry func() media.SourceGeometry) *MobileExecution {
	if device == nil || foreground == nil || pinned == nil || geometry == nil {
		return nil
	}
	m := &MobileExecution{slot: s, device: device, foreground: foreground, pinned: pinned, geometry: geometry, held: make(map[control]bool)}
	m.gate.cleanup = m.retire
	if !s.owner.CompareAndSwap(nil, m) {
		return nil
	}
	return m
}
func (m *MobileExecution) Close()       { m.gate.Close() }
func (m *MobileExecution) Closed() bool { return m.gate.Closed() }
func (m *MobileExecution) Finish()      { m.gate.Finish() }

// Quarantine is terminal for uncertain Unicode submission. Never resend a
// prefix or allow a subsequent session to guess the native key state.
func (m *MobileExecution) Quarantine() { m.uncertain.Store(true); m.Close() }

func (m *MobileExecution) retire() {
	if len(m.held) == 0 {
		m.releaseSlot()
		return
	}
	go m.neutralize()
}
func (m *MobileExecution) releaseSlot() {
	if !m.uncertain.Load() {
		m.slot.owner.CompareAndSwap(m, nil)
	}
}
func (m *MobileExecution) neutralize() {
	start := time.Now()
	for _, delay := range [...]time.Duration{0, 50 * time.Millisecond, 150 * time.Millisecond, 500 * time.Millisecond} {
		time.Sleep(time.Until(start.Add(delay)))
		for c := range m.held {
			if m.slot.owner.Load() != m || !m.pinned() {
				break
			}
			var err error
			if c.kind == Button {
				err = m.device.(MobilePointerDevice).ApplyButtonUp(c.code)
			} else {
				err = m.device.Apply(Event{Kind: Key, Code: c.code})
			}
			if err == nil && m.pinned() {
				delete(m.held, c)
			}
		}
		if len(m.held) == 0 {
			m.releaseSlot()
			return
		}
	}
}

func MapMobilePoint(g media.SourceGeometry, x, y int32) (Event, bool) {
	if !g.Valid() || x < 0 || y < 0 || uint32(x) < g.VideoX || uint32(y) < g.VideoY {
		return Event{}, false
	}
	px, okX := MapPixelIndex(int32(uint32(x)-g.VideoX), int32(g.VideoW), int32(g.CaptureW))
	py, okY := MapPixelIndex(int32(uint32(y)-g.VideoY), int32(g.VideoH), int32(g.CaptureH))
	if !okX || !okY {
		return Event{}, false
	}
	capture := Rect{g.CaptureX, g.CaptureY, int32(g.CaptureW), int32(g.CaptureH)}
	return capture.absolute(capture.X+px, capture.Y+py)
}

func (m *MobileExecution) apply(e Event) error {
	if !m.pinned() {
		return ErrPaused
	}
	c := control{e.Kind, e.Code}
	var err error
	switch e.Kind {
	case Button, Key:
		if m.held[c] == e.Down {
			return ErrEvent
		}
		if e.Kind == Button {
			d, ok := m.device.(MobilePointerDevice)
			if !ok || e.Code < 1 || e.Code > 5 {
				return ErrEvent
			}
			if e.Down {
				pos, ok := MapMobilePoint(m.geometry(), e.X, e.Y)
				if !ok {
					return ErrOutside
				}
				m.held[c] = true
				err = d.ApplyAtomicMoveAndButtonDown(pos, e.Code)
			} else {
				err = d.ApplyButtonUp(e.Code)
			}
		} else {
			if !hid.KeyboardUsage(e.Code) || hid.Lock(e.Code) != 0 || e.X != 0 || e.Y != 0 {
				return ErrEvent
			}
			if e.Down {
				m.held[c] = true
			}
			err = m.device.Apply(e)
		}
		if err == nil && !e.Down {
			delete(m.held, c)
		}
	case Absolute, Wheel:
		if e.Down || e.Code != 0 {
			return ErrEvent
		}
		if e.Kind == Absolute {
			pos, ok := MapMobilePoint(m.geometry(), e.X, e.Y)
			if !ok {
				return ErrOutside
			}
			e = pos
		}
		err = m.device.Apply(e)
	default:
		return ErrEvent
	}
	if err != nil || !m.pinned() {
		m.Close()
		return ErrDevice
	}
	return nil
}
