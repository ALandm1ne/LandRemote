package clientcore

import (
	"sync"
	"time"

	"landremote/internal/inputwire"
)

type ForegroundResponse struct {
	ChallengeID, PresentID, AUSeq, VisibilityEpoch, WindowGeneration, FocusGeneration uint64
}

func (c *control) issue(m inputwire.MobileGuard, now time.Time) error {
	if m.RequestSeq <= c.lastChallenge || m.SourceRevision != c.id.SourceRevision || m.DisplayRevision != c.id.DisplayRevision || m.FrameSerial > c.current.tag.Serial {
		return c.revoke("invalid_challenge")
	}
	c.lastChallenge = m.RequestSeq
	c.challenge = pendingChallenge{message: m, at: now}
	c.notify(ControlEvent{Event: "foreground_challenge", ChallengeID: m.RequestSeq, PresentID: c.id.PresentID, AUSeq: c.id.AUSeq})
	return nil
}

// SubmitForeground uses only the retained receipt for the most recently
// ordered Presented. Host RequestSeq is single-use and scoped to the SID.
func (s *Session) SubmitForeground(r ForegroundResponse) error {
	c := s.control
	if c == nil {
		return ErrReadOnly
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	p, id := c.challenge, c.id
	if c.closed || c.expired(now) || r.ChallengeID == 0 || r.ChallengeID != p.message.RequestSeq ||
		now.Before(p.at) || now.Sub(p.at) >= 100*time.Millisecond || c.current.tag.Serial <= c.verifiedSerial ||
		r.PresentID != id.PresentID || r.AUSeq != id.AUSeq || r.WindowGeneration != id.WindowGeneration ||
		r.FocusGeneration != id.FocusGeneration || r.VisibilityEpoch != id.VisibilityEpoch {
		return ErrPresentation
	}
	m, err := s.presentation.Reply(p.message, UIObservation{PresentID: id.PresentID, SourceRevision: id.SourceRevision, DisplayRevision: id.DisplayRevision,
		VisibilityEpoch: id.VisibilityEpoch, WindowGeneration: id.WindowGeneration, FocusGeneration: id.FocusGeneration, CheckedAt: now}, now)
	if err != nil {
		return err
	}
	c.challenge = pendingChallenge{}
	if err = c.guard(m); err != nil {
		return err
	}
	c.verifiedSerial = m.FrameSerial
	c.foregroundUntil = p.at.Add(2 * time.Second)
	c.notify(ControlEvent{Event: "foreground_verified", ChallengeID: r.ChallengeID, PresentID: id.PresentID, AUSeq: id.AUSeq})
	c.updatePhase(now)
	return nil
}

// UIObservation is sampled on the UI thread after the visible swap.
type UIObservation struct {
	PresentID, SourceRevision, DisplayRevision         uint64
	VisibilityEpoch, WindowGeneration, FocusGeneration uint64
	CheckedAt                                          time.Time
}

type pendingChallenge struct {
	message inputwire.MobileGuard
	at      time.Time
}

// ForegroundTracker is scoped to a single input generation.
type ForegroundTracker struct {
	mu                   sync.Mutex
	epoch, seq, accepted uint64
	last                 time.Time
	pending              [8]pendingChallenge
	previous             inputwire.MobileGuard
}

func NewForegroundTracker(epoch uint64) *ForegroundTracker { return &ForegroundTracker{epoch: epoch} }

func (f *ForegroundTracker) Issue(frame inputwire.FrameRef, now time.Time) (inputwire.MobileGuard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var zero inputwire.MobileGuard
	if f.seq != 0 && now.Sub(f.last) < 500*time.Millisecond {
		return zero, ErrPresentation
	}
	seq, err := nextCounter(f.seq)
	if err != nil {
		return zero, err
	}
	m := inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, InputEpoch: f.epoch, RequestSeq: seq, FrameRef: frame}
	if _, err = inputwire.EncodeMobileGuard(m, inputwire.HostToController); err != nil {
		return zero, err
	}
	for i, slot := range f.pending {
		if slot.message.RequestSeq == 0 || now.Sub(slot.at) >= 2*time.Second {
			f.seq, f.last = seq, now
			f.pending[i] = pendingChallenge{message: m, at: now}
			return m, nil
		}
	}
	return zero, ErrPresentation
}

// Reply never trusts a serial supplied by the UI. It comes from Go's
// retained SEI for the currently shown AU.
func (p *Presentation) Reply(m inputwire.MobileGuard, ui UIObservation, now time.Time) (inputwire.MobileGuard, error) {
	var zero inputwire.MobileGuard
	if m.Op != inputwire.OpForegroundChallenge {
		return zero, ErrPresentation
	}
	if _, err := inputwire.EncodeMobileGuard(m, inputwire.HostToController); err != nil {
		return zero, err
	}
	s, err := p.Current(now)
	if err != nil || s.tag.Epoch != m.InputEpoch || s.tag.Serial < m.FrameSerial || s.tag.Proof == [16]byte{} ||
		ui.PresentID != s.PresentID || ui.SourceRevision != m.SourceRevision || ui.DisplayRevision != m.DisplayRevision ||
		ui.CheckedAt.Before(s.received) || now.Before(ui.CheckedAt) || now.Sub(ui.CheckedAt) >= 100*time.Millisecond {
		return zero, ErrPresentation
	}
	m.Op = inputwire.OpForegroundReply
	m.FrameSerial = s.tag.Serial
	m.PresentID = s.PresentID
	m.VisibilityEpoch, m.WindowGeneration, m.FocusGeneration = ui.VisibilityEpoch, ui.WindowGeneration, ui.FocusGeneration
	if _, err := inputwire.EncodeMobileGuard(m, inputwire.ControllerToHost); err != nil {
		return zero, err
	}
	return m, nil
}

// Accept consumes the request once. presentedSerial must already have
// been verified via the ordered Presented record on this same generation.
func (f *ForegroundTracker) Accept(reply inputwire.MobileGuard, presentedSerial uint64, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reply.Op != inputwire.OpForegroundReply || reply.InputEpoch != f.epoch || reply.RequestSeq <= f.accepted {
		return ErrPresentation
	}
	if _, err := inputwire.EncodeMobileGuard(reply, inputwire.ControllerToHost); err != nil {
		return err
	}
	for i, slot := range f.pending {
		m := slot.message
		if m.RequestSeq != reply.RequestSeq {
			continue
		}
		f.pending[i] = pendingChallenge{}
		prev := f.previous
		if now.Before(slot.at) || now.Sub(slot.at) >= 2*time.Second || reply.SourceRevision != m.SourceRevision ||
			reply.DisplayRevision != m.DisplayRevision || reply.FrameSerial < m.FrameSerial || reply.FrameSerial != presentedSerial ||
			reply.FrameSerial <= prev.FrameSerial || reply.PresentID <= prev.PresentID ||
			prev.RequestSeq != 0 && (prev.FocusGeneration != reply.FocusGeneration || prev.VisibilityEpoch != reply.VisibilityEpoch ||
				prev.WindowGeneration != reply.WindowGeneration || prev.SourceRevision != reply.SourceRevision || prev.DisplayRevision != reply.DisplayRevision) {
			return ErrPresentation
		}
		f.previous, f.accepted = reply, reply.RequestSeq
		return nil
	}
	return ErrPresentation
}
