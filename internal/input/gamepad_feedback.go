package input

import "time"

// GamepadFeedback is an optional, non-blocking, latest-value view of the
// virtual target. Serial is local to that target and never goes on the wire.
type GamepadFeedback interface {
	Rumble() (serial uint64, low, high uint8, err error)
}

// GamepadMotor is a bounded return frame. For zero output send FeedbackStop
// on the reliable channel with the same Seq as the all-zero Motor.
type GamepadMotor struct {
	Seq                   uint64
	Low, High, DurationMS uint16
}

type padFeedback struct {
	generation, observed uint64
	enabled              bool
	last                 GamepadMotor
	sent                 time.Time
}

func (s *padSlot) rumble() (serial uint64, low, high uint8, err error) {
	dev, ok := s.device.(GamepadFeedback)
	if !ok {
		return 0, 0, 0, ErrDevice
	}
	err = guardPad(func() error {
		var e error
		serial, low, high, e = dev.Rumble()
		return e
	})
	return
}

// ArmFeedback requires independent local approval, after physical endpoint
// validation. Never replay a vibration observed before this arm.
func (m *GamepadManager) ArmFeedback(l GamepadLease, generation uint64) error {
	if l.Slot >= GamepadSlots || generation == 0 {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matches(l) || !s.neutralSeen || s.feedback.enabled || generation <= s.feedback.generation {
		return ErrPaused
	}
	if !m.live(s) {
		return s.fail(ErrPaused)
	}
	serial, _, _, err := s.rumble()
	if err != nil {
		return ErrDevice
	}
	s.feedback = padFeedback{generation: generation, observed: serial, enabled: true}
	return nil
}

func (m *GamepadManager) DisarmFeedback(l GamepadLease, generation uint64) error {
	if l.Slot >= GamepadSlots || generation == 0 {
		return ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matches(l) || s.feedback.generation != generation {
		return ErrPaused
	}
	s.feedback = padFeedback{generation: generation}
	return nil
}

// PollFeedback runs on the session writer. It never drives physical motors.
// The endpoint must independently enforce identity, deadline and duty limits.
func (m *GamepadManager) PollFeedback(l GamepadLease, generation uint64) (GamepadMotor, bool, error) {
	if l.Slot >= GamepadSlots {
		return GamepadMotor{}, false, ErrEvent
	}
	s := &m.slots[l.Slot]
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &s.feedback
	if !s.matches(l) || !f.enabled || f.generation != generation {
		return GamepadMotor{}, false, ErrPaused
	}
	if !m.live(s) {
		return GamepadMotor{}, false, s.fail(ErrPaused)
	}
	serial, low, high, err := s.rumble()
	if err != nil || serial < f.observed || f.last.Seq == ^uint64(0) {
		f.enabled = false
		return GamepadMotor{}, false, ErrDevice
	}
	now := m.clock.Now()
	if serial == f.observed {
		if f.last.DurationMS == 0 || now.Sub(f.sent) < 40*time.Millisecond {
			return GamepadMotor{}, false, nil
		}
	} else if (low != 0 || high != 0) && f.last.Seq != 0 && now.Sub(f.sent) < 10*time.Millisecond {
		return GamepadMotor{}, false, nil
	}
	if !m.live(s) {
		return GamepadMotor{}, false, s.fail(ErrPaused)
	}
	frame := GamepadMotor{Seq: f.last.Seq + 1, Low: min(uint16(low)*257, 16383), High: min(uint16(high)*257, 16383)}
	if low != 0 || high != 0 {
		frame.DurationMS = 150
	}
	f.observed, f.last, f.sent = serial, frame, now
	return frame, true, nil
}
