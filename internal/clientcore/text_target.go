package clientcore

import (
	"time"

	"landremote/internal/inputwire"
)

type textTarget struct {
	request, editor, revision, action uint64
	ref                               [16]byte
	issued, expires                   time.Time
	cancelled                         bool
	pending                           *pendingText
}

func (c *control) frameRef() inputwire.FrameRef {
	return inputwire.FrameRef{FrameSerial: c.current.tag.Serial, SourceRevision: c.id.SourceRevision, DisplayRevision: c.id.DisplayRevision}
}

func (c *control) textEvent(phase string) {
	t := &c.text
	c.notify(ControlEvent{Event: "text_state", Phase: phase, EditorGeneration: t.editor, ActionID: t.action, EditRevision: t.revision})
}

func (s *Session) BindTextTarget(editor, present uint64) error {
	c := s.control
	if c == nil {
		return ErrReadOnly
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	t := &c.text
	if !c.textEnabled || !c.active(now) || present != c.id.PresentID || editor <= c.editorFloor {
		return ErrPresentation
	}
	if t.editor != 0 {
		return ErrBusy
	}
	if err := c.flush(now); err != nil {
		return err
	}
	t.request++
	if t.request == 0 {
		return c.revoke("counter_exhausted")
	}
	c.editorFloor = editor
	t.editor, t.issued = editor, now
	if err := c.guard(inputwire.MobileGuard{Op: inputwire.OpBindTarget, RequestSeq: t.request, InputEpoch: c.current.tag.Epoch, FrameRef: c.frameRef()}); err != nil {
		return err
	}
	c.textEvent("binding")
	return nil
}

func (s *Session) CancelTextTarget(editor uint64) error {
	c := s.control
	if c == nil {
		return ErrReadOnly
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &c.text
	if c.closed || editor == 0 || editor != t.editor {
		return ErrPresentation
	}
	if t.ref == [16]byte{} {
		// If Bind is in flight, consume its reply solely to cancel the returned ref.
		t.cancelled = true
		return nil
	}
	return c.cancelTarget("cancelled")
}

func (c *control) cancelTarget(reason string) error {
	t := &c.text
	t.request++
	if t.request == 0 {
		return c.revoke("counter_exhausted")
	}
	err := c.guard(inputwire.MobileGuard{Op: inputwire.OpCancelTarget, RequestSeq: t.request, InputEpoch: c.current.tag.Epoch, TargetRef: t.ref})
	c.clearText(reason)
	return err
}

func (c *control) clearText(reason string) {
	t := &c.text
	if t.editor == 0 {
		return
	}
	if p := t.pending; p != nil {
		clear(p.raw)
		if p.sent {
			reason = "unknown"
		}
	}
	c.textEvent(reason)
	*t = textTarget{request: t.request}
}

func (c *control) expireText(now time.Time) {
	t := &c.text
	if t.editor == 0 {
		return
	}
	if p := t.pending; p != nil && !now.Before(p.deadline) {
		if p.sent {
			c.clearText("unknown")
			c.revoke("text_unknown")
		} else {
			_ = c.cancelTarget("expired")
		}
		return
	}
	if t.ref == [16]byte{} {
		if now.Sub(t.issued) >= 2*time.Second {
			c.clearText("expired")
			c.revoke("bind_timeout")
		}
	} else if !now.Before(t.expires) {
		_ = c.cancelTarget("expired")
	}
}
