package clientcore

import (
	"time"

	"landremote/internal/hid"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/viewerwire"
)

type edge struct {
	kind input.Kind
	code uint16
}
type queuedInput struct {
	event input.Event
	at    time.Time
}

func (s *Session) Pointer(p viewerwire.MappedPointer) error {
	e := input.Event{Kind: input.Absolute, X: p.X, Y: p.Y, Code: p.Button, Down: p.Down}
	if p.Button != 0 {
		e.Kind = input.Button
	}
	return s.enqueue(p.PresentationID, e)
}
func (s *Session) Key(k viewerwire.InputEvent2) error {
	if k.Kind == "wheel" && k.Code == 0 && !k.Down && (k.X != 0 || k.Y != 0) {
		return s.enqueue(k.PresentationID, input.Event{Kind: input.Wheel, X: k.X, Y: k.Y})
	}
	if k.Kind != "key" || k.X != 0 || k.Y != 0 || !hid.KeyboardUsage(k.Code) || hid.Lock(k.Code) != 0 {
		return input.ErrEvent
	}
	return s.enqueue(k.PresentationID, input.Event{Kind: input.Key, Code: k.Code, Down: k.Down})
}

func (s *Session) enqueue(id viewerwire.PresentationID, e input.Event) error {
	c := s.control
	if c == nil {
		return ErrReadOnly
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	key := edge{e.Kind, e.Code}
	motion := e.Kind == input.Absolute
	if id != c.id || !c.active(now) {
		if !motion && !e.Down && c.planned[key] {
			return c.revoke("lost_release")
		}
		return ErrPresentation
	}
	if motion || e.Kind == input.Button {
		if e.Code > 5 || motion && e.Down {
			return input.ErrEvent
		}
		if _, ok := input.MapMobilePoint(c.current.geometry, e.X, e.Y); !ok {
			if !motion && !e.Down && c.planned[key] {
				return c.revoke("lost_release")
			}
			return input.ErrOutside
		}
	}
	// Wheel deltas are ordered and bounded, but never acquire a holder.
	if !motion && c.edges >= 128 {
		return c.revoke("input_overflow")
	}
	if e.Kind == input.Key || e.Kind == input.Button {
		if c.planned[key] == e.Down {
			return input.ErrEvent
		}
		if e.Down {
			c.planned[key] = true
			if e.Kind == input.Key && c.sasChord() {
				delete(c.planned, key)
				return input.ErrEvent
			}
		} else {
			delete(c.planned, key)
		}
	}
	n := len(c.queue)
	if motion && n > 0 && c.queue[n-1].event.Kind == input.Absolute {
		c.queue[n-1].event = e
		return nil
	}
	if !motion {
		c.edges++
	}
	c.queue = append(c.queue, queuedInput{e, now})
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

func (c *control) sasChord() bool {
	down := func(code uint16) bool { return c.planned[edge{input.Key, code}] }
	return down(hid.KeyDelete) && (down(hid.KeyLeftCtrl) || down(hid.KeyRightCtrl)) && (down(hid.KeyLeftAlt) || down(hid.KeyRightAlt))
}

func (c *control) flush(now time.Time) error {
	for _, q := range c.queue {
		if now.Before(q.at) || now.Sub(q.at) >= 250*time.Millisecond || !c.active(now) {
			return c.revoke("input_stale")
		}
		e := q.event
		if err := c.send(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: c.current.tag.Epoch, Event: e})); err != nil {
			return err
		}
		if e.Kind == input.Key || e.Kind == input.Button {
			k := edge{e.Kind, e.Code}
			if e.Down {
				c.held[k] = true
			} else {
				delete(c.held, k)
			}
		}
		now = c.now()
	}
	c.queue = c.queue[:0]
	c.edges = 0
	return nil
}

// RejectInput fences a malformed packet if it could have been the only
// release of a held or queued edge.
func (s *Session) RejectInput() {
	if c := s.control; c != nil {
		c.mu.Lock()
		if len(c.held) > 0 || len(c.planned) > 0 {
			c.revoke("lost_release")
		}
		c.mu.Unlock()
	}
}

// Clear is terminal for this generation. B1 closes its execution gate
// on loss of presentation and requires a new authenticated session.
func (s *Session) ClearInput() error {
	if s.control == nil {
		return ErrReadOnly
	}
	s.BeginClose()
	return nil
}
