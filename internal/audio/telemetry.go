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

// Telemetry takes one consistent value copy. Producers never allocate or
// mutate a snapshot for readers; no device callback runs under this lock.
func (j *JitterBuffer) Telemetry() TelemetrySnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	const ms = int(FrameDuration / time.Millisecond)
	return TelemetrySnapshot{
		BufferedMs: len(j.packets) * ms, TargetMs: j.currentTarget * ms,
		MinMs: j.cfg.TargetFrames * ms, MaxMs: j.maxTarget * ms,
		UnderrunCount: j.underruns, Rebuffers: j.rebuffers,
		// DroppedOverrun historically includes skipped sequence numbers.
		// Count only actual packet evictions and rejections here.
		OverflowDrops: j.overflowDrops, LateDrops: j.stats.DroppedLate,
		PLCFrames: j.stats.PLCFrames, DriftPPM: j.drift.ppm,
	}
}

const decayFrames = int(5 * time.Second / FrameDuration)
