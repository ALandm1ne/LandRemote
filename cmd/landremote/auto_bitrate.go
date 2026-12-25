package main

import (
	"math/bits"
	"sync"
	"time"

	"github.com/pion/rtcp"

	"landremote/internal/winmedia"
)

const startupBitrate = 18 * winmedia.Mbps

// Capture can outlive a WebRTC epoch. The source reads EncoderCap and publishes
// geometry while the current video sender processes RTCP.
type autoBitrateController struct {
	mu   sync.Mutex
	now  func() time.Time
	logf func(string, ...any)

	width, height, fps int
	baseBps, capBps    uint32
	manual             bool
	videoSSRC          uint32

	modeSince                                  time.Time
	lastDecrease, lastCongestion, lastIncrease time.Time

	haveTotalLost   bool
	lastTotalLost   uint32
	lastSequence    uint32
	lastReportClean bool
	nacks           nackWindow
}

func (c *autoBitrateController) Cap() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.capBps // entering manual mode always clears the cap
}

// The source asks for a rate before opening the encoder and only then
// publishes its geometry. Supply a ceiling even if the current mode is
// uncapped, so the first frame of a larger mode cannot overshoot it.
func (c *autoBitrateController) EncoderCap() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.encoderCapLocked()
}

func (c *autoBitrateController) encoderCapLocked() uint32 {
	if c.manual || c.capBps != 0 {
		return c.capBps
	}
	if !c.lastCongestion.IsZero() && c.baseBps != 0 {
		return c.baseBps
	}
	return max(startupBitrate, c.baseBps)
}

// Snapshot the old cap at lock acquisition and keep logging off the capture lock.
func (c *autoBitrateController) unlockAndLog(old uint32) {
	next, base := c.capBps, c.baseBps
	c.mu.Unlock()
	if old != next && c.logf != nil {
		c.logf("auto bitrate cap: %s -> %s (base %.1f Mbps)",
			winmedia.FormatBitrate(old), winmedia.FormatBitrate(next), float64(base)/winmedia.Mbps)
	}
}

func (c *autoBitrateController) startMode(now time.Time, ceiling uint32) {
	c.modeSince = now
	c.haveTotalLost, c.lastTotalLost = false, 0
	c.lastReportClean = false
	c.nacks = nackWindow{}
	c.capBps = 0
	if !c.manual && ceiling < c.baseBps {
		c.capBps = max(winmedia.AutoBitrateFloor(c.baseBps), ceiling)
	}
}

func (c *autoBitrateController) reset(now time.Time) {
	c.startMode(now, startupBitrate)
	c.lastDecrease, c.lastCongestion, c.lastIncrease = time.Time{}, time.Time{}, time.Time{}
}

func (c *autoBitrateController) ResetEpoch(now time.Time, videoSSRC uint32) {
	c.mu.Lock()
	defer c.unlockAndLog(c.capBps)
	c.videoSSRC = videoSSRC
	c.reset(now)
}

func (c *autoBitrateController) SetManual(manual bool) {
	c.mu.Lock()
	defer c.unlockAndLog(c.capBps)
	if c.manual != manual {
		c.manual = manual
		c.reset(c.now())
	}
}

func (c *autoBitrateController) OnMediaStatus(s winmedia.ActiveMediaStatus) {
	c.mu.Lock()
	defer c.unlockAndLog(c.capBps)
	// A live bitrate change also publishes status. Never feed the capped
	// encoder rate back into the curve or extend grace on that notification.
	if c.width == s.Width && c.height == s.Height && c.fps == s.EffectiveFPS {
		return
	}
	ceiling := c.encoderCapLocked()
	c.width, c.height, c.fps = s.Width, s.Height, s.EffectiveFPS
	if c.width < 2 || c.height < 2 || c.fps <= 0 {
		c.baseBps = 0
	} else {
		c.baseBps = winmedia.TargetBitrate(c.width, c.height, c.fps)
	}
	c.startMode(c.now(), ceiling)
}

// Round a fractional floor up to the first legal whole-Mbps step.
func (c *autoBitrateController) boundedCap(bps uint32) uint32 {
	const step = winmedia.Mbps
	floor := (winmedia.AutoBitrateFloor(c.baseBps) + step - 1) / step
	bps = max(floor, bps/step) * step
	if bps >= c.baseBps {
		return 0
	}
	return bps
}

func (c *autoBitrateController) decrease(now time.Time, percent uint64, cooldown time.Duration) {
	// Even a signal inside the shared cooldown postpones recovery.
	c.lastCongestion = now
	if !c.lastDecrease.IsZero() && now.Sub(c.lastDecrease) < cooldown {
		return
	}
	rate := winmedia.ResolveAutoBitrate(c.baseBps, c.capBps)
	// A mode switch may have landed exactly on a fractional floor. Rounding
	// to whole Mbps must never increase the rate on a congestion signal.
	if next := c.boundedCap(uint32(uint64(rate) * percent / 100)); next != 0 && next < rate {
		c.capBps = next
	}
	c.lastDecrease = now
}

func (c *autoBitrateController) recover(now time.Time, cleanProgress bool) {
	if c.capBps == 0 {
		return
	}
	step := uint32(4)
	if c.lastCongestion.IsZero() {
		if now.Sub(c.modeSince) < 2*time.Second || now.Sub(c.lastIncrease) < 2*time.Second {
			return
		}
		if cleanProgress {
			// Probe by a quarter of the target, limiting growth to 50% of
			// the current cap. Keep the first IDR and probe cadence unchanged.
			const quarter = 4 * winmedia.Mbps
			step = max(step, min((c.baseBps+quarter-1)/quarter, c.capBps/(2*winmedia.Mbps)))
		}
	} else {
		if now.Sub(c.lastCongestion) < 6*time.Second || now.Sub(c.lastIncrease) < 4*time.Second {
			return
		}
		step = max(2, (c.baseBps/20+winmedia.Mbps/2)/winmedia.Mbps)
	}
	c.capBps = c.boundedCap(c.capBps + step*winmedia.Mbps)
	c.lastIncrease = now
}

func (c *autoBitrateController) OnRTCP(now time.Time, packet rtcp.Packet) {
	c.mu.Lock()
	defer c.unlockAndLog(c.capBps)
	age := now.Sub(c.modeSince)
	if c.manual || c.baseBps == 0 || age < 500*time.Millisecond {
		return
	}
	// Opening the decoder can itself generate a keyframe request. Real
	// loss reports and NACK bursts need only the shorter settling period.
	if age < time.Second {
		switch packet.(type) {
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			return
		}
	}
	matches := func(ssrc uint32) bool { return c.videoSSRC == 0 || ssrc == c.videoSSRC }
	switch p := packet.(type) {
	case *rtcp.ReceiverReport:
		for _, r := range p.Reports {
			if !matches(r.SSRC) {
				continue
			}
			var delta uint32
			if c.haveTotalLost && r.TotalLost > c.lastTotalLost {
				delta = r.TotalLost - c.lastTotalLost
			}
			// An idle receiver also reports zero loss. Only accelerate on two
			// lossless reports with forward progress in the extended RTP sequence.
			clean := r.FractionLost == 0 && (!c.haveTotalLost || r.TotalLost == c.lastTotalLost)
			forward := int32(r.LastSequenceNumber-c.lastSequence) > 0
			progress := clean && c.lastReportClean && forward
			if !c.haveTotalLost || forward {
				c.lastSequence = r.LastSequenceNumber
			}
			c.lastReportClean = clean
			c.lastTotalLost, c.haveTotalLost = r.TotalLost, true
			switch {
			case r.FractionLost >= 15:
				c.decrease(now, 68, 1500*time.Millisecond)
			case r.FractionLost >= 5 || delta >= 8:
				c.decrease(now, 78, 1500*time.Millisecond)
			case r.FractionLost <= 2 && delta <= 1:
				c.recover(now, progress)
			}
		}
	case *rtcp.PictureLossIndication:
		if matches(p.MediaSSRC) {
			c.decrease(now, 80, 2*time.Second)
		}
	case *rtcp.FullIntraRequest:
		// FIR normally carries the destination in its entries and MediaSSRC=0.
		for _, entry := range p.FIR {
			if matches(entry.SSRC) {
				c.decrease(now, 80, 2*time.Second)
				return
			}
		}
		if len(p.FIR) == 0 && matches(p.MediaSSRC) {
			c.decrease(now, 80, 2*time.Second)
		}
	case *rtcp.TransportLayerNack:
		if matches(p.MediaSSRC) && len(p.Nacks) > 0 {
			c.lastReportClean = false
			if c.nacks.add(now, p.Nacks) {
				c.decrease(now, 85, 2*time.Second)
			}
		}
	}
}

// Only the 16 most recent packet requests can affect the threshold. Store
// their timestamps in a ring so even a large burst needs no allocation.
type nackWindow struct {
	times [16]time.Time
	next  int
}

func (w *nackWindow) add(now time.Time, pairs []rtcp.NackPair) bool {
	count := 0
	for _, pair := range pairs {
		count += 1 + bits.OnesCount16(uint16(pair.LostPackets))
		if count >= len(w.times) {
			break
		}
	}
	for range min(count, len(w.times)) {
		w.times[w.next] = now
		w.next = (w.next + 1) % len(w.times)
	}
	oldest := w.times[w.next]
	return count > 0 && !oldest.IsZero() && now.Sub(oldest) < time.Second
}
