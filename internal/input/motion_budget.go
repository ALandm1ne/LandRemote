package input

import "time"

// One token is stored as 1e9 units so short interarrival times never lose
// fractional credit. Callers use fixed rates and capacities. Capping elapsed
// before multiplication also handles a clock jump after a long idle period.
type tokenBucket struct {
	last        time.Time
	credit      int64
	initialized bool
}

func (b *tokenBucket) take(now time.Time, rate, capacity, cost int64) bool {
	limit := capacity * int64(time.Second)
	if !b.initialized {
		b.credit, b.last, b.initialized = limit, now, true
	} else if now.After(b.last) {
		elapsed := min(int64(now.Sub(b.last)), (limit+rate-1)/rate)
		b.credit, b.last = min(limit, b.credit+elapsed*rate), now
	}
	cost *= int64(time.Second)
	if cost > b.credit {
		return false
	}
	b.credit -= cost
	return true
}

type GameTraffic uint8

const (
	GameReliable GameTraffic = iota + 1
	GameMouse
	GamePad
	GameFeedback
)

// GameBudget belongs to one serial reader or writer for the connection,
// across all mode and slot changes. Its zero value starts with one burst.
// A false result with nil error only suppresses a replaceable fast report.
// An error closes admission. Local cleanup never consumes network credit.
type GameBudget struct {
	packets, bytes, reliable, reliableBytes, mouse, pad, feedback tokenBucket
	rejected                                                      [64]time.Time
	index, count                                                  int
	overloadSince                                                 time.Time
	overloaded, closed                                            bool
}

// Reject accounts for a malformed packet or a rate violation in a rolling
// one-second window. It never allocates storage proportional to bad traffic.
func (b *GameBudget) Reject(now time.Time) error {
	if b.closed || b.count == len(b.rejected) && now.Sub(b.rejected[b.index]) < time.Second {
		b.closed = true
		return ErrPaused
	}
	b.rejected[b.index] = now
	b.index = (b.index + 1) % len(b.rejected)
	b.count = min(b.count+1, len(b.rejected))
	return nil
}

func (b *GameBudget) Admit(now time.Time, kind GameTraffic, size int, hz uint16) (bool, error) {
	if b.closed || size <= 0 || size > 256 || kind != GameReliable && size > 128 {
		return false, ErrEvent
	}
	packets := b.packets.take(now, 2200, 96, 1)
	bytes := b.bytes.take(now, 320<<10, 16<<10, int64(size))
	var ok bool
	switch kind {
	case GameReliable:
		records := b.reliable.take(now, 400, 32, 1)
		ok = b.reliableBytes.take(now, 80<<10, 8<<10, int64(size)) && records
	case GameMouse:
		ok = (hz == 500 || hz == 1000) && b.mouse.take(now, int64(hz), 16, 1)
	case GamePad:
		ok = (hz == 125 || hz == 250 || hz == 500) && b.pad.take(now, int64(hz), 8, 1)
	case GameFeedback:
		ok = b.feedback.take(now, 100, 4, 1)
	default:
		return false, ErrEvent
	}
	if ok && packets && bytes {
		if kind != GameReliable {
			b.overloaded = false
		}
		return true, nil
	}
	if !b.overloaded {
		b.overloaded, b.overloadSince = true, now
	}
	if kind == GameReliable || now.Sub(b.overloadSince) >= 40*time.Millisecond {
		b.closed = true
		return false, ErrPaused
	}
	return false, b.Reject(now)
}
