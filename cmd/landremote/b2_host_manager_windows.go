package main

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winservice"
)

// Carried only in the authenticated supervisor's state.snapshot. The grant
// itself remains an ExecutionSnapshot, never a flag in this optional frame.
type b2HostFrame struct {
	Current managedstate.CurrentGeneration `json:"current"`
	Peers   uint64                         `json:"peers,string"`
	Reply   string                         `json:"reply,omitempty"`
	Denied  bool                           `json:"denied,omitempty"`
}

const (
	hostControl  = "host-control-v1"
	hostRead     = "host-read-v1"
	hostRenew    = "host-renew-v1"
	hostEnded    = "host-ended-v1"
	hostTerminal = "host-terminal-v1"
	hostRequest  = "host-request-v1"
)

type b2HostRequest struct {
	id, peer, session, op string
}

func (q b2HostRequest) appendTo(reply *manageipc.Reply) {
	reply.Body.Page = append(reply.Body.Page,
		manageipc.Projection{ID: q.session, Status: q.op, Revision: reply.Revision},
		manageipc.Projection{ID: q.peer, Status: "host-peer-v1", Revision: reply.Revision},
		manageipc.Projection{ID: q.id, Status: hostRequest, Revision: reply.Revision})
}

func b2HostIntent(page []manageipc.Projection, s ExecutionSnapshot) (b2HostRequest, bool) {
	var q b2HostRequest
	if len(page) != 3 || page[2].Status != hostRequest || page[1].Status != "host-peer-v1" ||
		!manageipc.ValidID(page[2].ID) || !cacheHex(page[1].ID, 64) || !manageipc.ValidID(page[0].ID) ||
		page[0].Revision != s.GrantDenyFloor || page[1].Revision != s.GrantDenyFloor || page[2].Revision != s.GrantDenyFloor {
		return q, false
	}
	q = b2HostRequest{page[2].ID, page[1].ID, page[0].ID, page[0].Status}
	switch q.op {
	case hostControl, hostRead:
		return q, s.State == executionDisabled && s.Session == "" && s.Scope == 0
	case hostRenew, hostEnded, hostTerminal:
		return q, s.State == executionEnabled && s.Session == q.session && s.Peer == q.peer && s.Scope == 0
	}
	return q, false
}

type b2HostManager struct {
	a       *workbenchAuthority
	allowed func() bool
	once    sync.Once
	until   atomic.Int64
	retire  sync.Once
	mu      sync.Mutex
	last    b2HostRequest
	result  string
	denied  bool
}

func newB2HostManager(a *workbenchAuthority, allowed func() bool, displayDir string) *b2HostManager {
	if a == nil || a.updates == nil || allowed == nil || !filepath.IsAbs(displayDir) || displayDir != serviceDisplayDir() {
		return nil
	}
	return &b2HostManager{a: a, allowed: allowed}
}

// Never perform registry, SCM or store I/O in the lease sender. A stalled
// policy observation expires just like the authenticated worker lease.
func (m *b2HostManager) observePolicy() {
	tick := time.NewTicker(winservice.WorkerLeaseInterval)
	defer tick.Stop()
	for m.a.ctx.Err() == nil {
		now := windows.DurationSinceBoot()
		var until time.Duration
		if m.allowed() {
			until = now + winservice.WorkerLeaseMaxAge
		}
		m.until.Store(int64(until))
		select {
		case <-m.a.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *b2HostManager) retireSession(s ExecutionSnapshot) {
	// Stop renewal between invocations, preserving the duplex channel for
	// worker.restrict and its six resource receipts. S0 stays service-owned.
	w := m.a.control
	m.retire.Do(func() {
		w.join.Go(func() {
			w.send.Lock()
			defer w.send.Unlock()
			current := w.gate.Snapshot()
			if current.Session == s.Session && current.WorkerEpoch == s.WorkerEpoch && current.Scope == 0 {
				w.gate.ApplyDenial(current.GrantDenyFloor, revokeSession)
			}
		})
	})
}

func (m *b2HostManager) frame(s ExecutionSnapshot, viewer bool) *b2HostFrame {
	if m == nil || viewer || s.Session == "" && m.a.updates != nil && m.a.updates.active.Load() != nil {
		return nil
	}
	a, w := m.a, m.a.control
	m.once.Do(func() { w.join.Go(m.observePolicy) })
	d := w.writer.latest.Load()
	if windows.DurationSinceBoot() >= time.Duration(m.until.Load()) || d.Floor != s.GrantDenyFloor ||
		d.Pending != "" || d.PendingScope != 0 || a.public.Load() != &w.state || !w.gate.Persisted() {
		if s.Session != "" {
			m.retireSession(s)
		}
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.Session == "" && (m.last.id == "" || m.result != "") && w.gate.Snapshot().Session == "" {
		// Pairing and approval own admission exclusively. Stop any idle
		// listener before allowing it to share the same machine identity.
		if !w.admission.TryLock() {
			return nil
		}
		busy := w.activity != nil
		w.admission.Unlock()
		if busy {
			return nil
		}
	}
	return &b2HostFrame{Current: d.Current, Peers: w.state.Peers.Revision, Reply: m.result, Denied: m.denied}
}

func (m *b2HostManager) accept(ctx context.Context, frame managedViewFrame, ack *manageipc.Reply) bool {
	page := ack.Body.Page
	if len(page) == 0 || page[len(page)-1].Status != hostRequest {
		return true
	}
	if m == nil || frame.Host == nil || frame.Viewer != nil || len(page) < 3 {
		return false
	}
	s := frame.ExecutionSnapshot
	q, ok := b2HostIntent(page[len(page)-3:], s)
	if !ok || ctx.Err() != nil || !s.Lease.ValidAt(windows.DurationSinceBoot()) {
		return false
	}
	ack.Body.Page = page[:len(page)-3]
	if q.op == hostEnded || q.op == hostTerminal {
		if q.op == hostTerminal || !m.a.updates.remoteActive(s) {
			m.retireSession(s)
		}
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last.id == q.id {
		return m.last == q
	}
	if m.last.id != "" && m.result == "" {
		return false
	}
	m.last, m.result, m.denied = q, "", false
	m.a.control.join.Go(func() {
		ok := m.grant(ctx, frame, q)
		m.mu.Lock()
		m.result, m.denied = q.id, !ok
		m.mu.Unlock()
	})
	return true
}

func (m *b2HostManager) grant(ctx context.Context, frame managedViewFrame, q b2HostRequest) bool {
	a, w := m.a, m.a.control
	d := w.writer.latest.Load()
	s := frame.ExecutionSnapshot
	user, err := winservice.ActiveConsoleUser()
	if err != nil || user != w.user || ctx.Err() != nil || !m.allowed() || !a.workerReady(s, windows.DurationSinceBoot()) ||
		a.updates != nil && a.updates.active.Load() != nil ||
		a.public.Load() != &w.state || !w.gate.Persisted() || d.Current != frame.Host.Current || d.Floor != s.GrantDenyFloor ||
		d.Pending != "" || d.PendingScope != 0 || a.viewers.active.Load() != nil || !currentMatches(a.store, d.Current) {
		return false
	}
	paired, control, _ := controllerCeiling(w.state, q.peer)
	if !paired || d.controllerBlocked(q.peer) || q.op == hostControl && (!control || d.Policy.Policies[managedstate.ControllerPolicy].Revoked) {
		return false
	}
	reconnect := q.op == hostRenew
	if !reconnect {
		// A worker is retired after its sole binding. The observed ordinary
		// desktop and worker lifetime cannot be reused for a second session.
		s = ExecutionSnapshot{Actor: w.user.UserSID, Session: q.session, Peer: q.peer, ActiveSince: time.Now().Unix(),
			ServiceEpoch: w.serviceEpoch, WorkerEpoch: w.worker.WorkerEpoch, ConsoleEpoch: w.consoleEpoch,
			DesktopEpoch: uint64(s.Lease.IssuedAt), Desktop: hostaccess.UserDesktop,
			PolicyRevision: d.Policy.Revision, SharingRevision: 1, PeerRevision: w.state.Peers.Revision,
			GrantRevision: w.worker.ProcessCreated, GrantDenyFloor: d.Floor, Paired: true, Control: q.op == hostControl,
			State: executionEnabled}
	}
	s.Lease = winservice.WorkerLease{}
	if w.admit(a.store, a.updates, s, reconnect, func() error {
		// A failed reconnect cannot claim a synchronous drain. The final
		// authenticated restriction and process exit own recovery.
		return winservice.ErrRunState
	}) != nil {
		return false
	}
	a.activity.Add(1)
	return true
}
