package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/windisplay"
	"landremote/internal/winupdate"
)

func boundFixture(t *testing.T) (*desktopBridge, *bridgeUpdateBackend, *bridgeUpdateHelper) {
	t.Helper()
	b, host, h := newBridgeUpdateFixture(t)
	s := desktopUpdateRPC(t, b, `{"v":1,"op":"snapshot","updateSchema":4}`)
	if !s.Update.UpdateNegotiated {
		t.Fatal("negotiation failed")
	}
	u := b.updater
	u.status.ReleaseID = strings.Repeat("a", 64)
	u.stable.Release = &verifiedRelease{ReleaseID: u.status.ReleaseID, Tag: u.status.LatestVersion, Expected: u.expected}
	return b, host, h
}

func prepareBound(t *testing.T, b *desktopBridge) string {
	t.Helper()
	id := b.updater.Snapshot().ReleaseID
	r := desktopUpdateRPC(t, b, fmt.Sprintf(`{"v":1,"op":"prepare-update","requestId":"pre","releaseId":"%s"}`, id))
	p, c := r.UpdatePreflight, r.UpdateReceipt
	if !r.OK || p == nil || p.Blocked || p.RequestID != "pre" || p.ReleaseID != id || !cacheHex(p.PreflightID, 32) ||
		c == nil || c.ReleaseID != id || c.PreflightID != p.PreflightID || c.RequestID != "pre" || c.Status != "applied" {
		t.Fatal("unbound prepare receipt", r, p, c)
	}
	exp, err := time.Parse(time.RFC3339, p.ExpiresAt)
	if err != nil || exp.Location() != time.UTC || time.Until(exp) > time.Minute || time.Until(exp) < 55*time.Second {
		t.Fatal("permit lifetime", p.ExpiresAt, err)
	}
	return fmt.Sprintf(`{"v":1,"op":"apply-update","requestId":"apply","releaseId":"%s","preflightId":"%s","allowDisconnect":true,"clientPid":1234}`, id, p.PreflightID)
}

func TestUpdatePermitStrictJSONAndReceipts(t *testing.T) {
	b, _, h := boundFixture(t)
	for _, line := range []string{`{"v":1,"op":"prepare-update"}`, confirmedApply} {
		if r := desktopUpdateRPC(t, b, line); r.OK || r.UpdateReceipt == nil || r.UpdateReceipt.Status != "rejected" {
			t.Fatal("accepted legacy after negotiation", r)
		}
	}
	line := prepareBound(t, b)
	for _, bad := range []string{"0", "-1", "4294967296", "1.5", "null", `"1234"`, `1234,"clientPid":2`} {
		if _, ok := parseDesktopRequest([]byte(strings.Replace(line, "1234", bad, 1))); ok {
			t.Fatalf("invalid clientPid %s", bad)
		}
	}
	for _, drop := range []string{`"allowDisconnect":true,`, `"requestId":"apply",`, `,"clientPid":1234`} {
		if _, ok := parseDesktopRequest([]byte(strings.Replace(line, drop, "", 1))); ok {
			t.Fatal("missing required field", drop)
		}
	}
	h.decision <- winupdate.ErrElevationCancelled
	r := desktopUpdateRPC(t, b, line)
	q, _ := parseDesktopRequest([]byte(line))
	if !r.OK || r.UpdateReceipt == nil || r.UpdateReceipt.Status != "accepted" || r.UpdateReceipt.ReleaseID != q.ReleaseID ||
		r.UpdateReceipt.PreflightID != q.PreflightID || r.UpdateReceipt.RequestID != "apply" {
		t.Fatal("apply receipt", r.UpdateReceipt)
	}
	b.updater.workers.Wait()
	if r := desktopUpdateRPC(t, b, line); r.OK || h.aborts != 1 || h.commits != 0 {
		t.Fatal("permit replayed", r)
	}
}

func TestUpdatePermitBindsReadyReleaseAndSource(t *testing.T) {
	for _, kind := range []string{"expired", "release", "source", "epoch", "frozen", "revalidating", "superseded", "model", "consent", "nohelper"} {
		t.Run(kind, func(t *testing.T) {
			b, host, h := boundFixture(t)
			if kind == "consent" {
				host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true}
			}
			line := prepareBound(t, b)
			switch kind {
			case "expired":
				b.install.permit.ExpiresAt = time.Now()
			case "release":
				line = strings.Replace(line, b.updater.status.ReleaseID, strings.Repeat("b", 64), 1)
			case "source":
				b.updater.sourceRev++
			case "epoch":
				b.install.epoch = operationID()
			case "frozen":
				b.updater.stable.frozen = true
			case "revalidating":
				b.updater.status.Revalidating = true
			case "superseded":
				prepareBound(t, b)
			case "model":
				b.model.ModelID = operationID()
			case "consent":
				line = strings.Replace(line, "true", "false", 1)
			case "nohelper":
				orig := defaultUpdateRepo
				defer func() { defaultUpdateRepo = orig }()
				defaultUpdateRepo = "official/project"
				b.supervisor = nil
			}
			r := desktopUpdateRPC(t, b, line)
			if r.OK || r.UpdateReceipt == nil || r.UpdateReceipt.Status != "rejected" || h.req.InstallerPath != "" || host.begins != 0 {
				t.Fatal("unsafe permit", kind, r)
			}
		})
	}
}

func TestUpdatePermitAtomicConsumption(t *testing.T) {
	b, _, _ := boundFixture(t)
	q, _ := parseDesktopRequest([]byte(prepareBound(t, b)))
	var granted atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := b.consumePermit(q); err == nil {
				granted.Add(1)
			}
		})
	}
	wg.Wait()
	if granted.Load() != 1 {
		t.Fatal("concurrent admission", granted.Load())
	}
}

func TestUpdatePermitRejectsUnobservedService(t *testing.T) {
	mockRunningUpdateService(t)
	b, host, helper := boundFixture(t)
	r := desktopUpdateRPC(t, b, fmt.Sprintf(`{"v":1,"op":"prepare-update","requestId":"pre","releaseId":"%s"}`, b.updater.Snapshot().ReleaseID))
	if r.UpdatePreflight == nil || !r.UpdatePreflight.Blocked || r.UpdatePreflight.BlockReason != updateDomainUnknown ||
		b.install.permit != nil || host.begins != 0 || helper.req.TransactionID != "" {
		t.Fatal("local model claimed a running service", r.UpdatePreflight)
	}
}

func TestUpdatePermitReverifyAfterUAC(t *testing.T) {
	for _, kind := range []string{"replace", "reconnect", "worker", "ended", "transient", "new", "console", "domains", "uncertain", "other-journal"} {
		t.Run(kind, func(t *testing.T) {
			b, host, h := boundFixture(t)
			old := queryInstallEnvironment
			defer func() { queryInstallEnvironment = old }()
			env := installEnvironment{SessionID: 2, StateDirs: []string{b.dir}}
			other := t.TempDir()
			if kind == "other-journal" {
				env.StateDirs = []string{b.dir, other}
				env.ServiceDir = other
			}
			queryInstallEnvironment = func(string) (installEnvironment, error) { return env, nil }
			if kind != "new" {
				host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true, ActivityRevision: 54}
			}
			line := prepareBound(t, b)
			startBridgeAuthorization(t, b, h, line)
			if h.req.ProtocolVersion != winupdate.ProtocolVersionV2 || !cacheHex(h.req.TransactionID, 32) ||
				!cacheHex(h.req.MaintenanceID, 32) || h.req.ReleaseID != b.updater.status.ReleaseID {
				t.Fatal("wrong v2 request")
			}
			switch kind {
			case "replace":
				host.activity.ActivityRevision++
			case "reconnect":
				host.activity.InboundState = "reconnecting"
				host.activity.ActivityRevision++
			case "worker":
				host.activity.WorkerID = operationID()
			case "ended":
				host.activity = SessionActivitySnapshot{ActivityRevision: 55}
			case "transient":
				host.activity = SessionActivitySnapshot{ActivityRevision: 56, AdmissionRevision: 1}
			case "new":
				host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true, ActivityRevision: 1}
			case "console":
				env.SessionID = ^uint32(0)
			case "domains":
				env.StateDirs = []string{b.dir, other}
				env.ServiceDir = other
			case "uncertain":
				host.activityErr = errors.New("private")
			case "other-journal":
				if err := os.WriteFile(filepath.Join(other, windisplay.JournalFilename), []byte("pending"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			h.decision <- nil
			b.updater.workers.Wait()
			s := b.updater.Snapshot()
			if kind == "ended" {
				if !s.HandoffCommitted || h.commits != 1 || host.begins != 1 || host.round != h.req.MaintenanceID {
					t.Fatal("confirmed idle", s)
				}
			} else if s.HandoffCommitted || s.State != "ready" || strings.Contains(s.Message, "private") || host.begins != 0 || h.aborts != 1 || h.commits != 0 {
				t.Fatal("unsafe drain", kind, s)
			}
		})
	}
}

func TestUpdatePermitCommitAckLoss(t *testing.T) {
	b, host, h := boundFixture(t)
	line := prepareBound(t, b)
	h.commitErr = io.EOF
	startBridgeAuthorization(t, b, h, line)
	h.decision <- nil
	b.updater.workers.Wait()
	s := b.updater.Snapshot()
	if s.State != "outcome_unknown" || s.HandoffCommitted || s.InstallOutcome != "unknown" || s.InstallNotice == "" ||
		h.commits != 1 || h.aborts != 0 || host.aborts != 0 || !b.model.maintenance || desktopUpdateRPC(t, b, line).OK || b.updater.StartCheck() == nil {
		t.Fatal("unconfirmed commit retried or aborted", s)
	}
	old := readInstallResults
	defer func() { readInstallResults = old }()
	record := winupdate.ResultRecord{TransactionID: h.req.TransactionID, ReleaseID: h.req.ReleaseID, Phase: "install_done", Outcome: "setup_failed"}
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return []winupdate.ResultRecord{record}, nil }
	b.reconcileInstall(t.Context(), true)
	if host.aborts != 0 {
		t.Fatal("aborted under held lock")
	}
	if runtime.GOOS == "windows" {
		h.release()
		b.reconcileInstall(t.Context(), true)
		if s := b.updater.Snapshot(); s.InstallOutcome != "setup_failed" || host.aborts != 1 || b.model.maintenance || s.State == "ready" {
			t.Fatal("failed reconciliation", s)
		}
	}
}

func TestUpdateResultPrecedenceAnd3010(t *testing.T) {
	now := time.Now()
	code := uint32(3010)
	r := winupdate.ResultRecord{Phase: "install_done", Outcome: "reboot_required", SetupExitCode: &code, RebootRequired: true, TargetVersion: "1.2.3", CompletedAt: now, ServiceRequired: true, ServiceRestored: true, WorkerReady: true}
	check := func(version string, boot time.Time, service bool, want string) {
		t.Helper()
		if got := reconcileOutcome(r, version, boot, service); got != want || installNotice(got) == "" {
			t.Fatal(got, want)
		}
	}
	later := now.Add(time.Hour)
	check("1.2.3", now, true, "reboot_required")
	check("1.2.2", later, true, "reboot_required")
	check("1.2.3", later, false, "reboot_required")
	check("1.2.3", later, true, "installed")
	r.WorkerReady = false
	check("1.2.3", later, true, "recovery_failed")
	code = 5
	check("1.2.3", later, true, "setup_failed")
	r.Phase = "commit_pending"
	check("1.2.3", later, true, "unknown")
}

func TestUpdateResultCacheRetention(t *testing.T) {
	c := isolatedUpdateCache(t)
	id := strings.Repeat("3", 64)
	dir := filepath.Join(c.root, "releases", id)
	if err := createPrivateUpdateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, updateInstallerName(currentAppVersion()))
	if _, err := writeCacheObject(path, []byte("installer")); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"preparing", "commit_pending", "committed", "install_done"} {
		c.cleanupInstalled(t.Context(), []winupdate.ResultRecord{{ReleaseID: id, Phase: phase, Outcome: "unknown"}})
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("deleted while %s: %v", phase, err)
		}
	}
	release, err := c.tryLock(cacheLeaseOffset(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	c.cleanupInstalled(t.Context(), nil)
	release()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("deleted under read lease", err)
	}
	c.cleanupInstalled(t.Context(), nil)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old installer not retired", err)
	}
}

func TestUpdateResultStartupAndExplicitRecheck(t *testing.T) {
	b, host, h := newBridgeUpdateFixture(t)
	old := readInstallResults
	defer func() { readInstallResults = old }()
	code := uint32(3010)
	record := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("b", 64),
		Phase: "install_done", Outcome: "reboot_required", ServiceRestored: true, SetupExitCode: &code,
		TargetVersion: currentAppVersion(), RebootRequired: true, CompletedAt: time.Now().UTC()}
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return []winupdate.ResultRecord{record}, nil }
	for range 2 {
		s := desktopUpdateRPC(t, b, `{"v":1,"op":"snapshot"}`).Update
		if s.InstallOutcome != "reboot_required" || !strings.Contains(s.InstallNotice, "重启 Windows") || s.HandoffCommitted {
			t.Fatal("3010 disappeared on launch", s)
		}
	}
	record.Outcome = "installed"
	record.RebootRequired = false
	code = 0
	b.reconcileInstall(t.Context(), true)
	if s := b.updater.Snapshot(); s.InstallOutcome != "installed" || host.begins != 0 || h.req.InstallerPath != "" {
		t.Fatal("reconciliation triggered installation", s)
	}
}
