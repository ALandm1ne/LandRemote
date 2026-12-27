package main

import (
	"context"
	"sync"
	"time"
)

type audioCommitStage uint8

const (
	commitStart audioCommitStage = iota + 1
	commitRead
	commitEnqueue
	commitEncode
	commitWriteRTP
	commitGap
)

type audioCommitState uint8

const (
	commitActive audioCommitState = iota + 1
	commitRevoking
	commitRevoked
)

const hostAudioLeaseDuration = 200 * time.Millisecond
const hostAudioVerifyInterval = 100 * time.Millisecond

// One gate per grant. time.Now supplies a monotonic component. Deadlines
// start at the beginning of verification, never when a slow probe returns.
type audioCommitGate struct {
	mu               sync.Mutex
	ctx              context.Context
	now              func() time.Time
	until            time.Time
	generation       uint64
	state            audioCommitState
	inFlight         int
	native           bool
	revoked, drained chan struct{}
	reason           hostAudioReason
	afterEnter       func(audioCommitStage) // optional deterministic barrier, outside mu
}

func newAudioCommitGate(ctx context.Context, generation uint64, now func() time.Time, verified time.Time) *audioCommitGate {
	return &audioCommitGate{ctx: ctx, generation: generation, now: now, until: verified.Add(hostAudioLeaseDuration),
		state: commitActive, revoked: make(chan struct{}), drained: make(chan struct{})}
}

func (g *audioCommitGate) validLocked() bool {
	if g.state != commitActive {
		return false
	}
	if !g.now().Before(g.until) {
		g.revokeLocked("expired")
	} else if g.ctx.Err() != nil {
		g.revokeLocked(audioEpochEnded)
	}
	return g.state == commitActive
}

func (g *audioCommitGate) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.validLocked()
}

// Concurrent Start validation and ticker probes may finish out of order.
// A late observation cannot renew an expired or already revoked grant.
func (g *audioCommitGate) renew(observed time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.validLocked() {
		return false
	}
	if until := observed.Add(hostAudioLeaseDuration); until.After(g.until) {
		g.until = until
	}
	return true
}

func (g *audioCommitGate) TryEnter(stage audioCommitStage, generation uint64) (leave func(), ok bool) {
	g.mu.Lock()
	if stage < commitStart || stage > commitGap || generation == 0 || generation != g.generation || !g.validLocked() {
		g.mu.Unlock()
		return nil, false
	}
	g.inFlight++
	g.mu.Unlock()
	if g.afterEnter != nil {
		g.afterEnter(stage)
	}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		g.inFlight--
		g.finishLocked()
		g.mu.Unlock()
	}), true
}

// Attach before preparing capture. Even when no ticket is outstanding,
// revocation must wait for native close and the codec owner's exit.
func (g *audioCommitGate) attach() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.validLocked() || g.native {
		return false
	}
	g.native = true
	return true
}

func (g *audioCommitGate) nativeClosed() {
	g.mu.Lock()
	g.native = false
	g.finishLocked()
	g.mu.Unlock()
}

func (g *audioCommitGate) finishLocked() {
	if g.state == commitRevoking && g.inFlight == 0 && !g.native {
		g.state = commitRevoked
		close(g.drained)
	}
}

func (g *audioCommitGate) revokeLocked(reason hostAudioReason) {
	if g.state == commitActive {
		g.state = commitRevoking
		g.reason = reason
		close(g.revoked)
		g.finishLocked()
	}
}

// Never join here. PC close may be needed to unblock an admitted write.
func (g *audioCommitGate) beginRevoke(reason hostAudioReason) {
	g.mu.Lock()
	g.revokeLocked(reason)
	g.mu.Unlock()
}
