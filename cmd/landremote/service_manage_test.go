package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestManageServiceSchema(t *testing.T) {
	for _, line := range []string{
		`{"v":2,"op":"manage-service","action":"stop"}`,
		`{"v":1,"op":"manage-service"}`,
		`{"v":1,"op":"manage-service","action":null}`,
		`{"v":1,"op":"manage-service","Action":"start"}`,
		`{"v":1,"op":"manage-service","action":"start","action":"stop"}`,
		`{"v":1,"op":"manage-service","action":"restart"}`,
		`{"v":1,"op":"manage-service","action":"stop --service-name Other"}`,
		`{"v":1,"op":"manage-service","action":"install","stateDir":"elsewhere"}`,
		`{"v":1,"op":"manage-service","action":"start","mode":""}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Fatal("accepted", line)
		}
	}
}

func stubServiceAction(t *testing.T, run func(context.Context, string, string) error) {
	t.Helper()
	old := runElevatedServiceAction
	runElevatedServiceAction = run
	t.Cleanup(func() { runElevatedServiceAction = old })
}

func TestManageServiceHandoff(t *testing.T) {
	failure := errors.New("private process error")
	for _, tc := range []struct {
		name, action, before, after string
		err                         error
		code                        string
		release, restart            bool
	}{
		{"install", "install", "absent", "running", nil, "ok", true, true},
		{"start", "start", "stopped", "running", nil, "ok", true, true},
		{"stop", "stop", "running", "stopped", nil, "ok", false, true},
		{"uninstall", "uninstall", "running", "absent", nil, "ok", false, true},
		{"uninstall stopped", "uninstall", "stopped", "absent", nil, "ok", false, false},
		{"cancel install", "install", "absent", "absent", errServiceCancelled, "cancelled", true, true},
		{"start disabled", "start", "stopped", "stopped", failure, "service-error", true, true},
		{"cancel stop", "stop", "running", "running", errServiceCancelled, "cancelled", false, false},
		{"stop failed", "stop", "running", "running", failure, "service-error", false, false},
		{"uninstall failed after stop", "uninstall", "running", "stopped", failure, "service-error", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.before
			dir := t.TempDir()
			writeWorkerStartupError(dir, errSignalConfig)
			m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, nil)
			b := desktopBridge{dir: dir, model: m, serviceStatus: func() (bool, bool) {
				return state != "absent", state == "running"
			}}
			defer b.Close()
			released, calls := 0, 0
			if state == "running" {
				b.worker = &workbenchBackend{}
			} else {
				b.releaseResident = func() { released++ }
			}
			stubServiceAction(t, func(ctx context.Context, action, gotDir string) error {
				calls++
				if action != tc.action || gotDir != dir || (released == 1) != tc.release || ctx.Err() != nil {
					t.Fatal(action, gotDir, released, ctx.Err())
				}
				if release, err := acquireSessionLease(dir); err == nil {
					release()
					t.Fatal("admitted a session during elevation")
				}
				state = tc.after
				return tc.err
			})
			line := `{"v":1,"op":"manage-service","action":"` + tc.action + `"}`
			q, ok := parseDesktopRequest([]byte(line))
			if !ok {
				t.Fatal(line)
			}
			r := b.handle(t.Context(), q)
			if _, found := readWorkerStartupError(dir); tc.action != "install" && found != (tc.err != nil) {
				t.Fatal("unexpected startup error after service action", tc.action, found)
			}
			if calls != 1 || (released == 1) != tc.release || r.OK != (tc.err == nil) || r.Code != tc.code ||
				r.RestartBridge != tc.restart || r.ServiceInstalled != (tc.after != "absent") || r.ServiceRunning != (tc.after == "running") {
				t.Fatalf("calls %d, releases %d, reply %+v", calls, released, r)
			}
			if tc.err == errServiceCancelled && r.Message != "已取消管理员授权。" ||
				tc.err == failure && r.Message != "系统服务操作未完成，请确认管理员权限且服务未被系统禁用。" {
				t.Fatal(r.Message)
			}
			if release, err := acquireSessionLease(dir); err != nil {
				t.Fatal("leaked session guard", err)
			} else {
				release()
			}
		})
	}
}

func TestManageServiceGuards(t *testing.T) {
	stubServiceAction(t, func(context.Context, string, string) error {
		t.Fatal("unexpected elevation")
		return nil
	})
	for _, guard := range []string{"viewer", "inbound", "resident", "other instance", "session lease", "maintenance", "update", "install", "start", "stop", "uninstall"} {
		t.Run(guard, func(t *testing.T) {
			dir := t.TempDir()
			m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, nil)
			b := desktopBridge{dir: dir, model: m, updater: newAppUpdater(t.Context(), dir),
				releaseResident: func() { t.Fatal("unexpected resident release") },
				serviceStatus:   func() (bool, bool) { return false, false }}
			defer b.Close()
			action, code := "install", "busy"
			switch guard {
			case "viewer":
				m.viewer = &localViewer{}
			case "inbound":
				m.external = &workbenchBackend{latest: &workbenchSnapshot{Busy: true}}
			case "resident":
				b.residentActive = func() sessionActivity { return sessionActive }
			case "other instance":
				b.model, b.releaseResident = nil, nil
				b.residentActive = func() sessionActivity { return sessionIdle }
			case "maintenance":
				release, err := acquireMaintenanceAdmissionLock(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "session lease":
				release, err := acquireSessionLease(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "update":
				b.updater.status.State = "downloading"
			default:
				action, code = guard, "service-state"
				b.refreshServiceStatus() // a recent cache entry must not authorize the request
				b.serviceStatus = func() (bool, bool) { return action != "uninstall", action == "start" }
			}
			r := b.handle(t.Context(), desktopRequest{Op: "manage-service", ServiceAction: action})
			if r.OK || r.Code != code || r.RestartBridge ||
				code == "busy" && guard != "other instance" && r.Message != "请先结束当前远控会话或等待更新完成后再操作后台服务。" {
				t.Fatal(r)
			}
		})
	}
}

func TestManageServiceReleasesResidentOnce(t *testing.T) {
	dir := t.TempDir()
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, nil)
	count := 0
	stubServiceAction(t, func(context.Context, string, string) error {
		if m.ctx.Err() == nil || count != 1 {
			t.Fatal("resident was still open at elevation")
		}
		return errServiceCancelled
	})
	input := io.NopCloser(strings.NewReader("{\"v\":1,\"op\":\"manage-service\",\"action\":\"install\"}\n{\"v\":1,\"op\":\"snapshot\"}\n"))
	var out strings.Builder
	if err := serveDesktopModelWithLock(t.Context(), m, input, &out, func() { count++ }); err != nil {
		t.Fatal(err)
	}
	var r desktopReply
	if err := json.Unmarshal([]byte(out.String()), &r); err != nil || !r.RestartBridge || r.Code != "cancelled" || count != 1 {
		t.Fatal(err, out.String(), count)
	}
}
