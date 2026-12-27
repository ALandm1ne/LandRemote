package winaudio

import "time"

const (
	normalSample  = 100 * time.Millisecond
	suspectSample = 25 * time.Millisecond
	suspectAfter  = 350 * time.Millisecond
	maxSampleGap  = 500 * time.Millisecond
	frozenAfter   = 800 * time.Millisecond
	slowWindow    = 1500 * time.Millisecond
	minAnomalies  = 3
)

type progressSample struct {
	At                    time.Time
	Generation, AttemptID uint64

	Rate, Capacity, Padding uint32
	Submitted               uint64
	PaddingValid            bool

	ClockPosition, ClockFrequency uint64
	ClockValid                    bool
	ClockHR                       uint32

	PendingFrames              uint32
	WantPlayback               bool
	WriteNoRoom, WriteRejected bool
}

func (s progressSample) validAfter(prev progressSample) bool {
	if !s.PaddingValid || s.Rate == 0 || s.Capacity == 0 || s.Padding > s.Capacity || uint64(s.Padding) > s.Submitted {
		return false
	}
	// Both subtractions are unsigned and bounded. A decreasing C = W - P
	// would imply that already consumed frames returned to the queue.
	return !prev.PaddingValid || (s.Rate == prev.Rate && s.Capacity == prev.Capacity &&
		s.Submitted >= prev.Submitted && s.consumed() >= prev.consumed())
}

func (s progressSample) consumed() uint64 { return s.Submitted - uint64(s.Padding) }

func (s progressSample) validClock() bool {
	return s.ClockValid && s.ClockFrequency != 0 && s.ClockHR == 0
}

type progressWatchdog struct {
	previous     progressSample // most recent valid baseline for this client
	lastAt       time.Time
	haveSample   bool
	resumeGap    bool
	invalidSince time.Time
	invalidCount int
	rejectSince  time.Time
	rejectCount  int
	lastConsume  time.Time
	bad, good    int
	suspected    bool
	unreliable   bool
	frozenClock  bool
	window       progressWindow
}

func (w *progressWatchdog) suspect() bool        { return w.suspected }
func (w *progressWatchdog) invalidPadding() bool { return w.invalidCount != 0 }
func (w *progressWatchdog) clockTrusted() bool   { return !w.unreliable && w.previous.validClock() }

func (w *progressWatchdog) interval() time.Duration {
	if w.suspect() || w.invalidPadding() {
		return suspectSample
	}
	return normalSample
}

func (w *progressWatchdog) resetDemand() {
	w.bad, w.good, w.rejectCount = 0, 0, 0
	w.suspected = false
	w.window.count = 0
}

// observe is called only in Playing. Startup consumption has its own hard
// deadline and must not carry suspicion into the installed client.
func (w *progressWatchdog) observe(s progressSample) RouteReason {
	switch s.ClockHR {
	case 0x88890004: // AUDCLNT_E_DEVICE_INVALIDATED
		return ReasonDeviceInvalidated
	case 0x88890010: // AUDCLNT_E_SERVICE_NOT_RUNNING
		return ReasonServiceUnavailable
	case 0x88890026: // AUDCLNT_E_RESOURCES_INVALIDATED
		return ReasonResourcesInvalidated
	}
	gap := s.At.Sub(w.lastAt)
	w.resumeGap = false
	if !w.haveSample || w.previous.Generation != s.Generation || w.previous.AttemptID != s.AttemptID ||
		gap > maxSampleGap || gap < 0 {
		*w = progressWatchdog{haveSample: true, resumeGap: w.haveSample && gap > maxSampleGap}
		w.previous.Generation, w.previous.AttemptID = s.Generation, s.AttemptID
	} else if gap == 0 {
		return ReasonNone // repeated query at the same instant is not independent evidence
	}
	w.lastAt = s.At
	prev := w.previous
	if !s.validAfter(prev) {
		w.resetDemand()
		if w.invalidCount == 0 {
			w.invalidSince = s.At
		}
		w.invalidCount++
		if w.invalidCount >= minAnomalies && s.At.Sub(w.invalidSince) >= suspectAfter {
			return ReasonInvalidPadding
		}
		return ReasonNone
	}
	w.invalidCount = 0
	w.previous = s

	// Position is in device clock units, not PCM frames. Only equality and
	// direction at an unchanged frequency matter here. A broken clock does
	// not invalidate a healthy W - P series.
	comparable := prev.validClock() && s.validClock() && s.ClockFrequency == prev.ClockFrequency
	moved := comparable && s.ClockPosition > prev.ClockPosition
	frozen := comparable && s.ClockPosition == prev.ClockPosition
	consumed := prev.PaddingValid && s.consumed() > prev.consumed()
	if moved {
		w.unreliable = false
	} else if prev.PaddingValid && (!frozen || consumed) {
		w.unreliable = true
	}
	if !s.WantPlayback || (s.Padding == 0 && s.PendingFrames == 0) {
		w.resetDemand()
		return ReasonNone
	}

	// A full queue is not a rejected write. Require the requested room to
	// have been available and no intervening successful submission.
	if s.WriteRejected && !s.WriteNoRoom && s.PendingFrames > 0 && s.PendingFrames <= s.Capacity-s.Padding {
		if w.rejectCount == 0 || s.Submitted != prev.Submitted {
			w.rejectCount, w.rejectSince = 0, s.At
		}
		w.rejectCount++
		if w.rejectCount >= minAnomalies && s.At.Sub(w.rejectSince) >= frozenAfter {
			return ReasonWriteBlocked
		}
	} else {
		w.rejectCount = 0
	}
	if w.window.count == 0 || consumed {
		w.lastConsume = s.At
		w.frozenClock = w.clockTrusted()
		w.bad = 0
		if w.suspected {
			w.good++
			if w.good >= 3 {
				w.suspected = false
			}
		}
	} else {
		w.good = 0
		w.bad++
		w.frozenClock = w.frozenClock && frozen
		elapsed := s.At.Sub(w.lastConsume)
		if elapsed >= suspectAfter {
			w.suspected = true
		}
		if w.bad >= minAnomalies && ((w.frozenClock && elapsed >= frozenAfter) || elapsed >= slowWindow) {
			return ReasonNoProgress
		}
	}
	if w.window.slow(s) {
		return ReasonNoProgress
	}
	return ReasonNone
}

type progressMark struct {
	at       time.Time
	consumed uint64
}

// Keep one mark per sampling interval, plus the last mark at or before
// the cutoff. This bounds storage even under continuous device notifications.
type progressWindow struct {
	marks        [slowWindow/suspectSample + 2]progressMark
	start, count int
}

func (w *progressWindow) slow(s progressSample) bool {
	n := len(w.marks)
	for w.count > 1 && s.At.Sub(w.marks[(w.start+1)%n].at) >= slowWindow {
		w.start = (w.start + 1) % n
		w.count--
	}
	if w.count == 0 || s.At.Sub(w.marks[(w.start+w.count-1)%n].at) >= suspectSample {
		w.marks[(w.start+w.count)%n] = progressMark{s.At, s.consumed()}
		w.count++
	}
	first := w.marks[w.start]
	elapsed := s.At.Sub(first.at)
	if w.count < minAnomalies+1 || elapsed < slowWindow {
		return false
	}
	return float64(s.consumed()-first.consumed) < float64(s.Rate)*elapsed.Seconds()/10
}
