package audio

import "time"

// TelemetrySnapshot describes one playout epoch. MinMs and MaxMs bound the
// adaptive target. BufferedMs counts actual packets, excluding sequence gaps.
// The render sink supplies device fields for its lifetime across jitter resets.
type TelemetrySnapshot struct {
	BufferedMs, TargetMs, MinMs, MaxMs int
	UnderrunCount, OverflowDrops       uint64
	PLCFrames, LateDrops, Rebuffers    uint64
	DeviceSwitches, DeviceFallbacks    uint64
	ActiveDeviceID                     string
	// Positive DriftPPM drains excess PCM faster. Negative values build headroom.
	DriftPPM int
}

// Telemetry reads one immutable publication without taking the playout lock.
func (j *JitterBuffer) Telemetry() TelemetrySnapshot {
	if t := j.telemetry.Load(); t != nil {
		return *t
	}
	return TelemetrySnapshot{}
}

// The producer and consumer already serialize mutations with j.mu.
func (j *JitterBuffer) publishTelemetry() {
	const ms = int(FrameDuration / time.Millisecond)
	j.telemetry.Store(&TelemetrySnapshot{
		BufferedMs: len(j.packets) * ms, TargetMs: j.currentTarget * ms,
		MinMs: j.cfg.TargetFrames * ms, MaxMs: j.maxTarget * ms,
		UnderrunCount: j.underruns, Rebuffers: j.rebuffers,
		// DroppedOverrun historically includes skipped sequence numbers.
		// Count only actual packet evictions and rejections here.
		OverflowDrops: j.overflowDrops, LateDrops: j.stats.DroppedLate,
		PLCFrames: j.stats.PLCFrames, DriftPPM: j.driftPPM,
	})
}

const (
	decayFrames = int(5 * time.Second / FrameDuration)
	maxDriftPPM = 5000
)

// trackPlayout runs once per primary decode. Never discard a packet or add a
// silence frame just to chase the target. One empty run raises it by one frame,
// while five uninterrupted seconds repay one frame of extra latency.
func (j *JitterBuffer) trackPlayout() {
	if j.currentTarget > j.cfg.TargetFrames {
		j.cleanFrames++
		if j.cleanFrames >= decayFrames {
			j.currentTarget--
			j.cleanFrames = 0
		}
	}

	// Include the frame just taken. Low-pass the depth error in thousandths
	// of a frame, ignoring isolated early/late arrivals within a quarter frame.
	err := (len(j.packets) + 1 - j.currentTarget) * 1000
	j.depthError += (err - j.depthError) / 16
	want := j.depthError - max(-250, min(250, j.depthError))
	j.slewDrift(want * 5)
}

// Slew by at most 0.01% per frame, up to 0.5% in either direction.
func (j *JitterBuffer) slewDrift(want int) {
	want = max(-maxDriftPPM, min(maxDriftPPM, want))
	j.driftPPM += max(-100, min(100, want-j.driftPPM))
}
