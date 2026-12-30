package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winaudio"
	"landremote/internal/winmedia"
	"landremote/internal/winupdate"
)

// Never query SCM or a live resident from a unit test, including legacy bridge fixtures.
func init() {
	activityServiceDomain = func() (string, bool, error) { return "", false, nil }
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return nil, nil }
	resultMaintenanceDirs = func(dir string) ([]string, error) { return []string{dir}, nil }
	queryInstallEnvironment = func(dir string) (installEnvironment, error) {
		return installEnvironment{SessionID: 1, StateDirs: []string{dir}}, nil
	}
	desktopWorker = func(string) workbenchDialer { return nil }
	desktopServiceStatus = func() (bool, bool) { return false, false }
	queryResidentActive = func(context.Context, string) sessionActivity { return sessionUnknown }
}

func TestDesktopServiceMissingSignaling(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	b := newServiceBridge(t.Context(), residentOptions{dir: dir}, func(context.Context) (workbenchConn, error) {
		return nil, errWorkbench
	})
	defer b.Close()
	b.serviceStatus = func() (bool, bool) { return true, true }
	snapshot := func() desktopReply { return b.handle(t.Context(), desktopRequest{Op: "snapshot"}) }
	r := snapshot()
	if r.Mode != "service-controller" || !r.ServiceRunning || r.ControllerAvailable || r.HostManageable ||
		r.Code != "service-unavailable" || !r.ServiceStartFailed || r.Message != missingSignalMessage {
		t.Fatal(r)
	}
	const url = "wss://example.invalid"
	if _, err := rendezvous.LoadOrCreateIdentity(dir); err != nil {
		t.Fatal(err)
	}
	if r := snapshot(); !r.PairState.CanPairDirect || !r.ServiceStartFailed || r.Message != missingSignalMessage {
		t.Fatal("offline pairing hid service guidance", r)
	}
	b.model.o.signal = url
	if r := snapshot(); r.ServiceStartFailed || r.Message != "正在连接后台系统服务…" {
		t.Fatal(r)
	}
	b.model.o.signal = ""
	t.Setenv("LANDREMOTE_SIGNAL_URL", url)
	if r := snapshot(); r.Message != "正在连接后台系统服务…" {
		t.Fatal(r)
	}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	if err := rendezvous.SaveSignalConfig(dir, rendezvous.SignalConfig{URL: url}); err != nil {
		t.Fatal(err)
	}
	if r := snapshot(); r.Message != "正在连接后台系统服务…" {
		t.Fatal(r)
	}
}

func TestDesktopUpdateV4Negotiation(t *testing.T) {
	for _, raw := range []string{
		`{"v":1,"op":"snapshot","updateSchema":4,"updateSchema":4}`,
		`{"v":1,"op":"snapshot","UpdateSchema":4}`,
		`{"v":1,"op":"snapshot","updateSchema":null}`,
		`{"v":1,"op":"snapshot","updateSchema":"4"}`,
		`{"v":1,"op":"snapshot","updateSchema":3}`,
		`{"v":1,"op":"snapshot","updateResume":false}`,
		`{"v":1,"op":"set-update-automation","autoDownload":true}`,
		`{"v":1,"op":"set-update-automation","requestId":"a","configRevision":"b"}`,
		`{"v":1,"op":"set-update-automation","requestId":"a","configRevision":"b","autoCheck":"false"}`,
		`{"v":1,"op":"set-update-automation","requestId":"a","configRevision":"b","AutoCheck":true}`,
		`{"v":1,"op":"set-update-config","source":"auto","source":"mirror"}`,
		`{"v":1,"op":"set-update-config","source":"auto","configRevision":null}`,
	} {
		if _, ok := parseDesktopRequest([]byte(raw)); ok {
			t.Fatal("accepted", raw)
		}
	}
	u := testUpdater(t)
	b := desktopBridge{dir: filepath.Dir(u.path), updater: u, serviceStatus: func() (bool, bool) { return false, false }}
	call := func(line string) desktopReply {
		t.Helper()
		q, ok := parseDesktopRequest([]byte(line))
		if !ok {
			t.Fatal("bad request", line)
		}
		return b.handle(t.Context(), q)
	}
	plain := `{"v":1,"op":"snapshot"}`
	resume := `{"v":1,"op":"snapshot","updateResume":true}`
	legacy := call(plain).Update
	if legacy.UpdateNegotiated || legacy.UpdateSchema != 4 || !legacy.SourceProbeSupported || !legacy.BoundInstallSupported || legacy.Source == "auto" || legacy.AutoDownloadEffective || !legacy.ConfigValid {
		t.Fatal(legacy)
	}
	if call(resume).OK || call(`{"v":1,"op":"set-update-config","source":"auto"}`).OK || call(`{"v":1,"op":"set-update-automation","requestId":"a","configRevision":"b","autoCheck":false}`).OK {
		t.Fatal("negotiation bypass")
	}
	s := call(`{"v":1,"op":"snapshot","updateSchema":4}`).Update
	if !s.UpdateNegotiated || s.Source != "auto" || !call(plain).Update.UpdateNegotiated || !call(resume).Update.UpdateNegotiated {
		t.Fatal(s)
	}
	const secret = "fixture-local-secret"
	r := call(`{"v":1,"op":"set-update-config","source":"auto","requestId":"save","configRevision":"` + s.ConfigRevision + `","token":"` + secret + `"}`)
	if !r.OK || r.UpdateReceipt == nil || !r.UpdateReceipt.Persisted || r.UpdateReceipt.RequestID != "save" || r.Update.ConfigRevision == s.ConfigRevision {
		t.Fatal(r.Code)
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), u.config.protected) {
		t.Fatal("sensitive data leaked")
	}
	r = call(`{"v":1,"op":"set-update-automation","requestId":"off","configRevision":"` + s.ConfigRevision + `","autoCheck":false}`)
	if !r.OK || r.Update.AutoCheck || !r.Update.AutoDownload || r.UpdateReceipt == nil || !r.UpdateReceipt.Applied || !r.UpdateReceipt.Persisted || r.UpdateReceipt.Operation != "set-update-automation" {
		t.Fatal(r.Code)
	}
	r = call(`{"v":1,"op":"set-update-automation","requestId":"on","configRevision":"` + s.ConfigRevision + `","autoCheck":true}`)
	if r.OK || r.Update.AutoCheck || r.UpdateReceipt == nil || r.UpdateReceipt.Applied || r.UpdateReceipt.Reason == "" {
		t.Fatal("stale enable accepted")
	}
}

func TestDesktopUpdateDraftRevisionAndIncrementalSave(t *testing.T) {
	u := testUpdater(t)
	dir := filepath.Dir(u.path)
	a := &desktopBridge{dir: dir, updater: u}
	b := &desktopBridge{dir: dir, updater: newAppUpdater(t.Context(), dir)}
	defer b.Close()
	const negotiate = `{"v":1,"op":"snapshot","updateSchema":4}`
	draft := desktopUpdateRPC(t, a, negotiate).Update
	desktopUpdateRPC(t, b, negotiate)
	save := func(bridge *desktopBridge, revision, patch string) desktopReply {
		t.Helper()
		return desktopUpdateRPC(t, bridge, `{"v":1,"op":"set-update-config","requestId":"save","configRevision":"`+revision+`",`+patch+`}`)
	}
	repoEdit := save(b, draft.ConfigRevision, `"repo":"other/fork"`)
	if !repoEdit.OK || repoEdit.Update.Source != "auto" {
		t.Fatal(repoEdit.Message, repoEdit.Update)
	}
	poll := desktopUpdateRPC(t, a, `{"v":1,"op":"snapshot"}`).Update
	if poll.Repo != "other/fork" || poll.ConfigRevision == draft.ConfigRevision {
		t.Fatal("poll did not observe other instance", poll)
	}
	const mirror = `"mirrorUrl":"https://custom.invalid/latest.json"`
	conflict := save(a, draft.ConfigRevision, `"repo":null,`+mirror)
	if conflict.OK || conflict.UpdateReceipt == nil || conflict.UpdateReceipt.Status != "rejected" ||
		conflict.UpdateReceipt.Reason != errStaleRevision.Error() || conflict.Update.ConfigRevision != poll.ConfigRevision {
		t.Fatal("stale mirror draft accepted", conflict.UpdateReceipt)
	}
	if r := desktopUpdateRPC(t, a, `{"v":1,"op":"set-update-config","repo":"old/repo"}`); r.OK {
		t.Fatal("missing negotiated revision accepted")
	}
	r := save(a, poll.ConfigRevision, `"source":null,"repo":null,`+mirror)
	if !r.OK || r.Update.Repo != "other/fork" {
		t.Fatal("null repo clobbered disk", r.Update)
	}
	r = save(a, r.Update.ConfigRevision, `"token":"local-token"`)
	if !r.OK || !r.Update.HasToken {
		t.Fatal("token-only patch failed")
	}
	r = save(a, r.Update.ConfigRevision, `"clearToken":true`)
	cfg, err := loadUpdateConfig(u.path, dir)
	if !r.OK || err != nil || cfg.Token != "" || cfg.Repo != "other/fork" || cfg.MirrorURL != "https://custom.invalid/latest.json" || cfg.Source != "auto" {
		t.Fatal("incremental update lost a setting", err)
	}
	// A stale disable is allowed, but the receipt must identify the actual
	// disk revision it patched, never the original editor revision.
	off := desktopUpdateRPC(t, b, `{"v":1,"op":"set-update-automation","requestId":"off","configRevision":"`+poll.ConfigRevision+`","autoCheck":false}`)
	if !off.OK || off.UpdateReceipt == nil || off.UpdateReceipt.PreviousConfigRevision != r.Update.ConfigRevision ||
		off.UpdateReceipt.ConfigRevision != off.Update.ConfigRevision || off.UpdateReceipt.ConfigRevision == r.Update.ConfigRevision {
		t.Fatal("ambiguous write acknowledgement", off.UpdateReceipt)
	}
}

func TestDesktopUpdateControlSkipsWorkbenchPoll(t *testing.T) {
	u := testUpdater(t)
	dir := filepath.Dir(u.path)
	var calls atomic.Int32
	w := &workbenchBackend{ctx: t.Context(), dial: func(context.Context) (workbenchConn, error) {
		calls.Add(1)
		return nil, errWorkbench
	}}
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, w)
	b := &desktopBridge{dir: dir, updater: u, model: m, worker: w, updateNegotiated: true}
	defer b.Close()
	off := desktopUpdateRPC(t, b, `{"v":1,"op":"set-update-automation","requestId":"off","configRevision":"`+u.Snapshot().ConfigRevision+`","autoCheck":false}`)
	cancel := desktopUpdateRPC(t, b, `{"v":1,"op":"cancel-update","requestId":"cancel"}`)
	if !off.OK || !cancel.OK || calls.Load() != 0 {
		t.Fatal("control waited on a presentation poll", off.Message, cancel.Message, calls.Load())
	}
}

func TestDesktopUpdateRequests(t *testing.T) {
	for _, line := range []string{
		`{"v":2,"op":"check-update"}`, `{"op":"apply-update"}`,
		`{"v":1,"op":"download-update","mode":""}`, `{"v":1,"op":"snapshot","token":""}`,
		`{"v":1,"op":"set-update-config","repo":null}`, `{"v":1,"op":"set-update-config","repo":"","bad":true}`,
		`{"v":1,"op":"set-update-config","repo":"","clearToken":"true"}`,
		`{"v":1,"op":"prepare-update","allowDisconnect":true}`, `{"v":1,"op":"cancel-update","clientPid":1}`,
		`{"v":1,"op":"apply-update","clientPid":-1}`, `{"v":1,"op":"apply-update","clientPid":4294967296}`,
		`{"v":1,"op":"apply-update","clientPid":null}`, `{"v":1,"op":"apply-update","allowDisconnect":"true"}`,
		`{"v":1,"op":"apply-update","allowDisconnect":null}`, `{"v":1,"op":"apply-update","path":"bad"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Error(line)
		}
	}
}

func TestDesktopBridgeUpdateSourceConfig(t *testing.T) {
	u := testUpdater(t)
	b := desktopBridge{dir: filepath.Dir(u.path), updater: u, serviceStatus: func() (bool, bool) { return false, false }}
	const token = "fixture-update-bridge-secret"
	const mirror = "https://updates.example.com/custom/latest.json"
	call := func(line string) desktopUpdateStatus {
		t.Helper()
		var out strings.Builder
		if err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader(line)), &out, func(q desktopRequest) desktopReply {
			return b.handle(t.Context(), q)
		}); err != nil {
			t.Fatal(err)
		}
		var reply desktopReply
		if strings.Contains(out.String(), token) || json.Unmarshal([]byte(out.String()), &reply) != nil || !reply.OK {
			t.Fatal("invalid or unsafe update settings response")
		}
		return reply.Update
	}
	if s := call(`{"v":1,"op":"set-update-config","repo":"org/project","token":"` + token + `","clearToken":false}`); s.Source != "github" || s.Repo != "org/project" || !s.HasToken {
		t.Fatal(s)
	}
	if s := call(`{"v":1,"op":"set-update-config","source":"mirror","mirrorUrl":"` + mirror + `","repo":"org/project","token":"","clearToken":false}`); s.Source != "mirror" || s.MirrorURL != mirror || s.Repo != "org/project" || !s.HasToken || u.config.Token != token {
		t.Fatal(s)
	}
	if s := call(`{"v":1,"op":"set-update-config","source":"github"}`); s.Source != "github" || s.MirrorURL != mirror || s.Repo != "org/project" || !s.HasToken {
		t.Fatal(s)
	}
	if s := call(`{"v":1,"op":"set-update-config","source":"mirror","repo":"org/project","token":"","clearToken":true}`); s.Source != "mirror" || s.MirrorURL != mirror || s.HasToken {
		t.Fatal(s)
	}
	cfg, err := loadUpdateConfig(u.path, b.dir)
	if err != nil || cfg.Source != "mirror" || cfg.MirrorURL != mirror || cfg.Repo != "org/project" || cfg.Token != "" {
		t.Fatal("mirror settings did not persist or token was not cleared")
	}
}

func TestDesktopUpdateModes(t *testing.T) {
	for _, busy := range []bool{true, false} {
		t.Run(map[bool]string{true: "resident", false: "normal"}[busy], func(t *testing.T) {
			u := testUpdater(t)
			token := "fixture-" + t.Name()
			serveUpdateFixture(t, u, token, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, setupBody) })
			activity := sessionActive
			b := desktopBridge{
				dir: filepath.Dir(u.path), updater: u,
				serviceStatus:  func() (bool, bool) { return true, true },
				residentActive: func() sessionActivity { return activity },
				guard:          func(string) (func(), sessionActivity) { return func() {}, sessionIdle },
			}
			defer b.Close()
			if !busy {
				b.model = &trayModel{ctx: t.Context(), id: &rendezvous.Identity{}, o: residentOptions{dir: filepath.Dir(u.path)}, viewer: &localViewer{}}
			}
			launches := 0
			u.launch = func(string) error { launches++; return nil }
			call := func(op string) desktopReply {
				t.Helper()
				q := map[string]any{"v": 1, "op": op}
				if op == "set-update-config" {
					q["repo"] = "org/project"
					q["token"] = token
					q["clearToken"] = false
				}
				data, _ := json.Marshal(q)
				var out strings.Builder
				err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader(string(data))), &out, func(q desktopRequest) desktopReply { return b.handle(t.Context(), q) })
				var r desktopReply
				if err != nil || strings.Contains(out.String(), token) || json.Unmarshal([]byte(out.String()), &r) != nil {
					t.Fatal("unsafe or invalid JSONL response")
				}
				if r.AppVersion != currentAppVersion() || r.AppCommit != currentAppCommit() || !r.ServiceInstalled || !r.ServiceRunning || r.Update.CurrentVersion != currentAppVersion() {
					t.Fatal("missing desktop metadata")
				}
				return r
			}
			if r := call("snapshot"); busy && (r.Code != "resident-in-use" || !strings.Contains(r.Message, "其他 LandRemote 实例")) {
				t.Fatal(r)
			}
			if r := call("set-update-config"); !r.OK || !r.Update.HasToken {
				t.Fatal(r)
			}
			if r := call("check-update"); !r.OK || r.Update.State != "checking" {
				t.Fatal(r)
			}
			waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State == "available" })
			if r := call("download-update"); !r.OK {
				t.Fatal(r)
			}
			waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State == "ready" })
			if r := call("apply-update"); r.OK || r.Message != "当前有活动远程会话，请先断开后再安装更新" || launches != 0 {
				t.Fatal(r)
			}
			for range 2 {
				if s := call("snapshot").Update; s.State != "ready" || !strings.Contains(s.Message, "活动远程会话") {
					t.Fatal(s)
				}
			}
			if busy {
				activity = sessionUnknown
				if r := call("apply-update"); r.OK || !strings.Contains(r.Message, "无法确认") || launches != 0 {
					t.Fatal(r)
				}
			}
			activity = sessionIdle
			if !busy {
				b.model.viewer = nil
			}
			if r := call("apply-update"); !r.OK || r.Code != "update_launching" || r.Update.State != "applying" || strings.Contains(r.Update.Message, "活动远程会话") || strings.Contains(r.Update.Message, "无法确认") || launches != 1 {
				t.Fatal(r)
			}
		})
	}
}

func desktopUpdateRPC(t *testing.T, b *desktopBridge, line string) desktopReply {
	t.Helper()
	var out strings.Builder
	err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader(line+"\n")), &out,
		func(q desktopRequest) desktopReply { return b.handle(t.Context(), q) })
	var r desktopReply
	if err != nil || json.Unmarshal([]byte(out.String()), &r) != nil || r.Code == "bad-request" {
		t.Fatalf("update RPC %s: %s %v", line, out.String(), err)
	}
	if strings.Contains(out.String(), `"handoffCommitted":`) != r.Update.HandoffCommitted ||
		strings.Contains(out.String(), `"updatePreflight":`) != (r.UpdatePreflight != nil) {
		t.Fatalf("unexpected optional update fields in %s", out.String())
	}
	return r
}

func TestDesktopBridgeCancelUpdate(t *testing.T) {
	u := rangeUpdater(t, func(r *http.Request) *http.Response {
		if r.Header.Get("Range") != rangeProbe {
			<-r.Context().Done()
		}
		return rangePartial(t, r)
	})
	b := &desktopBridge{dir: filepath.Dir(u.path), updater: u}
	defer b.Close()
	if r := desktopUpdateRPC(t, b, `{"v":1,"op":"prepare-update"}`); r.OK || r.UpdatePreflight != nil || !strings.Contains(r.Message, "下载") {
		t.Fatal(r)
	}
	if r := desktopUpdateRPC(t, b, `{"v":1,"op":"download-update"}`); !r.OK {
		t.Fatal(r)
	}
	waitUpdate(t, u, func(s DesktopUpdateStatus) bool { return s.DownloadMode == "parallel" && s.ActiveWorkers > 0 })
	r := desktopUpdateRPC(t, b, `{"v":1,"op":"cancel-update"}`)
	if !r.OK || r.Update.State != "available" || r.Update.Message != "已取消下载" || r.Update.ActiveWorkers != 0 ||
		r.Update.DownloadMode != "" || r.Update.BytesPerSecond != 0 || r.Update != u.Snapshot() {
		t.Fatal(r)
	}
	checkRangeFiles(t, u, false)
}

// Exercise the real trayModel, including its viewer cancellation and lease
// accounting, with a backend that controls the host's cleanup observations.
type bridgeUpdateBackend struct {
	controllerBackend
	round                 string
	activity              SessionActivitySnapshot
	activityErr, beginErr error
	begins, aborts, polls int
	drain                 func(int) (MaintenanceStatus, SessionActivitySnapshot, error)
}

func (m *bridgeUpdateBackend) maintenanceStatusV2(context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	s, a, err := m.maintenanceStatus()
	if s.Active {
		s.ID = m.round
	}
	if a.WorkerID == "" {
		a.WorkerID = strings.Repeat("d", 32)
	}
	return s, a, err
}

func (m *bridgeUpdateBackend) beginMaintenanceV2(ctx context.Context, id string, expected SessionActivitySnapshot) (MaintenanceStatus, error) {
	_, a, _ := m.maintenanceStatusV2(ctx)
	if expected.WorkerID != a.WorkerID || expected.ActivityRevision != a.ActivityRevision {
		return MaintenanceStatus{}, errActivityChanged
	}
	m.round = id
	s, err := m.beginMaintenance()
	s.ID = id
	return s, err
}

func (m *bridgeUpdateBackend) abortMaintenanceV2(_ context.Context, id string) MaintenanceStatus {
	if id != m.round {
		return MaintenanceStatus{State: "failed"}
	}
	return m.abortMaintenance()
}

func (m *bridgeUpdateBackend) observation() *workbenchSnapshot { return nil }

func (m *bridgeUpdateBackend) beginMaintenance() (MaintenanceStatus, error) {
	m.begins++
	return MaintenanceStatus{Active: true, State: "draining"}, m.beginErr
}

func (m *bridgeUpdateBackend) abortMaintenance() MaintenanceStatus {
	m.aborts++
	return MaintenanceStatus{State: "idle"}
}

func (m *bridgeUpdateBackend) maintenanceStatus() (MaintenanceStatus, SessionActivitySnapshot, error) {
	if m.begins == m.aborts {
		return MaintenanceStatus{State: "idle"}, m.activity, m.activityErr
	}
	m.polls++
	if m.drain != nil {
		return m.drain(m.polls)
	}
	return MaintenanceStatus{Active: true, State: "drained", DisplayRestored: true, LeaseReleased: true}, SessionActivitySnapshot{}, nil
}

// The fake helper takes the same byte-1 admission lock as elevated-apply.
// The prompt and decision channels let tests observe the live session at UAC.
type bridgeUpdateHelper struct {
	req                 winupdate.TransactionRequest
	prompt              chan struct{}
	decision            chan error
	beginErr, commitErr error
	release             func()
	commits, aborts     int
}

func (h *bridgeUpdateHelper) Begin(_ context.Context, req winupdate.TransactionRequest) (updateTransaction, error) {
	h.req = req
	if h.beginErr != nil {
		return nil, h.beginErr
	}
	return h, nil
}

func (h *bridgeUpdateHelper) WaitElevationReady(ctx context.Context) error {
	close(h.prompt)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-h.decision:
		if err != nil {
			return err
		}
	}
	var err error
	h.release, err = acquireMaintenanceAdmissionLock(h.req.StateDir)
	return err
}

func (h *bridgeUpdateHelper) Commit(ctx context.Context, extra []uint32) error {
	h.commits++
	if ctx.Err() != nil || extra != nil || !isMaintenanceAdmissionActive(h.req.StateDir) {
		return errors.New("unexpected commit")
	}
	release, err := acquireExclusiveSessionGuard(h.req.StateDir)
	if err != nil {
		return err
	}
	release()
	return h.commitErr
}

func (h *bridgeUpdateHelper) Abort(ctx context.Context) error {
	h.aborts++
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if h.release != nil {
		h.release()
	}
	return nil
}

func newBridgeUpdateFixture(t *testing.T) (*desktopBridge, *bridgeUpdateBackend, *bridgeUpdateHelper) {
	t.Helper()
	u := testUpdater(t)
	u.status.State, u.status.LatestVersion = "ready", "v1.2.3"
	u.verifiedPath, u.expected = filepath.Join(u.tempDir, setupName), sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(u.path)
	host := &bridgeUpdateBackend{}
	model := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, host)
	h := &bridgeUpdateHelper{prompt: make(chan struct{}), decision: make(chan error, 1)}
	b := &desktopBridge{dir: dir, model: model, supervisor: h, updater: u, guard: func(dir string) (func(), sessionActivity) {
		release, err := acquireExclusiveSessionGuard(dir)
		if err != nil {
			return nil, sessionActive
		}
		return release, sessionIdle
	}}
	t.Cleanup(func() {
		b.Close()
		model.close()
		if h.release != nil {
			h.release()
		}
	})
	return b, host, h
}

func TestDesktopBridgePrepareUpdate(t *testing.T) {
	b, host, _ := newBridgeUpdateFixture(t)
	prepare := func() desktopUpdatePreflight {
		t.Helper()
		r := desktopUpdateRPC(t, b, `{"v":1,"op":"prepare-update"}`)
		if !r.OK || r.UpdatePreflight == nil || r.Update.State != "ready" {
			t.Fatal(r)
		}
		return *r.UpdatePreflight
	}
	if p := prepare(); p != (desktopUpdatePreflight{}) {
		t.Fatal(p)
	}
	host.activity = SessionActivitySnapshot{InboundState: "connecting", CanDisconnectInbound: true, SuperScreenActive: true}
	if p := prepare(); !p.NeedsConfirmation || !p.InboundActive || p.OutboundActive || !p.SuperScreenActive ||
		!p.CanDisconnectInbound || p.Blocked || p.SessionSummary != "当前正在共享本机屏幕（超级屏已开启）" {
		t.Fatal(p)
	}
	b.model.viewer = &localViewer{cancel: func() { t.Error("preflight disconnected viewer") }, done: make(chan struct{})}
	host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true}
	if p := prepare(); !p.InboundActive || !p.OutboundActive || !p.CanStopOutbound || p.Blocked ||
		p.SessionSummary != "当前正在共享本机屏幕并已连接到其他设备" {
		t.Fatal(p)
	}
	host.activity = SessionActivitySnapshot{InboundState: "idle"}
	if p := prepare(); !p.NeedsConfirmation || p.InboundActive || !p.OutboundActive || !p.CanStopOutbound ||
		p.SessionSummary != "当前已连接到远程设备" {
		t.Fatal(p)
	}
	b.model.viewer = nil
	for _, a := range []SessionActivitySnapshot{{OutboundState: "active"}, {SessionBusy: true}, {ActiveSessions: 1}} {
		host.activity = a
		if p := prepare(); !p.Blocked || !p.NeedsConfirmation || p.BlockReason != updateForeignSession || p.CanStopOutbound {
			t.Fatal(p)
		}
	}
	host.activity = SessionActivitySnapshot{}
	host.activityErr = errMaintenanceOwner
	if p := prepare(); !p.Blocked || p.BlockReason != updateForeignSession {
		t.Fatal(p)
	}
	host.activityErr = nil
	release, err := acquireSessionLease(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if p := prepare(); !p.Blocked || !p.NeedsConfirmation || p.BlockReason != updateForeignSession {
		t.Fatal(p)
	}
	if r := desktopUpdateRPC(t, b, `{"v":1,"op":"apply-update"}`); r.OK || r.Message != errUpdateSessionActive.Error() {
		t.Fatal(r)
	}
	release()
	b.model = nil
	for _, activity := range []sessionActivity{sessionActive, sessionUnknown, sessionIdle} {
		b.residentActive = func() sessionActivity { return activity }
		p := prepare()
		if !p.Blocked || p.BlockReason != updateForeignSession && p.BlockReason != updateReadOnly {
			t.Fatal(activity, p)
		}
	}
}

func mockRunningUpdateService(t *testing.T) {
	t.Helper()
	previous := queryInstallEnvironment
	t.Cleanup(func() { queryInstallEnvironment = previous })
	queryInstallEnvironment = func(dir string) (installEnvironment, error) {
		return installEnvironment{SessionID: 1, StateDirs: []string{dir}, ServiceDir: dir, ServiceRunning: true}, nil
	}
}

func TestDesktopBridgePrepareUnavailableService(t *testing.T) {
	mockRunningUpdateService(t)
	b := newServiceBridge(t.Context(), residentOptions{dir: t.TempDir()}, func(context.Context) (workbenchConn, error) {
		return nil, errWorkbench
	})
	defer b.Close()
	b.updater.status.State = "ready"
	r := desktopUpdateRPC(t, b, `{"v":1,"op":"prepare-update"}`)
	if !r.OK || r.UpdatePreflight == nil || !r.UpdatePreflight.ServiceManaged || !r.UpdatePreflight.Blocked || r.UpdatePreflight.BlockReason != updateForeignSession {
		t.Fatal(r)
	}
}

const confirmedApply = `{"v":1,"op":"apply-update","allowDisconnect":true,"clientPid":1234}`

func startBridgeAuthorization(t *testing.T, b *desktopBridge, h *bridgeUpdateHelper, line string) {
	t.Helper()
	r := desktopUpdateRPC(t, b, line)
	if !r.OK || r.Update.State != "authorizing" || r.Update.HandoffCommitted || r.Update.Message != "正在请求 Windows 管理员授权…" {
		t.Fatal(r)
	}
	select {
	case <-h.prompt:
	case <-time.After(3 * time.Second):
		t.Fatal("no elevation request", b.updater.Snapshot())
	}
}

func checkInstallBusy(t *testing.T, b *desktopBridge, state string) {
	t.Helper()
	s := b.updater.Snapshot()
	if s.State != state || b.updater.StartCheck() == nil || b.updater.StartDownload() == nil ||
		b.updater.SetConfig("", "", true) == nil || b.updater.CancelDownload() != s ||
		desktopUpdateRPC(t, b, confirmedApply).OK || b.updater.Snapshot() != s {
		t.Fatal("concurrent update mutated install", state, b.updater.Snapshot())
	}
}

func TestDesktopBridgeUpdateElevationCancelled(t *testing.T) {
	b, host, h := newBridgeUpdateFixture(t)
	host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true}
	var stops atomic.Int32
	b.model.viewer = &localViewer{cancel: func() { stops.Add(1) }, done: make(chan struct{})}
	if r := desktopUpdateRPC(t, b, `{"v":1,"op":"apply-update"}`); r.OK || r.Message != "当前有活动远程会话，请先断开后再安装更新" {
		t.Fatal(r)
	}
	startBridgeAuthorization(t, b, h, confirmedApply)
	checkInstallBusy(t, b, "authorizing")
	h.decision <- winupdate.ErrElevationCancelled
	s := waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "ready" })
	if s.Message != "已取消管理员授权，当前远程会话未中断" || s.HandoffCommitted ||
		host.begins != 0 || host.aborts != 0 || stops.Load() != 0 || h.aborts != 1 || h.commits != 0 {
		t.Fatal(s, host, h)
	}
	if path, _, _, ok := b.updater.PreparedInstaller(); !ok || path != h.req.InstallerPath {
		t.Fatal("cancelled authorization discarded verified download")
	}
}

func TestDesktopBridgeUpdateHandoff(t *testing.T) {
	b, host, h := newBridgeUpdateFixture(t)
	host.activity = SessionActivitySnapshot{Busy: true, SessionBusy: true, CanDisconnectInbound: true, SuperScreenActive: true}
	var stops atomic.Int32
	done := make(chan struct{})
	b.model.viewer = &localViewer{cancel: func() { stops.Add(1) }, done: done}
	host.drain = func(n int) (MaintenanceStatus, SessionActivitySnapshot, error) {
		ms := MaintenanceStatus{Active: true, State: "drained", DisplayRestored: true, LeaseReleased: true}
		var a SessionActivitySnapshot
		switch n {
		case 1:
			ms.State = "draining"
		case 2:
			ms.DisplayRestored = false
		case 3:
			ms.LeaseReleased = false
		case 4:
			a.Busy = true
		case 5:
			a.SessionBusy = true
		case 6:
			a.ActiveSessions = 1
		}
		return ms, a, nil
	}
	startBridgeAuthorization(t, b, h, confirmedApply)
	if host.begins != 0 || stops.Load() != 0 || h.req.StateDir != b.dir || h.req.TargetVersion != "v1.2.3" ||
		h.req.InstallerPath != b.updater.verifiedPath || h.req.ExpectedSHA256 != hex.EncodeToString(b.updater.expected[:]) ||
		!reflect.DeepEqual(h.req.WatchPIDs, []uint32{1234}) {
		t.Fatal("premature drain or incorrect transaction", h.req)
	}
	h.decision <- nil
	waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return stops.Load() == 1 })
	checkInstallBusy(t, b, "draining")
	// BeginMaintenance cancels once. StopOutbound joins that same cleanup
	// and must wait for done before polling the host.
	if host.begins != 1 || host.polls != 0 || h.commits != 0 || !isMaintenanceAdmissionActive(b.dir) {
		t.Fatal("did not wait for viewer exit")
	}
	b.model.mu.Lock()
	b.model.viewer = nil
	b.model.mu.Unlock()
	close(done)
	waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "launching" })
	r := desktopUpdateRPC(t, b, `{"v":1,"op":"snapshot"}`)
	if !r.OK || !r.Update.HandoffCommitted || r.Update.State != "launching" || r.Update.Message != "正在启动安装程序并重启 LandRemote…" ||
		host.polls != 7 || h.commits != 1 || stops.Load() != 1 {
		t.Fatal(r, host.polls, h.commits)
	}
	checkInstallBusy(t, b, "launching")
	b.Close()
	if h.aborts != 0 || host.aborts != 0 {
		t.Fatal("close aborted committed handoff")
	}
}

func TestDesktopBridgeUpdateRollback(t *testing.T) {
	const displayFailure = "超级屏未能安全退出，请检查实体显示器"
	for _, tc := range []struct {
		name, want                   string
		maintenance, commits, aborts int
	}{
		{"begin", "更新助手", 0, 0, 0},
		{"elevation", "管理员授权", 0, 0, 1},
		{"maintenance", "维护", 1, 0, 1},
		{"display", displayFailure, 1, 0, 1},
		{"snapshot", "无法确认", 1, 0, 1},
		{"commit", "接管", 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, host, h := newBridgeUpdateFixture(t)
			host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true, SuperScreenActive: true}
			internal := errors.New("private failure detail")
			var decision error
			switch tc.name {
			case "begin":
				h.beginErr = internal
			case "elevation":
				decision = internal
			case "maintenance":
				host.beginErr = internal
			case "display", "snapshot":
				host.drain = func(int) (MaintenanceStatus, SessionActivitySnapshot, error) {
					if tc.name == "snapshot" {
						return MaintenanceStatus{}, SessionActivitySnapshot{}, errMaintenanceOwner
					}
					return MaintenanceStatus{State: "failed", Active: true, Error: displayFailure}, SessionActivitySnapshot{}, nil
				}
			case "commit":
				h.commitErr = internal
			}
			h.decision <- decision
			if r := desktopUpdateRPC(t, b, confirmedApply); !r.OK || r.Update.State != "authorizing" {
				t.Fatal(r)
			}
			s := waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "ready" })
			if !strings.Contains(s.Message, tc.want) || strings.Contains(s.Message, internal.Error()) || s.HandoffCommitted ||
				host.begins != tc.maintenance || host.aborts != tc.maintenance || b.model.maintenance ||
				h.commits != tc.commits || h.aborts != tc.aborts || isMaintenanceAdmissionActive(b.dir) {
				t.Fatal(s, host, h)
			}
			if _, _, _, ok := b.updater.PreparedInstaller(); !ok {
				t.Fatal("lost installer after rollback")
			}
		})
	}
}

func TestDesktopBridgeUpdateOwnership(t *testing.T) {
	t.Run("foreign resident", func(t *testing.T) {
		b, _, h := newBridgeUpdateFixture(t)
		b.model = nil
		activity := sessionActive
		b.residentActive = func() sessionActivity { return activity }
		if r := desktopUpdateRPC(t, b, confirmedApply); r.OK || r.Message != updateForeignSession || h.req.InstallerPath != "" {
			t.Fatal(r)
		}
		activity = sessionIdle
		if r := desktopUpdateRPC(t, b, confirmedApply); r.OK || r.Message != updateReadOnly || h.req.InstallerPath != "" {
			t.Fatal("read-only instance submitted an installation", r)
		}
	})
	t.Run("new session without consent", func(t *testing.T) {
		b, host, h := newBridgeUpdateFixture(t)
		startBridgeAuthorization(t, b, h, `{"v":1,"op":"apply-update"}`)
		host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true}
		h.decision <- nil
		s := waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "ready" })
		if s.Message != errUpdateSessionActive.Error() || host.begins != 0 || h.commits != 0 || h.aborts != 1 || len(h.req.WatchPIDs) != 0 {
			t.Fatal(s, h)
		}
	})
	t.Run("no packaged helper", func(t *testing.T) {
		b, host, _ := newBridgeUpdateFixture(t)
		b.supervisor = nil
		host.activity = SessionActivitySnapshot{Busy: true, CanDisconnectInbound: true}
		if r := desktopUpdateRPC(t, b, confirmedApply); r.OK || r.Message != updateMissingHelper || host.begins != 0 {
			t.Fatal(r)
		}
		host.activity = SessionActivitySnapshot{}
		release, err := acquireMaintenanceAdmissionLock(b.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if r := desktopUpdateRPC(t, b, confirmedApply); r.OK || r.Message != updateMaintenanceBusy {
			t.Fatal("legacy launch during another update", r)
		}
		release()
		b.updater.launch = func(string) error { return nil }
		if r := desktopUpdateRPC(t, b, confirmedApply); !r.OK || r.Code != "update_launching" || r.Update.State != "applying" || host.begins != 0 {
			t.Fatal("idle development build lost legacy launcher", r)
		}
	})
}

func TestDesktopBridgeUpdateCheckInstaller(t *testing.T) {
	b, host, h := newBridgeUpdateFixture(t)
	if err := os.WriteFile(b.updater.verifiedPath, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	desktopUpdateRPC(t, b, confirmedApply)
	s := waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return s.State == "error" })
	if s.Message != hashFailure || h.req.InstallerPath != "" || host.begins != 0 {
		t.Fatal("tampered installer sent to helper", s)
	}
}

func TestDesktopBridgeCloseAbortsPendingUpdate(t *testing.T) {
	for _, draining := range []bool{false, true} {
		b, host, h := newBridgeUpdateFixture(t)
		var stops atomic.Int32
		b.model.viewer = &localViewer{cancel: func() { stops.Add(1) }, done: make(chan struct{})}
		startBridgeAuthorization(t, b, h, confirmedApply)
		if draining {
			h.decision <- nil
			waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return stops.Load() == 1 })
		}
		b.Close()
		if (host.begins == 1) != draining || host.begins != host.aborts || int(stops.Load()) != host.begins || h.aborts != 1 || h.commits != 0 ||
			isMaintenanceAdmissionActive(b.dir) || b.updater.Snapshot().HandoffCommitted {
			t.Fatal("incomplete shutdown", host, h)
		}
	}
}

func TestDesktopBridgeUpdateTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{{"outbound", 20 * time.Second}, {"display", 25 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, host, h := newBridgeUpdateFixture(t)
				if tc.name == "outbound" {
					b.model.viewer = &localViewer{cancel: func() {}, done: make(chan struct{})}
				}
				host.drain = func(int) (MaintenanceStatus, SessionActivitySnapshot, error) {
					return MaintenanceStatus{Active: true, State: "draining"}, SessionActivitySnapshot{}, nil
				}
				startBridgeAuthorization(t, b, h, confirmedApply)
				start := time.Now()
				h.decision <- nil
				b.updater.workers.Wait()
				s := b.updater.Snapshot()
				if time.Since(start) != tc.timeout || s.State != "ready" || s.Message != updateDrainTimeout ||
					host.aborts != 1 || h.aborts != 1 || h.commits != 0 {
					t.Fatal(time.Since(start), s, host, h)
				}
			})
		})
	}
}

func TestDesktopBridgeServiceAbortOnShutdown(t *testing.T) {
	mockRunningUpdateService(t)
	b, _, h := newBridgeUpdateFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stops, aborts atomic.Int32
	w := &workbenchBackend{ctx: ctx, dial: func(ctx context.Context) (workbenchConn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var q workbenchRequest
			if readWorkbench(server, &q, 1024) != nil {
				return
			}
			ms := MaintenanceStatus{State: "idle"}
			switch q.Op {
			case "maintenance-status-v2":
			case "begin-maintenance-v2":
				ms = MaintenanceStatus{ID: q.MaintenanceID, State: "draining", Active: true}
			case "abort-maintenance-v2":
				aborts.Add(1)
			default:
				return
			}
			_ = writeWorkbench(server, maintenanceReplyV2{Version: 1, Code: "ok", WorkerID: strings.Repeat("d", 32), MaintenanceID: ms.ID, Maintenance: ms})
		}()
		return client, nil
	}}
	b.worker, b.model.external = w, w
	b.model.viewer = &localViewer{cancel: func() { stops.Add(1) }, done: make(chan struct{})}
	startBridgeAuthorization(t, b, h, confirmedApply)
	h.decision <- nil
	waitUpdate(t, b.updater, func(s DesktopUpdateStatus) bool { return stops.Load() == 1 })
	cancel()
	b.Close()
	if aborts.Load() != 1 || h.aborts != 1 || h.commits != 0 || stops.Load() != 1 {
		t.Fatal("service still in maintenance after parent cancellation", aborts.Load(), h)
	}
}

func TestDesktopUIConfigCompatibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller-ui.json")
	for _, data := range []string{`{"audioVolume":37}`, `{"audioVolume":37,"themeMode":""}`, `{"themeMode":"system"}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		ui, err := loadControllerUIConfig(dir)
		if strings.Contains(data, "system") {
			if err == nil {
				t.Fatal("invalid theme accepted")
			}
		} else if err != nil || ui.ThemeMode != "light" || ui.CloseModeConfigured || ui.AudioVolume != 37 {
			t.Fatal(data, ui, err)
		}
	}
}

func TestDesktopUIPreferences(t *testing.T) {
	for _, code := range []string{"ok", "resident-in-use"} {
		t.Run(code, func(t *testing.T) {
			dir := t.TempDir()
			b := desktopBridge{dir: dir}
			if code == "ok" {
				b.dir = "" // exercise the model directory fallback
				b.model = &trayModel{ctx: t.Context(), id: &rendezvous.Identity{}, o: residentOptions{dir: dir}}
			}
			call := func(line string) desktopReply {
				t.Helper()
				var out strings.Builder
				err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader(line)), &out,
					func(q desktopRequest) desktopReply { return b.handle(t.Context(), q) })
				var r desktopReply
				if err != nil || json.Unmarshal([]byte(out.String()), &r) != nil ||
					!strings.Contains(out.String(), `"closeModeConfigured":`) {
					t.Fatal(line, out.String(), err)
				}
				return r
			}
			const snap = `{"v":1,"op":"snapshot"}`
			if !call(snap).HostClipboardAllowed {
				t.Fatal("expected default allow")
			}
			for _, enabled := range []string{"false", "true"} {
				r := call(`{"v":1,"op":"set-host-clipboard-allowed","enabled":` + enabled + "}")
				if !r.OK || r.Code != code || r.HostClipboardAllowed != (enabled == "true") || call(snap).HostClipboardAllowed != r.HostClipboardAllowed {
					t.Fatal("host clipboard policy", r)
				}
				raw, err := os.ReadFile(filepath.Join(dir, hostClipboardPolicyName))
				if err != nil || strings.TrimSpace(string(raw)) != `{"allowInboundClipboard":`+enabled+"}" {
					t.Fatal("stored host policy", err)
				}
			}
			for _, tail := range []string{`}`, `,"enabled":null}`, `,"enabled":"true"}`, `,"enabled":false,"peer":"spoof"}`} {
				if r := call(`{"v":1,"op":"set-host-clipboard-allowed"` + tail); r.Code != "bad-request" {
					t.Fatal("invalid host policy accepted")
				}
			}
			for _, tc := range []struct {
				line, theme, closeMode string
				configured             bool
				volume                 int
				visible                bool
			}{
				{snap, "light", "hide", false, 100, true},
				{`{"v":1,"op":"set-theme-mode","mode":"dark"}`, "dark", "hide", false, 100, true},
				{`{"v":1,"op":"set-close-mode","mode":"hide"}`, "dark", "hide", true, 100, true},
				{`{"v":1,"op":"set-close-mode","mode":"exit"}`, "dark", "exit", true, 100, true},
				{`{"v":1,"op":"set-audio-volume","volume":23}`, "dark", "exit", true, 23, true},
				{`{"v":1,"op":"set-hud-visible","visible":false}`, "dark", "exit", true, 23, false},
				{`{"v":1,"op":"set-close-mode","mode":"ask"}`, "dark", "hide", false, 23, false},
				{`{"v":1,"op":"set-theme-mode","mode":"light"}`, "light", "hide", false, 23, false},
			} {
				for _, line := range []string{tc.line, snap} {
					r := call(line)
					if r.Code != code || (line != snap && !r.OK) || r.ThemeMode != tc.theme || r.CloseMode != tc.closeMode ||
						r.CloseModeConfigured != tc.configured || r.AudioVolume != tc.volume || r.HudVisible != tc.visible {
						t.Fatalf("after %s, %s returned %+v", tc.line, line, r)
					}
				}
			}
			defer b.updater.Close()
			for _, line := range []string{
				`{"v":1,"op":"set-theme-mode","mode":"system"}`,
				`{"v":1,"op":"set-theme-mode","mode":""}`,
				`{"v":1,"op":"set-theme-mode"}`,
				`{"v":1,"op":"set-theme-mode","mode":"dark","deviceId":""}`,
				`{"v":1,"op":"set-close-mode","mode":"other"}`,
				`{"v":1,"op":"set-close-mode","mode":"exit","readOnly":false}`,
			} {
				if r := call(line); r.OK || r.Code != "bad-request" || r.ThemeMode != "light" {
					t.Fatal(line, r)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "controller-ui.json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			if r := call(`{"v":1,"op":"set-close-mode","mode":"exit"}`); r.OK || r.Code != "setting-failed" || r.CloseMode != "hide" {
				t.Fatal("failed save changed close mode", r)
			}
		})
	}
}

func TestDesktopTransferRequests(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		q     desktopRequest
		valid bool
	}{
		{desktopRequest{Op: "set-clipboard-sync", DeviceID: id, Mode: "on"}, true},
		{desktopRequest{Op: "set-file-transfer", DeviceID: id, Mode: "off"}, true},
		{desktopRequest{Op: "set-file-transfer", DeviceID: "host", Mode: "off"}, false},
		{desktopRequest{Op: "set-clipboard-sync", DeviceID: id, Mode: "true"}, false},
		{desktopRequest{Op: "send-files", DeviceID: id, Paths: []string{"a", "b"}, DestDir: "D:/Target"}, true},
		{desktopRequest{Op: "send-files", DeviceID: id}, false},
		{desktopRequest{Op: "send-files", DeviceID: id, Paths: make([]string, 257)}, false},
		{desktopRequest{Op: "send-files", DeviceID: id, Paths: []string{""}}, false},
		{desktopRequest{Op: "snapshot", Paths: []string{"a"}}, false},
		{desktopRequest{Op: "cancel-transfer"}, true},
		{desktopRequest{Op: "cancel-transfer", DeviceID: id}, true},
		{desktopRequest{Op: "cancel-transfer", Mode: "on"}, false},
	} {
		tc.q.Version = 1
		b, e := json.Marshal(tc.q)
		if e != nil {
			t.Fatal(e)
		}
		if _, ok := parseDesktopRequest(b); ok != tc.valid {
			t.Errorf("accepted %s = %v", b, ok)
		}
	}
}

func TestPeerTransferPreferences(t *testing.T) {
	dir := t.TempDir()
	a := strings.Repeat("ab", 32)
	b := strings.Repeat("cd", 32)
	p := preferencesFor(dir, a)
	if v, _, _ := p.snapshot(); v != defaultFeatures {
		t.Fatal(v)
	}
	var wg sync.WaitGroup
	for _, files := range []bool{true, false} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e := p.set(files, false); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	preferencesByPath.Delete(p.peerPrefsKey)
	p = preferencesFor(dir, a)
	if v, _, _ := p.snapshot(); v != (peerFeatures{}) {
		t.Fatal("restart lost preferences", v)
	}
	if v, _, _ := preferencesFor(dir, b).snapshot(); v != defaultFeatures {
		t.Fatal("crossed peers", v)
	}
	if e := os.WriteFile(p.path, []byte(`{"version":1,"peers":{"`+a+`":{"transfer":{"clipboardSync":false}}}}`), 0600); e != nil {
		t.Fatal(e)
	}
	p.refresh()
	if v, _, _ := p.snapshot(); v != (peerFeatures{Files: true}) {
		t.Fatal("missing switch lost default", v)
	}
	for _, pattern := range []string{".prefs-*", "prefs.json.tmp-*"} {
		if matches, err := filepath.Glob(filepath.Join(dir, pattern)); err != nil || len(matches) != 0 {
			t.Fatal(matches, err)
		}
	}
}

func TestDropGeometry(t *testing.T) {
	g := dropGeometry{Width: 7680, Height: 4320}
	g.Video.X = 2
	g.Video.Y = 4
	g.Video.Width = 3840
	g.Video.Height = 2160
	for _, tc := range []struct {
		x, y, wantX, wantY int32
		inside             bool
	}{{2, 4, 0, 0, true}, {3841, 2163, 7679, 4319, true}, {1, 4, 0, 0, false}, {3842, 4, 0, 0, false}, {2, 3, 0, 0, false}} {
		x, y, ok := g.mapPoint(tc.x, tc.y)
		if x != tc.wantX || y != tc.wantY || ok != tc.inside {
			t.Fatal(tc, x, y, ok)
		}
	}
}
func TestDesktopRequestFraming(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for _, c := range []struct {
		line  string
		valid bool
	}{
		{`{"v":1,"op":"set-audio-mute","mode":"muted"}`, true},
		{`{"v":1,"op":"set-audio-mute","mode":"unmuted"}`, true},
		{`{"v":1,"op":"set-audio-mute","mode":"other"}`, false},
		{`{"v":1,"op":"set-audio-mute"}`, false},
		{`{"v":1,"op":"set-audio-mute","mode":"muted","deviceId":"` + id + `"}`, false},
		{`{"v":1,"op":"snapshot"}`, true}, {`{"v":1,"op":"start","deviceId":"` + id + `"}`, true},
		{`{"v":1,"op":"start","deviceId":"` + id + `","readOnly":true}`, true},
		{`{"v":1,"op":"start","deviceId":"` + id + `","readOnly":false}`, true},
		{`{"v":1,"op":"start","deviceId":"` + id + `","readOnly":null}`, false},
		{`{"v":1,"op":"start","deviceId":"` + id + `","readOnly":"true"}`, false},
		{`{"v":1,"op":"snapshot","readOnly":false}`, false},
		{`{"v":1,"op":"stop-viewer"}`, true},
		{`{"v":1,"op":"stop-viewer","deviceId":"` + id + `"}`, true},
		{`{"v":1,"op":"stop-viewer","deviceId":""}`, false},
		{`{"v":1,"op":"stop-viewer","deviceId":null}`, false},
		{`{"v":1,"op":"set-focused-viewer","deviceId":"` + id + `"}`, true},
		{`{"v":1,"op":"set-focused-viewer","deviceId":""}`, true},
		{`{"v":1,"op":"set-focused-viewer"}`, false},
		{`{"v":1,"op":"set-focused-viewer","deviceId":"` + id + `","sessionId":"old"}`, false},
		{`{"v":1,"op":"reveal","deviceId":"` + id + `"}`, true}, {`{"v":1,"op":"set-close","mode":"hide"}`, true},
		{`{"v":1,"op":"start","deviceId":"label"}`, false}, {`{"op":"quit"}`, false},
		{`{"v":1,"op":"snapshot"} {"v":1,"op":"quit"}`, false}, {`{"v":2,"op":"quit"}`, false},
		{`{"v":1,"op":"snapshot","signal":"anything"}`, false}, {`{"v":1,"op":"disconnect","deviceId":"` + id + `"}`, false},
		{`{"v":1,"op":"set-close","mode":"hidden-service"}`, false}, {`{"v":1,"op":"reveal","deviceId":"` + strings.ToUpper(id) + `"}`, false},
		{`{"v":1,"op":"set-control","mode":"read-only"}`, true}, {`{"v":1,"op":"set-control","mode":"allowed"}`, true},
		{`{"v":1,"op":"set-control"}`, false}, {`{"v":1,"op":"set-control","mode":"other"}`, false},
		{`{"v":1,"op":"set-control","mode":"allowed","deviceId":"` + id + `"}`, false}, // local only
	} {
		if _, ok := parseDesktopRequest([]byte(c.line)); ok != c.valid {
			t.Fatalf("%s: got %t", c.line, ok)
		}
	}
	var got []string
	var out strings.Builder
	serve := func(data string) error {
		return serveDesktopRequests(context.Background(), io.NopCloser(strings.NewReader(data)), &out, func(q desktopRequest) desktopReply { got = append(got, q.Op); return idleDesktopReply("ok", "") })
	}
	if err := serve("bad\n{\"v\":1,\"op\":\"refresh\"}\r\n{\"v\":1,\"op\":\"quit\"}\n{\"v\":1,\"op\":\"snapshot\"}\n"); err != nil || strings.Join(got, ",") != "refresh,quit" || strings.Count(out.String(), "\n") != 3 {
		t.Fatal(got, out.String(), err)
	}
	var reply desktopReply
	if err := json.NewDecoder(strings.NewReader(out.String())).Decode(&reply); err != nil || reply.Code != "bad-request" || reply.OK {
		t.Fatal(reply, err)
	}
	if err := serve(strings.Repeat("a", 65537)); err == nil || len(got) != 2 {
		t.Fatal("oversize accepted", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	in, w := io.Pipe()
	defer w.Close()
	done := make(chan error, 1)
	go func() { done <- serveDesktopRequests(ctx, in, io.Discard, nil) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel left reader behind")
	}
}

// Test UI projection separately from media. A busy remote is not evidence
// that this runtime owns a window; a callback alone is not a verified session.
func TestDesktopViewerOwnership(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	now := time.Now()
	ready := PeerStatus{ID: a, Label: "first", PresenceKnown: true, Online: true, expires: now.Add(time.Minute), HostStatusPayload: rendezvous.HostStatusPayload{UpdatedAt: now.Unix(), Ready: true, SessionState: hostOrdinaryDesktop}}
	other := ready
	other.ID = b
	other.Label = "second"
	host := newHostDaemon(nil, nil, nil)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{a: ready, b: other}, initialized: true}
	m := &trayModel{ctx: context.Background(), id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: host, tracker: tracker}}
	bridge := desktopBridge{model: m}
	call := func(op, id string) desktopReply {
		return bridge.handle(context.Background(), desktopRequest{Version: 1, Op: op, DeviceID: id})
	}
	check := func(x, y string) {
		t.Helper()
		r := call("snapshot", "")
		if len(r.Devices) != 2 || r.Devices[0].Phase != x || r.Devices[1].Phase != y {
			t.Fatal(r)
		}
	}
	for _, mode := range []string{"muted", "unmuted"} {
		r := bridge.handle(context.Background(), desktopRequest{Op: "set-audio-mute", Mode: mode})
		if !r.OK || r.AudioMuted != (mode == "muted") || call("snapshot", "").AudioMuted != r.AudioMuted {
			t.Fatal(mode, r)
		}
	}
	check("ready", "ready")
	ready.Busy = true
	ready.Ready = false
	tracker.rows[a] = ready
	check("waiting", "ready")
	if r := call("start", a); r.Code != "not-ready" {
		t.Fatal(r)
	}
	n := 0
	v := &localViewer{peer: a, reveal: func(context.Context) bool { n++; return true }}
	m.viewer = v
	check("waiting", "waiting")
	if r := call("reveal", a); r.Code != "no-viewer" {
		t.Fatal(r)
	}
	v.verified = true
	check("connected", "waiting")
	if r := call("reveal", b); r.Code != "no-viewer" || n != 0 {
		t.Fatal(r)
	}
	if r := call("start", a); r.Code != "viewer-busy" || n != 0 {
		t.Fatal(r)
	}
	if r := call("reveal", a); !r.OK || n != 1 {
		t.Fatal(r)
	}
	v.reveal = func(context.Context) bool { return false }
	if r := call("reveal", a); r.Code != "not-foreground" {
		t.Fatal(r)
	}
	v.reveal = nil
	check("waiting", "waiting")
	if r := call("reveal", a); r.OK {
		t.Fatal(r)
	}
	m.viewer = nil
	check("waiting", "ready")
	ready.Ready = true
	ready.Busy = false
	ready.expires = now.Add(-time.Second)
	tracker.rows[a] = ready
	check("waiting", "ready")
	if r := call("start", a); r.Code != "not-ready" {
		t.Fatal(r)
	}
}

func TestDesktopViewerStartWithUnrelatedBadMediaPrefs(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires a Qt viewer named pipe")
	}
	dir := t.TempDir()
	good, bad := strings.Repeat("a", 64), strings.Repeat("b", 64)
	path, err := peerConfigPath(dir, bad, "media")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	state := &workbenchSnapshot{}
	for _, id := range []string{good, bad} {
		state.Peers = append(state.Peers, PeerStatus{ID: id, PresenceKnown: true, Online: true,
			HostStatusPayload: rendezvous.HostStatusPayload{UpdatedAt: 1, Ready: true, SessionState: hostOrdinaryDesktop}})
	}
	backend := &workbenchBackend{latest: state}
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, backend)
	backend.ctx = m.ctx
	m.qtViewers = true
	defer m.close()
	b := desktopBridge{model: m}
	defer b.Close()
	call := func(op, id string) desktopReply {
		return b.handle(t.Context(), desktopRequest{Op: op, DeviceID: id})
	}
	if r := call("snapshot", ""); r.Code != "setting-failed" || len(r.Devices) != 2 {
		t.Fatal(r)
	}
	if r := call("start", bad); r.Code != "setting-failed" || r.ViewerSession != nil {
		t.Fatal("malformed peer was admitted")
	}
	r := call("start", good)
	if !r.OK || r.Code != "ok" || r.ViewerSession == nil || r.ViewerSession.DeviceID != good ||
		r.ViewerSession.SessionID == "" || r.ViewerSession.PipeName == "" || r.ViewerSession.Token == "" ||
		!reflect.DeepEqual(r.ViewerSession.PipeVersions, []int{1, 2}) {
		t.Fatalf("start returned %q, missing or invalid viewer descriptor", r.Code)
	}
}

func TestDesktopBridgeSuperScreenOnConnect(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	m := &trayModel{ctx: context.Background(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	b := desktopBridge{model: m}
	restore := false
	want := peerDisplayConfig{ResolutionMode: "custom", CustomWidth: 2560, CustomHeight: 1440, RefreshHz: 120, DPIMode: "custom", CustomDPIPercent: 125, DPIByResolution: map[string]uint32{"2560x1440": 150}, RestoreOnDisconnect: &restore}
	if err := savePeerDisplayConfig(m.o.dir, id, want); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		line, err := json.Marshal(map[string]any{"v": 1, "op": "set-super-screen-on-connect", "peer": id, "enabled": enabled})
		if err != nil {
			t.Fatal(err)
		}
		q, ok := parseDesktopRequest(line)
		if !ok {
			t.Fatal(string(line))
		}
		reply := b.handle(m.ctx, q)
		if !reply.OK || len(reply.Devices) != 1 || reply.Devices[0].SuperScreenOnConnect != enabled {
			t.Fatal(reply)
		}
		got, err := loadPeerDisplayConfig(m.o.dir, id)
		want.SuperScreenOnConnect = enabled
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(got, want, err)
		}
	}
}

func TestDesktopBridgeHostAudioReadOnly(t *testing.T) {
	for _, line := range []string{
		`{"v":1,"op":"host-audio-apply","intent":"endpoint"}`,
		`{"v":1,"op":"host-audio-stop","intent":"off"}`,
		`{"v":1,"op":"set-audio-volume","volume":42,"hostAudio":true}`,
		`{"v":1,"op":"set-media-prefs","deviceId":"` + strings.Repeat("ab", 32) + `","bitrateMbps":42,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":96,"audioJitterMode":"low","allowLanPcm":true}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Fatal("legacy receiver accepted host authority", line)
		}
	}
	var b desktopBridge
	var reply desktopReply
	b.readAudioOutputs(&reply, defaultControllerUIConfig())
	if reply.HostAudio == nil || *reply.HostAudio != unavailableAudio() {
		t.Fatal("legacy bridge claimed host policy or runtime authority", reply.HostAudio)
	}
}

func TestDesktopBridgeViewport(t *testing.T) {
	dir := t.TempDir()
	b := &desktopBridge{dir: dir}
	defer b.Close()
	const request = `{"v":1,"op":"viewport.update","expectedRevision":"%d","patch":{"edgePanEnabled":false}}`
	for _, extra := range []string{`"peer":"chosen"`, `"deviceId":"chosen"`, `"stateDir":"other"`,
		`"scope":"peer"`, `"expectedRevision":"1"`, `"patch":{}`, `"legacyViewport":{}`} {
		if _, ok := parseDesktopRequest([]byte("{" + extra + "," + fmt.Sprintf(request, 1)[1:])); ok {
			t.Fatal("accepted", extra)
		}
	}
	q, ok := parseDesktopRequest([]byte(fmt.Sprintf(request, 1)))
	if !ok || b.handle(t.Context(), q).OK {
		t.Fatal("unbound bridge accepted viewport edit")
	}
	parent := localViewerTestIdentity(t)
	bound := &qtViewerLaunch{parent: parent, enhanced: true, legacy: `{"edgePanEnabled":true}`}
	snap := b.handle(t.Context(), desktopRequest{Op: "snapshot", launch: bound}).ViewportState
	if snap == nil || !snap.Global.EdgePanEnabled || snap.Revision == 0 {
		t.Fatal("missing preview", snap)
	}
	if _, err := os.Stat(filepath.Join(dir, "prefs.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview published preferences", err)
	}
	q, ok = parseDesktopRequest([]byte(fmt.Sprintf(request, snap.Revision)))
	if !ok {
		t.Fatal("rejected global edit")
	}
	reply := b.handle(t.Context(), q)
	if !reply.OK || reply.ViewportState == nil || reply.ViewportState.Global.EdgePanEnabled ||
		reply.ViewportState.Result != "ok" || len(readSessionPrefs(t, dir).Peers) != 0 {
		t.Fatal(reply.Code, reply.ViewportState)
	}
	if got := b.handle(t.Context(), q); got.OK || got.Code != "conflict" ||
		got.ViewportState == nil || got.ViewportState.Revision != reply.ViewportState.Revision || got.ViewportState.Result != "conflict" {
		t.Fatal("manual import bypassed CAS", got.Code, got.ViewportState)
	}
	parent.close()
	if got := b.handle(t.Context(), q); got.OK || got.Code != "identity-changed" {
		t.Fatal("lost parent still allowed", got.Code)
	}
}

func TestDesktopBridgeMediaSettings(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	model := &trayModel{ctx: context.Background(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	v := &localViewer{peer: id, media: defaultPeerMediaConfig(), ui: defaultControllerUIConfig()}
	model.viewer = v
	applied := makeQtMediaState(v.media, v.ui, "")
	v.liveMedia = &viewerMediaControls{
		setMedia:  func(c peerMediaConfig) { applied.qtMediaPrefs = projectMedia(c) },
		setVolume: func(volume int) { applied.AudioVolume = volume },
	}
	bridge := desktopBridge{model: model}
	for _, line := range []string{
		`{"v":1,"op":"set-media-prefs","deviceId":"` + id + `","bitrateMbps":42,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":96,"audioJitterMode":"low"}`,
		`{"v":1,"op":"set-audio-volume","volume":0}`,
		`{"v":1,"op":"set-hud-visible","visible":false}`,
		`{"v":1,"op":"set-experimental-features","enabled":true}`,
	} {
		q, ok := parseDesktopRequest([]byte(line))
		if !ok {
			t.Fatal(line)
		}
		r := bridge.handle(context.Background(), q)
		if !r.OK || len(r.Devices) != 1 || projectMedia(r.Devices[0].MediaPrefs) != applied.qtMediaPrefs || r.AudioVolume != applied.AudioVolume || r.HudVisible != v.ui.HudVisible || r.ExperimentalFeatures != v.ui.ExperimentalFeatures {
			t.Fatal(line, r, applied)
		}
	}
	if applied.BitrateMbps != 42 || applied.AudioVolume != 0 || v.ui.HudVisible || !v.ui.ExperimentalFeatures {
		t.Fatal(applied)
	}
	for _, line := range []string{`{"v":1,"op":"set-media-prefs","id":"` + id + `"}`, `{"v":1,"op":"set-audio-volume","volume":-1}`, `{"v":1,"op":"set-audio-volume","volume":101}`, `{"v":1,"op":"set-hud-visible","visible":null}`, `{"v":1,"op":"snapshot","volume":0}`, `{"v":1,"op":"set-experimental-features","enabled":null}`, `{"v":1,"op":"set-experimental-features"}`, `{"v":1,"op":"set-experimental-features","enabled":1}`, `{"v":1,"op":"set-experimental-features","enabled":true,"extra":1}`} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Fatal(line)
		}
	}
}

func TestDesktopUpdateGuardFailsClosed(t *testing.T) {
	for _, activity := range []sessionActivity{sessionActive, sessionUnknown} {
		u := testUpdater(t)
		u.status.State = "ready"
		b := desktopBridge{dir: filepath.Dir(u.path), updater: u, guard: func(string) (func(), sessionActivity) { return nil, activity }, residentActive: func() sessionActivity { return sessionIdle }}
		r := b.handle(t.Context(), desktopRequest{Op: "apply-update"})
		if r.OK || r.Update.State != "ready" || r.Code != "update_failed" || !strings.Contains(r.Message, map[sessionActivity]string{sessionActive: "活动远程会话", sessionUnknown: "无法确认"}[activity]) {
			t.Fatal(r)
		}
	}
}

func TestBridgePollWhileChecking(t *testing.T) {
	u := testUpdater(t)
	token := "test-canary-PAT-17529"
	b := desktopBridge{dir: filepath.Dir(u.path), updater: u}
	resume := make(chan struct{})
	u.client = &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-resume:
			return nil, errors.New("https://example.invalid/?signature=" + token)
		}
	})}
	if err := u.SetConfig("org/project", token, false); err != nil {
		t.Fatal(err)
	}
	done := make(chan []desktopReply, 1)
	go func() {
		var replies []desktopReply
		for _, op := range []string{"check-update", "snapshot", "download-update", "check-update"} {
			replies = append(replies, b.handle(t.Context(), desktopRequest{Op: op}))
		}
		done <- replies
	}()
	select {
	case <-time.After(2 * time.Second):
		t.Fatal("JSONL bridge blocked on release check")
	case replies := <-done:
		for i, r := range replies {
			data, _ := json.Marshal(r)
			if r.Update.State != "checking" || strings.Contains(string(data), token) || r.OK != (i == 0) {
				t.Fatal("unexpected bridge response while checking")
			}
		}
	}
	close(resume)
	waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State == "error" })
	reply := b.handle(t.Context(), desktopRequest{Op: "snapshot"})
	data, _ := json.Marshal(reply)
	if strings.Contains(string(data), token) || reply.Update.State != "error" {
		t.Fatal("unsafe failure snapshot")
	}
}

func TestDesktopSnapshotPolicyFailure(t *testing.T) {
	for _, cause := range []string{"corrupt", "no-local-app-data"} {
		t.Run(cause, func(t *testing.T) {
			dir := t.TempDir()
			if cause == "corrupt" {
				if err := os.WriteFile(filepath.Join(dir, hostClipboardPolicyName), []byte("{bad"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if runtime.GOOS != "windows" {
					t.Skip("Windows shared state")
				}
				t.Setenv("ProgramData", dir)
				t.Setenv("LOCALAPPDATA", "")
			}
			b := desktopBridge{dir: dir}
			defer b.Close()
			for _, resident := range []bool{true, false} {
				if !resident {
					b.model = &trayModel{ctx: t.Context(), id: &rendezvous.Identity{}, o: residentOptions{dir: dir}}
				}
				r := b.handle(t.Context(), desktopRequest{Op: "snapshot"})
				if r.HostClipboardAllowed || r.Version != 1 || r.Devices == nil || resident && r.Code != "resident-in-use" || !resident && (!r.OK || r.Code != "ok") {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestDesktopRevokesClipboardBeforeAck(t *testing.T) {
	dir := t.TempDir()
	b := desktopBridge{dir: dir}
	defer b.Close()
	backend, _, _ := loopSharing(t)
	s := newSharingEpoch(t.Context(), backend, preferencesFor(dir, strings.Repeat("a", 64)), func() uint64 { return 1 }, true, true, false)
	s.hostDir = filepath.Dir(openPeerStore(dir).path)
	s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true, Files: true})
	s.activate()
	defer s.close()
	sharingWait(t, "active clipboard", func() bool { return s.clipAllowed(s.clipboardGrant(), clipboardwire.KindText) })
	old := s.clipboardGrant()
	r := b.handle(t.Context(), desktopRequest{Op: "set-host-clipboard-allowed", Enabled: false})
	if !r.OK || r.HostClipboardAllowed || s.clipAllowed(old, clipboardwire.KindText) || s.grant().Clipboard || !s.grant().Files {
		t.Fatal("grant survived ACK", r)
	}
	r = b.handle(t.Context(), desktopRequest{Op: "set-host-clipboard-allowed", Enabled: true})
	if !r.OK || !s.grant().Clipboard || s.clipAllowed(old, clipboardwire.KindText) {
		t.Fatal("stale grant revived")
	}
}

func TestDesktopAudioOutputs(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	m := &trayModel{ctx: t.Context(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	var calls atomic.Int32
	m.outputs.enumerate = func() ([]winaudio.OutputDevice, error) {
		calls.Add(1)
		return []winaudio.OutputDevice{{ID: "global", Name: "Speaker", Active: true}}, nil
	}
	var requests []outputRequest
	v := &localViewer{peer: id, media: defaultPeerMediaConfig(), ui: defaultControllerUIConfig(), liveMedia: &viewerMediaControls{
		setMedia: func(peerMediaConfig) {}, setVolume: func(int) {}, setOutputDevice: func(r outputRequest) { requests = append(requests, r) },
	}}
	m.viewer = v
	b := desktopBridge{model: m}
	defer b.Close()
	run := func(line string) desktopReply {
		t.Helper()
		q, ok := parseDesktopRequest([]byte(line))
		if !ok {
			t.Fatal("parse", line)
		}
		r := b.handle(t.Context(), q)
		if !r.OK || !r.AudioOutputsSupported {
			t.Fatal(r.Code)
		}
		return r
	}
	run(`{"v":1,"op":"snapshot"}`)
	sharingWait(t, "initial asynchronous audio catalog", func() bool { return !m.outputs.refreshing.Load() })
	if r := run(`{"v":1,"op":"snapshot"}`); len(r.AudioOutputs) != 1 || r.AudioOutputs[0].ID != "global" {
		t.Fatal("snapshot did not use the cached output")
	}
	run(`{"v":1,"op":"list-audio-outputs"}`)
	sharingWait(t, "explicit audio refresh", func() bool { return !m.outputs.refreshing.Load() })
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
	global := `{"v":1,"op":"set-audio-output","audioOutputDeviceId":"global"}`
	if r := run(global); r.AudioOutputDeviceID != "global" || len(requests) != 1 || requests[0].id != "global" {
		t.Fatal(requests)
	}
	base := `{"v":1,"op":"set-media-prefs","deviceId":"` + id + `","bitrateMbps":42,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":96,"audioJitterMode":"low"`
	for _, device := range []string{"pin", ""} {
		run(base + `,"audioOutputDeviceId":"` + device + `"}`)
		r := run(base + "}")
		p := r.Devices[0].MediaPrefs.AudioOutputDeviceID
		if p == nil || *p != device || requests[len(requests)-1].id != device {
			t.Fatal("lost override")
		}
	}
	run(strings.Replace(global, "global", "other", 1))
	if len(requests) != 3 {
		t.Fatal("global overrode peer")
	}
	r := run(base + `,"audioOutputDeviceId":null}`)
	if r.Devices[0].MediaPrefs.AudioOutputDeviceID != nil || len(requests) != 4 || requests[3].id != "other" {
		t.Fatal(requests)
	}
	m.observeOutput(v, 1, audioOutputState{Status: "failed"})
	if v.output.Status != "switching" {
		t.Fatal("stale completion")
	}
	for _, bad := range []string{
		`{"v":1,"op":"set-audio-output","audioOutputDeviceId":null}`, `{"v":1,"op":"set-audio-output"}`,
		base + `,"audioOutputDeviceId":"bad\u0000id"}`, base + `,"audioOutputDeviceId":"\ud800"}`,
		base + `,"audioOutputDeviceId":"","audioOutputDeviceId":null}`,
	} {
		if _, ok := parseDesktopRequest([]byte(bad)); ok {
			t.Fatal("accepted invalid request")
		}
	}
}

func TestDesktopAudioOutputsDuringEnumeration(t *testing.T) {
	for _, modeled := range []bool{true, false} {
		t.Run(map[bool]string{true: "viewer", false: "standalone"}[modeled], func(t *testing.T) {
			b := &desktopBridge{dir: t.TempDir()}
			defer b.Close()
			cache := &b.outputs
			if modeled {
				m := &trayModel{ctx: t.Context(), o: residentOptions{dir: b.dir}, id: &rendezvous.Identity{}}
				b.model, cache = m, &m.outputs
			}
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var calls atomic.Int32
			cache.enumerate = func() ([]winaudio.OutputDevice, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return []winaudio.OutputDevice{{ID: "speakers", Name: "Speakers", Active: true, IsDefault: true}}, nil
			}
			done := make(chan desktopReply, 1)
			go func() { done <- b.handle(t.Context(), desktopRequest{Op: "list-audio-outputs"}) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("bridge did not schedule a refresh")
			}
			select {
			case r := <-done:
				if !r.AudioOutputsSupported || len(r.AudioOutputs) != 0 {
					t.Fatal("pending enumeration disabled the selector")
				}
			case <-time.After(time.Second):
				unblock()
				<-done
				t.Fatal("bridge waited for enumeration")
			}
			if !modeled {
				unblock()
				sharingWait(t, "standalone catalog", func() bool { return !cache.refreshing.Load() })
				return
			}
			m := b.model
			p := newQtViewerPipe(nil, qtViewerSession{})
			p.audioOutputControls, p.state.Phase, p.controls = true, "connected", nil
			p.version, p.acked, p.epoch, p.configID, p.format = 2, true, 1, 1, rendezvous.BaselineH264VideoFormat()
			p.listOutputs = func() { m.scheduleOutputRefresh(true) }
			v := &localViewer{peer: strings.Repeat("ab", 32), media: defaultPeerMediaConfig(), ui: defaultControllerUIConfig(), qt: p}
			m.mu.Lock()
			m.viewer = v
			m.mu.Unlock()
			var sent []outputRequest
			live := &viewerMediaControls{
				setMedia: func(peerMediaConfig) {}, setVolume: func(int) {},
				setOutputDevice: func(r outputRequest) {
					if !m.mu.TryLock() {
						t.Fatal("route callback under model lock")
					}
					m.mu.Unlock()
					sent = append(sent, r)
				},
			}
			if !p.handleOutput(qtJSON(qtListAudioOutputs, struct{}{})) {
				t.Fatal("list command rejected")
			}
			if err := m.setViewerOutput(v, new("headphones"), 11); err != nil {
				t.Fatal(err)
			}
			m.bindMedia(v, live)
			m.bindMedia(v, nil)
			m.bindMedia(v, live)
			if len(sent) != 2 || sent[0].id != "headphones" || sent[1].id != "headphones" || sent[1].seq <= sent[0].seq || v.outputRequestID != 11 {
				t.Fatalf("wrong reconnect replay %+v", sent)
			}
			p.queueAU([]byte{0, 0, 1, 0x65, 1}, 1, winmedia.FrameTag{}, false, true, 1)
			if frame, _ := p.next(); frame.kind != qtVideoAU2 {
				t.Fatal("video stalled during enumeration")
			}
			m.observeOutput(v, sent[1].seq, describeRoute(sent[1], winaudio.RouteSnapshot{Phase: winaudio.RouteWaiting, Reason: winaudio.ReasonTargetInactive}))
			unblock()
			sharingWait(t, "viewer catalog", func() bool { return !cache.refreshing.Load() })
			if calls.Load() != 1 || len(p.output.Outputs) != 1 || p.output.Status != "waiting_pinned" || p.output.ActiveID != "" ||
				p.output.RequestID != 11 || p.output.Effective != "headphones" || len(sent) != 2 {
				t.Fatalf("late enumeration changed the selected route %+v", p.output)
			}
		})
	}
}

func TestDesktopAudioOutputsSupersededWrite(t *testing.T) {
	dir := t.TempDir()
	v := &localViewer{peer: strings.Repeat("ab", 32), media: defaultPeerMediaConfig(), ui: defaultControllerUIConfig(), playback: newAudioControl(nil)}
	m := &trayModel{o: residentOptions{dir: dir}, viewer: v}
	if !v.playback.route(outputRequest{1, "original"}) {
		t.Fatal("initial route")
	}
	v.outputSeq = 1
	path, err := prefsStorePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockStore(path)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- m.setViewerOutput(v, new("old"), 8) }()
	sharingWait(t, "revoke before persistence", func() bool { return !v.playback.current.Load().PreferenceVerified })
	if !m.mu.TryLock() {
		t.Fatal("model locked while waiting for prefs lease")
	}
	m.mu.Unlock()
	go func() { second <- m.setViewerOutput(v, new("headphones"), 9) }()
	sharingWait(t, "superseding intent", func() bool { return v.latestRequest.Load() == 9 })
	release()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal("stale preference published", err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if err := m.setViewerOutput(v, nil, 8); !errors.Is(err, context.Canceled) {
		t.Fatal("replayed old selection")
	}
	m.observeOutput(v, 1, audioOutputState{RequestedID: "original", ActiveID: "original", Status: "active"})
	got, err := loadPeerMediaConfig(dir, v.peer)
	if err != nil || got.AudioOutputDeviceID == nil || *got.AudioOutputDeviceID != "headphones" || v.outputRequestID != 9 ||
		v.outputSeq != 2 || v.output.RequestedID != "headphones" || v.output.ActiveID != "" {
		t.Fatal("late completion rolled back selection", err)
	}
}

func TestDesktopAudioOutputsFailedSave(t *testing.T) {
	dir := t.TempDir()
	putPrefsFixture(t, filepath.Join(dir, "prefs.json"), `{"version":2}`)
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.audioOutputControls, p.authed, p.controls = true, true, nil
	v := &localViewer{peer: strings.Repeat("ab", 32), playback: newAudioControl(nil), qt: p, outputSeq: 1}
	m := &trayModel{viewer: v, o: residentOptions{dir: dir}}
	v.ui.AudioOutputDeviceID = "original"
	v.output = audioOutputState{Status: "active", RequestedID: "original", ActiveID: "original"}
	v.playback.route(outputRequest{1, "original"})
	if err := m.setGlobalOutput("headphones"); err == nil {
		t.Fatal("expected future prefs version to block write")
	}
	m.observeOutput(v, 1, audioOutputState{Status: "active", RequestedID: "original", ActiveID: "original"})
	if v.playback.current.Load().PreferenceVerified || p.output.Status != "unavailable" || p.output.ActiveID != "" || p.output.Effective != "original" {
		t.Fatalf("failed save left the old route active: %+v", p.output)
	}
	p.setOutput = func(id *string, n uint64) error { return m.setViewerOutput(v, id, n) }
	if !p.handleOutput(qtFrame{kind: qtSetAudioOutput, data: []byte(`{"audioOutputDeviceId":"","requestId":7}`)}) ||
		p.output.RequestID != 7 || p.output.Override || p.output.Error == "" || len(p.controls) != 2 {
		t.Fatalf("wrong failure acknowledgement: %+v", p.output)
	}
}

func TestDesktopCompactSignalSnapshot(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	defer b.Close()
	if err := rendezvous.NewProfileStore(b.dir).Save(testSignalConfig()); err != nil {
		t.Fatal(err)
	}
	r := b.handle(t.Context(), desktopRequest{Op: "snapshot"})
	if r.Signal == nil || r.Signal.DefaultID != "home" || r.SignalConfig != nil || r.SignalPreview != nil || r.SignalExport != "" {
		t.Fatal("wrong snapshot shape")
	}
}

func TestDesktopBridgeVideoPrefs(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	model := &trayModel{ctx: context.Background(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	bridge := desktopBridge{model: model}
	base := `{"v":1,"op":"set-media-prefs","deviceId":"` + id + `","bitrateMbps":42,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":96,"audioJitterMode":"low"`
	for _, tc := range []struct {
		extra, codec string
		chroma       bool
	}{
		{"", "", false},
		{`,"videoCodec":"hevc","chroma444":true`, "hevc", true},
		{"", "hevc", true},
		{`,"videoCodec":"av1"`, "av1", true},
		{`,"chroma444":false`, "av1", false},
		{`,"chroma444":true`, "av1", true},
		{`,"videoCodec":""`, "auto", true},
		{`,"videoCodec":"h264"`, "h264", true},
	} {
		q, ok := parseDesktopRequest([]byte(base + tc.extra + "}"))
		if !ok {
			t.Fatal(tc)
		}
		reply := bridge.handle(context.Background(), q)
		if !reply.OK || len(reply.Devices) != 1 {
			t.Fatal(reply)
		}
		got, err := loadPeerMediaConfig(model.o.dir, id)
		if err != nil || got.VideoCodec != tc.codec || got.Chroma444 != tc.chroma {
			t.Fatal(tc, got, err)
		}
		raw, err := json.Marshal(reply.Devices[0])
		var device struct {
			Media      map[string]any `json:"mediaPrefs"`
			VideoCodec string         `json:"videoCodec"`
			Chroma444  bool           `json:"chroma444"`
		}
		if err != nil || json.Unmarshal(raw, &device) != nil || len(device.Media) != 5 || device.VideoCodec != tc.codec || device.Chroma444 != tc.chroma {
			t.Fatalf("%+v: %s %v", tc, raw, err)
		}
		state := qtJSON(qtMsgMediaState, makeQtMediaState(got, defaultControllerUIConfig(), ""))
		var fields map[string]any
		if json.Unmarshal(state.data, &fields) != nil || len(fields) != 11 || fields["videoCodec"] != nil || fields["chroma444"] != nil {
			t.Fatal(string(state.data))
		}
	}
	// The v1 viewer replaces all five fields via the same model method.
	if err := model.setMediaPrefs(id, defaultPeerMediaConfig(), false); err != nil {
		t.Fatal(err)
	}
	if got, err := loadPeerMediaConfig(model.o.dir, id); err != nil || got.VideoCodec != "h264" || !got.Chroma444 || got.BitrateMbps != 0 {
		t.Fatal(got, err)
	}
	for _, bad := range []string{`"videoCodec":null`, `"videoCodec":"HEVC"`, `"videoCodec":"vp9"`, `"chroma444":null`, `"chroma444":0`, `"chroma444":"true"`} {
		if _, ok := parseDesktopRequest([]byte(base + "," + bad + "}")); ok {
			t.Fatal("accepted", bad)
		}
	}
}

func TestExperimentalGatePreservesPeer(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	c := defaultPeerMediaConfig()
	c.VideoCodec, c.Chroma444 = "hevc", true
	if err := savePeerMediaConfig(dir, id, c); err != nil {
		t.Fatal(err)
	}
	initial, err := loadControllerUIConfig(dir)
	if err != nil || initial.ExperimentalFeatures {
		t.Fatal("experimental features must default off", err)
	}
	v := &localViewer{peer: id, media: c, ui: initial}
	m := &trayModel{o: residentOptions{dir: dir}, viewer: v}
	applied := v.effectiveMedia()
	v.liveMedia = &viewerMediaControls{setVolume: func(int) {}, setMedia: func(c peerMediaConfig) { applied = c }}
	for _, on := range []bool{false, true, false, true} {
		if err := m.updateUI(func(ui *controllerUIConfig) { ui.ExperimentalFeatures = on }); err != nil {
			t.Fatal(err)
		}
		ui, err := loadControllerUIConfig(dir)
		if err != nil || ui.ExperimentalFeatures != on || applied.Chroma444 != on || !v.media.Chroma444 {
			t.Fatal(err, ui, applied)
		}
		saved, err := loadPeerMediaConfig(dir, id)
		if err != nil || !saved.Chroma444 {
			t.Fatal(err, saved)
		}
		pipe := newQtViewerPipe(nil, qtViewerSession{DeviceID: id})
		pipe.version = 2
		pipe.media = makeQtMediaState(saved, ui, "")
		var cfg PairedVideoControllerConfig
		pipe.configure(&cfg, dir)
		if cfg.Chroma444 != on {
			t.Fatal("pipe snapshot ignored gate", on)
		}
	}
}

func TestDesktopUpdateNegotiatedUnsignedManualDownload(t *testing.T) {
	signedSourceFixture(t) // simulate an official build configured to use a private fork
	u := testUpdater(t)
	serveUpdateFixture(t, u, "", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, setupBody) })
	if err := u.SetConfig("org/project", "", false); err != nil {
		t.Fatal(err)
	}
	b := &desktopBridge{dir: filepath.Dir(u.path), updater: u}
	call := func(line string) desktopReply { return desktopUpdateRPC(t, b, line) }
	call(`{"v":1,"op":"snapshot","updateSchema":4}`)
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	if s := u.Snapshot(); s.State != "available" || s.SignatureVerified || s.AutoCheckEffective || s.ReleaseID != "" {
		t.Fatal("expected deferred checksum", s)
	}
	r := call(`{"v":1,"op":"download-update","requestId":"manual","releaseId":""}`)
	if !r.OK || r.UpdateReceipt == nil || r.UpdateReceipt.Status != "accepted" || r.UpdateReceipt.ReleaseID != "" ||
		r.UpdateReceipt.DownloadID == "" || r.UpdateReceipt.DownloadID != r.Update.DownloadID {
		t.Fatal("missing manual download receipt", r.Message, r.UpdateReceipt)
	}
	s := waitUpdate(t, u, func(s DesktopUpdateStatus) bool { return s.State != "downloading" })
	if s.State != "ready" || !cacheHex(s.ReleaseID, 64) || s.SignatureVerified || s.AutoDownloadEffective {
		t.Fatal("checksum-only download failed or promoted source", s)
	}
	for _, op := range []string{"prepare-update", "apply-update"} {
		if call(`{"v":1,"op":"` + op + `"}`).OK {
			t.Fatal("unbound installation action accepted", op)
		}
	}
}

func TestDesktopUpdateNegotiatedProbeAndBoundDownload(t *testing.T) {
	for _, line := range []string{
		`{"v":1,"op":"probe-update-sources","manual":true}`,
		`{"v":1,"op":"probe-update-sources","requestId":"p"}`,
		`{"v":1,"op":"probe-update-sources","requestId":"p","manual":null}`,
		`{"v":1,"op":"probe-update-sources","requestId":"p","manual":true,"manual":false}`,
		`{"v":1,"op":"download-update","requestId":"d","releaseId":"path"}`,
		`{"v":1,"op":"download-update","releaseId":null}`,
		`{"v":1,"op":"cancel-update","releaseId":"unexpected"}`,
		`{"v":1,"op":"cancel-update","downloadId":""}`,
		`{"v":1,"op":"cancel-update","DownloadId":"wrong-case"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Fatalf("accepted invalid request %s", line)
		}
	}
	f := signedTestCache(t)
	u := testUpdater(t)
	r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
	serveVerifiedMirror(u, r, func(req *http.Request) *http.Response {
		<-req.Context().Done()
		return rangeResponse(200, setupBody)
	})
	b := &desktopBridge{dir: filepath.Dir(u.path), updater: u}
	call := func(line string) desktopReply { return desktopUpdateRPC(t, b, line) }
	probe := `{"v":1,"op":"probe-update-sources","requestId":"probe","manual":true}`
	if call(probe).OK || call(`{"v":1,"op":"download-update","requestId":"download"}`).OK {
		t.Fatal("unnegotiated extension")
	}
	call(`{"v":1,"op":"snapshot","updateSchema":4}`)
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	reply := call(probe)
	if !reply.OK || reply.UpdateReceipt == nil || reply.UpdateReceipt.Status != "accepted" || reply.Update.MirrorProbe.State != "probing" || reply.Update.State != "available" {
		t.Fatal(reply.Update, reply.UpdateReceipt)
	}
	u.workers.Wait()
	if s := u.Snapshot(); s.MirrorProbe.State != "ok" || s.ReleaseID != r.ReleaseID || !s.CacheSupported {
		t.Fatal(s)
	}
	if s := call(`{"v":1,"op":"snapshot","updateResume":true}`).Update; s.MirrorProbe.State != "unknown" {
		t.Fatal("probe survived resume")
	}
	start := func(id string) desktopReply {
		return call(`{"v":1,"op":"download-update","requestId":"d","releaseId":"` + id + `"}`)
	}
	if start("").OK || call(`{"v":1,"op":"download-update","requestId":"d"}`).OK {
		t.Fatal("unbound official download accepted")
	}
	if rejected := start(strings.Repeat("0", 64)); rejected.OK || rejected.UpdateReceipt == nil || rejected.UpdateReceipt.Status != "rejected" {
		t.Fatal("release binding ignored")
	}
	reply = start(r.ReleaseID)
	if !reply.OK || reply.UpdateReceipt == nil || reply.UpdateReceipt.Status != "accepted" || reply.Update.DownloadID == "" || reply.UpdateReceipt.DownloadID != reply.Update.DownloadID {
		t.Fatal(reply.Update, reply.UpdateReceipt)
	}
	cancel := func(id string) desktopReply {
		return call(`{"v":1,"op":"cancel-update","requestId":"c","downloadId":"` + id + `"}`)
	}
	if stale := cancel("another"); stale.OK || stale.Update.State != "downloading" {
		t.Fatal("stale cancellation")
	}
	if stopped := cancel(reply.Update.DownloadID); !stopped.OK || stopped.Update.State != "available" || stopped.UpdateReceipt == nil || !stopped.UpdateReceipt.Applied || stopped.UpdateReceipt.DownloadID != reply.Update.DownloadID {
		t.Fatal(stopped.Update, stopped.UpdateReceipt)
	}
	data, _ := json.Marshal(reply.Update)
	if strings.Contains(string(data), "signature_sha256") || strings.Contains(string(data), "releases/") || strings.Contains(string(data), "staging") || strings.Contains(string(data), "receipt.json") {
		t.Fatal("exposed internal evidence")
	}
}
