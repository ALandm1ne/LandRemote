package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/winservice"
)

func TestResidentHostTeardownBudget(t *testing.T) {
	// Mode and DPI readback can poll for another 1.5s and 1s after Exit.
	const minimum = captureReleaseTimeout + superScreenTimeout + 2500*time.Millisecond
	grace := winservice.DefaultRestartPolicy().StopTimeout
	if winservice.HostTeardownBudget < minimum || grace <= winservice.HostTeardownBudget {
		t.Fatalf("worker budget %s, need at least %s plus exit margin before %s", winservice.HostTeardownBudget, minimum, grace)
	}
	for _, slow := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var log strings.Builder
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := &residentRun{ctx: ctx, host: newHostDaemon(nil, nil, nil), diag: &log}
			r.workers.Go(r.watchHostTeardown)
			synctest.Sleep(grace)
			cancel()
			synctest.Sleep(minimum)
			if slow {
				synctest.Sleep(winservice.HostTeardownBudget - minimum)
			}
			close(r.host.done)
			r.workers.Wait()
			if strings.Contains(log.String(), "display recovery unconfirmed") != slow {
				t.Fatalf("slow=%t, log=%q", slow, log.String())
			}
		})
	}
}

func TestOpenHostDiagLog(t *testing.T) {
	if w, closeFn := openHostDiagLog(""); w != nil {
		closeFn()
		t.Fatalf("expected nil writer for empty path")
	}

	logPath := filepath.Join(t.TempDir(), "host-diag.log")
	w, closeFn := openHostDiagLog(logPath)
	if w == nil {
		t.Fatalf("expected non-nil writer")
	}
	if _, err := fmt.Fprintln(w, "capture paused (dxgi-acquire (0x887a0026)); retrying"); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read live log: %v", err)
	}
	stamp, _, _ := strings.Cut(string(raw), " ")
	if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
		t.Fatalf("live log is missing an RFC3339 timestamp: %v", err)
	}
	closeFn()
	// Writes after close must remain safe no-ops.
	if _, err := fmt.Fprintln(w, "ignored after close"); err != nil {
		t.Fatalf("write after close failed: %v", err)
	}

	raw, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "capture paused (dxgi-acquire (0x887a0026)); retrying\n") {
		t.Fatalf("unexpected log contents: %q", got)
	}
	if strings.Contains(got, "ignored after close") {
		t.Fatalf("expected closed log to stop writing, got: %q", got)
	}
}

func TestHostDiagPathPrecedence(t *testing.T) {
	t.Setenv("LANDREMOTE_HOST_LOG", "")
	if got := hostDiagPath(""); got != "" {
		t.Fatalf("default path = %q", got)
	}
	t.Setenv("LANDREMOTE_HOST_LOG", "environment.log")
	if got := hostDiagPath(""); got != "environment.log" {
		t.Fatalf("environment path = %q", got)
	}
	if got := hostDiagPath("flag.log"); got != "flag.log" {
		t.Fatalf("flag path = %q", got)
	}
}

func TestViewerDiagPath(t *testing.T) {
	t.Setenv("LANDREMOTE_VIEWER_LOG", "")
	if got := viewerDiagPath(); got != "" {
		t.Fatalf("default viewer diag path = %q", got)
	}
	t.Setenv("LANDREMOTE_VIEWER_LOG", "  viewer-diag.log  ")
	if got := viewerDiagPath(); got != "viewer-diag.log" {
		t.Fatalf("trimmed viewer diag path = %q", got)
	}
}
