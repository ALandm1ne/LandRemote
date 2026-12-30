package input

import (
	"time"

	"landremote/internal/hid"
)

// GameProof refers to an actual displayed AU. The tag epoch belongs to the
// prepared root and cannot be supplied by an individual input message.
type GameProof struct {
	PresentID, AUSeq, TagSerial uint64
	TagProof                    [16]byte
}

type GameGain struct {
	X, Y    uint32 // unsigned Q16.16
	InvertY bool
}

func (g GameGain) Valid() bool {
	return g.X >= 16384 && g.X <= 262144 && g.Y >= 16384 && g.Y <= 262144
}

// GameMotion is cumulative within a segment. SampleTimeUs is diagnostic
// only. A lost or reordered fast report cannot cause a delta to be replayed.
type GameMotion struct {
	Segment, CumX, CumY, SampleTimeUs uint32
}

func (m GameMotion) Valid() bool {
	return m.Segment != 0 && countOK(int32(m.CumX)) && countOK(int32(m.CumY))
}

func countOK(d int32) bool { return d >= -32767 && d <= 32767 }

// ValidGameEdge accepts an empty checkpoint, a mapped keyboard-page usage,
// a position-free button or a bounded wheel. Consumer aliases are excluded.
func ValidGameEdge(e Event) bool {
	switch e.Kind {
	case Key:
		return hid.KeyboardUsage(e.Code) && e.X == 0 && e.Y == 0
	case Button:
		return e.Code >= 1 && e.Code <= 5 && e.X == 0 && e.Y == 0
	case Wheel:
		return !e.Down && e.Code == 0 && e.X >= -1200 && e.X <= 1200 && e.Y >= -1200 && e.Y <= 1200 && (e.X != 0 || e.Y != 0)
	default:
		return e == (Event{})
	}
}

// MouseReport with NextSegment == 0 represents F.Motion. A nonzero
// NextSegment represents R.MotionFence and FastSeq is its terminalFastSeq.
type MouseReport struct {
	Motion      GameMotion
	FastSeq     uint64
	Edge        Event
	NextSegment uint32
}

func (r MouseReport) Valid() bool {
	if !r.Motion.Valid() || r.FastSeq > 512 {
		return false
	}
	if r.NextSegment == 0 {
		return r.FastSeq > 0 && r.Edge == (Event{})
	}
	return r.NextSegment == r.Motion.Segment+1 && ValidGameEdge(r.Edge) &&
		(r.FastSeq > 0 || r.Motion.CumX == 0 && r.Motion.CumY == 0)
}

func distance(d int32) int64 {
	if d < 0 {
		return -int64(d)
	}
	return int64(d)
}

// MotionSource is owned by the viewer's serial input writer. The writer
// binds each report to its original presentation before enqueueing. Discard
// the source on escape, write failure or any error. Never flush on teardown.
type MotionSource struct {
	pending               MouseReport
	travelX, travelY      int64
	period                time.Duration
	first, last, nextSend time.Time
	dirty                 bool
}

func NewMotionSource(hz uint16) (*MotionSource, error) {
	if hz != 500 && hz != 1000 {
		return nil, ErrEvent
	}
	s := &MotionSource{period: time.Second / time.Duration(hz)}
	s.pending.Motion.Segment = 1
	return s, nil
}

// Add accepts a physical relative sample or a checked, coalesced delta.
// A returned checkpoint closes the previous segment before this sample.
func (s *MotionSource) Add(dx, dy int32, sampleTimeUs uint32, now time.Time) (MouseReport, bool, error) {
	if !countOK(dx) || !countOK(dy) || s.pending.Motion.Segment == 0 {
		return MouseReport{}, false, ErrEvent
	}
	if dx == 0 && dy == 0 {
		return MouseReport{}, false, nil
	}
	x, y := distance(dx), distance(dy)
	var prior MouseReport
	if s.pending.FastSeq == 512 || s.travelX+x > 32767 || s.travelY+y > 32767 || s.checkpointDue(now) {
		var err error
		prior, err = s.Fence(Event{})
		if err != nil {
			return MouseReport{}, false, err
		}
	}
	if s.pending.FastSeq == 0 {
		s.first = now
	}
	s.travelX += x
	s.travelY += y
	s.pending.FastSeq++
	m := &s.pending.Motion
	m.CumX += uint32(dx)
	m.CumY += uint32(dy)
	m.SampleTimeUs = sampleTimeUs
	s.dirty, s.last = true, now
	return prior, prior.NextSegment != 0, nil
}

// Fence freezes the complete tail even if the final movement never went on F.
// Use an empty edge for a checkpoint before an unrelated reliable pad edge.
func (s *MotionSource) Fence(e Event) (MouseReport, error) {
	r := s.pending
	r.Edge, r.NextSegment = e, r.Motion.Segment+1
	if r.NextSegment == 0 || !r.Valid() {
		return MouseReport{}, ErrEvent
	}
	s.pending = MouseReport{Motion: GameMotion{Segment: r.NextSegment}}
	s.dirty, s.travelX, s.travelY = false, 0, 0
	return r, nil
}

func (s *MotionSource) checkpointDue(now time.Time) bool {
	return s.pending.FastSeq != 0 && (now.Sub(s.first) >= 20*time.Millisecond || now.Sub(s.last) >= 8*time.Millisecond)
}

// Tick emits at most one record. A due reliable checkpoint supersedes F.
func (s *MotionSource) Tick(now time.Time) (MouseReport, bool, error) {
	if s.checkpointDue(now) {
		r, err := s.Fence(Event{})
		return r, err == nil, err
	}
	if !s.dirty || now.Before(s.nextSend) {
		return MouseReport{}, false, nil
	}
	s.nextSend, s.dirty = now.Add(s.period), false
	return s.pending, true, nil
}
