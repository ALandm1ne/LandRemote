package main

import (
	"context"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/displayobserve"
	"landremote/internal/manageipc"
	"landremote/internal/windisplay"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
)

// The B2 authenticated, sequenced snapshot already pins the worker, console,
// grant, SID, deny floor and lease. A worker never submits release metadata.
type workerUpdateFrame struct {
	Version   string              `json:"target,omitempty"`
	Candidate string              `json:"candidate,omitempty"`
	Critical  bool                `json:"critical,omitempty"`
	Result    *workerUpdateResult `json:"result,omitempty"`
}

type workerUpdateResult struct {
	Request   string `json:"request"`
	Operation string `json:"operation"`
	Phase     string `json:"phase"`
}

const (
	updateProbeOK     = "update-display-v1"
	updateProbeFailed = "update-unsafe-v1"
	updatePrepare     = "update-prepare-v1"
	updateDrained     = "update-drained-v1"
	updateObservation = "update-observation-v1"
)

func (u *serviceUpdates) frame(f managedViewFrame) *workerUpdateFrame {
	if u == nil {
		return nil
	}
	v := &workerUpdateFrame{}
	if f.Host == nil || f.Viewer != nil {
		return v
	}
	if op := u.active.Load(); op != nil {
		if op.owner != nil || !sameUpdateGrant(f.ExecutionSnapshot, op.grant) {
			return v
		}
		v.Result = op.phase.Load()
	}
	if windows.DurationSinceBoot() >= time.Duration(u.remoteUntil.Load()) {
		return v
	}
	r, _ := u.current()
	c := r.remote()
	v.Version, v.Candidate, v.Critical = c.TargetVersion, c.ReleaseID, c.SecurityCritical
	return v
}

// Only the heartbeat thread calls accept. Downloading and staging never run
// on it. Missing or stale observations invalidate an active operation too.
func (u *serviceUpdates) accept(f managedViewFrame, ack *manageipc.Reply) bool {
	if f.Update == nil {
		return u == nil
	}
	if u == nil || len(ack.Body.Page) < 2 {
		return false
	}
	n := len(ack.Body.Page) - 2
	p, observation := ack.Body.Page[n], ack.Body.Page[n+1]
	ack.Body.Page = ack.Body.Page[:n]
	deadline, err := strconv.ParseInt(observation.ID, 10, 64)
	if err != nil || deadline < 0 || observation.ID != strconv.FormatInt(deadline, 10) ||
		observation.Status != updateObservation || observation.Revision < u.probeEpoch {
		return false
	}
	digest := ack.Body.Digest
	ack.Body.Digest = ""
	if p.Revision != f.GrantDenyFloor || !manageipc.ValidID(p.ID) {
		return false
	}
	op := u.active.Load()
	switch p.Status {
	case updateProbeOK, updateProbeFailed:
		if p.ID != f.WorkerEpoch || digest != "" {
			return false
		}
		if op != nil && op.owner == nil {
			op.stop()
		}
	case updatePrepare, updateDrained:
		if f.Viewer != nil || f.Host == nil || !manageipc.ValidNonce(digest) || digest != f.Update.Candidate ||
			!remoteUpdateGrant(f.ExecutionSnapshot, windows.DurationSinceBoot()) {
			return false
		}
	default:
		return false
	}
	now := windows.DurationSinceBoot()
	if time.Duration(deadline) > now+winservice.WorkerLeaseMaxAge {
		return false
	}
	// An intervening failed desktop observation invalidates existing grants
	// even when a subsequent probe succeeded before the next heartbeat.
	changed := observation.Revision != u.probeEpoch
	u.probeEpoch = observation.Revision
	until := min(time.Duration(deadline), f.Lease.Deadline)
	if p.Status == updateProbeFailed || !f.Lease.ValidAt(now) || now >= until {
		u.displayUntil.Store(0)
		u.displayEpoch.Add(1)
		if op != nil {
			op.stop()
		}
		return true
	}
	if prev := time.Duration(u.displayUntil.Swap(int64(until))); prev <= now || changed {
		u.displayEpoch.Add(1)
		if op != nil {
			op.stop()
		}
	}
	u.probedAt.Store(deadline - int64(winservice.WorkerLeaseMaxAge))
	if p.Status == updateProbeOK {
		return true
	}
	if op == nil {
		if p.Status != updatePrepare || f.Update.Result != nil {
			return false
		}
		r, _ := u.current()
		if r == nil || r.remote().ReleaseID != digest {
			return false
		}
		var err error
		op, err = u.reserve(r, f.ExecutionSnapshot, u.a.activity.Load(), p.ID, nil)
		if err != nil {
			return false
		}
		u.a.control.join.Go(op.runRemote)
	}
	if op.owner != nil || op.requestID != p.ID || op.release.candidate.CandidateID != digest ||
		!sameUpdateGrant(op.grant, f.ExecutionSnapshot) {
		return false
	}
	if p.Status == updateDrained {
		result := f.Update.Result
		if result == nil || result.Operation != op.id || result.Request != p.ID || result.Phase == "preparing" {
			return false
		}
		if result.Phase == "prepared" {
			select {
			case op.drain <- struct{}{}:
			default:
			}
		}
	}
	return true
}

type workerUpdates struct {
	h                         *managedWorkerEndpoint
	cancel                    context.CancelFunc
	done                      chan struct{}
	until                     atomic.Int64
	mu                        sync.Mutex
	probeEpoch                uint64
	candidate                 remoteUpdateCandidate
	requested                 remoteUpdateCandidate
	request, operation, phase string
	drained                   bool
}

func newWorkerUpdates(h *managedWorkerEndpoint) *workerUpdates {
	if winupdate.ServiceUpdateBuild != currentAppVersion() || !b2TrustAvailable() || winupdate.ReleasePublicKeys != defaultUpdatePublicKey {
		return nil
	}
	ctx, cancel := context.WithCancel(h.ctx)
	u := &workerUpdates{h: h, cancel: cancel, done: make(chan struct{})}
	go u.probe(ctx)
	return u
}

func (u *workerUpdates) close() {
	if u != nil {
		u.cancel()
		<-u.done
	}
}

func (u *workerUpdates) probe(ctx context.Context) {
	defer close(u.done)
	store, err := openMachineStore(u.h.loc)
	if err != nil {
		return
	}
	defer store.Close()
	dir := serviceDisplayDir()
	if !filepath.IsAbs(dir) {
		return
	}
	display := windisplay.NewManager(filepath.Join(dir, windisplay.JournalFilename))
	super := windisplay.NewSuperScreenManager(filepath.Join(dir, windisplay.SuperScreenJournalFilename))
	defer super.Close()
	tick := time.NewTicker(winservice.WorkerLeaseInterval)
	defer tick.Stop()
	var previous displayobserve.TopologySnapshot
	for ctx.Err() == nil {
		start := windows.DurationSinceBoot()
		var next displayobserve.TopologySnapshot
		ok := residentDesktopState() == hostOrdinaryDesktop
		if ok {
			next, ok = b2DisplayObservation(dir, super, display)
			ok = ok && residentDesktopState() == hostOrdinaryDesktop
		}
		changed := !ok || !displayobserve.DiffTopologies(previous, next).IsFullyRestored()
		previous = next
		u.mu.Lock()
		if changed {
			u.probeEpoch++
		}
		if ok {
			u.until.Store(int64(start + winservice.WorkerLeaseMaxAge))
		} else {
			u.until.Store(0)
		}
		u.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (u *workerUpdates) apply(f managedViewFrame, ack *manageipc.Reply) bool {
	if f.Update == nil {
		return u == nil
	}
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	v := f.Update
	p := manageipc.Projection{ID: f.WorkerEpoch, Revision: f.GrantDenyFloor, Status: updateProbeFailed}
	u.candidate = remoteUpdateCandidate{}
	now := windows.DurationSinceBoot()
	if now < time.Duration(u.until.Load()) && f.Lease.ValidAt(now) {
		p.Status = updateProbeOK
		if f.Host != nil && f.Viewer == nil && manageipc.ValidNonce(v.Candidate) &&
			winupdate.CheckServiceUpgrade(currentAppVersion(), v.Version) == nil {
			u.candidate = remoteUpdateCandidate{TargetVersion: v.Version, ReleaseID: v.Candidate, SecurityCritical: v.Critical}
		}
	}
	if u.request != "" {
		r := v.Result
		if r != nil && (r.Request != u.request || !manageipc.ValidID(r.Operation) || u.operation != "" && u.operation != r.Operation) {
			return false
		}
		live := remoteUpdateGrant(f.ExecutionSnapshot, now)
		switch {
		case u.phase == "committed" || u.phase == "failed" || u.phase == "unknown":
			// A later heartbeat cannot re-arm a terminal operation.
		case u.drained && r != nil && (r.Phase == "failed" || r.Phase == "unknown" || r.Phase == "committed" && live):
			u.phase = r.Phase
		case u.candidate.ReleaseID == "" || u.candidate != u.requested || !live:
			u.phase = "failed"
			if u.drained {
				u.phase = "unknown"
			}
		default:
			if r != nil {
				switch r.Phase {
				case "preparing", "prepared", "committing", "failed":
					u.operation, u.phase = r.Operation, r.Phase
				default:
					return false
				}
			}
			p.ID, p.Status, ack.Body.Digest = u.request, updatePrepare, u.candidate.ReleaseID
			if u.drained {
				p.Status = updateDrained
			}
		}
	}
	ack.Body.Page = append(ack.Body.Page, p, manageipc.Projection{
		ID: strconv.FormatInt(u.until.Load(), 10), Status: updateObservation, Revision: u.probeEpoch})
	return true
}

func (u *workerUpdates) service() *remoteUpdateHostService {
	if u == nil {
		return nil
	}
	return &remoteUpdateHostService{
		Candidate: func(ctx context.Context) (remoteUpdateCandidate, error) {
			u.mu.Lock()
			defer u.mu.Unlock()
			s := u.h.gate.Snapshot()
			now := windows.DurationSinceBoot()
			if ctx.Err() != nil || now >= time.Duration(u.until.Load()) || !remoteUpdateGrant(s, now) || u.request != "" ||
				u.candidate.ReleaseID == "" {
				return remoteUpdateCandidate{}, errRemoteUpdateUnavailable
			}
			return u.candidate, nil
		},
		Request: u.begin, Commit: u.commit, Abort: u.abort,
	}
}

func (u *workerUpdates) begin(ctx context.Context, c remoteUpdateCandidate, peer, sid string, live func() bool) (string, error) {
	s := u.h.gate.Snapshot()
	if live == nil || !live() || s.Peer != peer || s.Session != sid || !remoteUpdateGrant(s, windows.DurationSinceBoot()) {
		return "", errRemoteUpdateUnavailable
	}
	u.mu.Lock()
	if u.request != "" || c != u.candidate || c.ReleaseID == "" {
		u.mu.Unlock()
		return "", errRemoteUpdateUnavailable
	}
	u.request = manageipc.NewID()
	u.requested = c
	u.mu.Unlock()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil && live() {
		u.mu.Lock()
		op, phase, match := u.operation, u.phase, u.candidate == c && u.request != ""
		u.mu.Unlock()
		if !match || phase == "failed" || phase == "unknown" {
			break
		}
		if phase == "prepared" && manageipc.ValidID(op) {
			return op, nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	u.abort("")
	return "", errRemoteUpdateUnavailable
}

func (u *workerUpdates) abort(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if id == "" || id == u.operation {
		u.request, u.operation, u.phase, u.drained = "", "", "", false
		u.requested = remoteUpdateCandidate{}
	}
}

func (u *workerUpdates) commit(ctx context.Context, id string) error {
	if ctx.Err() != nil || !u.h.host.drainedForUpdate() {
		return errRemoteUpdateUnavailable
	}
	u.mu.Lock()
	if u.phase != "prepared" || u.operation != id || id == "" || u.drained {
		u.mu.Unlock()
		return errRemoteUpdateUnavailable
	}
	u.drained = true
	u.mu.Unlock()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		u.mu.Lock()
		phase := u.phase
		u.mu.Unlock()
		switch phase {
		case "committed":
			return nil
		case "failed":
			return errRemoteUpdateUnavailable
		case "unknown":
			return winupdate.ErrCommitUnknown
		}
		select {
		case <-ctx.Done():
			return winupdate.ErrCommitUnknown
		case <-tick.C:
		}
	}
}
