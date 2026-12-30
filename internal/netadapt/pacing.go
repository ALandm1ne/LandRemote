package netadapt

import (
	"time"

	"landremote/internal/media"
)

// PacingWindow is the time between the first and last burst of one AU.
// A zero target keeps the original LAN schedule before rate selection.
func PacingWindow(packets, payloadBytes, fps int, targetBps uint32) time.Duration {
	if packets <= 0 {
		return 0
	}
	if targetBps > 0 && targetBps < 20_000_000 {
		if payloadBytes <= 0 {
			return 0
		}
		// Send at 1.5 times the target to leave room between frames.
		// Bound the byte count before multiplication even for invalid AUs.
		wire := time.Duration(min(payloadBytes, media.MaxAU)) * 16 * time.Second / (3 * time.Duration(targetBps))
		return min(60*time.Millisecond, max(time.Millisecond, wire))
	}

	gaps := (packets - 1) / 8
	if gaps >= 3 {
		// Large IDRs can take a full capture interval at high FPS.
		return time.Duration(min(gaps, 15)) * 800 * time.Microsecond
	}
	if fps <= 0 {
		fps = 60
	}
	return min(6*time.Millisecond, max(time.Millisecond, time.Second/time.Duration(fps)/3), time.Duration(gaps)*500*time.Microsecond)
}

// AdmitAU checks the byte debt before packetization assigns RTP sequences.
// The sender separately limits frame count. The wire-time budget is independent
// of FPS, including while capture is switching between FPS caps.
func AdmitAU(auBytes int, isKey bool, queuedBytes int, targetBps uint32, fps int) bool {
	if auBytes <= 0 || auBytes > media.MaxAU || queuedBytes < 0 {
		return false
	}
	if isKey || targetBps == 0 {
		return true
	}
	budget := max(128<<10, int(targetBps/32)) // 250 ms at the target bit rate
	return queuedBytes <= budget-auBytes
}
