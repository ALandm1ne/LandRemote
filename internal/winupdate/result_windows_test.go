package winupdate

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func resultFixture(t *testing.T) TransactionRequest {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "LandRemote", "updates", "results")
	old := resultDirectory
	resultDirectory = func() (string, error) { return dir, nil }
	t.Cleanup(func() { resultDirectory = old })
	req := TransactionRequest{ProtocolVersion: ProtocolVersionV2, TransactionID: randomHex(16),
		MaintenanceID: randomHex(16), ReleaseID: randomHex(32), TargetVersion: "v0.2.1"}
	var err error
	req.ResultPath, err = ResultPath(req.TransactionID)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRecoveryEvidenceRoundTrip(t *testing.T) {
	failed, reboot, ok := uint32(5), uint32(3010), uint32(0)
	for _, tc := range []struct {
		name   string
		result InstallResult
	}{
		{"service", InstallResult{Outcome: "setup_failed", ExitCode: &failed, ServiceRequired: true}},
		{"worker", InstallResult{Outcome: "setup_failed", ExitCode: &failed, ServiceRequired: true, ServiceRestored: true}},
		{"recovered", InstallResult{Outcome: "setup_failed", ExitCode: &failed, ServiceRequired: true, ServiceRestored: true, WorkerReady: true}},
		{"not required", InstallResult{Outcome: "setup_failed", ExitCode: &failed}},
		{"before setup", InstallResult{Outcome: "setup_failed", ServiceRequired: true}},
		{"pending reboot", InstallResult{Outcome: "recovery_failed", ExitCode: &reboot, RebootRequired: true, ServiceRequired: true}},
		{"installed", InstallResult{Outcome: "installed", ExitCode: &ok, ServiceRequired: true, ServiceRestored: true, WorkerReady: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, want := resultFixture(t), tc.result
			if err := persistResult(req, "install_done", want); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				records, err := ReadResults()
				if err != nil || len(records) != 1 {
					t.Fatal(records, err)
				}
				got := records[0]
				if got.Phase != "install_done" || got.Outcome != want.Outcome ||
					(got.SetupExitCode == nil) != (want.ExitCode == nil) ||
					want.ExitCode != nil && *got.SetupExitCode != *want.ExitCode ||
					got.ServiceRequired != want.ServiceRequired || got.ServiceRestored != want.ServiceRestored ||
					got.WorkerReady != want.WorkerReady || got.RebootRequired != want.RebootRequired {
					t.Fatalf("lost recovery evidence: got %+v want %+v", got, want)
				}
			}
		})
	}
}

func TestResultDPAPIAndStrictSchema(t *testing.T) {
	req := resultFixture(t)
	if records, err := ReadResults(); err != nil || len(records) != 0 {
		t.Fatal(records, err)
	}
	for _, phase := range []string{"preparing", "commit_pending", "committed", "install_done"} {
		code := uint32(3010)
		result := InstallResult{Outcome: "unknown", Detail: `C:\private\omitted.exe`, ServiceRequired: true}
		if phase == "install_done" {
			result.ExitCode = &code
			result.ServiceRestored = true
			result.WorkerReady = true
			result.RebootRequired = true
			result.Outcome = "reboot_required"
		}
		if err := persistResult(req, phase, result); err != nil {
			t.Fatal(phase, err)
		}
		if phase == "preparing" {
			// Simulate the desktop cache's long-lived read lease. The
			// directory chain remains pinned while the journal is updated.
			pins, err := stagePinDirectory(filepath.Dir(req.ResultPath))
			if err != nil {
				t.Fatal(err)
			}
			defer pins.close()
		}
		records, err := ReadResults()
		if err != nil || len(records) != 1 || records[0].Phase != phase || records[0].Outcome != result.Outcome ||
			records[0].TransactionID != req.TransactionID || records[0].ReleaseID != req.ReleaseID ||
			records[0].RebootRequired != result.RebootRequired || result.RebootRequired && *records[0].SetupExitCode != 3010 {
			t.Fatal(records, err)
		}
	}
	sealed, err := os.ReadFile(req.ResultPath)
	if err != nil || len(sealed) > maxResultSize || bytes.Contains(sealed, []byte(req.ReleaseID)) {
		t.Fatal("unprotected transaction", err)
	}
	raw, err := resultDPAPI(sealed, true)
	if err != nil || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("detail")) {
		t.Fatal("sensitive data in record", err)
	}
	for _, bad := range []string{
		strings.Replace(string(raw), "{", `{"extra":1,`, 1),
		strings.Replace(string(raw), "{", `{"schema_version":1,`, 1),
		strings.Replace(string(raw), `"schema_version":1`, `"schema_version":2`, 1),
		strings.Replace(string(raw), req.TransactionID, randomHex(16), 1),
		strings.Replace(string(raw), "reboot_required", "installed", 1),
	} {
		data, err := resultDPAPI([]byte(bad), false)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(req.ResultPath, data, 0600); err != nil {
			t.Fatal(err)
		}
		if records, err := ReadResults(); !errors.Is(err, errInvalidResult) || len(records) > 0 {
			t.Fatal("accepted invalid result", bad, records, err)
		}
	}
	if err := os.WriteFile(req.ResultPath, make([]byte, maxResultSize+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadResults(); !errors.Is(err, errInvalidResult) {
		t.Fatal("accepted oversized result", err)
	}
}

func TestWatcherCommitOwnership(t *testing.T) {
	for _, mode := range []string{"abort", "rejected", "lost-rejection", "lost-admin-ack", "lost-admin-exit", "lost-bridge-ack", "reboot"} {
		t.Run(mode, func(t *testing.T) {
			req := resultFixture(t)
			req.StateDirs = []string{t.TempDir()}
			if mode == "lost-admin-ack" {
				locks, err := reserveMaintenance(req.StateDirs[0], serviceSnapshot{})
				if err != nil {
					t.Fatal(err)
				}
				defer locks.close()
			}
			if err := persistResult(req, "preparing", InstallResult{Outcome: "unknown"}); err != nil {
				t.Fatal(err)
			}
			bridge, watch := net.Pipe()
			admin, client := net.Pipe()
			exited := make(chan struct{})
			defer bridge.Close()
			defer admin.Close()
			done := make(chan error, 1)
			var result InstallResult
			var launched bool
			go func() {
				defer watch.Close()
				defer client.Close()
				var err error
				result, err = watchUpdate(watch, &elevatedPeer{Conn: client, exited: exited}, req, func(string, ...string) error {
					launched = true
					return nil
				})
				done <- err
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := TransactionHandle{conn: bridge, version: ProtocolVersionV2}
			go func() {
				defer close(exited)
				defer admin.Close()
				send(admin, message{Kind: "elevation_ready", ProtocolVersion: ProtocolVersionV2})
				action, err := receive(admin)
				if err != nil {
					return
				}
				if action.Kind == "abort" {
					send(admin, message{Kind: "aborted", ProtocolVersion: ProtocolVersionV2})
					return
				}
				if strings.HasPrefix(mode, "lost-admin-") {
					return
				}
				if mode == "rejected" || mode == "lost-rejection" {
					send(admin, failure(errors.New("rejected")))
					return
				}
				send(admin, message{Kind: "handoff_committed", ProtocolVersion: ProtocolVersionV2})
				code := uint32(3010)
				send(admin, message{Kind: "install_done", ProtocolVersion: ProtocolVersionV2, Success: true,
					ExitCode: &code, RebootRequired: true, ServiceRestored: true, Outcome: "reboot_required"})
			}()
			if err := h.WaitElevationReady(ctx); err != nil {
				t.Fatal(err)
			}
			var err error
			switch mode {
			case "abort":
				err = h.Abort(ctx)
			case "lost-bridge-ack", "lost-rejection":
				err = send(bridge, message{Kind: "commit", ProtocolVersion: ProtocolVersionV2})
				bridge.Close()
			default:
				err = h.Commit(ctx, nil)
			}
			unknown := strings.HasPrefix(mode, "lost-admin-")
			if errors.Is(err, ErrCommitUnknown) != unknown || (err != nil) != (unknown || mode == "rejected") {
				t.Fatal("wrong acknowledgement outcome", err)
			}
			select {
			case <-ctx.Done():
				t.Fatal("watcher hung")
			case err = <-done:
			}
			records, readErr := ReadResults()
			if readErr != nil {
				t.Fatal(readErr)
			}
			switch mode {
			case "abort", "rejected":
				if len(records) != 0 || launched {
					t.Fatal("precommit did not clean up", records, launched, err)
				}
			case "lost-admin-ack":
				if len(records) != 1 || records[0].Phase != "commit_pending" || launched {
					t.Fatal("lost uncertain result", records, launched, err)
				}
			case "lost-admin-exit", "lost-rejection":
				if len(records) != 1 || records[0].Phase != "install_done" || records[0].Outcome != "unknown" || launched {
					t.Fatal("lost terminal unknown", records, launched, err)
				}
			default:
				if len(records) != 1 || records[0].Outcome != "reboot_required" || !launched ||
					!result.RebootRequired || result.ExitCode == nil || *result.ExitCode != 3010 {
					t.Fatal("lost reboot result", records, launched, err)
				}
			}
		})
	}
}

func TestFinishUnacknowledgedRetriesRecoveryLocks(t *testing.T) {
	req := resultFixture(t)
	req.StateDirs = []string{t.TempDir(), t.TempDir()}
	result := InstallResult{Outcome: "unknown", ServiceRequired: true}
	if err := persistResult(req, "commit_pending", result); err != nil {
		t.Fatal(err)
	}
	locks, err := reserveMaintenance(req.StateDirs[1], serviceSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	close(exited)
	released := make(chan error, 1)
	time.AfterFunc(120*time.Millisecond, func() { released <- locks.close() })
	err = finishUnacknowledged(&elevatedPeer{exited: exited}, req, result, time.Now().Add(time.Second))
	if releaseErr := <-released; releaseErr != nil || err != nil {
		t.Fatal("did not recover after transient contention", releaseErr, err)
	}
	records, err := ReadResults()
	if err != nil || len(records) != 1 || records[0].Phase != "install_done" || records[0].Outcome != "unknown" {
		t.Fatal("missing terminal unknown", records, err)
	}
}

func TestResolveResultRequiresAbandonedUnchangedRecord(t *testing.T) {
	req := resultFixture(t)
	unknown := InstallResult{Outcome: "unknown"}
	if err := persistResult(req, "committed", unknown); err != nil {
		t.Fatal(err)
	}
	records, err := ReadResults()
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	stale := records[0]
	release, err := lockResultOwner(req.TransactionID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ResolveResult(stale, false)
	release()
	if err == nil {
		t.Fatal("overwrote a live watcher during recovery")
	}
	done, err := ResolveResult(stale, false)
	if err != nil || done.Outcome != "unknown" || done.Phase != "install_done" || done.CompletedAt != stale.CompletedAt {
		t.Fatal(done, err)
	}
	retired, err := ResolveResult(done, true)
	if err != nil || retired.Phase != "retired" || retired.Outcome != "unknown" || retired.CompletedAt != stale.CompletedAt {
		t.Fatal(retired, err)
	}
	if records, err := ReadResults(); err != nil || len(records) != 1 || records[0] != retired {
		t.Fatal("retirement did not persist", records, err)
	}
	code := uint32(3010)
	if err := persistResult(req, "install_done", InstallResult{Outcome: "recovery_failed", ExitCode: &code, RebootRequired: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveResult(stale, true); err == nil {
		t.Fatal("overwrote a newer result")
	}
	// A partially readable directory must report both valid records and
	// the error, since the damaged transaction could be the newest.
	if err := os.WriteFile(filepath.Join(filepath.Dir(req.ResultPath), randomHex(16)+".bin"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	records, err = ReadResults()
	if !errors.Is(err, errInvalidResult) || len(records) != 1 || records[0].Outcome != "recovery_failed" || !records[0].RebootRequired {
		t.Fatal(records, err)
	}
}

func TestV2RejectsLegacyAndChangedDomains(t *testing.T) {
	bridge, watch := net.Pipe()
	h := TransactionHandle{conn: bridge, version: ProtocolVersionV2}
	go func() { defer watch.Close(); send(watch, message{Kind: "elevation_ready"}) }()
	if err := h.WaitElevationReady(t.Context()); err == nil {
		t.Fatal("accepted a legacy helper")
	}
	if startKind(0) == startKind(ProtocolVersionV2) {
		t.Fatal("legacy helper would ignore v2 fields")
	}
	desktop, other := t.TempDir(), t.TempDir()
	if locks, err := reserveMaintenance(desktop, serviceSnapshot{}, other); err == nil {
		locks.close()
		t.Fatal("accepted a changed state directory")
	}
}
