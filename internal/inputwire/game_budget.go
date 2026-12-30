package inputwire

import (
	"time"

	"landremote/internal/input"
)

// ReceiveGame combines the ordered reader and fast channel for one epoch and
// direction. Its caller serializes the two authenticated routes, supplying
// actual label, local arrival time and negotiated rates. Do not reset the
// receiver on mode changes. An error requires closing the game lease. A
// returned stop must still be applied to its matching object on error.
func (r *GameReceiver) ReceiveGame(now time.Time, epoch uint64, label string, isString bool, b []byte, mouseHz, padHz uint16) (GameRecord, bool, error) {
	if r.epoch == 0 || r.route.Label != Label {
		return GameRecord{}, false, ErrRoute
	}
	if epoch != r.epoch {
		return GameRecord{}, false, nil
	}
	if r.failed {
		return GameRecord{}, false, ErrWire
	}
	route := r.route
	route.Label = label
	if label != Label && label != GameLabel {
		return GameRecord{}, false, ErrRoute
	}
	bad := func() (GameRecord, bool, error) {
		if label == Label || r.budget.Reject(now) != nil {
			r.failed = true
			return GameRecord{}, false, ErrWire
		}
		return GameRecord{}, false, nil
	}
	if isString || len(b) < gameHeader || b[1] != gameVersion {
		return bad()
	}
	op := GameOp(b[0])<<8 | GameOp(b[2])
	n, err := route.size(op)
	if err != nil || n != len(b) {
		return bad()
	}
	kind, hz := input.GameReliable, uint16(0)
	switch op {
	case GameMotion:
		kind, hz = input.GameMouse, mouseHz
	case GamePadState:
		kind, hz = input.GamePad, padHz
	case GameMotor:
		kind = input.GameFeedback
	}
	ok, err := r.budget.Admit(now, kind, n, hz)
	if err != nil {
		r.failed = true
		return GameRecord{}, false, err
	}
	if !ok {
		return GameRecord{}, false, nil
	}
	if label == Label {
		return r.Receive(epoch, false, b)
	}
	m, err := DecodeGame(route, false, b)
	if err != nil {
		return bad()
	}
	return m, true, nil
}

// QueueMouse keeps a fence's reliable sequence distinct from the terminal
// fast sequence. Call only after verifying route and reliable order.
func (m GameRecord) QueueMouse(s *input.GameSession) error {
	if s == nil || m.Slot != GameRootSlot || m.Op != GameMotion && m.Op != GameMotionFence ||
		(m.Op == GameMotionFence) != (m.NextSegment != 0) {
		return ErrRoute
	}
	seq := m.Seq
	if m.Op == GameMotionFence {
		seq = m.TerminalFastSeq
	}
	return s.QueueMouse(input.GameRef{LeaseID: m.LeaseID, Generation: m.Generation, Q: m.Q, Proof: m.Proof},
		input.MouseReport{Motion: m.Motion, FastSeq: seq, Edge: m.Edge, NextSegment: m.NextSegment})
}
