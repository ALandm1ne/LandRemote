package main

import (
	"time"

	"landremote/internal/winmedia"
)

// Local measurements from the negotiated decoder, never inferred from RTP
// loss or a repaint. ConfigID and RecoveryID belong to a single viewer epoch.
type decodeLoadSample struct {
	Epoch                                      uint64
	ConfigID, RecoveryID, WindowSeq, ElapsedMS uint32
	Software444, Visible, Recovering           bool
	Received, Decoded, Presented               uint32
	QueueStart, QueueEnd, QueueP95US           uint32
	ServiceSamples, ServiceP95US               uint32
	LocalPresentP95US, UploadBusy, PresentBusy uint32
	RefDrops, Resyncs                          uint32
}

func (s decodeLoadSample) valid() bool {
	return s.ConfigID != 0 && s.WindowSeq != 0 && s.ElapsedMS >= 500 && s.ElapsedMS <= 3000 &&
		max(s.QueueStart, s.QueueEnd) <= 16 &&
		max(s.Received, s.Decoded, s.Presented, s.ServiceSamples, s.RefDrops, s.Resyncs) <= 2048 &&
		max(s.QueueP95US, s.ServiceP95US, s.LocalPresentP95US) <= 10_000_000 &&
		max(s.UploadBusy, s.PresentBusy) <= 65535 && (s.ServiceSamples != 0 || s.ServiceP95US == 0)
}

const (
	decodeFresh = 3 * time.Second
	decodeHold  = 15 * time.Second
)

func minNonZeroFPS(a, b uint32) uint32 {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

// LRMS has no LRMP sequence echo. Require convergence in the requested
// direction after a successful local write, never treat the write as an ACK.
type decodeCapRequest struct {
	cap, from, target uint32
	restore           bool
	deadline, sentAt  time.Time
	seqFloor, matches uint32
}

// The owner serializes samples, verified LRMS, preference edits and sends.
// No timers or goroutines survive an epoch. Times are local monotonic readings.
type decodeLoadPolicy struct {
	epoch                         uint64
	ssrc, negotiated, hostMax     uint32
	configID, recoveryID, window  uint32
	appliedFPS, appliedSeq        uint32
	appliedAt, lastSample, warmAt time.Time
	nextDown, nextUp              time.Time
	confirmedCap                  uint32
	pending                       *decodeCapRequest
	failures                      int
	trialCap                      uint32
	trialWindows                  int
	overloaded, severe, healthy   int
	limited                       bool
	prev                          decodeLoadSample
}

func (d *decodeLoadPolicy) cap() uint32 {
	if d.pending != nil {
		return d.pending.cap
	}
	return d.confirmedCap
}

func (d *decodeLoadPolicy) clearWindows() {
	d.overloaded, d.severe, d.healthy = 0, 0, 0
	d.limited = false
	d.prev = decodeLoadSample{}
}

func (d *decodeLoadPolicy) cancelRequest() {
	d.pending = nil
	d.trialWindows = 0
	d.clearWindows()
}

func (d *decodeLoadPolicy) ceiling(base uint32) uint32 {
	return minNonZeroFPS(base, minNonZeroFPS(d.negotiated, d.hostMax))
}

func (d *decodeLoadPolicy) request(now time.Time, cap, target uint32, restore bool) {
	d.cancelRequest()
	d.pending = &decodeCapRequest{cap: cap, from: d.appliedFPS, target: target,
		restore: restore, deadline: now.Add(decodeFresh)}
}

func (d *decodeLoadPolicy) sent(ssrc uint32, now time.Time) {
	if r := d.pending; r != nil && ssrc == d.ssrc && r.sentAt.IsZero() && now.Before(r.deadline) {
		// Bound both the time spent waiting for a write and the subsequent
		// wait for convergence. Reannouncements cannot extend the deadline.
		r.sentAt, r.seqFloor, r.deadline = now, d.appliedSeq, now.Add(decodeFresh)
	}
}

func (d *decodeLoadPolicy) applied(ssrc, seq uint32, s winmedia.ActiveMediaStatus, now time.Time) {
	if ssrc == 0 || d.ssrc != 0 && d.ssrc != ssrc || seq <= d.appliedSeq || now.Before(d.appliedAt) ||
		s.EffectiveFPS < winmedia.MinFPSCap || s.EffectiveFPS > s.MaxFPSForRes || s.MaxFPSForRes > winmedia.MaxFPSCap {
		return
	}
	if d.hostMax != 0 && d.hostMax != uint32(s.MaxFPSForRes) {
		d.cancelRequest()
	}
	if d.appliedFPS != uint32(s.EffectiveFPS) || now.Sub(d.appliedAt) > decodeFresh {
		d.clearWindows()
	}
	d.ssrc, d.appliedSeq, d.appliedAt = ssrc, seq, now
	d.appliedFPS, d.hostMax = uint32(s.EffectiveFPS), uint32(s.MaxFPSForRes)
	r := d.pending
	if r == nil || r.sentAt.IsZero() || !now.After(r.sentAt) || seq <= r.seqFloor || now.After(r.deadline) {
		return
	}
	if d.appliedFPS != r.target || d.appliedFPS == r.from && !r.restore {
		r.matches = 0
		return
	}
	r.matches++
	if r.matches < 2 {
		return
	}
	if r.target > r.from && !r.restore {
		d.trialCap, d.trialWindows = d.confirmedCap, 3
	}
	d.confirmedCap, d.pending, d.failures = r.cap, nil, 0
	d.nextDown = now.Add(5 * time.Second)
	if after := now.Add(15 * time.Second); d.nextUp.Before(after) {
		d.nextUp = after
	}
}

func (d *decodeLoadPolicy) tick(now time.Time, base uint32) string {
	if r := d.pending; r != nil {
		if now.Before(r.deadline) {
			return ""
		}
		d.cancelRequest()
		d.failures++
		d.nextDown, d.nextUp = now.Add(5*time.Second), now.Add(30*time.Second)
		if r.restore {
			// Keep advertising the original preference even without LRMS.
			d.confirmedCap = 0
			return "apply_unknown"
		}
		if d.failures >= 2 {
			return "disabled after repeated apply timeouts"
		}
		return "apply_timeout"
	}
	if now.Sub(d.lastSample) > decodeFresh || now.Sub(d.appliedAt) > decodeFresh {
		d.clearWindows()
		d.warmAt = time.Time{}
		if d.confirmedCap != 0 && (now.Sub(d.lastSample) >= decodeHold || now.Sub(d.appliedAt) >= decodeHold) {
			d.request(now, 0, d.ceiling(base), true)
		}
	}
	return ""
}

// Include non-standard user, refresh and host limits without rounding them
// onto the ladder. Ordinary overload steps down once; severe overload can
// skip to the highest sustainable step.
func decodeStep(fps, upper, safe uint32) (down, up uint32) {
	down, up = min(24, upper), upper
	for _, step := range [...]uint32{15, 20, 24, 30, 40, 45, 50, 60, 75, 90, 120, 144, 165, 240} {
		if step < fps && step <= safe && step <= upper {
			down = max(down, step)
		}
		if step > fps {
			up = min(up, step)
		}
	}
	return down, up
}

func (d *decodeLoadPolicy) observe(s decodeLoadSample, now time.Time, base uint32) {
	if !s.valid() || s.Epoch != d.epoch || s.ConfigID < d.configID ||
		s.ConfigID == d.configID && s.RecoveryID < d.recoveryID {
		return
	}
	if s.ConfigID != d.configID || s.RecoveryID != d.recoveryID {
		d.cancelRequest()
		d.configID, d.recoveryID, d.window = s.ConfigID, s.RecoveryID, 0
		d.warmAt = time.Time{}
	}
	if s.WindowSeq <= d.window || now.Sub(d.lastSample) < 500*time.Millisecond {
		return
	}
	if s.WindowSeq != d.window+1 || now.Sub(d.lastSample) > decodeFresh {
		d.clearWindows()
	}
	d.window = s.WindowSeq
	if !s.Software444 || !s.Visible || s.Recovering || s.Presented == 0 || s.Decoded == 0 {
		d.clearWindows()
		d.warmAt = time.Time{}
		return
	}
	if d.warmAt.IsZero() || now.Sub(d.lastSample) > decodeFresh {
		d.warmAt = now.Add(2 * time.Second)
	}
	d.lastSample = now
	fps, upper := d.appliedFPS, d.ceiling(base)
	if d.pending != nil || d.failures >= 2 || now.Before(d.warmAt) || fps == 0 || fps > upper || now.Sub(d.appliedAt) > decodeFresh {
		return
	}
	// A depleted input queue is not evidence of decoder overload.
	fullInput := s.Received*100000 >= 85*fps*s.ElapsedMS
	if !fullInput && (s.QueueStart == 0 || s.Received < 4 || s.QueueEnd == 0) {
		d.clearWindows()
		return
	}
	period := 1_000_000 / fps
	service := s.ServiceSamples >= max(4, fps*s.ElapsedMS/2500) && s.ServiceP95US > 0
	busy := s.UploadBusy+s.PresentBusy > 0
	backlog := s.QueueEnd > 0 && s.QueueEnd >= s.QueueStart
	severe := s.QueueP95US > min(200000, max(80000, 5*period)) ||
		backlog && s.Decoded*100000 < 65*fps*s.ElapsedMS
	overloaded := s.QueueP95US > 2*period && s.Decoded*100 < 98*s.Received ||
		service && s.ServiceP95US*10 > 9*period && s.QueueEnd > s.QueueStart ||
		busy && s.LocalPresentP95US > 3*period && s.LocalPresentP95US > d.prev.LocalPresentP95US
	healthy := fullInput && service && s.QueueP95US*2 < period && s.ServiceP95US*100 < 65*period &&
		s.QueueEnd <= s.QueueStart && s.RefDrops+s.Resyncs == 0 && !busy
	d.severe = consecutive(d.severe, severe)
	d.overloaded = consecutive(d.overloaded, overloaded || severe)
	prev := d.prev
	d.prev = s

	if d.trialWindows > 0 {
		d.trialWindows--
		if d.severe >= 2 && d.trialCap < fps {
			d.request(now, d.trialCap, d.trialCap, false)
			d.nextUp = now.Add(30 * time.Second)
			return
		}
	}
	safe := fps
	if d.severe >= 2 {
		safe = 850 * (prev.Decoded + s.Decoded) / (prev.ElapsedMS + s.ElapsedMS)
		if service {
			safe = min(safe, 850000/s.ServiceP95US)
		}
	}
	down, up := decodeStep(fps, upper, safe)
	d.healthy = consecutive(d.healthy, healthy && !severe && !overloaded && s.ServiceP95US*up < 800000)
	reduce := d.severe >= 2 || d.overloaded >= 3
	d.limited = reduce && down >= fps
	if reduce && !now.Before(d.nextDown) && down < fps {
		d.request(now, down, down, false)
	} else if d.confirmedCap == fps && d.healthy >= 12 && !now.Before(d.nextUp) && up > fps {
		cap := up
		if up == upper {
			cap = 0
		}
		d.request(now, cap, up, false)
	}
}

func consecutive(count int, condition bool) int {
	if condition {
		return min(count+1, 12)
	}
	return 0
}
