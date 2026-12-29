package clientcore

import (
	"context"
	"errors"
	"sync"
	"time"

	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

// ControlEvent is a positive list. Wire guards, tags and editable text
// never cross this boundary.
type ControlEvent struct {
	Event, Phase, Reason                     string
	Epoch, ChallengeID, PresentID, AUSeq     uint64
	EditorGeneration, EditRevision, ActionID uint64
	ConfigID                                 uint32
	Geometry                                 media.SourceGeometry
	Provisional, Text                        bool
}

func (s *Session) emit(e ControlEvent) {
	e.Epoch = s.epoch
	if s.req.OnControl != nil {
		s.req.OnControl(e)
	}
}

// One immutable owner per SID. The input lock serializes final liveness
// checks and nonblocking SCTP writes. Native callbacks run on the video
// worker outside this lock and may synchronously call back into Go.
type control struct {
	mu                                  sync.Mutex
	session                             *Session
	peer                                InputPeer
	display                             *displayTransition
	events                              chan ControlEvent
	wake                                chan struct{}
	phase, reason                       string
	closed, focused, textEnabled, video bool
	source                              media.SourceGeometry
	lease                               sourceLease
	current                             Shown
	id                                  viewerwire.PresentationID
	presentFloor, editorFloor           uint64
	challenge                           pendingChallenge
	lastChallenge, verifiedSerial       uint64
	foregroundUntil, heartbeat          time.Time
	queue                               []queuedInput
	edges                               int
	held, planned                       map[edge]bool
	text                                textTarget
}

func newControl(s *Session, present, editor uint64) *control {
	return &control{session: s, presentFloor: present, editorFloor: editor, events: make(chan ControlEvent, 64), wake: make(chan struct{}, 1),
		held: make(map[edge]bool), planned: make(map[edge]bool)}
}

func (c *control) now() time.Time { return c.session.runtime.ports.Clock.Now() }
func (c *control) notify(e ControlEvent) {
	select {
	case c.events <- e:
	default:
		c.reason = "event_overflow"
		c.closed = true
	}
}
func (c *control) setPhase(p string) {
	if c.phase != p {
		c.phase = p
		c.notify(ControlEvent{Event: "control_state", Phase: p, Text: c.textEnabled})
	}
}

func (c *control) bind(p InputPeer, text bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.peer != nil || !p.InputBound() {
		return ErrRetired
	}
	c.peer, c.textEnabled = p, text
	c.setPhase("waiting_focus")
	c.setPhase("waiting_visible_frame")
	return nil
}

func (c *control) geometry(au media.AccessUnit, cfg VideoConfig) (media.SourceGeometry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return media.SourceGeometry{}, ErrRetired
	}
	if d := c.display; d != nil {
		if d.switching || cfg.ConfigID <= d.configFloor || d.awaitingIDR && (!au.Keyframe || c.focused && !au.Tagged) {
			return media.SourceGeometry{}, errDisplayFrame
		}
		if g := au.SourceGeometry; g != nil && d.source != 0 &&
			(g.SourceRevision != d.source || g.DisplayRevision != d.display || au.Tag.Epoch <= d.inputFloor) {
			return media.SourceGeometry{}, errDisplayFrame
		}
		d.awaitingIDR = false
	}
	c.video = true
	if au.SourceGeometry == nil {
		// B1 attaches geometry only to tagged AUs. The local revision here
		// identifies a bootstrap receipt and is never a mappable source.
		if au.Tagged || c.current.tag.Epoch != 0 {
			return media.SourceGeometry{}, ErrPresentation
		}
		return media.SourceGeometry{SourceRevision: au.ID.Epoch, DisplayRevision: au.ID.Epoch, EncodedW: cfg.VisibleW, EncodedH: cfg.VisibleH}, nil
	}
	g := *au.SourceGeometry
	if !g.Valid() || g.EncodedW != cfg.VisibleW || g.EncodedH != cfg.VisibleH || c.source.Valid() && c.source != g ||
		c.lease.accepted != 0 && !c.lease.live(g, c.now()) {
		return g, c.revoke("source_changed")
	}
	c.source = g
	return g, nil
}

func (c *control) send(b []byte) error {
	if c.closed || c.peer == nil || c.session.ctx.Err() != nil || c.peer.SendInput(b) != nil {
		return c.revoke("input_path")
	}
	return nil
}
func (c *control) guard(g inputwire.MobileGuard) error {
	b, err := inputwire.EncodeMobileGuard(g, inputwire.ControllerToHost)
	if err != nil {
		return err
	}
	return c.send(b)
}

func (c *control) present(r viewerwire.Present3) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if d := c.display; d != nil && (d.switching || d.awaitingIDR || r.ConfigID <= d.configFloor) {
		return errDisplayFrame
	}
	if c.closed || c.expired(now) {
		return c.revoke("expired")
	}
	prev := c.id
	if r.PresentID <= c.presentFloor || prev.Valid() && (prev.WindowGeneration != r.WindowGeneration || prev.VisibilityEpoch != r.VisibilityEpoch || prev.FocusGeneration != r.FocusGeneration) {
		return c.revoke("presentation_changed")
	}
	shown, err := c.session.presentation.present3(r, now)
	if err != nil {
		return c.revoke("invalid_present")
	}
	c.presentFloor, c.id = r.PresentID, r.PresentationID
	if !c.focused {
		if r.Tagged {
			return c.revoke("missing_bootstrap")
		}
		if err = c.send(inputwire.EncodeView(input.ViewState{Focused: true})); err != nil {
			return err
		}
		c.focused = true
		c.setPhase("waiting_tagged_frame")
	}
	if !r.Tagged {
		if c.current.tag.Epoch != 0 {
			return c.revoke("proof_lost")
		}
		return nil
	}
	tag := shown.tag
	if shown.geometry != c.source || c.current.tag.Epoch != 0 && tag.Epoch != c.current.tag.Epoch {
		return c.revoke("source_changed")
	}
	if err = c.send(inputwire.EncodePresented(input.Frame{Epoch: tag.Epoch, Serial: tag.Serial, Proof: tag.Proof})); err != nil {
		return err
	}
	if c.current.tag.Epoch == 0 {
		c.heartbeat = now
	}
	c.current = shown
	c.updatePhase(now)
	return nil
}

func (c *control) expired(now time.Time) bool {
	return c.lease.expired(now) || !c.foregroundUntil.IsZero() && !now.Before(c.foregroundUntil) ||
		c.current.tag.Epoch != 0 && (now.Before(c.current.received) || now.Sub(c.current.received) >= revokeAfter)
}

func (c *control) active(now time.Time) bool {
	return !c.closed && c.peer != nil && c.peer.InputBound() && c.current.Fresh(now) && now.Before(c.foregroundUntil) && c.lease.live(c.current.geometry, now)
}
func (c *control) updatePhase(now time.Time) {
	switch {
	case c.active(now):
		c.setPhase("active")
	case c.current.tag.Epoch == 0:
		return
	case !c.current.Fresh(now):
		c.setPhase("waiting_tagged_frame")
	default:
		c.setPhase("waiting_foreground")
	}
}

func (c *control) run(ctx context.Context) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	guards, leases := c.peer.Guards(), c.peer.Leases()
	for {
		var m inputwire.MobileGuard
		var l media.SourceLease
		ok := true
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.wake:
		case m, ok = <-guards:
		case l, ok = <-leases:
		}
		c.mu.Lock()
		now := c.now()
		err := c.step(now, m, l, ok)
		var probe media.SourceLease
		if err == nil && !c.closed && c.video && (c.lease.seq == 0 || now.Sub(c.lease.last) >= 500*time.Millisecond) {
			probe, err = c.lease.probe(now)
		}
		c.mu.Unlock()
		if err == nil && probe.ProbeSeq != 0 && ctx.Err() == nil {
			err = c.peer.Probe(probe)
		}
		if err != nil {
			c.session.finish(err)
			return
		}
	}
}

func (c *control) step(now time.Time, m inputwire.MobileGuard, l media.SourceLease, ok bool) error {
	if c.closed {
		return ErrRetired
	}
	if !ok || !c.peer.InputBound() {
		return c.revoke("input_path")
	}
	if d := c.display; d != nil {
		if l.MediaEpoch == wireEpoch && l.State == media.LeaseRevoked {
			return c.revoke("source_revoked")
		}
		if d.switching || d.awaitingIDR {
			return nil
		}
		if l.ProbeSeq != 0 && l.ProbeSeq <= d.probeFloor {
			l = media.SourceLease{}
		}
		if m.InputEpoch != 0 && m.InputEpoch <= d.inputFloor {
			m = inputwire.MobileGuard{}
		}
	}
	if c.expired(now) {
		if c.lease.expired(now) {
			c.notify(ControlEvent{Event: "source_state", Phase: "expired", Geometry: c.source})
		}
		return c.revoke("expired")
	}
	if l.State != 0 {
		accepted := c.lease.accept(l, now)
		if c.lease.revoked || accepted && c.source.Valid() && !c.lease.live(c.source, now) {
			c.notify(ControlEvent{Event: "source_state", Phase: "revoked", Geometry: c.source})
			return c.revoke("source_revoked")
		}
		if accepted {
			c.notify(ControlEvent{Event: "source_state", Phase: "running", Geometry: media.SourceGeometry{SourceRevision: l.SourceRevision, DisplayRevision: l.DisplayRevision}})
		}
	}

	if m.Op != 0 {
		if m.InputEpoch != c.current.tag.Epoch || m.InputEpoch == 0 {
			return c.revoke("input_epoch")
		}
		if m.Op == inputwire.OpForegroundChallenge {
			if err := c.issue(m, now); err != nil {
				return err
			}
		} else if err := c.textReply(m, now); err != nil {
			return err
		}
	}
	if epoch := c.current.tag.Epoch; epoch != 0 && now.Sub(c.heartbeat) >= input.HeartbeatInterval {
		if err := c.send(inputwire.EncodeHeartbeat(epoch)); err != nil {
			return err
		}
		c.heartbeat = now
	}
	c.updatePhase(now)
	c.expireText(now)
	if c.closed {
		return ErrRetired
	}
	return c.flush(c.now())
}

func (c *control) revoke(reason string) error {
	if !c.closed && c.reason == "" {
		c.reason = reason
	}
	c.closed = true
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return ErrRetired
}

func (c *control) fence() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase == "revoked" {
		return
	}
	c.closed = true
	c.phase = "revoked"
	c.queue = nil
	c.edges = 0
	c.challenge = pendingChallenge{}
	c.foregroundUntil = time.Time{}
	if c.peer != nil && c.focused {
		epoch := c.current.tag.Epoch
		for k := range c.held {
			_ = c.peer.SendInput(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: epoch, Event: input.Event{Kind: k.kind, Code: k.code}}))
		}
		if epoch != 0 {
			if c.text.ref != [16]byte{} && c.text.request != ^uint64(0) {
				b, err := inputwire.EncodeMobileGuard(inputwire.MobileGuard{Op: inputwire.OpCancelTarget, InputEpoch: epoch, RequestSeq: c.text.request + 1, TargetRef: c.text.ref}, inputwire.ControllerToHost)
				if err == nil {
					_ = c.peer.SendInput(b)
				}
			}
			_ = c.peer.SendInput(inputwire.EncodeNotPresented(epoch))
		}
		_ = c.peer.SendInput(inputwire.EncodeView(input.ViewState{}))
	}
	clear(c.held)
	clear(c.planned)
	c.clearText("cancelled")
	c.current = Shown{}
}

func (c *control) publishTerminal(err error) {
	// The worker has stopped. Discard stale challenges, preserve text outcomes.
	for len(c.events) > 0 {
		e := <-c.events
		if e.Event == "text_state" || e.Event == "source_state" && e.Phase == "revoked" {
			c.session.emit(e)
		}
	}
	c.mu.Lock()
	reason := c.reason
	c.mu.Unlock()
	if errors.Is(err, rendezvous.ErrMobileScope) {
		reason = "unsupported_control"
	}
	if errors.Is(err, ErrDowngrade) {
		reason = "capability_downgrade"
	}
	if reason == "" && err != nil {
		reason = "session_ended"
	}
	c.session.emit(ControlEvent{Event: "control_state", Phase: "revoked", Reason: reason})
}
