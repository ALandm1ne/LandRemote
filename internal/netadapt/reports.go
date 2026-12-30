package netadapt

import (
	"math/bits"
	"time"

	"github.com/pion/rtcp"
)

func (c *Controller) matches(ssrc uint32) bool {
	return c.videoSSRC == 0 || ssrc == c.videoSSRC
}

// process returns whether the report belongs to this mode, and whether
// it supplied clean delivery evidence for FPS recovery.
func (c *Controller) process(now time.Time, packet rtcp.Packet) (accepted, clean bool) {
	age := now.Sub(c.modeSince)
	if p, ok := packet.(*rtcp.TransportLayerCC); ok {
		if p != nil && c.matches(p.MediaSSRC) {
			if s, ok := c.twcc.feedback(now, p); ok {
				return true, c.transportFeedback(now, s)
			}
		}
		return false, false
	}
	if age < 500*time.Millisecond {
		return false, false
	}
	switch p := packet.(type) {
	case *rtcp.ReceiverReport:
		if p != nil {
			for _, r := range p.Reports {
				if c.matches(r.SSRC) {
					return true, c.receiverReport(now, r)
				}
			}
		}
		return false, false
	case *rtcp.TransportLayerNack:
		if p != nil && c.matches(p.MediaSSRC) && len(p.Nacks) > 0 {
			c.rr.clean = false
			if c.nacks.add(now, p.Nacks) {
				c.decrease(now, percent(c.target(), 85), 2*time.Second, true)
			}
			return true, false
		}
		return false, false
	case *rtcp.PictureLossIndication:
		if p == nil || !c.matches(p.MediaSSRC) {
			return false, false
		}
	case *rtcp.FullIntraRequest:
		// FIR normally carries its destination in the entries.
		if p == nil || !c.firMatches(p) {
			return false, false
		}
	default:
		return false, false
	}
	// Opening a decoder can itself request an IDR.
	if age < time.Second {
		return false, false
	}
	c.decrease(now, percent(c.target(), 80), 2*time.Second, false)
	return true, false
}

func (c *Controller) firMatches(p *rtcp.FullIntraRequest) bool {
	for _, entry := range p.FIR {
		if c.matches(entry.SSRC) {
			return true
		}
	}
	return len(p.FIR) == 0 && c.matches(p.MediaSSRC)
}

type receiverReports struct {
	at                         time.Time
	totalLost                  int32
	sequence, lossMilli, rttMs uint32
	clean                      bool
}

func (c *Controller) receiverReport(now time.Time, r rtcp.ReceptionReport) bool {
	prev := &c.rr
	total := int32(r.TotalLost<<8) >> 8 // signed 24-bit cumulative loss
	have := !prev.at.IsZero()
	var delta int32
	if have {
		delta = max(0, total-prev.totalLost)
	}
	// An idle receiver also reports zero loss. Require consecutive clean
	// reports and forward progress past the extended sequence high-water mark.
	clean := r.FractionLost == 0 && (!have || total == prev.totalLost)
	forward := int32(r.LastSequenceNumber-prev.sequence) > 0
	progress := clean && prev.clean && forward
	if !have || forward {
		prev.sequence = r.LastSequenceNumber
	}
	prev.at, prev.totalLost, prev.clean = now, total, clean
	prev.lossMilli = uint32(r.FractionLost) * 1000 / 256
	if r.LastSenderReport != 0 {
		// A - LSR - DLSR in compact NTP units, modulo 2^32. This is
		// diagnostic only. Do not steer the bitrate from a peer clock.
		a := uint32(now.Unix()+2208988800)<<16 | uint32(int64(now.Nanosecond())<<16/1e9)
		if ticks := a - r.LastSenderReport - r.Delay; ticks > 0 && ticks <= 10<<16 {
			prev.rttMs = ticks * 1000 >> 16
		}
	}
	switch {
	case r.FractionLost >= 15:
		c.decrease(now, percent(c.target(), 68), 1500*time.Millisecond, true)
	case r.FractionLost >= 5 || delta >= 8:
		c.decrease(now, percent(c.target(), 78), 1500*time.Millisecond, true)
	case r.FractionLost <= 2 && delta <= 1:
		c.floorPressure = time.Time{}
		// A paused source cannot advance RTP sequence numbers. Reopen at
		// the floor on clean RR evidence, then require delivery to grow.
		if c.paused && clean && now.Sub(c.lastCongestion) >= 6*time.Second {
			c.paused = false
			return true
		}
		c.recover(now, progress)
	}
	return clean
}

// Only the 16 most recent requested packets can affect the threshold.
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
