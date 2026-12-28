package main

import (
	"context"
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

	"landremote/internal/manageipc"
	"landremote/internal/windisplay"
	"landremote/internal/winupdate"
)

type b2TestSupervisor struct {
	request         winupdate.TransactionRequest
	afterUAC        func()
	commits, aborts int
	commitErr       error
	readyErr        error
}

func (h *b2TestSupervisor) Begin(_ context.Context, req winupdate.TransactionRequest) (updateTransaction, error) {
	h.request = req
	return h, nil
}
func (h *b2TestSupervisor) WaitElevationReady(context.Context) error {
	if h.afterUAC != nil {
		h.afterUAC()
	}
	return h.readyErr
}
func (h *b2TestSupervisor) Commit(context.Context, []uint32) error {
	h.commits++
	return h.commitErr
}
func (h *b2TestSupervisor) Abort(context.Context) error {
	h.aborts++
	return nil
}

func managedUpdateFixture(t *testing.T) (*desktopBridge, *manageipc.Reply) {
	t.Helper()
	oldSession, oldQuery := queryManagedSession, queryInstallEnvironment
	t.Cleanup(func() { queryManagedSession, queryInstallEnvironment = oldSession, oldQuery })
	queryManagedSession = func() (uint32, error) { return 2, nil }
	queryInstallEnvironment = func(string) (installEnvironment, error) { panic("managed install discovered a legacy directory") }
	id := manageipc.NewID()
	status := &manageipc.Reply{
		Code: "ok", ServiceEpoch: manageipc.NewID(), Generation: 4, Revision: 2,
		RuntimeReady: true, Phase: "management-ready",
		Body: manageipc.ReplyBody{Page: []manageipc.Projection{{ID: id, Status: "idle", Revision: 8}}},
	}
	m := &managedBackend{mode: ManagedClient, installationID: id}
	m.exchange = func(_ context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		if ch != manageipc.Control || q.Operation != "maintenance.status" {
			return manageipc.Reply{}, errManagedUnavailable
		}
		return *status, nil
	}
	return &desktopBridge{managed: m, updateNegotiated: true, updater: testUpdater(t),
		guard: func(string) (func(), sessionActivity) { panic("managed install probed legacy lock") }}, status
}

func TestManagedUpdateAdmission(t *testing.T) {
	_, _, _ = signedB2Fixture(t)
	b, status := managedUpdateFixture(t)
	p, scope := b.inspectInstall(t.Context(), false)
	if p.Blocked || !p.ServiceManaged || len(scope.StateDirs) != 0 || len(scope.Domains) != 0 {
		t.Fatal("managed status was not obtained exclusively via management IPC", p)
	}
	status.Body.Page[0].Revision++
	p, next := b.inspectInstall(t.Context(), true)
	if p.Blocked || scope.permits(next) {
		t.Fatal("transient admission during elevation accepted")
	}
	status.RuntimeReady = false
	if p, _ := b.inspectInstall(t.Context(), true); !p.Blocked {
		t.Fatal("non-idle service accepted")
	}
	defaultUpdatePublicKey = ""
	if _, err := b.startUpdate(desktopRequest{}); err == nil || !b.managed.recovery.Load() {
		t.Fatal("missing B2 trust anchor did not require recovery")
	}
	if err := b.launchDevelopmentUpdate(desktopRequest{}, nil); err == nil {
		t.Fatal("managed development launch accepted")
	}
}

func TestManagedUpdatePermit(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI required")
	}
	for _, scenario := range []string{"ok", "generation", "admission", "service", "source", "epoch", "expired", "tampered", "lost-ack", "no-helper", "incompatible"} {
		t.Run(scenario, func(t *testing.T) {
			_, v, _ := signedB2Fixture(t)
			b, status := managedUpdateFixture(t)
			mockInstallJournal(t)
			u := b.updater
			u.resetLocked(updateConfig{Source: "auto"})
			lease := (signedCacheFixture{cache: u.cache}).publish(t, v, setupBody)
			u.stable.Release = v
			u.status.LatestVersion = v.Tag
			u.readyLocked(lease)
			h := &b2TestSupervisor{}
			b.supervisor = h
			h.afterUAC = func() {
				switch scenario {
				case "generation":
					status.Generation++
				case "admission":
					status.Body.Page[0].Revision++
				case "service":
					status.ServiceEpoch = manageipc.NewID()
				case "epoch":
					b.install.mu.Lock()
					b.install.epoch = operationID()
					b.install.mu.Unlock()
				case "expired":
					b.install.mu.Lock()
					b.install.permit.ExpiresAt = time.Now()
					b.install.mu.Unlock()
				case "incompatible":
					h.readyErr = winupdate.ErrUnsupported
				case "source":
					u.mu.Lock()
					u.sourceRev++
					u.mu.Unlock()
				case "tampered":
					if err := os.WriteFile(filepath.Join(filepath.Dir(lease.Path), "SHA256SUMS.txt"), []byte("corrupted"), 0600); err != nil {
						t.Error(err)
					}
				case "lost-ack":
					h.commitErr = winupdate.ErrCommitUnknown
				}
			}
			send := func(q desktopRequest) desktopReply {
				op, project := b.beginDesktopUpdate(t.Context(), q)
				var reply desktopReply
				project(&reply)
				if !op || reply.UpdateReceipt == nil || reply.UpdateReceipt.RequestID != q.UpdateRequestID ||
					reply.UpdateReceipt.Operation != q.Op || reply.UpdateReceipt.ReleaseID != q.ReleaseID {
					t.Fatal("managed receipt is unbound", reply.UpdateReceipt)
				}
				return reply
			}
			q := desktopRequest{Op: "prepare-update", UpdateRequestID: "pre", ReleaseID: v.ReleaseID}
			status.RuntimeReady = false
			reply := send(q)
			if reply.UpdateReceipt.Status != "rejected" || reply.UpdatePreflight == nil || !reply.UpdatePreflight.Blocked ||
				reply.UpdateReceipt.PreflightID != "" || b.install.permit != nil {
				t.Fatal("busy managed session issued a permit", reply.UpdateReceipt)
			}
			status.RuntimeReady = true
			reply = send(q)
			p := reply.UpdatePreflight
			if !reply.OK || p == nil || p.Blocked || !cacheHex(p.PreflightID, 32) ||
				reply.UpdateReceipt.Status != "applied" || reply.UpdateReceipt.PreflightID != p.PreflightID {
				t.Fatal("managed prepare", p, reply.UpdateReceipt)
			}
			q.Op, q.UpdateRequestID, q.PreflightID, q.ClientPID = "apply-update", "apply", p.PreflightID, 123
			if scenario == "no-helper" {
				b.supervisor = nil
				if reply := send(q); reply.OK || reply.UpdateReceipt.Status != "rejected" || !b.managed.recovery.Load() {
					t.Fatal("helper missing without recovery")
				}
				return
			}
			if reply := send(q); !reply.OK || reply.UpdateReceipt.Status != "accepted" || reply.UpdateReceipt.PreflightID != p.PreflightID {
				t.Fatal("managed apply", reply.UpdateReceipt)
			}
			u.workers.Wait()
			req := h.request
			if req.Managed == nil || req.B2Evidence == nil || req.Managed.InstallationID != b.managed.installationID ||
				req.Managed.OperationID != req.TransactionID || req.Managed.ReleaseBundleID != v.SumsSHA256 ||
				req.Managed.TargetVersion != v.Tag || req.StateDir != "" || len(req.StateDirs) != 0 ||
				len(req.Managed.WatchPIDs) != 1 || req.Managed.WatchPIDs[0] != q.ClientPID ||
				string(req.B2Evidence.Descriptor) != string(v.Descriptor) {
				t.Fatal("wrong managed helper binding")
			}
			switch scenario {
			case "ok":
				if h.commits != 1 || h.aborts != 0 || !u.Snapshot().HandoffCommitted {
					t.Fatal("managed commit failed")
				}
			case "lost-ack":
				if h.commits != 1 || h.aborts != 0 || u.Snapshot().InstallOutcome != "unknown" || b.install.pending == nil {
					t.Fatal("managed commit compensated")
				}
				code := uint32(3010)
				record := winupdate.ResultRecord{TransactionID: req.TransactionID, ReleaseID: v.ReleaseID, TargetVersion: v.Tag,
					Phase: "install_done", Outcome: "reboot_required", RebootRequired: true, SetupExitCode: &code, CompletedAt: time.Now(),
					ServiceRequired: true, ServiceRestored: true, WorkerReady: true}
				mockInstallJournal(t, record)
				b.reconcileInstall(t.Context(), true)
				if u.Snapshot().InstallOutcome != "reboot_required" || b.install.pending == nil {
					t.Fatal("managed 3010 not retained")
				}
				appVersion = v.Version
				record.CompletedAt = lastSystemBoot().Add(-time.Hour)
				status.RuntimeReady = false
				mockInstallJournal(t, record)
				b.reconcileInstall(t.Context(), true)
				if u.Snapshot().InstallOutcome != "reboot_required" || b.install.pending == nil {
					t.Fatal("managed 3010 cleared without independent readiness")
				}
				status.RuntimeReady = true
				previous := verifyAudioRecovery
				t.Cleanup(func() { verifyAudioRecovery = previous })
				audioReady := false
				verifyAudioRecovery = func(context.Context) bool { return audioReady }
				b.reconcileInstall(t.Context(), true)
				if u.Snapshot().InstallOutcome != "reboot_required" || b.install.pending == nil {
					t.Fatal("managed 3010 cleared without verified audio recovery")
				}
				audioReady = true
				b.reconcileInstall(t.Context(), true)
				if u.Snapshot().InstallOutcome != "installed" || b.install.pending != nil || h.aborts != 0 {
					t.Fatal("managed 3010 unresolved after confirmed restart")
				}
			default:
				if h.commits != 0 || h.aborts != 1 || u.Snapshot().HandoffCommitted {
					t.Fatal("unsafe managed commit", scenario)
				}
				if scenario == "incompatible" && !b.managed.recovery.Load() {
					t.Fatal("incompatible helper did not require repair")
				}
			}
			if _, err := b.startUpdate(q); err == nil {
				t.Fatal("replayed permit accepted")
			}
		})
	}
}

func TestB2FirstHopPermit(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI required")
	}
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing-helper-%v", missing), func(t *testing.T) {
			_, v, _ := signedB2Fixture(t)
			u := testUpdater(t)
			dir := filepath.Dir(u.path)
			model := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, &bridgeUpdateBackend{})
			t.Cleanup(model.close)
			b := &desktopBridge{dir: dir, model: model, updater: u, updateNegotiated: true}
			u.resetLocked(updateConfig{Source: "auto"})
			u.stable.Release = v
			u.status.LatestVersion = v.Tag
			u.readyLocked((signedCacheFixture{cache: u.cache}).publish(t, v, setupBody))
			h := &bridgeUpdateHelper{prompt: make(chan struct{}), decision: make(chan error, 1)}
			if !missing {
				b.supervisor = h
				h.decision <- nil
				t.Cleanup(func() {
					if h.release != nil {
						h.release()
					}
				})
			}
			q := desktopRequest{UpdateRequestID: "prepare", ReleaseID: v.ReleaseID}
			p, err := b.prepareUpdate(t.Context(), q)
			if err != nil || p.Blocked || p.ServiceManaged {
				t.Fatal("standalone B2 preflight", p, err)
			}
			q.UpdateRequestID, q.PreflightID, q.ClientPID = "start", p.PreflightID, 1234
			_, err = b.startUpdate(q)
			if missing {
				if err == nil || !b.b2RecoveryRequired() || u.Snapshot().HandoffCommitted {
					t.Fatal("B2 first hop accepted a missing helper")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			u.workers.Wait()
			req := h.req
			if req.Managed != nil || req.B2Evidence == nil || string(req.B2Evidence.Descriptor) != string(v.Descriptor) ||
				req.StateDir != b.dir || len(req.StateDirs) != 1 || req.StateDirs[0] != b.dir ||
				h.commits != 1 || h.aborts != 0 || !u.Snapshot().HandoffCommitted || b.b2RecoveryRequired() {
				t.Fatal("first hop required an existing service or lost evidence", u.Snapshot())
			}
		})
	}
}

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

// Mirror the watcher's durable replacement without using the real user's
// result directory. The tests still acquire the real maintenance gates.
func mockInstallJournal(t *testing.T, records ...winupdate.ResultRecord) {
	t.Helper()
	read, resolve := readInstallResults, resolveInstallResult
	t.Cleanup(func() { readInstallResults, resolveInstallResult = read, resolve })
	readInstallResults = func() ([]winupdate.ResultRecord, error) {
		return append([]winupdate.ResultRecord(nil), records...), nil
	}
	resolveInstallResult = func(r winupdate.ResultRecord, retire bool) (winupdate.ResultRecord, error) {
		for i := range records {
			if records[i] == r && r.Outcome == "unknown" {
				r.Phase = "install_done"
				if retire {
					r.Phase = "retired"
				}
				records[i] = r
				return r, nil
			}
		}
		t.Fatalf("unexpected journal replacement %+v", r)
		return r, nil
	}
}

func TestUpdatePermitAbandonedCommit(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires cross-process recovery locks")
	}
	for _, phase := range []string{"commit_pending", "committed"} {
		t.Run(phase, func(t *testing.T) {
			b, host, h := boundFixture(t)
			h.commitErr = io.EOF
			startBridgeAuthorization(t, b, h, prepareBound(t, b))
			h.decision <- nil
			b.updater.workers.Wait()
			mockInstallJournal(t, winupdate.ResultRecord{TransactionID: h.req.TransactionID, ReleaseID: h.req.ReleaseID,
				TargetVersion: h.req.TargetVersion, Phase: phase, Outcome: "unknown", CompletedAt: time.Now().UTC()})
			if phase == "committed" {
				read := readInstallResults
				readInstallResults = func() ([]winupdate.ResultRecord, error) {
					records, _ := read()
					return records, errors.New("another damaged transaction")
				}
			}
			b.reconcileInstall(t.Context(), true)
			if records, _ := readInstallResults(); records[0].Phase != phase || host.aborts != 0 || b.install.pending == nil {
				t.Fatal("recovered under an active admission lock", records)
			}
			h.release()
			b.reconcileInstall(t.Context(), true)
			b.reconcileInstall(t.Context(), true)
			s := b.updater.Snapshot()
			if records, _ := readInstallResults(); records[0].Phase != "install_done" || records[0].Outcome != "unknown" ||
				b.install.pending != nil || b.updater.installInProgress() || b.model.maintenance || host.aborts != 1 ||
				s.InstallOutcome != "unknown" || s.InstallNotice == "" || s.State != "error" || h.commits != 1 || h.aborts != 0 {
				t.Fatal("abandoned transaction stuck or retried", records, s)
			}
		})
	}
}

func TestUpdateResultRestartAndSupersededPins(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires cross-process recovery locks")
	}
	b, host, h := newBridgeUpdateFixture(t)
	now := time.Now().UTC()
	old := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("a", 64),
		Phase: "commit_pending", Outcome: "unknown", TargetVersion: "v8.0.0", CompletedAt: now.Add(-time.Hour)}
	latest := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("b", 64),
		Phase: "committed", Outcome: "unknown", TargetVersion: "v9.0.0", CompletedAt: now}
	mockInstallJournal(t, latest, old)
	release, err := acquireMaintenanceAdmissionLock(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	b.reconcileInstall(t.Context(), false)
	if records, _ := readInstallResults(); records[0] != latest || records[1] != old {
		t.Fatal("retired live transaction", records)
	}
	release()
	b.reconcileInstall(t.Context(), true)
	records, _ := readInstallResults()
	keep := protectedInstallers(records)
	if records[0].Phase != "install_done" || records[1].Phase != "retired" || len(keep) != 1 || !keep[latest.ReleaseID] {
		t.Fatal("restart did not preserve only the current unresolved installer", records, keep)
	}
	code := uint32(0)
	success := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("c", 64),
		Phase: "install_done", Outcome: "installed", TargetVersion: currentAppVersion(), CompletedAt: now.Add(time.Hour),
		ServiceRestored: true, SetupExitCode: &code}
	mockInstallJournal(t, success, records[0], records[1])
	// A successful result normally stops polling. A contended retirement
	// still needs a chance to finish once Setup releases the active gate.
	releaseActive, err := acquireExclusiveSessionGuard(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	b.reconcileInstall(t.Context(), true)
	releaseActive()
	if records, _ := readInstallResults(); len(protectedInstallers(records)) != 1 || b.updater.Snapshot().InstallOutcome != "installed" {
		t.Fatal("retired under an active Setup lock", records)
	}
	b.install.checked = time.Now().Add(-time.Minute)
	b.reconcileInstall(t.Context(), false)
	if records, _ := readInstallResults(); len(protectedInstallers(records)) != 0 || b.updater.Snapshot().InstallOutcome != "installed" {
		t.Fatal("later success did not free obsolete pins", records)
	}
	old.TargetVersion = currentAppVersion()
	mockInstallJournal(t, old)
	b.reconcileInstall(t.Context(), true)
	if records, _ := readInstallResults(); len(protectedInstallers(records)) != 0 || b.updater.Snapshot().InstallOutcome != "unknown" ||
		h.req.InstallerPath != "" || host.aborts != 0 || host.begins != 0 {
		t.Fatal("retirement of current target inferred success or retried installation", records)
	}
}

func TestUpdateLivePreparationDoesNotSupersedeResult(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires cross-process recovery locks")
	}
	b, _, _ := newBridgeUpdateFixture(t)
	now := time.Now().UTC()
	active := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("a", 64),
		Phase: "preparing", Outcome: "unknown", TargetVersion: "v9.0.0", CompletedAt: now}
	old := winupdate.ResultRecord{TransactionID: operationID(), ReleaseID: strings.Repeat("b", 64),
		Phase: "install_done", Outcome: "unknown", TargetVersion: "v8.0.0", CompletedAt: now.Add(-time.Hour)}
	mockInstallJournal(t, active, old)
	resolveInstallResult = func(r winupdate.ResultRecord, retire bool) (winupdate.ResultRecord, error) {
		if r != active || retire {
			t.Fatal("used provisional preparation as proof of supersession", r)
		}
		return r, errors.New("watcher active")
	}
	b.reconcileInstall(t.Context(), true)
	if !b.install.retryResults {
		t.Fatal("live preparation did not schedule another check")
	}
}

func TestUpdateResultDamageOverridesSuccess(t *testing.T) {
	b, _, _ := newBridgeUpdateFixture(t)
	read := readInstallResults
	t.Cleanup(func() { readInstallResults = read })
	code := uint32(0)
	success := winupdate.ResultRecord{TransactionID: operationID(), Phase: "install_done", Outcome: "installed",
		SetupExitCode: &code, ServiceRestored: true, TargetVersion: currentAppVersion()}
	readInstallResults = func() ([]winupdate.ResultRecord, error) {
		return []winupdate.ResultRecord{success}, errors.New("unreadable result")
	}
	b.reconcileInstall(t.Context(), true)
	if s := b.updater.Snapshot(); s.InstallOutcome != "unknown" || !strings.Contains(s.InstallNotice, "无法读取") {
		t.Fatal("older success masked damaged result", s)
	}
}

func TestUpdateResultRecoveryFailureAlsoRequiresReboot(t *testing.T) {
	b, _, _ := newBridgeUpdateFixture(t)
	code := uint32(3010)
	r := winupdate.ResultRecord{TransactionID: operationID(), Phase: "install_done", Outcome: "recovery_failed",
		SetupExitCode: &code, RebootRequired: true, TargetVersion: currentAppVersion(), CompletedAt: time.Now().UTC()}
	mockInstallJournal(t, r)
	for range 2 {
		b.reconcileInstall(t.Context(), true)
		if s := b.updater.Snapshot(); s.InstallOutcome != "recovery_failed" || !strings.Contains(s.InstallNotice, "恢复主机服务") ||
			!strings.Contains(s.InstallNotice, "重启 Windows") {
			t.Fatal("lost recovery failure or reboot notice", s)
		}
	}
	if notice := resultNotice(r, "recovery_failed", r.CompletedAt.Add(time.Hour)); notice != installNotice("recovery_failed") {
		t.Fatal("reboot notice persisted past a confirmed boot", notice)
	}
	if boot := lastSystemBoot(); !boot.IsZero() {
		r.CompletedAt = boot.Add(-time.Hour)
		mockInstallJournal(t, r)
		b.install.checked = time.Now().Add(-time.Minute)
		b.reconcileInstall(t.Context(), false)
		if s := b.updater.Snapshot(); s.InstallOutcome != "recovery_failed" || s.InstallNotice != installNotice("recovery_failed") {
			t.Fatal("post-boot refresh dropped the recovery warning or kept the reboot notice", s)
		}
	}
}

func TestSetupFailureRecoveryNotice(t *testing.T) {
	failed, reboot, ok := uint32(5), uint32(3010), uint32(0)
	const service = "上次更新后未能确认主机服务已恢复，请检查本机服务。"
	const worker = "上次服务已启动，但未能确认工作进程就绪，请检查远程连接。"
	for _, tc := range []struct {
		name                      string
		code                      *uint32
		required, restored, ready bool
		outcome, extra            string
	}{
		{"service", &failed, true, false, false, "setup_failed", service},
		{"worker", &failed, true, true, false, "setup_failed", worker},
		{"recovered", &failed, true, true, true, "setup_failed", ""},
		{"not required", &failed, false, false, false, "setup_failed", ""},
		{"before setup", nil, true, false, false, "setup_failed", ""},
		{"pending reboot", &reboot, true, false, false, "recovery_failed", installNotice("reboot_required")},
		{"installed", &ok, true, true, true, "installed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			rec := winupdate.ResultRecord{Phase: "install_done", TargetVersion: "1.2.3", CompletedAt: now,
				Outcome: tc.outcome, SetupExitCode: tc.code, RebootRequired: tc.code != nil && *tc.code == 3010,
				ServiceRequired: tc.required, ServiceRestored: tc.restored, WorkerReady: tc.ready}
			for _, boot := range []time.Time{now.Add(-time.Hour), now.Add(-time.Hour), now.Add(time.Hour)} {
				outcome := reconcileOutcome(rec, rec.TargetVersion, boot, tc.ready)
				want := installNotice(tc.outcome)
				if !rec.RebootRequired || !boot.After(now) {
					want += tc.extra
				}
				if notice := resultNotice(rec, outcome, boot); outcome != tc.outcome || notice != want {
					t.Fatalf("outcome %q notice %q, want %q %q", outcome, notice, tc.outcome, want)
				}
			}
		})
	}
}

func TestManagedUpdateBlockedInstallHint(t *testing.T) {
	read, resolve, domains := readInstallResults, resolveInstallResult, resultMaintenanceDirs
	t.Cleanup(func() { readInstallResults, resolveInstallResult, resultMaintenanceDirs = read, resolve, domains })
	resolveInstallResult = func(winupdate.ResultRecord, bool) (winupdate.ResultRecord, error) {
		panic("blocked desktop modified the watcher journal")
	}
	resultMaintenanceDirs = func(string) ([]string, error) { panic("blocked desktop discovered lock domains") }
	code := uint32(3010)
	r := winupdate.ResultRecord{Phase: "install_done", Outcome: "reboot_required", SetupExitCode: &code, RebootRequired: true,
		ReleaseID: strings.Repeat("a", 64), TargetVersion: currentAppVersion(), CompletedAt: time.Now().UTC(),
		ServiceRequired: true, ServiceRestored: true, WorkerReady: true}
	var readErr error
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return []winupdate.ResultRecord{r}, readErr }
	check := func(outcome, notice string) {
		t.Helper()
		s := blockedInstallHint()
		if s.InstallOutcome != outcome || s.InstallNotice != notice || s.HandoffCommitted || s.SignatureVerified ||
			s.ReleaseID != "" || s.State != "" || s.BoundInstallSupported || s.AutomationSupported || s.ConfigValid {
			t.Fatal("unexpected maintenance hint", s)
		}
	}
	check("reboot_required", installNotice("reboot_required"))
	b := blockedBridge(Maintenance)
	b.installed = true
	defer b.Close()
	snapshot := func() desktopReply {
		return b.handle(t.Context(), desktopRequest{Version: 1, Op: "snapshot", UpdateSchema: 4})
	}
	if s := snapshot(); s.ServiceStatus != "maintenance" || s.MaintenancePhase != "reboot_required" || s.Update.InstallNotice != installNotice("reboot_required") || s.ControllerAvailable || s.OK || b.updater != nil {
		t.Fatal("fenced desktop lost the reboot notice or granted access", s)
	}
	r.Outcome, r.WorkerReady = "recovery_failed", false
	check("recovery_failed", installNotice("recovery_failed")+installNotice("reboot_required"))
	if s := snapshot(); !s.RecoveryRequired || s.MaintenancePhase != "recovery_failed" || s.Update.InstallNotice != installNotice("recovery_failed")+installNotice("reboot_required") {
		t.Fatal("fenced desktop lost recovery or reboot notice", s)
	}
	r.CompletedAt, r.Outcome, r.WorkerReady = lastSystemBoot().Add(-time.Hour), "reboot_required", true
	check("reboot_required", installNotice("reboot_required"))
	r.Outcome, r.RebootRequired, code = "installed", false, 0
	check("unknown", installNotice("unknown"))
	r.Outcome = "setup_failed"
	readErr = errors.New("partial journal")
	check("unknown", installNotice("unknown"))
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return nil, nil }
	check("", "")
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
