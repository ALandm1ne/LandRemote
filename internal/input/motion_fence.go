package input

import "time"

type mouseSample struct {
	report          MouseReport
	ref             GameRef
	received, until time.Time
}

type mouseState struct {
	segment              uint32
	committed            MouseReport
	fractionX, fractionY int64
	travelX, travelY     int64
	latest, future       mouseSample
	// The reliable reader supplies already ordered, deduplicated fences.
	// At 116 bytes each this also fits the 16 KiB wire queue limit.
	fences      [64]mouseSample
	head, count int
	fenceDue    time.Time
}

func (m *mouseState) deadline(d time.Time) time.Time {
	if m.count != 0 {
		f := &m.fences[m.head]
		d = earlier(d, earlier(f.received.Add(40*time.Millisecond), f.until))
	} else if m.latest.report.FastSeq != 0 {
		d = earlier(d, m.fenceDue)
	}
	return d
}

func sameXY(a, b GameMotion) bool {
	return a.CumX == b.CumX && a.CumY == b.CumY
}

func (s *GameSession) fail(err error) error {
	s.host.barrier()
	return err
}

// QueueMouse is for an authenticated, decoded Motion or a sequential
// MotionFence. Only Tick can issue device input. Stale roots never disturb
// the current held ledger, even if the stale report purports to be an Up.
func (s *GameSession) QueueMouse(ref GameRef, r MouseReport) error {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if !s.matches(ref) || !s.live(now) || s.options.MouseHz == 0 {
		return ErrPaused
	}
	if !r.Valid() {
		return s.fail(ErrEvent)
	}
	_, until, ok := s.evidence(ref.Q, ref.Proof, now, false)
	if !ok {
		if r.NextSegment != 0 {
			return s.fail(ErrFrame)
		}
		return ErrFrame
	}
	p := mouseSample{r, ref, now, earlier(until, s.deadline)}
	m := &s.mouse
	seg := r.Motion.Segment
	if r.NextSegment != 0 {
		if m.count == len(m.fences) || uint64(seg) != uint64(m.segment)+uint64(m.count) {
			return s.fail(ErrEvent)
		}
		m.fences[(m.head+m.count)%len(m.fences)] = p
		m.count++
		s.arm(now)
		return nil
	}

	if seg < m.segment || seg-m.segment > 1 {
		return nil
	}
	if seg == m.segment && r.FastSeq == m.committed.FastSeq && !sameXY(r.Motion, m.committed.Motion) {
		return s.fail(ErrEvent)
	}
	latest := &m.latest
	if seg != m.segment {
		latest = &m.future
	}
	if r.FastSeq == latest.report.FastSeq && !sameXY(r.Motion, latest.report.Motion) {
		return s.fail(ErrEvent)
	}
	if r.FastSeq <= latest.report.FastSeq {
		return nil
	}
	if seg-m.segment < uint32(m.count) {
		// The reliable terminal already queued takes precedence. Detect
		// contradictory late reports even while the OS call is in flight.
		f := m.fences[(m.head+int(seg-m.segment))%len(m.fences)].report
		if !covers(f, r) {
			return s.fail(ErrEvent)
		}
		return nil
	}
	if latest == &m.future {
		p.until = earlier(p.until, now.Add(40*time.Millisecond))
		if latest.report.FastSeq != 0 {
			p.until = earlier(p.until, latest.until)
			p.received = latest.received
		}
	} else if latest.report.FastSeq == 0 {
		m.fenceDue = now.Add(60 * time.Millisecond)
	}
	*latest = p
	s.arm(now)
	return nil
}

func covers(f, observed MouseReport) bool {
	return f.FastSeq > observed.FastSeq ||
		f.FastSeq == observed.FastSeq && sameXY(f.Motion, observed.Motion)
}

// Subtraction modulo 2^32 is defined for uint32. Narrowing interprets the
// result as signed. The ambiguous half range and all oversized deltas fail
// before negation or scaling. Products and remainders fit comfortably in i64.
func scaledAxis(cum, previous uint32, travel, remainder int64, gain uint32, invert bool) (int32, int64, int64, bool) {
	delta := int32(cum - previous)
	travel += distance(delta)
	if !countOK(delta) || travel > 32767 {
		return 0, 0, 0, false
	}
	n := int64(delta) * int64(gain)
	if invert {
		n = -n
	}
	n += remainder
	return int32(n / 65536), n % 65536, travel, true
}

func (m *mouseState) commit(p mouseSample, now time.Time) {
	if p.report.NextSegment == 0 {
		m.committed = p.report
		return
	}
	m.fences[m.head] = mouseSample{}
	m.head, m.count = (m.head+1)%len(m.fences), m.count-1
	m.segment, m.committed = p.report.NextSegment, MouseReport{}
	m.travelX, m.travelY = 0, 0
	m.latest, m.future = m.future, mouseSample{}
	if !now.Before(m.latest.until) {
		m.latest = mouseSample{}
	} else {
		m.fenceDue = m.latest.received.Add(60 * time.Millisecond)
	}
}

// Tick submits at most one atomic batch. The session writer must drain
// pending reliable fences before processing a later reliable action. F only
// occupies one current and one future slot, independent of callback rate.
func (s *GameSession) Tick() error {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if !s.live(now) || s.confirmed == 0 || h.gameBusy || s.options.MouseHz == 0 {
		return ErrPaused
	}
	m := &s.mouse
	p := m.latest
	if m.count != 0 {
		p = m.fences[m.head]
		if !covers(p.report, m.latest.report) {
			return s.fail(ErrEvent)
		}
	} else if p.report.FastSeq <= m.committed.FastSeq {
		return nil
	}
	_, until, ok := s.evidence(p.ref.Q, p.ref.Proof, now, false)
	until = earlier(earlier(p.until, until), s.ends())
	if !ok || !now.Before(until) {
		if p.report.NextSegment == 0 {
			return nil // wait for the reliable tail
		}
		return s.fail(ErrFrame)
	}
	edge := p.report.Edge
	held := control{edge.Kind, edge.Code}
	digital := edge.Kind == Key || edge.Kind == Button
	if digital && h.held[held] == edge.Down {
		return s.fail(ErrEvent)
	}

	gain := s.options.Gain
	a, b := p.report.Motion, m.committed.Motion
	x, fx, tx, xOK := scaledAxis(a.CumX, b.CumX, m.travelX, m.fractionX, gain.X, false)
	y, fy, ty, yOK := scaledAxis(a.CumY, b.CumY, m.travelY, m.fractionY, gain.Y, gain.InvertY)
	if !xOK || !yOK || !h.motionBudget.take(now, 1_000_000, 32767, tx-m.travelX+ty-m.travelY) {
		return s.fail(ErrEvent)
	}
	if x != 0 || y != 0 || edge != (Event{}) {
		move := Event{}
		if x != 0 || y != 0 {
			move = Event{Kind: Relative, X: x, Y: y}
		}
		if err := s.submit(move, edge, until); err != nil {
			return err
		}
	}
	if digital {
		if edge.Down {
			h.held[held] = true
		} else {
			delete(h.held, held)
		}
	}
	m.travelX, m.travelY, m.fractionX, m.fractionY = tx, ty, fx, fy
	now = h.clock.Now()
	m.commit(p, now)
	s.arm(now)
	return nil
}

// submit drops Host.mu during platform checks and the native call. Close
// and all ordinary barriers can therefore seal the final CAS immediately.
// A call that won the CAS before revocation owns the old ledger until return.
func (s *GameSession) submit(move, edge Event, until time.Time) error {
	h := s.host
	dev := h.device.(GameDevice)
	s.submitUntil, s.claimed = until, false
	h.gameBusy = true
	h.mu.Unlock()
	err := callGameDevice(dev, move, edge, s.claim)
	h.mu.Lock()
	if s.claimed {
		s.gate.Finish()
	}
	if err != nil || !s.claimed || h.game != s || !h.clock.Now().Before(until) {
		if h.game == s {
			h.seen.DeviceFailed, h.granted = true, false
			h.barrier()
		}
		dev.ReleaseAll()
		h.gameBusy = false
		return ErrDevice
	}
	h.gameBusy = false
	return nil
}

func callGameDevice(d GameDevice, move, edge Event, claim func() bool) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrDevice
		}
	}()
	return d.ApplyGameBatch(move, edge, claim)
}
