package netadapt

import "time"

const (
	mbps                  = 1_000_000
	MinAdaptiveBitrateBps = 300_000
	startupBitrate        = 18 * mbps
)

// Mode describes the source's uncapped pixel-rate curve. LegacyFloorBps
// preserves the existing encoder policy until sustained loss or usable TWCC
// establishes that this path needs a lower rate.
type Mode struct {
	Width, Height, FPS      int
	BaseBps, LegacyFloorBps uint32
}

// Quantize before comparing with the current rate, but release the cap
// immediately on reaching even a fractional source ceiling.
func boundedCap(bps, base uint32) uint32 {
	if bps >= base || base <= MinAdaptiveBitrateBps {
		return 0
	}
	step := uint32(mbps)
	if bps < 2*mbps {
		step = 100_000
	}
	return max(MinAdaptiveBitrateBps, bps/step*step)
}

type fpsRung struct {
	maxBps, fps uint32
}

func (m Mode) ladder() [3]fpsRung {
	// Compare area without multiplying potentially oversized dimensions.
	if m.Width > 0 && m.Height > (1920*1080-1)/m.Width {
		return [3]fpsRung{{3_000_000, 30}, {1_500_000, 20}, {800_000, 15}}
	}
	return [3]fpsRung{{1_500_000, 30}, {600_000, 15}}
}

type fpsLadder struct {
	cap   uint32
	rungs [3]struct {
		active bool
		since  time.Time
	}
}

// Track each threshold independently. Crossing a second threshold during
// the first one's hold must neither restart that hold nor skip the next one.
func (l *fpsLadder) update(now time.Time, mode Mode, capBps uint32, clean bool) {
	if mode.FPS < 15 || mode.BaseBps == 0 {
		*l = fpsLadder{}
		return
	}
	l.cap = 0
	for i, rung := range mode.ladder() {
		state := &l.rungs[i]
		want := capBps != 0 && capBps <= rung.maxBps
		hold := 2 * time.Second
		if state.active {
			hold = 6 * time.Second
		}
		switch {
		case want == state.active || (state.active && !clean):
			state.since = time.Time{}
		case state.since.IsZero():
			state.since = now
		case now.Sub(state.since) >= hold:
			state.active, state.since = want, time.Time{}
		}
		if state.active {
			l.cap = min(rung.fps, uint32(mode.FPS))
		}
	}
}
