package audio

import (
	"bytes"
	"sync"

	"github.com/thesyncim/gopus"
)

type Packet struct {
	Seq       uint16
	Timestamp uint32
	Payload   []byte
}

type PopAction int

const (
	PopSilence PopAction = iota
	PopDecode
	PopFEC
	PopPLC
)

type JitterConfig struct{ TargetFrames, MaxFrames, MaxConsecutivePLC int }
type JitterStats struct {
	PacketsReceived, PacketsPlayed, FECFrames, PLCFrames, SilenceFrames uint64
	DroppedLate, DroppedDuplicate, DroppedOverrun                       uint64
}

// JitterBuffer supports a network producer and a playout consumer. Returned
// payloads are immutable and remain valid across subsequent Push and Pop calls.
type JitterBuffer struct {
	mu                       sync.Mutex
	cfg                      JitterConfig
	packets                  map[uint16][]byte
	nextSeq                  uint16
	minSeq                   uint16 // oldest acceptable sequence after playout or overrun
	active, hasMinSeq        bool
	currentTarget, maxTarget int
	primeWaits, cleanFrames  int
	underrunPLC              int // concealment already emitted while waiting for nextSeq
	consecutivePLC           int
	stats                    JitterStats
	underruns, rebuffers     uint64
	overflowDrops            uint64
	drift                    DriftController
	ledger                   playoutLedger
	discontinuity            bool
}

func JitterPolicyConfig(mode string) (JitterConfig, bool) {
	switch mode {
	case "low":
		return JitterConfig{2, 8, 4}, true
	case "balanced":
		return JitterConfig{3, 12, 4}, true
	case "smooth":
		return JitterConfig{5, 16, 4}, true
	}
	return JitterConfig{}, false
}

func NewJitterBuffer(cfg JitterConfig) *JitterBuffer {
	j := &JitterBuffer{packets: make(map[uint16][]byte)}
	j.SetConfig(cfg)
	return j
}

func (j *JitterBuffer) SetConfig(cfg JitterConfig) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if cfg.MaxFrames <= 0 {
		cfg.MaxFrames = 12
	}
	cfg.MaxFrames = min(cfg.MaxFrames, 32767)
	if cfg.TargetFrames <= 0 {
		cfg.TargetFrames = 3
	}
	cfg.TargetFrames = min(cfg.TargetFrames, cfg.MaxFrames)
	if cfg.MaxConsecutivePLC <= 0 {
		cfg.MaxConsecutivePLC = 4
	}
	if cfg != j.cfg {
		j.cleanFrames = 0
	}
	j.cfg = cfg
	j.maxTarget = max(cfg.TargetFrames, min(cfg.MaxFrames-2, cfg.TargetFrames+3))
	j.currentTarget = min(max(j.currentTarget, cfg.TargetFrames), j.maxTarget)
	// Shrink the sequence window as well as the packet count. Otherwise a
	// sparse old queue can exceed the new cap when a gap is filled later.
	trim := 0
	for seq := range j.packets {
		trim = max(trim, int(uint16(seq-j.nextSeq))+1-cfg.MaxFrames)
	}
	for range trim {
		j.discontinuity = true
		if _, ok := j.packets[j.nextSeq]; ok {
			delete(j.packets, j.nextSeq)
			j.stats.DroppedOverrun++
			j.overflowDrops++
		}
		j.nextSeq++
		j.minSeq, j.hasMinSeq = j.nextSeq, true
		j.underrunPLC = 0
	}
}

func (j *JitterBuffer) Push(p Packet) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(p.Payload) == 0 || len(p.Payload) > MaxPacketBytes {
		return
	}
	j.stats.PacketsReceived++
	if _, ok := j.packets[p.Seq]; ok {
		j.stats.DroppedDuplicate++
		return
	}
	if j.hasMinSeq && int16(p.Seq-j.minSeq) < 0 {
		j.stats.DroppedLate++
		return
	}
	if len(j.packets) == 0 && !j.active {
		j.nextSeq = p.Seq
	}
	delta := int(int16(p.Seq - j.nextSeq))
	if delta < 0 {
		// During initial priming an earlier first packet can arrive second.
		for seq := range j.packets {
			if int(uint16(seq-p.Seq)) >= j.cfg.MaxFrames {
				j.stats.DroppedOverrun++
				j.overflowDrops++
				j.cleanFrames = 0
				return
			}
		}
		j.nextSeq = p.Seq
	}
	if delta >= j.cfg.MaxFrames {
		j.discontinuity = true
		drop := delta - j.cfg.MaxFrames + 1
		for seq := range j.packets {
			if int(uint16(seq-j.nextSeq)) < drop {
				delete(j.packets, seq)
				j.overflowDrops++
			}
		}
		j.nextSeq += uint16(drop)
		j.minSeq, j.hasMinSeq = j.nextSeq, true
		j.underrunPLC = 0
		j.cleanFrames = 0
		j.stats.DroppedOverrun += uint64(drop)
	}
	j.packets[p.Seq] = bytes.Clone(p.Payload)
}

// Pop is the synchronous consumer API. Its caller consumes the whole block
// immediately, without carrying any unallocated FIR input across calls.
func (j *JitterBuffer) Pop() ([]byte, PopAction) {
	j.mu.Lock()
	defer j.mu.Unlock()
	o := j.inventoryLocked()
	discontinuity := j.discontinuity || j.underrunPLC != 0
	payload, action := j.popLocked()
	o.Normal = action == PopDecode && !discontinuity
	j.discontinuity = false
	j.consumeLocked(o, action == PopDecode)
	return payload, action
}

func (j *JitterBuffer) popLocked() ([]byte, PopAction) {
	if !j.active {
		if len(j.packets) == 0 {
			j.primeWaits = 0
		} else {
			j.primeWaits++
		}
		if len(j.packets) < j.currentTarget && j.primeWaits < j.currentTarget {
			j.stats.SilenceFrames++
			return nil, PopSilence
		}
		j.active = true
	}
	if len(j.packets) == 0 {
		// Without a later packet there is no evidence that nextSeq was lost.
		if j.underrunPLC == 0 {
			j.underruns++
			j.currentTarget = min(j.currentTarget+1, j.maxTarget)
			j.cleanFrames = 0
		}
		if j.consecutivePLC >= j.cfg.MaxConsecutivePLC {
			return j.idle()
		}
		j.consecutivePLC++
		j.underrunPLC++
		j.stats.PLCFrames++
		return nil, PopPLC
	}
	if _, ok := j.packets[j.nextSeq]; !ok {
		minDelta := uint16(32767)
		for seq := range j.packets {
			minDelta = min(minDelta, seq-j.nextSeq)
		}
		// Credit frames already concealed before the later packet arrived.
		skip := min(int(minDelta), j.underrunPLC)
		j.nextSeq += uint16(skip)
		j.underrunPLC -= skip
		if remaining := minDelta - uint16(skip); remaining > 0 {
			if j.consecutivePLC >= j.cfg.MaxConsecutivePLC {
				j.nextSeq += remaining
				j.minSeq, j.hasMinSeq = j.nextSeq, true
				return j.idle()
			}
			j.consecutivePLC++
			j.nextSeq++
			j.minSeq, j.hasMinSeq = j.nextSeq, true
			j.cleanFrames = 0
			if next := j.packets[j.nextSeq]; gopus.PacketHasLBRR(next) {
				j.stats.FECFrames++
				return next, PopFEC
			}
			j.stats.PLCFrames++
			return nil, PopPLC
		}
	}
	packet := j.packets[j.nextSeq]
	delete(j.packets, j.nextSeq)
	j.nextSeq++
	j.minSeq, j.hasMinSeq = j.nextSeq, true
	j.consecutivePLC, j.underrunPLC = 0, 0
	j.stats.PacketsPlayed++
	return packet, PopDecode
}

func (j *JitterBuffer) idle() ([]byte, PopAction) {
	j.active = false
	j.rebuffers++
	j.cleanFrames = 0
	j.primeWaits, j.consecutivePLC, j.underrunPLC = 0, 0, 0
	j.stats.SilenceFrames++
	return nil, PopSilence
}

func (j *JitterBuffer) Stats() JitterStats {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stats
}

type ReprimeResult struct {
	Discarded int
	MinSeq    uint16
	HasMinSeq bool
}

// Reprime drops the buffered tail within a media epoch. Delayed packets from
// that tail must not start a new talkspurt, even when the queue crosses zero.
func (j *JitterBuffer) Reprime() ReprimeResult {
	j.mu.Lock()
	defer j.mu.Unlock()

	discarded := len(j.packets)
	furthest := -1
	for seq := range j.packets {
		if distance := int(uint16(seq - j.nextSeq)); distance < j.cfg.MaxFrames {
			furthest = max(furthest, distance)
		}
	}
	if furthest >= 0 {
		last := j.nextSeq + uint16(furthest)
		if !j.hasMinSeq || int16(last-j.minSeq) >= 0 {
			j.minSeq, j.hasMinSeq = last+1, true
		}
	}
	j.clearPlayout()
	j.nextSeq = j.minSeq
	return ReprimeResult{Discarded: discarded, MinSeq: j.minSeq, HasMinSeq: j.hasMinSeq}
}

// clearPlayout resets only short-lived state. The caller holds j.mu.
func (j *JitterBuffer) clearPlayout() {
	clear(j.packets)
	j.active = false
	j.currentTarget = j.cfg.TargetFrames
	j.primeWaits, j.cleanFrames, j.consecutivePLC, j.underrunPLC = 0, 0, 0, 0
	j.resetPlayoutLocked()
}

func (j *JitterBuffer) Reset() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.clearPlayout()
	j.nextSeq, j.minSeq, j.hasMinSeq = 0, 0, false
	j.stats = JitterStats{}
	j.underruns, j.rebuffers, j.overflowDrops = 0, 0, 0
}

type JitterSnapshot struct {
	JitterStats
	CurrentTargetFrames, QueuedFrames int
}

func (j *JitterBuffer) Snapshot() JitterSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return JitterSnapshot{j.stats, j.currentTarget, len(j.packets)}
}
