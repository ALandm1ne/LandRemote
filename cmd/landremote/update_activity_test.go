package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUpdateActivitySingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		o := updateActivityObserver{read: func(ctx context.Context) updateActivity {
			calls.Add(1)
			if d, ok := ctx.Deadline(); !ok || time.Until(d) != 2500*time.Millisecond {
				t.Error("unbounded observation")
			}
			<-ctx.Done()
			return activityIdle
		}}
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				if o.observe(t.Context()) != activityUnknown {
					t.Error("timeout interpreted as idle")
				}
			})
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("parallel observers", calls.Load())
		}
		wg.Wait()
		o.read = func(context.Context) updateActivity { return activityActive }
		if o.observe(t.Context()) != activityActive {
			t.Fatal("stale observation")
		}
	})
}

func TestUpdateActivityReadOnlyLocalAndViewer(t *testing.T) {
	b := desktopBridge{dir: t.TempDir(), guard: func(string) (func(), sessionActivity) {
		t.Fatal("observer attempted install guard")
		return nil, sessionUnknown
	}, residentActive: func() sessionActivity {
		t.Fatal("read-only instance used legacy resident RPC")
		return sessionIdle
	}}
	if b.readUpdateActivity(t.Context()) != activityUnknown {
		t.Fatal("resident-in-use claimed idle")
	}
	m := initTrayModel(t.Context(), residentOptions{dir: b.dir}, nil, nil)
	b.model = m
	want := activityUnknown
	if singleInteractiveSession() {
		want = activityIdle
	}
	if got := b.readUpdateActivity(t.Context()); got != want {
		t.Fatal("unconfigured", got)
	}
	original := activityServiceDomain
	activityServiceDomain = func() (string, bool, error) { return "other", true, nil }
	if got := b.readUpdateActivity(t.Context()); got != activityUnknown {
		t.Error("unobserved service", got)
	}
	activityServiceDomain = original
	m.startFailed = true
	if b.readUpdateActivity(t.Context()) != activityUnknown {
		t.Fatal("unavailable host claimed idle")
	}
	m.startFailed = false
	m.pairing = true
	if b.readUpdateActivity(t.Context()) != activityUnknown {
		t.Fatal("pairing claimed idle")
	}
	m.pairing, m.viewer = false, &localViewer{reconnecting: true}
	if b.readUpdateActivity(t.Context()) != activityActive {
		t.Fatal("reconnecting viewer missed")
	}
	m.viewer, m.maintenance = nil, true
	if b.readUpdateActivity(t.Context()) != activityMaintenance {
		t.Fatal("maintenance missed")
	}
	if _, err := os.Stat(filepath.Join(b.dir, "session-activity.lock")); !os.IsNotExist(err) {
		t.Fatal("observer touched activity lock")
	}
}

func TestUpdateActivityWorkerV2Only(t *testing.T) {
	worker := &workbenchBackend{ctx: t.Context()}
	m := initTrayModel(t.Context(), residentOptions{}, nil, worker)
	b := desktopBridge{model: m, worker: worker}
	r := maintenanceReplyV2{Version: 1, Code: "ok", WorkerID: operationID(), Maintenance: MaintenanceStatus{State: "idle"}}
	observe := func(reply any, want updateActivity) {
		t.Helper()
		done := make(chan struct{})
		worker.dial = func(ctx context.Context) (workbenchConn, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > updateActivityTimeout {
				t.Error("unbounded service call")
			}
			c, server := net.Pipe()
			go func() {
				defer close(done)
				defer server.Close()
				var req workbenchRequest
				if readWorkbench(server, &req, 1024) != nil || req.Version != 1 || req.Op != "maintenance-status-v2" {
					t.Error("unexpected control request", req.Op)
					return
				}
				_ = writeWorkbench(server, reply)
			}()
			return c, nil
		}
		got := b.readUpdateActivity(t.Context())
		<-done
		if got != want {
			t.Fatal("worker activity", got, want)
		}
	}
	observe(r, activityIdle)
	m.viewer = &localViewer{}
	observe(r, activityActive)
	m.viewer = nil
	r.SessionBusy, r.Busy, r.InboundState = true, true, "connecting"
	observe(r, activityActive)
	r.MaintenanceID = operationID()
	r.Maintenance = MaintenanceStatus{State: "draining", Active: true, ID: r.MaintenanceID}
	observe(r, activityMaintenance)
	observe(workbenchReply{Code: "ok", Version: 1, Maintenance: &MaintenanceStatus{State: "idle"}}, activityUnknown)
}
