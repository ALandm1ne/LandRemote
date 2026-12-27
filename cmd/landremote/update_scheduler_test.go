package main

import (
	"context"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUpdateSchedulerNegotiationAndBuild(t *testing.T) {
	signedSourceFixture(t)
	validKey := defaultUpdatePublicKey
	defaultUpdatePublicKey = "invalid"
	dev := testUpdater(t)
	b := desktopBridge{updater: dev, updateNegotiated: true}
	b.startUpdateScheduler()
	if s := dev.Snapshot(); s.AutomationSupported || s.AutoCheckEffective || s.AutoDownloadEffective || dev.scheduler != nil {
		t.Fatal("partial build enabled background work")
	}
	defaultUpdatePublicKey = validKey
	u := testUpdater(t)
	b = desktopBridge{updater: u}
	b.startUpdateScheduler()
	if s := u.Snapshot(); s.AutoCheckEffective || s.AutoDownloadEffective || u.scheduler != nil {
		t.Fatal("unnegotiated bridge started scheduler")
	}
	b.updateNegotiated = true
	b.startUpdateScheduler()
	first := u.scheduler
	b.startUpdateScheduler()
	if s := u.Snapshot(); !s.AutomationSupported || !s.AutoCheckEffective || !s.AutoDownloadEffective || first == nil || u.scheduler != first {
		t.Fatal("negotiated scheduler", s)
	}
	u.Close()
	select {
	case <-first.done:
	default:
		t.Fatal("Close left scheduler alive")
	}
}

// Install all fake transports and release evidence before publishing the
// scheduler. Advancing a synthetic clock alone does not synchronize writes.
func startTestScheduler(u *appUpdater, read func(context.Context) updateActivity, clock func() time.Time) *updateScheduler {
	s := newUpdateScheduler(read)
	s.int63n = func(int64) int64 { return 0 }
	s.now = clock
	u.mu.Lock()
	u.negotiated = true
	u.startSchedulerLocked(s)
	u.mu.Unlock()
	return s
}

func TestUpdateSchedulerWallWakeManualCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		signedSourceFixture(t)
		var offset atomic.Int64
		now := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		u := testUpdater(t)
		defer u.Close()
		var calls atomic.Int32
		u.mirrorClient.Transport = updateRoundTrip(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return rangeResponse(200, "{\"tag_name\":\"0.0.1\"}"), nil
		})
		s := startTestScheduler(u, nil, now)
		assertCalls := func(want int32) {
			t.Helper()
			synctest.Wait()
			if got := calls.Load(); got != want {
				t.Fatalf("at %v, got %d calls, want %d, snapshot %+v", now(), got, want, u.Snapshot())
			}
		}
		synctest.Sleep(15*time.Second - time.Nanosecond)
		assertCalls(0)
		synctest.Sleep(time.Nanosecond)
		assertCalls(1)
		if snap := u.Snapshot(); snap.State != "up_to_date" || snap.OperationOrigin != "automatic" {
			t.Fatal(snap)
		}
		synctest.Sleep(time.Hour)
		if err := u.StartCheck(); err != nil {
			t.Fatal(err)
		}
		assertCalls(2)
		synctest.Sleep(6*time.Hour - time.Second)
		assertCalls(2)
		synctest.Sleep(time.Second)
		assertCalls(3)
		offset.Store(int64(5 * updateCheckCadence))
		u.resumeUpdates()
		synctest.Sleep(4 * time.Second)
		u.resumeUpdates()
		assertCalls(3)
		synctest.Sleep(time.Second)
		assertCalls(4)
		offset.Store(int64(-2 * updateCheckCadence))
		s.signal()
		assertCalls(4)
		synctest.Sleep(5 * time.Hour)
		assertCalls(4)
		offset.Store(int64(10 * updateCheckCadence))
		synctest.Sleep(updateMaxTick)
		assertCalls(5)
		if _, err := u.DisableAutomation(t.Context(), true, false); err != nil {
			t.Fatal(err)
		}
		u.resumeUpdates()
		synctest.Sleep(8 * time.Hour)
		assertCalls(5)
	})
}

func TestUpdateSchedulerBackoffAndServerDeadline(t *testing.T) {
	s := newUpdateScheduler(nil)
	now := time.Now().UTC()
	for _, high := range []bool{false, true} {
		var p updateSchedule
		s.int63n = func(n int64) int64 {
			if high {
				return n - 1
			}
			return 0
		}
		for _, minutes := range []int{1, 5, 15, 30, 60, 60} {
			s.failed(&p, now, context.DeadlineExceeded)
			want := time.Duration(minutes) * time.Minute
			if high {
				want += want / 5
			} else {
				want -= want / 5
			}
			if p.due.Sub(now) != want {
				t.Fatal("wrong retry delay", p.due.Sub(now), want)
			}
		}
		server := now.Add(3 * time.Hour)
		s.failed(&p, now, &updateFailure{RetryAt: server})
		if !p.due.Equal(server) {
			t.Fatal("ignored server cooldown")
		}
	}
}

func TestUpdateSchedulerManualDiscoveryWithAutoCheckOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signedTestCache(t)
		u := testUpdater(t)
		defer u.Close()
		r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
		var requests atomic.Int32
		serveVerifiedMirror(u, r, func(*http.Request) *http.Response {
			requests.Add(1)
			return rangeResponse(200, setupBody)
		})
		if _, err := u.DisableAutomation(t.Context(), true, false); err != nil {
			t.Fatal(err)
		}
		startTestScheduler(u, func(context.Context) updateActivity { return activityIdle }, time.Now)
		if err := u.StartCheck(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		synctest.Sleep(2 * time.Minute)
		synctest.Wait()
		if s := u.Snapshot(); s.State != "available" || s.ReleaseID != r.ReleaseID || !s.SignatureVerified ||
			s.AutoDownloadEffective || s.DownloadDeferred || requests.Load() != 0 {
			t.Fatal("manual discovery triggered background download", s, requests.Load())
		}
	})
}

func TestUpdateSchedulerDeferredDownloadPreemptionAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signedTestCache(t)
		var state atomic.Uint32
		u := testUpdater(t)
		defer u.Close()
		r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
		var requests atomic.Int32
		serveVerifiedMirror(u, r, func(req *http.Request) *http.Response {
			requests.Add(1)
			<-req.Context().Done()
			return rangeResponse(200, setupBody)
		})
		s := startTestScheduler(u, func(context.Context) updateActivity {
			return updateActivity(state.Load())
		}, time.Now)
		synctest.Sleep(15 * time.Second)
		synctest.Wait()
		assertDeferred := func() {
			t.Helper()
			synctest.Wait()
			snap := u.Snapshot()
			if snap.State != "available" || !snap.DownloadDeferred || snap.ReleaseID != r.ReleaseID || !snap.SignatureVerified || snap.DownloadID != "" {
				t.Fatal("expected verified deferred release", snap)
			}
			if entries, err := os.ReadDir(u.tempDir); err != nil || len(entries) != 0 {
				t.Fatal("unpublished staging retained", err)
			}
		}
		assertDeferred()
		synctest.Sleep(20 * time.Second)
		assertDeferred()
		for _, reason := range []updateActivity{activityActive, activityMaintenance, activityUnknown} {
			before := requests.Load()
			state.Store(uint32(activityIdle))
			s.activityChanged()
			synctest.Sleep(2 * time.Second)
			if requests.Load() != before {
				t.Fatal("download before sustained idle")
			}
			synctest.Sleep(time.Second)
			synctest.Wait()
			if snap := u.Snapshot(); snap.State != "downloading" || snap.OperationOrigin != "automatic" || snap.DownloadID == "" || requests.Load() != before+1 {
				t.Fatal("automatic transfer did not start", snap)
			}
			state.Store(uint32(reason))
			if reason == activityActive {
				s.activityChanged()
			} else {
				synctest.Sleep(2 * time.Second)
			}
			assertDeferred()
		}
		state.Store(uint32(activityIdle))
		s.activityChanged()
		synctest.Sleep(3 * time.Second)
		synctest.Wait()
		id := u.Snapshot().DownloadID
		if snap, err := u.cancelDownload(id); err != nil || id == "" || snap.State != "available" {
			t.Fatal("user cancellation", err, snap)
		}
		count := requests.Load()
		s.activityChanged()
		u.resumeUpdates()
		synctest.Sleep(time.Hour)
		if requests.Load() != count || u.Snapshot().DownloadDeferred {
			t.Fatal("suppression lost on wake")
		}
		u.mu.Lock()
		untilNext := time.Until(s.check.due)
		u.mu.Unlock()
		synctest.Sleep(untilNext + 3*time.Second)
		synctest.Wait()
		if requests.Load() != count+1 || u.Snapshot().State != "downloading" {
			t.Fatal("normal cycle did not clear suppression", u.Snapshot())
		}
		u.CancelDownload()
		if err := u.StartDownload(); err != nil {
			t.Fatal(err)
		}
		state.Store(uint32(activityActive))
		s.activityChanged()
		synctest.Sleep(5 * time.Second)
		if snap := u.Snapshot(); snap.State != "downloading" || snap.OperationOrigin != "manual" {
			t.Fatal("preempted manual transfer", snap)
		}
		u.mu.Lock()
		suppressed := s.suppressedID
		u.mu.Unlock()
		if suppressed != "" {
			t.Fatal("manual retry did not clear cancellation")
		}
		u.CancelDownload()
	})
}
