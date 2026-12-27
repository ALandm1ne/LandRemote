package main

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

type revocationScope uint8

const (
	revokeControl revocationScope = iota + 1
	revokeLogin
	revokeSharing
	revokePair
	revokeSession
)

// ReleaseReceipts records physical completion independently of persistence.
// In particular canceling an agent, pausing a renderer or requesting a display
// change does not establish exit, RenderSink.Done or display readback.
type ReleaseReceipts struct {
	InputNeutral      bool `json:"input_neutral"`
	LockKeysRestored  bool `json:"lock_keys_restored"`
	AgentsExited      bool `json:"agents_exited"`
	CheckpointsPaused bool `json:"checkpoints_paused"`
	AudioDone         bool `json:"audio_done"`
	DisplayReadback   bool `json:"display_readback"`
}

// ObserveAudioDone is called by the cleanup owner with RenderSink.Done().
// Neither cancellation nor a value on an open channel proves completion.
func (r *ReleaseReceipts) ObserveAudioDone(done <-chan struct{}) {
	select {
	case _, open := <-done:
		r.AudioDone = r.AudioDone || !open
	default:
	}
}

func (r ReleaseReceipts) Complete() bool {
	return r.InputNeutral && r.LockKeysRestored && r.AgentsExited &&
		r.CheckpointsPaused && r.AudioDone && r.DisplayReadback
}

type revocationBarrier struct {
	current     atomic.Pointer[ExecutionSnapshot]
	now         func() time.Duration
	stopRenewal func()
	notify      func(ExecutionSnapshot)

	// The writer lock protects publication only. No disk, IPC, worker join or
	// device operation runs under it. Pending writes form a FIFO so a second
	// emergency can immediately fence a grant while an earlier save stalls.
	mu                        sync.Mutex
	closed, failed, exhausted bool
	lastWrite                 chan struct{}
}

func newRevocationBarrier(floor uint64, now func() time.Duration, stopRenewal func(), notify func(ExecutionSnapshot)) *revocationBarrier {
	b := &revocationBarrier{now: now, stopRenewal: stopRenewal, notify: notify}
	b.current.Store(&ExecutionSnapshot{GrantDenyFloor: floor})
	return b
}

// closeLocked retires this binding permanently. Only a new admission against
// verified durable state can grant a new execution epoch.
func (b *revocationBarrier) closeLocked(s ExecutionSnapshot) ExecutionSnapshot {
	b.closed = true
	s.State = executionDisabled
	if s.WorkerEpoch != "" {
		s.State = executionRevoking
	}
	s.Control, s.Login, s.Sharing = false, false, false
	if s.Scope == revokePair || s.Scope == revokeSession {
		s.Paired = false
	}
	s.Receipts = ReleaseReceipts{}
	b.current.Store(&s)
	return s
}

// Both callbacks are nonblocking signals to independent pumps. Receivers
// recheck the latest floor, since a newer restriction may already exist.
func (b *revocationBarrier) signal(s ExecutionSnapshot) {
	if b.stopRenewal != nil {
		b.stopRenewal()
	}
	if b.notify != nil {
		b.notify(s)
	}
}

// Invalidate handles EOF, suspend/resume and loss of a trusted observation.
// It closes execution without inventing a durable policy change.
func (b *revocationBarrier) Invalidate() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	s := b.closeLocked(b.Snapshot())
	b.mu.Unlock()
	b.signal(s)
}

// ApplyDenial receives an authenticated service restriction at the worker.
// Missing intermediate updates are safe. A replay cannot roll back the floor
// or discard receipts for a newer denial. Durability belongs to the service.
func (b *revocationBarrier) ApplyDenial(floor uint64, scope revocationScope) {
	b.mu.Lock()
	s := b.Snapshot()
	if b.closed && floor <= s.GrantDenyFloor {
		b.mu.Unlock()
		return
	}
	s.GrantDenyFloor = max(s.GrantDenyFloor, floor)
	s.Scope = scope
	s = b.closeLocked(s)
	b.mu.Unlock()
	b.signal(s)
}

// Restrict linearizes the local denial before stopping renewal, waking the
// control pump or waiting for storage. persist must durably record the deny
// intent and resulting policy. An uncertain write requires offline recovery.
func (b *revocationBarrier) Restrict(scope revocationScope, persist func(ExecutionSnapshot) error) error {
	b.mu.Lock()
	s := b.Snapshot()
	s.Scope = scope
	if s.GrantDenyFloor == math.MaxUint64 {
		b.failed, b.exhausted = true, true
		s = b.closeLocked(s)
		b.mu.Unlock()
		b.signal(s)
		return errors.New("revocation floor exhausted")
	}
	s.GrantDenyFloor++
	s = b.closeLocked(s)
	previous, done := b.lastWrite, make(chan struct{})
	b.lastWrite = done
	b.mu.Unlock()

	b.signal(s)
	if previous != nil {
		<-previous
	}
	var err error
	if persist == nil || scope < revokeControl || scope > revokeSession {
		err = errors.New("revocation could not be persisted")
	} else {
		err = persist(s)
	}
	b.mu.Lock()
	b.failed = b.failed || err != nil
	if b.lastWrite == done {
		b.lastWrite = nil
	}
	close(done)
	b.mu.Unlock()
	return err
}

// Persisted and Acknowledge are intentionally independent. Neither one
// establishes the process exit proof required to clear Dirty.
func (b *revocationBarrier) Persisted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastWrite == nil && !b.failed
}

// Acknowledge merges only verified receipts for this exact worker and denial.
// It returns true only when all six cleanup owners have reported completion.
func (b *revocationBarrier) Acknowledge(workerEpoch string, floor uint64, r ReleaseReceipts) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.Snapshot()
	if !b.closed || b.exhausted || workerEpoch == "" || s.WorkerEpoch != workerEpoch || s.GrantDenyFloor != floor {
		return false
	}
	a := &s.Receipts
	a.InputNeutral = a.InputNeutral || r.InputNeutral
	a.LockKeysRestored = a.LockKeysRestored || r.LockKeysRestored
	a.AgentsExited = a.AgentsExited || r.AgentsExited
	a.CheckpointsPaused = a.CheckpointsPaused || r.CheckpointsPaused
	a.AudioDone = a.AudioDone || r.AudioDone
	a.DisplayReadback = a.DisplayReadback || r.DisplayReadback
	if a.Complete() {
		s.State = executionDisabled
	}
	b.current.Store(&s)
	return a.Complete()
}
