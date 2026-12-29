package clientcore

import (
	"time"
	"unicode/utf16"

	"landremote/internal/inputwire"
)

type TextRequest struct {
	EditorGeneration, EditRevision, ActionID, PresentID uint64
	Text                                                string
}

type pendingText struct {
	raw              []byte
	issued, deadline time.Time
	sent             bool
}

func (s *Session) SubmitTextCommit(r TextRequest) error {
	c := s.control
	if c == nil {
		return ErrReadOnly
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	t := &c.text
	if !c.textEnabled || !c.active(now) || r.PresentID != c.id.PresentID || r.EditorGeneration != t.editor || t.ref == [16]byte{} ||
		!now.Before(t.expires) || r.EditRevision <= t.revision || r.ActionID <= t.action {
		return ErrPresentation
	}
	if t.pending != nil {
		return ErrBusy
	}
	raw := []byte(r.Text)
	if err := inputwire.ValidateInteractiveTextInput(raw); err != nil {
		clear(raw)
		return err
	}
	if err := c.flush(now); err != nil {
		clear(raw)
		return err
	}
	t.request++
	if t.request == 0 {
		clear(raw)
		return c.revoke("counter_exhausted")
	}
	t.action, t.revision = r.ActionID, r.EditRevision
	t.pending = &pendingText{raw: raw, issued: now, deadline: now.Add(500 * time.Millisecond)}
	m := inputwire.MobileGuard{Op: inputwire.OpPrepareText, RequestSeq: t.request, InputEpoch: c.current.tag.Epoch, TargetRef: t.ref,
		Serial: t.request, FrameRef: c.frameRef(), ByteCount: uint16(len(raw)), UnitCount: uint16(len(utf16.Encode([]rune(r.Text))))}
	if err := c.guard(m); err != nil {
		return err
	}
	c.textEvent("preparing")
	return nil
}

var textStatus = [...]string{"ok", "denied", "expired", "target_changed", "restricted", "unknown"}

func (c *control) textReply(m inputwire.MobileGuard, now time.Time) error {
	t := &c.text
	if !c.textEnabled || m.InputEpoch != c.current.tag.Epoch || int(m.Status) >= len(textStatus) {
		return c.revoke("text_protocol")
	}
	if m.RequestSeq < t.request || t.editor == 0 {
		return nil
	} // cancelled, late, or already consumed
	if m.RequestSeq != t.request {
		return c.revoke("text_sequence")
	}
	status := textStatus[m.Status]
	if m.Op == inputwire.OpTargetBound {
		if t.ref != [16]byte{} || t.pending != nil {
			return c.revoke("text_protocol")
		}
		if m.Status != inputwire.StatusOK {
			c.clearText(status)
			return nil
		}
		if m.TargetRef == [16]byte{} || m.RemainingMS == 0 || m.RemainingMS > 30000 {
			return c.revoke("text_protocol")
		}
		t.ref = m.TargetRef
		t.expires = t.issued.Add(time.Duration(m.RemainingMS) * time.Millisecond)
		if t.cancelled || !c.active(now) || !now.Before(t.expires) || now.Sub(t.issued) >= 2*time.Second {
			return c.cancelTarget("cancelled")
		}
		c.textEvent("bound")
		return nil
	}
	p := t.pending
	if p == nil || m.Serial != t.request {
		return nil
	}
	switch m.Op {
	case inputwire.OpTextReady:
		if p.sent {
			return nil
		}
		if m.Status != inputwire.StatusOK {
			clear(p.raw)
			t.pending = nil
			if m.Status == inputwire.StatusDenied {
				c.textEvent(status)
			} else {
				c.clearText(status)
			}
			return nil
		}
		if m.RemainingMS == 0 || m.RemainingMS > 500 || !c.active(now) || !now.Before(t.expires) || now.Before(p.issued) ||
			!now.Before(p.issued.Add(time.Duration(m.RemainingMS)*time.Millisecond)) {
			return c.cancelTarget("expired")
		}
		b, err := inputwire.EncodeTextCommit(inputwire.TextCommit{InputEpoch: m.InputEpoch, CommitSerial: m.Serial, UTF8: p.raw})
		clear(p.raw)
		p.raw = nil
		if err != nil {
			return c.revoke("text_protocol")
		}
		defer clear(b)
		p.sent = true
		p.deadline = now.Add(time.Second)
		if err = c.send(b); err != nil {
			return err
		}
		c.textEvent("sent")
	case inputwire.OpTextResult:
		if !p.sent {
			return c.revoke("text_protocol")
		}
		if !now.Before(p.deadline) || m.Status == inputwire.StatusUnknown {
			c.clearText("unknown")
			return c.revoke("text_unknown")
		}
		t.pending = nil
		if m.Status == inputwire.StatusOK {
			c.textEvent(status)
		} else {
			c.clearText(status)
		}
	default:
		return c.revoke("text_protocol")
	}
	return nil
}
