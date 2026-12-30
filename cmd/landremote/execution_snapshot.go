package main

import (
	"time"

	"landremote/internal/hostaccess"
	"landremote/internal/winservice"
)

type executionState uint8

const (
	executionDisabled executionState = iota
	executionRevoking
	executionEnabled
)

type executionAction uint8

const (
	executeInput executionAction = iota + 1
	executeSAS
	executeDisplay
	executeSharing
	executeFilePublish
	executeVideo
)

// ExecutionSnapshot is a value-only projection for one authenticated binding.
// No callbacks, mutable documents or references to the service store cross
// the publication boundary. A copy conveys no authority after its lease.
type ExecutionSnapshot struct {
	Actor           string                 `json:"actor"`
	Session         string                 `json:"session"`
	ActiveSince     int64                  `json:"active_since,string,omitzero"`
	Peer            string                 `json:"peer"`
	ServiceEpoch    string                 `json:"service_epoch"`
	WorkerEpoch     string                 `json:"worker_epoch"`
	ConsoleEpoch    uint64                 `json:"console_epoch,string"`
	DesktopEpoch    uint64                 `json:"desktop_epoch,string"`
	Desktop         hostaccess.Desktop     `json:"desktop"`
	PolicyRevision  uint64                 `json:"policy_revision,string"`
	SharingRevision uint64                 `json:"sharing_revision,string"`
	PeerRevision    uint64                 `json:"peer_revision,string"`
	GrantRevision   uint64                 `json:"grant_revision,string"`
	GrantDenyFloor  uint64                 `json:"grant_deny_floor,string"`
	Paired          bool                   `json:"paired"`
	Control         bool                   `json:"control"`
	Login           bool                   `json:"login"`
	Sharing         bool                   `json:"sharing"`
	Lease           winservice.WorkerLease `json:"lease"`
	State           executionState         `json:"state"`
	Scope           revocationScope        `json:"scope"`
	Receipts        ReleaseReceipts        `json:"receipts"`
}

func (s ExecutionSnapshot) validAt(now time.Duration) bool {
	return s.State == executionEnabled && s.Scope == 0 && s.Receipts == (ReleaseReceipts{}) &&
		s.Actor != "" && s.Session != "" && s.Peer != "" && s.Paired &&
		s.ConsoleEpoch != 0 && s.DesktopEpoch != 0 &&
		(s.Desktop == hostaccess.UserDesktop || s.Desktop == hostaccess.LoginScreen) &&
		s.PolicyRevision != 0 && s.SharingRevision != 0 && s.PeerRevision != 0 &&
		s.GrantRevision != 0 && s.GrantDenyFloor != 0 &&
		s.ServiceEpoch == s.Lease.ServiceEpoch && s.WorkerEpoch == s.Lease.WorkerEpoch &&
		s.Lease.ValidAt(now)
}

func (s ExecutionSnapshot) allows(action executionAction, now time.Duration) bool {
	if !s.validAt(now) {
		return false
	}
	ordinary := s.Desktop == hostaccess.UserDesktop
	switch action {
	case executeInput:
		return s.Control && (ordinary || s.Login)
	case executeSAS:
		return s.Control && s.Login
	case executeDisplay:
		return ordinary && s.Control
	case executeSharing, executeFilePublish:
		return ordinary && s.Control && s.Sharing
	case executeVideo:
		return ordinary || s.Control && s.Login
	}
	return false
}

// BindWorker pins the supervisor's process epoch before any session is granted.
// Even a denial during bootstrap must address exactly this worker.
func (b *revocationBarrier) BindWorker(serviceEpoch, workerEpoch string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.Snapshot()
	if b.closed || serviceEpoch == "" || workerEpoch == "" || s.State != executionDisabled {
		return false
	}
	if s.WorkerEpoch != "" {
		return s.ServiceEpoch == serviceEpoch && s.WorkerEpoch == workerEpoch
	}
	s.ServiceEpoch, s.WorkerEpoch = serviceEpoch, workerEpoch
	b.current.Store(&s)
	return true
}

// PublishStandby carries the authenticated floor before first admission.
// No peer, session or grant may be smuggled into a standby heartbeat.
func (b *revocationBarrier) PublishStandby(s ExecutionSnapshot) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.Snapshot()
	want := ExecutionSnapshot{ServiceEpoch: old.ServiceEpoch, WorkerEpoch: old.WorkerEpoch,
		GrantDenyFloor: s.GrantDenyFloor, Lease: s.Lease}
	if b.closed || b.now == nil || old.State != executionDisabled || s != want ||
		s.GrantDenyFloor == 0 || s.GrantDenyFloor < old.GrantDenyFloor ||
		s.ServiceEpoch != s.Lease.ServiceEpoch || s.WorkerEpoch != s.Lease.WorkerEpoch {
		return false
	}
	now := b.now()
	if !s.Lease.ValidAt(now) || old.Lease.WorkerEpoch != "" && !s.Lease.Renews(old.Lease, now) {
		return false
	}
	b.current.Store(&s)
	return true
}

// heartbeat is the sole service-side publisher of lease timestamps. Reading
// the grant and advancing its lease under one lock prevents a late standby
// tick from overwriting a concurrent admission.
func (b *revocationBarrier) heartbeat(lease winservice.WorkerLease) (ExecutionSnapshot, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.Snapshot()
	if b.closed || b.now == nil || s.GrantDenyFloor == 0 || s.Scope != 0 ||
		lease.ServiceEpoch != s.ServiceEpoch || lease.WorkerEpoch != s.WorkerEpoch {
		return ExecutionSnapshot{}, false
	}
	now := b.now()
	if !lease.ValidAt(now) || s.Lease.WorkerEpoch != "" && !lease.Renews(s.Lease, now) {
		return ExecutionSnapshot{}, false
	}
	s.Lease = lease
	b.current.Store(&s)
	return s, true
}

// registerGrant runs while S1 and S0 are held. A session can use only the
// current pump's remaining lease. A reconnect cannot alter the binding.
func (b *revocationBarrier) registerGrant(s ExecutionSnapshot, reconnect bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.Snapshot()
	if b.closed || b.now == nil || old.GrantDenyFloor != s.GrantDenyFloor ||
		old.ServiceEpoch != s.ServiceEpoch || old.WorkerEpoch != s.WorkerEpoch ||
		s.Lease != (winservice.WorkerLease{}) {
		return false
	}
	s.Lease = old.Lease
	if !s.validAt(b.now()) || reconnect && old != s || !reconnect && old.State != executionDisabled {
		return false
	}
	b.current.Store(&s)
	return true
}

// Publish accepts the initial authenticated grant or a heartbeat for exactly
// that grant. A different binding requires fresh admission. In particular a
// delayed heartbeat can neither undo a denial nor resurrect an expired lease.
func (b *revocationBarrier) Publish(s ExecutionSnapshot) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.Snapshot()
	if b.closed || b.now == nil || s.GrantDenyFloor < old.GrantDenyFloor ||
		old.WorkerEpoch != "" && (s.ServiceEpoch != old.ServiceEpoch || s.WorkerEpoch != old.WorkerEpoch) {
		return false
	}
	now := b.now()
	if !s.validAt(now) || old.Lease.WorkerEpoch != "" && !s.Lease.Renews(old.Lease, now) {
		return false
	}
	if old.State == executionEnabled {
		old.Lease = s.Lease
		if old != s {
			return false
		}
	}
	b.current.Store(&s)
	return true
}

func (b *revocationBarrier) Snapshot() ExecutionSnapshot {
	if s := b.current.Load(); s != nil {
		return *s
	}
	return ExecutionSnapshot{}
}

// Allows is the last local gate before a new operation. The control pump
// can be stalled indefinitely and this check still expires on time.
func (b *revocationBarrier) Allows(action executionAction) bool {
	if b.now == nil {
		return false
	}
	now := b.now()
	s := b.current.Load()
	return s != nil && s.allows(action, now)
}
