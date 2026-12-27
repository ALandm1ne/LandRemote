package audio

import "math"

// PlayoutObservation is in 48 kHz source frames, per channel. Cycle identifies
// a single 20 ms allocation, irrespective of the number of device writes.
type PlayoutObservation struct {
	Epoch, Generation, Cycle       uint64
	Contiguous, Prefetched, Target int
	Normal                         bool
}

const (
	maxDriftPPM  = 5000
	maxInventory = 32767 * FrameSamples // largest unambiguous RTP sequence window
)

// DriftController is owned by the playout consumer. Positive ppm consumes
// source frames faster. An abnormal cycle leaves the filtered error alone.
type DriftController struct {
	epoch, generation, cycle uint64
	started                  bool
	smooth                   float64
	ppm                      int
}

func (d *DriftController) Reset() { *d = DriftController{} }

func (d *DriftController) Step(o PlayoutObservation) int {
	if o.Contiguous < 0 || o.Contiguous > maxInventory ||
		o.Prefetched < 0 || o.Prefetched > maxInventory ||
		o.Target < 0 || o.Target > maxInventory || (o.Normal && o.Target == 0) {
		return d.ppm
	}
	if o.Epoch != d.epoch || o.Generation != d.generation {
		*d = DriftController{epoch: o.Epoch, generation: o.Generation}
	}
	if d.started && o.Cycle <= d.cycle {
		return d.ppm
	}
	d.started, d.cycle = true, o.Cycle
	want := 0
	if o.Normal {
		e := float64(o.Contiguous+o.Prefetched-o.Target) / FrameSamples
		d.smooth += (e - d.smooth) / 16
		out := 5000 * (d.smooth - min(.25, max(-.25, d.smooth)))
		want = int(math.Round(min(maxDriftPPM, max(-maxDriftPPM, out))))
	}
	d.ppm += min(100, max(-100, want-d.ppm))
	return d.ppm
}

// The renderer needs at most one additional Opus block for FIR lookahead.
// Keep a small bounded FIFO also accommodating a partially produced block.
type playoutLedger struct {
	blocks      [4]playoutBlock
	count, used int
	pull        PlayoutObservation // inventory before the latest FIR pull
	observation PlayoutObservation // held for the current 960-frame cycle
}

type playoutBlock struct {
	real, discontinuity bool
}

// inventoryLocked snapshots exactly the part of the timeline that can be
// reached without crossing a missing packet or a synthetic source block.
func (j *JitterBuffer) inventoryLocked() PlayoutObservation {
	o := PlayoutObservation{Target: j.currentTarget * FrameSamples}
	for i, block := range j.ledger.blocks[:j.ledger.count] {
		if !block.real {
			return o
		}
		o.Prefetched += FrameSamples
		if i == 0 {
			o.Prefetched -= j.ledger.used
		}
	}
	for seq := j.nextSeq; j.packets[seq] != nil; seq++ {
		o.Contiguous += FrameSamples
	}
	return o
}

// PopForRender transfers one source block to the FIR ledger. Merely pulling
// ahead never advances the control loop. A single renderer owns this API.
func (j *JitterBuffer) PopForRender() ([]byte, PopAction) {
	j.mu.Lock()
	defer j.mu.Unlock()
	l := &j.ledger
	if l.count == len(l.blocks) {
		return nil, PopSilence
	}
	l.pull = j.inventoryLocked()
	discontinuity := j.discontinuity || j.underrunPLC != 0
	payload, action := j.popLocked()
	l.blocks[l.count] = playoutBlock{real: action == PopDecode, discontinuity: discontinuity}
	l.count++
	j.discontinuity = false
	return payload, action
}

// FinishDecode excludes a failed or short primary decode from real inventory.
// Must be called before advancing or pulling another block.
func (j *JitterBuffer) FinishDecode(ok bool) {
	if ok {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if l := &j.ledger; l.count != 0 {
		l.blocks[l.count-1].real = false
	}
}

// AdvancePlayout counts only newly allocated source frames. Rebuilding a
// device tail, retrying a write and retaining FIR history cost no inventory.
func (j *JitterBuffer) AdvancePlayout(frames int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	l := &j.ledger
	if frames <= 0 || frames > l.count*FrameSamples-l.used {
		return
	}
	pull := l.pull
	l.pull = PlayoutObservation{}
	for frames > 0 {
		if l.used == 0 {
			l.observation = pull
			if pull.Target == 0 {
				// Allocating previously prefetched frames with no new pull.
				l.observation = j.inventoryLocked()
			}
		}
		n := min(frames, FrameSamples-l.used)
		// A single FIR run can finish a partial cycle and start another.
		// Subtract only the previous cycle's allocation. Packets arriving
		// during decode must not affect the pre-pull observation.
		if n <= pull.Prefetched {
			pull.Prefetched -= n
		} else {
			pull = PlayoutObservation{}
		}
		frames -= n
		l.used += n
		if l.used == FrameSamples {
			block := l.blocks[0]
			l.observation.Normal = block.real && !block.discontinuity
			j.consumeLocked(l.observation, block.real)
			l.used, l.observation = 0, PlayoutObservation{}
			l.count--
			copy(l.blocks[:l.count], l.blocks[1:l.count+1])
		}
	}
}

// PlayoutUnavailable represents one elapsed 20 ms interval without output.
func (j *JitterBuffer) PlayoutUnavailable() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.consumeLocked(PlayoutObservation{}, false)
}

// DiscardPrefetch drops unallocated input when the same receiver loses its
// FIR history, for example after a device fault. No cycle has elapsed just
// because we discarded a buffer. Freeze on the next allocation instead.
func (j *JitterBuffer) DiscardPrefetch() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ledger.count != 0 || j.drift.started {
		j.discontinuity = true
	}
	j.ledger = playoutLedger{}
}

// ResetPlayout discards the matching render history without dropping network
// packets. The media owner calls Reset or Reprime to also clear the queue.
func (j *JitterBuffer) ResetPlayout() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.resetPlayoutLocked()
}

func (j *JitterBuffer) resetPlayoutLocked() {
	j.ledger = playoutLedger{}
	j.drift.Reset()
	j.discontinuity = false
}

func (j *JitterBuffer) consumeLocked(o PlayoutObservation, primary bool) {
	o.Cycle = j.drift.cycle + 1
	j.drift.Step(o)
	if primary && j.currentTarget > j.cfg.TargetFrames {
		j.cleanFrames++
		if j.cleanFrames >= decayFrames {
			j.currentTarget--
			j.cleanFrames = 0
		}
	}
}
