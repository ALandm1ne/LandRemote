package main

import (
	"context"
	"errors"
	"math/rand"
	"sync/atomic"
	"time"
)

const (
	updateCheckCadence = 6 * time.Hour
	updateWakeWindow   = time.Minute
	updateMaxTick      = time.Minute
	updateDeferredPoll = 10 * time.Second
	updateTransferPoll = 2 * time.Second
)

// All deadlines and admission state are guarded by appUpdater.mu. A local
// session callback may run under a model lock and must only signal the loop.
type updateScheduler struct {
	now                                  func() time.Time
	newTimer                             func(time.Duration) *time.Timer
	int63n                               func(int64) int64
	activity                             updateActivityObserver
	wake, done                           chan struct{}
	activityRevision                     atomic.Uint64
	observed                             uint64
	sourceRev                            uint64
	lastWall, startup, lastWake, settled time.Time
	check, download                      updateSchedule
	releaseID, suppressedID              string
	suppressedUntil                      time.Time
	nextPoll, idleUntil                  time.Time
}

type updateSchedule struct {
	due, retryAt time.Time
	failures     int
}

func newUpdateScheduler(read func(context.Context) updateActivity) *updateScheduler {
	return &updateScheduler{
		now: time.Now, newTimer: time.NewTimer, int63n: rand.Int63n,
		activity: updateActivityObserver{read: read},
		wake:     make(chan struct{}, 1), done: make(chan struct{}),
	}
}

func (s *updateScheduler) jitter(lo, hi time.Duration) time.Duration {
	return lo + time.Duration(s.int63n(int64(hi-lo)+1))
}

func (s *updateScheduler) failed(plan *updateSchedule, now time.Time, err error) {
	backoff := [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}
	d := backoff[min(plan.failures, len(backoff)-1)]
	plan.failures++
	plan.due = now.Add(s.jitter(d-d/5, d+d/5))
	var f *updateFailure
	if errors.As(err, &f) && f.RetryAt.After(plan.retryAt) {
		plan.retryAt = f.RetryAt.UTC()
	}
	if plan.retryAt.After(plan.due) {
		plan.due = plan.retryAt
	}
}

func (s *updateScheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *updateScheduler) activityChanged() {
	s.activityRevision.Add(1)
	s.signal()
}

func (u *appUpdater) wakeUpdatesLocked() {
	if u.scheduler != nil {
		u.scheduler.signal()
	}
}

func (u *appUpdater) wakeUpdates() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.wakeUpdatesLocked()
}

func (u *appUpdater) resumeUpdates() {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.scheduler
	if s == nil || u.ctx.Err() != nil || !u.automationStillAllowed("check") {
		return
	}
	now := s.now().UTC()
	if !now.Before(s.lastWake) && now.Sub(s.lastWake) < updateWakeWindow {
		return
	}
	s.lastWake, s.settled = now, now.Add(s.jitter(5*time.Second, 15*time.Second))
	s.idleUntil = time.Time{}
	s.signal()
}

func (b *desktopBridge) startUpdateScheduler() {
	if !b.updateNegotiated || b.updater == nil {
		return
	}
	u := b.updater
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.negotiated || u.closed || u.ctx.Err() != nil {
		return
	}
	u.negotiated = true
	u.restoreLocked()
	if !u.capabilities.automation {
		return
	}
	s := newUpdateScheduler(b.trackUpdateActivity())
	if b.model != nil {
		b.model.setActivityWake(s.activityChanged)
	}
	u.startSchedulerLocked(s)
}

func (u *appUpdater) startSchedulerLocked(s *updateScheduler) {
	u.scheduler = s
	s.sourceRev = u.sourceRev
	now := s.now()
	s.lastWall = now.UTC()
	// Keep a monotonic startup floor in addition to the wall deadlines.
	s.startup = now.Add(s.jitter(15*time.Second, 30*time.Second))
	s.check.due = s.startup.UTC()
	if !u.lastSuccessfulCheck.IsZero() {
		s.check.due = u.lastSuccessfulCheck.Add(updateCheckCadence)
	}
	go s.run(u)
}

func (s *updateScheduler) run(u *appUpdater) {
	defer close(s.done)
	timer := s.newTimer(0)
	defer timer.Stop()
	for u.ctx.Err() == nil {
		select {
		case <-u.ctx.Done():
			return
		case <-s.wake:
		case <-timer.C:
		}
		timer.Reset(min(updateMaxTick, s.step(u)))
	}
}

func (u *appUpdater) recordCheckLocked(op *updateOperation, err error) {
	s := u.scheduler
	now := time.Now().UTC()
	if s != nil {
		now = s.now().UTC()
	}
	if err == nil {
		u.lastSuccessfulCheck = now
		if s != nil {
			s.check = updateSchedule{due: now.Add(updateCheckCadence)}
			if op.Origin == originAutomatic && !now.Before(s.suppressedUntil) {
				s.suppressedID = ""
			}
		}
	} else if s != nil {
		s.failed(&s.check, now, err)
	}
}

func (s *updateScheduler) suppress(id string) {
	s.suppressedID = id
	s.suppressedUntil = s.check.due
	if !s.suppressedUntil.After(s.now().UTC()) || s.check.failures != 0 {
		s.suppressedUntil = s.now().UTC().Add(updateCheckCadence)
	}
}

func (s *updateScheduler) manualDownload(id string) {
	if s.suppressedID == id {
		s.suppressedID = ""
	}
	s.download = updateSchedule{}
	s.idleUntil, s.nextPoll = time.Time{}, time.Time{}
}

func (s *updateScheduler) wallLocked(u *appUpdater) time.Time {
	now := s.now().Round(0).UTC()
	// A suspended machine cannot supply evidence of sustained idle.
	if !s.idleUntil.IsZero() && now.Sub(s.lastWall) > 5*time.Second {
		s.idleUntil, s.nextPoll = time.Time{}, time.Time{}
	}
	if now.Before(s.lastWall) {
		// Preserve each remaining delay across a backwards clock adjustment.
		// A server deadline remains an absolute lower bound.
		for _, plan := range []*updateSchedule{&s.check, &s.download} {
			if plan.due.After(s.lastWall) {
				plan.due = now.Add(plan.due.Sub(s.lastWall))
				if plan.retryAt.After(plan.due) {
					plan.due = plan.retryAt
				}
			}
		}
		if s.suppressedUntil.After(s.lastWall) {
			s.suppressedUntil = now.Add(s.suppressedUntil.Sub(s.lastWall))
		}
		s.idleUntil, s.nextPoll, s.lastWake, s.settled = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	}
	s.lastWall = now
	if s.sourceRev != u.sourceRev {
		s.sourceRev = u.sourceRev
		s.check = updateSchedule{due: now.Add(s.jitter(15*time.Second, 30*time.Second))}
		if !u.lastSuccessfulCheck.IsZero() {
			s.check.due = u.lastSuccessfulCheck.Add(updateCheckCadence)
		}
		s.releaseID = ""
	}
	return now
}

func (u *appUpdater) canAutoDownloadLocked() bool {
	r := u.stable.Release
	return u.negotiated && u.status.State == "available" && r != nil && !u.stable.frozen &&
		r.ReleaseID != "" && r.ReleaseID == u.status.ReleaseID && u.status.SignatureVerified &&
		u.scheduler.suppressedID != r.ReleaseID && u.automationStillAllowed("download")
}

// Each pass starts at most one operation. Never hold the updater mutex while
// waiting for a session RPC or the cross-process automation admission gate.
func (s *updateScheduler) step(u *appUpdater) time.Duration {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := s.wallLocked(u)
	if u.ctx.Err() != nil {
		return updateMaxTick
	}
	if op := u.activeDownload; op != nil && op.Origin == originAutomatic {
		start := s.now()
		u.mu.Unlock()
		observed := s.activity.observe(op.ctx)
		u.mu.Lock()
		if u.activeDownload == op && (observed != activityIdle || !u.currentLocked(op)) {
			u.deferDownloadLocked()
			s.idleUntil = time.Time{}
			s.nextPoll = s.now().UTC().Add(updateDeferredPoll)
		}
		return max(0, updateTransferPoll-s.now().Sub(start))
	}
	if wait := s.startup.Sub(s.now()); wait > 0 {
		return wait
	}
	if now.Before(s.settled) {
		return s.settled.Sub(now)
	}
	if u.busyLocked() {
		return updateMaxTick
	}
	delay := updateMaxTick
	if u.automationStillAllowed("check") {
		if !now.Before(s.check.due) {
			return s.admitLocked(u, false)
		}
		delay = min(delay, s.check.due.Sub(now))
	}
	if !u.canAutoDownloadLocked() {
		s.idleUntil = time.Time{}
		u.status.DownloadDeferred = false
		return delay
	}
	u.status.DownloadDeferred = true
	id := u.status.ReleaseID
	if id != s.releaseID {
		s.releaseID = id
		s.download = updateSchedule{}
		s.nextPoll, s.idleUntil = time.Time{}, time.Time{}
	}
	if now.Before(s.download.due) {
		return min(delay, s.download.due.Sub(now))
	}
	revision := s.activityRevision.Load()
	if revision != s.observed {
		s.observed = revision
		s.nextPoll, s.idleUntil = time.Time{}, time.Time{}
	}
	if now.Before(s.nextPoll) {
		return min(delay, s.nextPoll.Sub(now))
	}
	generation := u.generation
	u.mu.Unlock()
	observed := s.activity.observe(u.ctx)
	u.mu.Lock()
	sample := s.now()
	now = sample.UTC()
	if generation != u.generation || u.busyLocked() || id != u.status.ReleaseID ||
		!u.canAutoDownloadLocked() || revision != s.activityRevision.Load() || now.Before(s.settled) {
		s.idleUntil = time.Time{}
		return min(delay, updateDeferredPoll)
	}
	switch {
	case observed != activityIdle:
		s.idleUntil = time.Time{}
		s.nextPoll = now.Add(updateDeferredPoll)
	case s.idleUntil.IsZero():
		s.idleUntil = sample.Add(s.jitter(3*time.Second, 5*time.Second))
		s.nextPoll = s.idleUntil.UTC()
	case !sample.Before(s.idleUntil):
		s.idleUntil = time.Time{}
		return s.admitLocked(u, true)
	default:
		s.nextPoll = now.Add(s.idleUntil.Sub(sample))
	}
	return min(delay, s.nextPoll.Sub(now))
}

func (s *updateScheduler) admitLocked(u *appUpdater, download bool) time.Duration {
	generation, rev := u.generation, u.config.revision
	u.automationAdmitting = true
	u.mu.Unlock()
	work, release, err := u.admitAutomation(u.ctx, download)
	if err != nil {
		u.refreshConfig(u.ctx)
	}
	u.mu.Lock()
	u.automationAdmitting = false
	if err != nil {
		return updateDeferredPoll
	}
	if work.Err() != nil || u.busyLocked() || u.generation != generation || u.config.revision != rev ||
		s.now().UTC().Before(s.settled) ||
		download && (!u.canAutoDownloadLocked() || s.observed != s.activityRevision.Load()) ||
		!download && !u.automationStillAllowed("check") {
		release()
		return updateDeferredPoll
	}
	if !download {
		op := u.beginContextLocked(work, "check", originAutomatic, 15*time.Minute)
		u.runCheckLocked(op, release)
		return updateMaxTick
	}
	cfg, r := u.config, u.stable.Release
	p, err := policyFor(cfg)
	if err != nil || !persistentAuthority(p) || r.Authority != p.Authority || r.TrustID != p.TrustID {
		release()
		return updateDeferredPoll
	}
	p.FallbackAllowed = p.FallbackAllowed && buildAllowsPublicFallback()
	if u.probes.publicDisabled && r.PublicAllowed {
		copy := *r
		copy.PublicAllowed = false
		r = &copy
	}
	prefer := p.FallbackAllowed && cfg.Source == "auto" && u.preferGitHubLocked(r)
	op := u.beginContextLocked(work, "download", originAutomatic, 15*time.Minute)
	u.startTransferLocked(p.DiscoverySource)
	if prefer {
		u.status.DownloadSource = "github"
	}
	u.workers.Go(func() {
		defer u.finish(op)
		defer release()
		ready, err := u.download(op, cfg, p, r, prefer)
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.current != op {
			ready.clear()
			return
		}
		if !u.currentLocked(op) || op.ctx.Err() == context.Canceled {
			ready.clear()
			u.deferDownloadLocked()
			return
		}
		if op.ctx.Err() != nil {
			err = updateNetworkError(op.ctx.Err())
		}
		u.logUpdate(op, u.status.DownloadSource, "download", err)
		if err != nil {
			ready.clear()
			u.deferDownloadLocked()
			if errors.Is(err, errUpdateConflict) || errors.Is(err, errUpdateRollback) {
				u.stable.frozen = true
				u.status.DownloadDeferred = false
				u.failLocked(err.Error())
			} else {
				s.failed(&s.download, s.now().UTC(), err)
				u.status.Message = err.Error()
			}
			return
		}
		u.detachLocked()
		u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
		u.stable = ready
		u.readyLocked(ready.Cache)
	})
	return updateTransferPoll
}

func (u *appUpdater) deferDownloadLocked() {
	u.detachLocked()
	u.startTransferLocked("")
	u.status.DownloadID, u.status.State = "", "available"
	u.status.AssetSize = u.stable.Release.Installer.Size
	u.status.DownloadDeferred, u.status.Message = true, "已推迟自动下载，等待空闲"
}
