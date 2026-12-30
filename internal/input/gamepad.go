package input

import (
	"sync"
	"sync/atomic"
	"time"
)

// GamepadState uses the Xbox 360 button map and signed XInput axes. Only a
// reliable PadEdge may advance ButtonRevision. It is never sent to the driver.
type GamepadState struct {
	Buttons        uint16
	LT, RT         uint8
	LX, LY, RX, RY int16
	ButtonRevision uint32
}

func (s GamepadState) Valid() bool {
	// No reserved/Guide bits or opposing D-pad directions.
	return s.Buttons&0x0c00 == 0 && s.Buttons&3 != 3 && s.Buttons&12 != 12
}

// GamepadDevice owns exactly one virtual target. Close must attempt removal
// even if neutralization fails. Methods are serialized and must never enter
// Host or the session owner. Rumble is optional (see GamepadFeedback).
type GamepadDevice interface {
	Report(GamepadState) error
	Neutralize() error
	Close() error
}

// Native targets perform their last gate check after assembling the report.
// The callback is synchronous and must never be retained by a driver.
type guardedGamepad interface {
	ReportIf(GamepadState, func() bool) error
}

// GamepadLease is issued locally on independent approval. A slot is a logical
// number, never a driver serial or XInput index. Only enable slots 1..3 if the
// peers have explicitly negotiated them. The root gate must be lock-free.
type GamepadLease struct {
	Slot                               uint8
	LeaseID, Generation, ConnectionGen uint64
	Root                               interface{ GamepadAllowed(uint64) bool }
}

const (
	GamepadSlots = 4
	GamepadIdle  = 150 * time.Millisecond
	gamepadGap   = 40 * time.Millisecond
)

type padSample struct {
	seq   uint64
	state GamepadState
	until time.Time
}

type padSlot struct {
	mu                              sync.Mutex
	lease                           GamepadLease
	opening, cancelled, quarantined bool
	device                          GamepadDevice
	neutralSeen                     bool
	state                           GamepadState
	last                            padSample
	latest, future                  padSample
	deadline, gap, wake             time.Time
	timer                           Timer
	feedback                        padFeedback
	claim                           func() bool
	submitUntil                     time.Time
}

// GamepadManager lives for one root. A revoked manager cannot be reused.
// The caller supplies the earlier of the root and confirmed challenge
// deadlines from GameSession.CheckGamepad. Input never extends the root.
type GamepadManager struct {
	clock   Clock
	revoked atomic.Bool
	slots   [GamepadSlots]padSlot
}

func NewGamepadManager(clock Clock) *GamepadManager {
	if clock == nil {
		clock = wallClock{}
	}
	return &GamepadManager{clock: clock}
}

func (s *padSlot) matches(l GamepadLease) bool {
	return l.LeaseID != 0 && s.lease.LeaseID == l.LeaseID && s.lease.Generation == l.Generation &&
		s.lease.ConnectionGen == l.ConnectionGen
}

func (m *GamepadManager) allowed(l GamepadLease, deadline time.Time) bool {
	return m.clock.Now().Before(deadline) && l.Root.GamepadAllowed(l.LeaseID) && !m.revoked.Load()
}

func padExpiry(now, deadline time.Time) time.Time {
	if bound := now.Add(GamepadIdle); bound.Before(deadline) {
		return bound
	}
	return deadline
}

// Attach reserves the generation before calling the target factory. An open
// racing a stop must still tear down its own result, never publish it.
func (m *GamepadManager) Attach(l GamepadLease, deadline time.Time, open func() (GamepadDevice, error)) error {
	if l.Slot >= GamepadSlots || l.LeaseID == 0 || l.Generation == 0 || l.ConnectionGen == 0 || l.Root == nil || open == nil {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	if s.quarantined || s.opening || s.device != nil || l.Generation <= s.lease.Generation || !m.allowed(l, deadline) {
		s.mu.Unlock()
		return ErrPaused
	}
	s.lease, s.opening, s.cancelled = l, true, false
	s.mu.Unlock()

	var dev GamepadDevice
	err := guardPad(func() error {
		var err error
		dev, err = open()
		return err
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opening, s.device = false, dev
	if err != nil || dev == nil {
		s.stop()
		return ErrDevice
	}
	if s.cancelled || !m.allowed(l, deadline) {
		return s.fail(ErrPaused)
	}
	if guardPad(dev.Neutralize) != nil {
		return s.fail(ErrDevice)
	}
	if !m.allowed(l, deadline) {
		return s.fail(ErrPaused)
	}
	s.deadline = padExpiry(m.clock.Now(), deadline)
	s.claim = func() bool {
		return m.clock.Now().Before(s.submitUntil) && m.live(s)
	}
	m.arm(s)
	return nil
}

// Recover only at the device boundary. A faulty device must not skip its own
// Close or prevent teardown of the other slots.
func guardPad(call func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrDevice
		}
	}()
	return call()
}

func (s *padSlot) stop() error {
	s.cancelled = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.neutralSeen, s.latest, s.future, s.last = false, padSample{}, padSample{}, padSample{}
	s.feedback, s.state = padFeedback{}, GamepadState{}
	s.claim = nil
	s.gap = time.Time{}
	if d := s.device; d != nil {
		s.device = nil
		neutral := guardPad(d.Neutralize)
		remove := guardPad(d.Close)
		if neutral != nil || remove != nil {
			s.quarantined = true
		}
	}
	if s.quarantined {
		return ErrDevice
	}
	return nil
}

func (s *padSlot) fail(cause error) error {
	if err := s.stop(); err != nil {
		return err
	}
	return cause
}

func (m *GamepadManager) live(s *padSlot) bool {
	return m.allowed(s.lease, s.deadline) && (s.gap.IsZero() || m.clock.Now().Before(s.gap))
}

// One timer per slot. Do not allocate a timer on every report. Recheck the
// generation and actual deadline when a delayed callback finally runs.
func (m *GamepadManager) arm(s *padSlot) {
	due := s.deadline
	if !s.gap.IsZero() && s.gap.Before(due) {
		due = s.gap
	}
	if s.timer != nil {
		if !due.Before(s.wake) {
			return
		}
		s.timer.Stop()
	}
	gen := s.lease.Generation
	s.wake = due
	s.timer = m.clock.AfterFunc(due.Sub(m.clock.Now()), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.device == nil || s.lease.Generation != gen || !s.wake.Equal(due) {
			return
		}
		s.timer = nil
		if !m.live(s) {
			s.stop()
			return
		}
		m.arm(s)
	})
}

// Report coalesces replaceable PadState samples. A snapshot can never press
// or release a button. Only the next revision can wait for a reliable edge.
func (m *GamepadManager) Report(l GamepadLease, seq uint64, state GamepadState, deadline time.Time) error {
	if l.Slot >= GamepadSlots {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.device == nil || !s.matches(l) {
		return ErrPaused
	}
	if !m.live(s) || !m.clock.Now().Before(deadline) {
		return s.fail(ErrPaused)
	}
	if seq == 0 || !state.Valid() || (!s.neutralSeen && state != (GamepadState{})) {
		return s.fail(ErrEvent)
	}
	for _, known := range [...]padSample{s.last, s.latest, s.future} {
		if seq == known.seq {
			if state != known.state {
				return s.fail(ErrEvent)
			}
			return nil
		}
	}
	rev := s.state.ButtonRevision
	if seq < s.last.seq || seq < s.latest.seq || seq < s.future.seq || state.ButtonRevision < rev {
		return nil
	}
	now := m.clock.Now()
	p := padSample{seq, state, padExpiry(now, deadline)}
	switch {
	case state.ButtonRevision == rev:
		if state.Buttons != s.state.Buttons || s.future.seq != 0 {
			return s.fail(ErrEvent)
		}
		s.latest = p
	case state.ButtonRevision == rev+1:
		if s.future.seq == 0 {
			s.gap = now.Add(gamepadGap)
			m.arm(s)
		} else if state.Buttons != s.future.state.Buttons {
			return s.fail(ErrEvent)
		}
		s.future = p
	}
	return nil
}

func (m *GamepadManager) submit(s *padSlot, p padSample) error {
	if !m.live(s) || !m.clock.Now().Before(p.until) {
		return s.fail(ErrPaused)
	}
	s.submitUntil = p.until
	err := guardPad(func() error {
		if native, ok := s.device.(guardedGamepad); ok {
			return native.ReportIf(p.state, s.claim)
		}
		return s.device.Report(p.state)
	})
	if err == ErrPaused {
		return s.fail(ErrPaused)
	}
	if err != nil {
		return s.fail(ErrDevice)
	}
	if !m.live(s) || !m.clock.Now().Before(p.until) {
		return s.fail(ErrPaused)
	}
	s.neutralSeen, s.state, s.deadline = true, p.state, p.until
	m.arm(s)
	return nil
}

// Tick commits at most one replaceable report. Run on the device owner at
// the negotiated rate. No delayed batch can outlive its original proof.
func (m *GamepadManager) Tick(slot uint8) error {
	if slot >= GamepadSlots {
		return ErrEvent
	}
	s := &m.slots[slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.device == nil {
		return ErrPaused
	}
	if !m.live(s) {
		return s.fail(ErrPaused)
	}
	if s.latest.seq == 0 {
		return nil
	}
	p := s.latest
	s.latest = padSample{}
	if err := m.submit(s, p); err != nil {
		return err
	}
	s.last = p
	return nil
}

// Edge commits buttons and their simultaneous axes as one report. A future
// snapshot can run only on a later Tick, after its buttons are confirmed.
func (m *GamepadManager) Edge(l GamepadLease, state GamepadState, deadline time.Time) error {
	if l.Slot >= GamepadSlots {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.device == nil || !s.matches(l) {
		return ErrPaused
	}
	prev := s.state
	if !s.neutralSeen || !state.Valid() || state.Buttons == prev.Buttons ||
		prev.ButtonRevision == ^uint32(0) || state.ButtonRevision != prev.ButtonRevision+1 ||
		(s.future.seq != 0 && state.Buttons != s.future.state.Buttons) {
		return s.fail(ErrEvent)
	}
	p := padSample{state: state, until: padExpiry(m.clock.Now(), deadline)}
	if err := m.submit(s, p); err != nil {
		return err
	}
	s.latest, s.future, s.gap = s.future, padSample{}, time.Time{}
	return nil
}

func (m *GamepadManager) Detach(l GamepadLease) error {
	if l.Slot >= GamepadSlots {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matches(l) {
		return ErrPaused
	}
	return s.stop()
}

// Revoke seals all slots before waiting for any in-flight device call.
func (m *GamepadManager) Revoke() error {
	m.revoked.Store(true)
	var err error
	for i := range m.slots {
		s := &m.slots[i]
		s.mu.Lock()
		if s.stop() != nil {
			err = ErrDevice
		}
		s.mu.Unlock()
	}
	return err
}

func (m *GamepadManager) Close() error { return m.Revoke() }
