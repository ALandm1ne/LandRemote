package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/winaudio"
)

// Diagnostics are opt-in, local to one playback session and never sent to
// the shared viewer writer. Neither event storage nor the queue holds IDs.
type audioDiagnostic struct {
	Version                                             uint8
	Phase                                               winaudio.RoutePhase
	Reason                                              winaudio.RouteReason
	DeviceSlot, TargetSlot                              uint16
	Stage, RetryMS                                      uint32
	ElapsedMS, DurationMS                               uint64
	RouteSeq, Revision, AppliedRevision, MediaEpoch     uint64
	AttemptID, Generation, WatchGeneration, TopologySeq uint64
	Stalls, Dropped                                     uint64
}

type audioDiagnostics struct {
	start     time.Time
	inbox     chan audioDiagnostic
	dropped   atomic.Uint64
	slotMu    sync.Mutex
	slots     map[string]uint16
	historyMu sync.Mutex
	history   [4096]audioDiagnostic
	count     uint64
}

func newAudioDiagnostics() *audioDiagnostics {
	return &audioDiagnostics{start: time.Now(), inbox: make(chan audioDiagnostic, 256), slots: make(map[string]uint16)}
}

func (d *audioDiagnostics) slot(id string) uint16 {
	if id == "" {
		return 0
	}
	if n := d.slots[id]; n != 0 {
		return n
	}
	if len(d.slots) >= 64 || !validOutputID(id) {
		return 65
	}
	n := uint16(len(d.slots) + 1)
	d.slots[id] = n
	return n
}

// Called by both the render owner and the independent heartbeat. Contention
// or a full queue costs one diagnostic, never a blocked render callback.
func (d *audioDiagnostics) enqueue(e winaudio.RenderEvent) {
	if d == nil {
		return
	}
	if !d.slotMu.TryLock() {
		d.dropped.Add(1)
		return
	}
	r := e.Snapshot
	device, target := d.slot(r.ActiveID), d.slot(r.RequestedID)
	d.slotMu.Unlock()
	event := audioDiagnostic{
		Version: 1, Phase: r.Phase, Reason: r.Reason, DeviceSlot: device, TargetSlot: target,
		Stage: e.Stage, RetryMS: r.RetryAfterMS,
		ElapsedMS:  uint64(max(0, e.At.Sub(d.start).Milliseconds())),
		DurationMS: uint64(max(0, e.Elapsed.Milliseconds())),
		RouteSeq:   r.Seq, Revision: r.Revision, AppliedRevision: r.AppliedRevision, MediaEpoch: e.MediaEpoch,
		AttemptID: r.AttemptID, Generation: r.Generation, WatchGeneration: r.WatchGeneration,
		TopologySeq: r.TopologySeq, Stalls: r.Stalls, Dropped: d.dropped.Load(),
	}
	select {
	case d.inbox <- event:
	default:
		d.dropped.Add(1)
	}
}

func (d *audioDiagnostics) collect(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case e := <-d.inbox:
			d.historyMu.Lock()
			d.history[d.count%uint64(len(d.history))] = e
			d.count++
			d.historyMu.Unlock()
		}
	}
}
