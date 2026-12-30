package netadapt

import (
	"math"
	"time"

	"github.com/pion/rtcp"
)

const (
	twccHistorySize = 2048
	maxTWCCStatuses = 4096 // same expansion budget as the RTCP demux
	twccWindow      = 500 * time.Millisecond
)

type twccSample struct {
	delay                        DelayState
	trend                        float64
	lossMilli, ackedBps, sentBps uint32
	packets                      int
	received                     bool
}

type sentPacket struct {
	at        time.Time
	arrivalUS int64
	bytes     uint32 // zero means no send record
	seq       uint16
	status    uint8
	reported  bool
}

// The controller serializes sends and feedback. Retaining the status alongside
// the send makes a repeated report idempotent and lets a late ACK correct loss.
type twccEstimator struct {
	history [twccHistorySize]sentPacket
	latest  time.Time
	delay   delayTrend
}

func (e *twccEstimator) sent(seq uint16, bytes int, at time.Time) {
	if bytes <= 0 || bytes > math.MaxUint16 {
		return
	}
	r := &e.history[seq%twccHistorySize]
	if r.bytes != 0 && r.seq == seq && at.Sub(r.at) < 5*time.Second {
		return // repair using the original extension
	}
	*r = sentPacket{seq: seq, at: at, bytes: uint32(bytes)}
}

// Validate the entire report before mutating any send records. Pion expands
// the final vector to 7 or 14 symbols, including unused alignment bits.
func decodeTWCC(p *rtcp.TransportLayerCC, statuses *[maxTWCCStatuses]uint8) bool {
	if p == nil || p.ReferenceTime > 0xffffff || p.PacketStatusCount == 0 || p.PacketStatusCount > maxTWCCStatuses {
		return false
	}
	count, filled := int(p.PacketStatusCount), 0
	for _, chunk := range p.PacketChunks {
		if filled == count {
			return false
		}
		switch c := chunk.(type) {
		case *rtcp.RunLengthChunk:
			if c == nil || c.RunLength == 0 || int(c.RunLength) > count-filled || c.PacketStatusSymbol > rtcp.TypeTCCPacketReceivedWithoutDelta {
				return false
			}
			for range c.RunLength {
				statuses[filled] = uint8(c.PacketStatusSymbol)
				filled++
			}
		case *rtcp.StatusVectorChunk:
			if c == nil || c.SymbolSize > rtcp.TypeTCCSymbolSizeTwoBit || len(c.SymbolList) == 0 || len(c.SymbolList) > 14>>c.SymbolSize {
				return false
			}
			for _, symbol := range c.SymbolList[:min(len(c.SymbolList), count-filled)] {
				if symbol > rtcp.TypeTCCPacketReceivedWithoutDelta || (c.SymbolSize == rtcp.TypeTCCSymbolSizeOneBit && symbol > 1) {
					return false
				}
				statuses[filled] = uint8(symbol)
				filled++
			}
		default:
			return false
		}
	}
	if filled != count {
		return false
	}
	deltas := p.RecvDeltas
	for _, s := range statuses[:count] {
		switch uint16(s) {
		case rtcp.TypeTCCPacketReceivedSmallDelta, rtcp.TypeTCCPacketReceivedLargeDelta:
			if len(deltas) == 0 || deltas[0] == nil || deltas[0].Type != uint16(s) {
				return false
			}
			d := deltas[0]
			const scale = rtcp.TypeTCCDeltaScaleFactor
			if d.Delta < math.MinInt16*scale || d.Delta > math.MaxInt16*scale ||
				(d.Type == rtcp.TypeTCCPacketReceivedSmallDelta && (d.Delta < 0 || d.Delta > math.MaxUint8*scale)) {
				return false
			}
			deltas = deltas[1:]
		}
	}
	return len(deltas) == 0
}

func (e *twccEstimator) feedback(now time.Time, p *rtcp.TransportLayerCC) (twccSample, bool) {
	var statuses [maxTWCCStatuses]uint8
	if !decodeTWCC(p, &statuses) {
		return twccSample{}, false
	}
	// Sign-extend the 24-bit difference from our latest arrival epoch.
	// Reference ticks are 64 ms. Pion already reports delta values in µs.
	anchor := e.delay.arrivalUS / 64_000
	ref := anchor + int64(int32((p.ReferenceTime-uint32(anchor))<<8)>>8)
	arrival := ref * 64_000
	deltas := p.RecvDeltas
	updated, received := false, false
	for i, status := range statuses[:p.PacketStatusCount] {
		timed := uint16(status) == rtcp.TypeTCCPacketReceivedSmallDelta || uint16(status) == rtcp.TypeTCCPacketReceivedLargeDelta
		if timed {
			// Even unmatched, duplicate and reordered packets advance the
			// receiver clock for subsequent deltas in this report.
			arrival += deltas[0].Delta
			deltas = deltas[1:]
		}
		seq := p.BaseSequenceNumber + uint16(i)
		r := &e.history[seq%twccHistorySize]
		if r.bytes == 0 || r.seq != seq || r.at.After(now) || now.Sub(r.at) > 5*time.Second || e.latest.Sub(r.at) > twccWindow {
			continue
		}
		if r.reported && (r.status != 0 || status == 0) {
			continue
		}
		r.reported, r.status = true, status
		updated = true
		received = received || status != 0
		if r.at.After(e.latest) {
			e.latest = r.at
		}
		if timed {
			r.arrivalUS = arrival
			e.delay.observe(r.at, arrival)
		}
	}
	if !updated {
		return twccSample{}, false
	}
	s := e.sample()
	s.received = received
	return s, true
}

// Count only packets covered by feedback. Exclude the first packet's bytes
// from each interval, since the interval starts at that packet's timestamp.
func (e *twccEstimator) sample() twccSample {
	var s twccSample
	if e.latest.Sub(e.delay.sentAt) < 250*time.Millisecond {
		s.delay, s.trend = e.delay.state, e.delay.slope
	}
	var lost int
	var sent, acked rateWindow
	for i := range e.history {
		r := &e.history[i]
		if !r.reported || e.latest.Sub(r.at) > twccWindow {
			continue
		}
		s.packets++
		sent.add(r.at.Sub(e.latest).Microseconds(), r.bytes)
		switch uint16(r.status) {
		case rtcp.TypeTCCPacketNotReceived:
			lost++
		case rtcp.TypeTCCPacketReceivedSmallDelta, rtcp.TypeTCCPacketReceivedLargeDelta:
			if !r.at.Before(e.delay.start) {
				acked.add(r.arrivalUS, r.bytes)
			}
		}
	}
	s.lossMilli = uint32(lost * 1000 / max(1, s.packets))
	s.sentBps, s.ackedBps = sent.bps(), acked.bps()
	return s
}

type rateWindow struct {
	first, last int64
	bytes       uint64
	firstBytes  uint32
}

func (w *rateWindow) add(us int64, bytes uint32) {
	if w.bytes == 0 || us < w.first {
		w.first, w.firstBytes = us, bytes
	}
	if w.bytes == 0 || us > w.last {
		w.last = us
	}
	w.bytes += uint64(bytes)
}

func (w *rateWindow) bps() uint32 {
	if w.last-w.first < 40_000 {
		return 0 // no credible rate from a single burst
	}
	return uint32(min(math.MaxUint32, (w.bytes-uint64(w.firstBytes))*8_000_000/uint64(w.last-w.first)))
}

type delayPoint struct {
	at time.Time
	ms float64
}

type delayTrend struct {
	start, sentAt  time.Time
	arrivalUS      int64
	previous, raw  float64
	groups         int
	points         [24]delayPoint
	n              int
	slope          float64
	state, pending DelayState
	since          time.Time
}

// Compare the leading packets of successive 5 ms send bursts. The median of
// three accumulated delay samples removes isolated scheduler stalls without
// damping a sustained queue ramp. Ignore older groups in reordered reports.
func (d *delayTrend) observe(at time.Time, arrivalUS int64) {
	gap := at.Sub(d.sentAt)
	if d.groups > 0 && gap < 5*time.Millisecond {
		return
	}
	delta := float64(arrivalUS-d.arrivalUS-gap.Microseconds()) / 1000
	if d.groups == 0 || gap > 250*time.Millisecond || math.Abs(delta) > 250 {
		*d = delayTrend{start: at, sentAt: at, arrivalUS: arrivalUS, groups: 1}
		return
	}
	next := d.raw + delta
	if d.groups >= 2 {
		median := d.previous + d.raw + next - min(d.previous, d.raw, next) - max(d.previous, d.raw, next)
		d.regress(delayPoint{d.sentAt, median})
	}
	d.previous, d.raw = d.raw, next
	d.sentAt, d.arrivalUS = at, arrivalUS
	d.groups++
}

func (d *delayTrend) regress(p delayPoint) {
	remove := 0
	for remove < d.n && (d.n-remove == len(d.points) || p.at.Sub(d.points[remove].at) > 250*time.Millisecond) {
		remove++
	}
	if remove > 0 {
		d.n = copy(d.points[:], d.points[remove:d.n])
	}
	d.points[d.n] = p
	d.n++
	span := p.at.Sub(d.points[0].at).Seconds()
	// At the 15 fps floor a 250 ms window may contain just four bursts.
	if d.n < 4 || span < 0.1 {
		d.state, d.pending, d.slope = DelayNormal, DelayNormal, 0
		return
	}
	// Regress accumulated delay (ms) against elapsed send time (s). Center
	// both axes near the last point to retain precision on long sessions.
	var sx, sy, sxx, sxy, syy float64
	for _, q := range d.points[:d.n] {
		x, y := q.at.Sub(p.at).Seconds(), q.ms-p.ms
		sx, sy = sx+x, sy+y
		sxx, sxy, syy = sxx+x*x, sxy+x*y, syy+y*y
	}
	n := float64(d.n)
	cov := sxy - sx*sy/n
	d.slope = cov / (sxx - sx*sx/n)
	// Raise the threshold with residual jitter. A clean ramp has little
	// residual error even with a large slope, so it remains detectable.
	noise := math.Sqrt(max(0, (syy-sy*sy/n-d.slope*cov)/n))
	threshold := 20 + min(80, 2*noise/span)
	candidate := DelayNormal
	if d.slope > threshold {
		candidate = DelayOveruse
	} else if d.slope < -threshold {
		candidate = DelayUnderuse
	}
	if candidate != d.pending {
		d.pending, d.since, d.state = candidate, p.at, DelayNormal
	}
	if p.at.Sub(d.since) >= 25*time.Millisecond {
		d.state = candidate
	}
}
