package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
)

// Bound to exactly one supervisor and worker lifetime. The catalog is a
// projection only. No authorization survives a lost heartbeat, an admission
// change, a desktop transition or a new policy generation.
type serviceUpdates struct {
	ctx          context.Context
	a            *workbenchAuthority
	catalog      atomic.Pointer[serviceCatalog]
	displayUntil atomic.Int64
	probedAt     atomic.Int64
	displayEpoch atomic.Uint64
	probeEpoch   uint64 // authenticated heartbeat thread only
	remoteUntil  atomic.Int64
	active       atomic.Pointer[serviceOperation]
	ticketMu     sync.Mutex
	ticket       *serviceTicket
}

type serviceCatalog struct {
	release *serviceRelease
	reason  string
}

func newServiceUpdates(ctx context.Context, a *workbenchAuthority) *serviceUpdates {
	u := &serviceUpdates{ctx: ctx, a: a}
	if !b2TrustAvailable() || winupdate.ServiceUpdateBuild != currentAppVersion() || winupdate.ReleasePublicKeys != defaultUpdatePublicKey {
		return nil
	}
	a.control.join.Go(u.discover)
	a.control.join.Go(u.reportHealth)
	a.control.join.Go(u.observeUpdatePolicy)
	return u
}

// Unlike the catalog refresh, revocation must take effect before the next
// authorization. An expired observation never counts as an idle desktop.
func (u *serviceUpdates) observeUpdatePolicy() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-tick.C:
			c := u.catalog.Load()
			if c == nil || c.release == nil {
				continue
			}
			at := windows.DurationSinceBoot()
			p, err := readUpdatePolicy()
			allowed := err == nil && p == c.release.policy && p.Silent
			remote := allowed && p.Remote && officialRemoteUpdateBuild == currentAppVersion() && winupdate.RemoteServiceDesktopReady()
			if remote {
				u.remoteUntil.Store(int64(at + 2*time.Second))
			} else {
				u.remoteUntil.Store(0)
			}
			if op := u.active.Load(); op != nil && (!allowed || op.owner == nil && !remote) {
				op.stop()
			}
		}
	}
}

func (u *serviceUpdates) reportHealth() {
	tick := time.NewTicker(winservice.WorkerLeaseInterval)
	defer tick.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-tick.C:
			s := u.a.control.gate.Snapshot()
			now := windows.DurationSinceBoot()
			if s.State == executionDisabled && s.Session == "" && u.a.workerReady(s, now) &&
				now < time.Duration(u.displayUntil.Load()) && winupdate.ReportServiceHealth(currentAppVersion()) == nil {
				return
			}
		}
	}
}

func (u *serviceUpdates) discover() {
	var last machineUpdatePolicy
	for u.ctx.Err() == nil {
		p, err := readUpdatePolicy()
		c := &serviceCatalog{}
		retry := time.Minute
		switch {
		case errors.Is(err, winupdate.ErrServiceUnsupported):
			c.reason = "disabled"
		case err != nil || p.Revision < last.Revision || p.Revision == last.Revision && p != last:
			c.reason = "invalid"
		default:
			last = p
			if !p.Silent {
				c.reason = "disabled"
				break
			}
			ctx, cancel := context.WithTimeout(u.ctx, 90*time.Second)
			client := serviceDownloader(ctx)
			r, err := serviceDiscovery(ctx, client, p)
			client.client.CloseIdleConnections()
			cancel()
			if err == nil {
				err = winupdate.ServiceUpgradeReady(currentAppVersion(), r.candidate.Version)
			}
			switch {
			case errors.Is(err, winupdate.ErrServiceUnsupported):
				c.reason = "disabled"
			case err != nil:
				c.reason = "invalid"
			default:
				c.release = r
				retry = 15 * time.Minute
			}
		}
		u.catalog.Store(c)
		timer := time.NewTimer(retry)
		select {
		case <-u.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (u *serviceUpdates) current() (*serviceRelease, string) {
	if u == nil {
		return nil, "disabled"
	}
	c := u.catalog.Load()
	if c == nil {
		return nil, "checking"
	}
	if c.reason != "" {
		return nil, c.reason
	}
	if c.release == nil || !time.Now().Before(c.release.expires) {
		return nil, "checking"
	}
	if windows.DurationSinceBoot() >= time.Duration(u.displayUntil.Load()) {
		return nil, "display"
	}
	return c.release, ""
}

func (r *serviceRelease) remote() remoteUpdateCandidate {
	if r == nil || !r.policy.Remote || !r.policy.Silent || officialRemoteUpdateBuild != currentAppVersion() {
		return remoteUpdateCandidate{}
	}
	c := r.candidate
	return remoteUpdateCandidate{TargetVersion: c.Version, ReleaseID: c.CandidateID, SecurityCritical: c.SecurityCritical}
}

func remoteUpdateGrant(s ExecutionSnapshot, now time.Duration) bool {
	return s.validAt(now) && s.Control && !s.Login && s.Desktop == hostaccess.UserDesktop &&
		manageipc.ValidID(s.Session) && manageipc.ValidNonce(s.Peer)
}

func sameUpdateGrant(a, b ExecutionSnapshot) bool {
	a.Lease = b.Lease
	return a == b
}

type serviceOperation struct {
	manager            *serviceUpdates
	release            *serviceRelease
	grant              ExecutionSnapshot
	admission, display uint64
	requestID, id      string
	owner              func() bool // local: revalidate the same authenticated caller and pipe
	activity           *winsecurestore.Activity
	ctx                context.Context
	stop               context.CancelFunc
	phase              atomic.Pointer[workerUpdateResult]
	drain              chan struct{}
	released           atomic.Bool
	confirming         atomic.Bool
}

func (u *serviceUpdates) reserve(r *serviceRelease, s ExecutionSnapshot, revision uint64, id string, owner func() bool) (*serviceOperation, error) {
	a, w := u.a, u.a.control
	now := windows.DurationSinceBoot()
	if !w.admission.TryLock() {
		return nil, manageipc.ErrBusy
	}
	defer w.admission.Unlock()
	active := w.gate.Snapshot()
	if !sameUpdateGrant(s, active) || !a.workerReady(active, now) || a.viewers.active.Load() != nil || a.activity.Load() != revision ||
		owner == nil && (!remoteUpdateGrant(active, now) || w.activity == nil || r.remote().ReleaseID == "") ||
		owner != nil && (s.State != executionDisabled || s.Session != "" || w.activity != nil) {
		return nil, manageipc.ErrAccessDenied
	}
	ctx, cancel := context.WithTimeout(u.ctx, 16*time.Minute)
	op := &serviceOperation{manager: u, release: r, grant: s, admission: revision, display: u.displayEpoch.Load(),
		requestID: id, id: manageipc.NewID(), owner: owner, activity: w.activity, ctx: ctx, stop: cancel, drain: make(chan struct{}, 1)}
	op.publish("preparing")
	if !u.active.CompareAndSwap(nil, op) {
		cancel()
		return nil, manageipc.ErrBusy
	}
	return op, nil
}

func (op *serviceOperation) publish(phase string) {
	op.phase.Store(&workerUpdateResult{Request: op.requestID, Operation: op.id, Phase: phase})
}

// All network, registry, file and helper operations run off the renewal
// loop. Only take admission for checking the exact owner of the S0 lease.
func (op *serviceOperation) authorize() error {
	u := op.manager
	a, w := u.a, u.a.control
	// The executor requests final authorization after obtaining X0. Wait
	// outside admission for a complete worker observation started after
	// that request. A stale heartbeat cannot satisfy this barrier.
	if op.confirming.Load() && !op.freshDisplay() {
		return manageipc.ErrAccessDenied
	}
	p, err := readUpdatePolicy()
	if err != nil || p != op.release.policy || !p.Silent || op.owner == nil && (!p.Remote || !winupdate.RemoteServiceDesktopReady()) {
		return manageipc.ErrAccessDenied
	}
	login, err := winservice.ActiveConsoleUser()
	if err != nil || login != w.user || !w.gate.Persisted() || op.ctx.Err() != nil ||
		op.owner != nil && !op.owner() {
		return manageipc.ErrAccessDenied
	}
	d := w.writer.latest.Load()
	if d.Pending != "" || d.PendingScope != 0 || d.Floor != op.grant.GrantDenyFloor || !currentMatches(a.store, d.Current) ||
		op.owner == nil && (d.Policy.Revision != op.grant.PolicyRevision || d.controllerBlocked(op.grant.Peer) ||
			d.Policy.Policies[managedstate.ControllerPolicy].Revoked || a.public.Load() != &w.state) {
		return manageipc.ErrAccessDenied
	}
	dir := serviceDisplayDir()
	if dir == "" || !displayJournalsClear(dir) {
		return manageipc.ErrAccessDenied
	}
	w.admission.Lock()
	defer w.admission.Unlock()
	r, _ := u.current()
	now := windows.DurationSinceBoot()
	s := w.gate.Snapshot()
	expected := op.activity
	if op.released.Load() {
		expected = nil
	}
	if r == nil || r.candidate != op.release.candidate || r.digest != op.release.digest || r.policy != p ||
		!sameUpdateGrant(s, op.grant) || !a.workerReady(s, now) || op.owner == nil && !remoteUpdateGrant(s, now) ||
		u.displayEpoch.Load() != op.display || w.activity != expected || a.viewers.active.Load() != nil ||
		a.activity.Load() != op.admission || u.active.Load() != op || op.ctx.Err() != nil {
		return manageipc.ErrAccessDenied
	}
	return nil
}

func (op *serviceOperation) freshDisplay() bool {
	start := windows.DurationSinceBoot()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		now := windows.DurationSinceBoot()
		u := op.manager
		if op.ctx.Err() != nil || now-start >= 2*time.Second || u.displayEpoch.Load() != op.display ||
			now >= time.Duration(u.displayUntil.Load()) {
			return false
		}
		if at := time.Duration(u.probedAt.Load()); at > start && at <= now {
			return true
		}
		select {
		case <-op.ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

func (op *serviceOperation) finish(committed bool) {
	op.stop()
	if !committed {
		op.manager.active.CompareAndSwap(op, nil)
	}
}

func (u *serviceUpdates) remoteActive(s ExecutionSnapshot) bool {
	if u == nil {
		return false
	}
	op := u.active.Load()
	return op != nil && op.owner == nil && sameUpdateGrant(s, op.grant)
}

func (op *serviceOperation) releaseSession() error {
	if op.owner != nil || op.activity == nil || op.authorize() != nil {
		return manageipc.ErrAccessDenied
	}
	w := op.manager.a.control
	w.admission.Lock()
	defer w.admission.Unlock()
	if w.activity != op.activity || op.released.Load() || !sameUpdateGrant(w.gate.Snapshot(), op.grant) || op.ctx.Err() != nil {
		return manageipc.ErrAccessDenied
	}
	if err := (ownedActivity{op.activity, w}).Close(); err != nil {
		w.gate.Invalidate()
		return err
	}
	op.released.Store(true)
	return nil
}

func (op *serviceOperation) runRemote() {
	committed := false
	defer func() {
		if !committed {
			op.publish("failed")
		}
		// Keep the terminal result until it has been seen, or the authenticated
		// worker has gone away. Never retry an indeterminate handoff.
		if !committed {
			select {
			case <-op.ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
		if committed {
			// The worker normally retires immediately after the signed BYE.
			// A lost receipt must not leave an executable grant across SCM stop.
			select {
			case <-op.manager.ctx.Done():
			case <-time.After(time.Second):
			}
		}
		op.finish(committed)
		if op.released.Load() {
			op.manager.a.host.retireSession(op.grant)
		}
	}()
	tx, err := op.prepare()
	if err != nil {
		return
	}
	defer tx.Abort()
	if op.authorize() != nil {
		return
	}
	op.publish("prepared")
	select {
	case <-op.ctx.Done():
		return
	case <-time.After(30 * time.Second):
		return
	case <-op.drain:
	}
	if op.releaseSession() != nil {
		return
	}
	op.publish("committing")
	ctx, cancel := context.WithTimeout(op.ctx, time.Minute)
	defer cancel()
	op.confirming.Store(true)
	err = tx.Commit(ctx)
	committed = err == nil || errors.Is(err, winupdate.ErrCommitUnknown)
	if err == nil {
		op.publish("committed")
	} else if committed {
		op.publish("unknown")
	}
}
