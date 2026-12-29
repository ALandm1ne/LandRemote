//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
)

// The test binary has its own main. Install its machine probe before package
// init so running tests never dispatches SCM commands or depends on the local
// installation. Production has no command-line or environment bypass.
var _ = func() bool {
	processProbe = func([]string) (ModeProbe, installationLocator) {
		return ModeProbe{Role: clientRole, Anchor: absent, Service: absent}, installationLocator{}
	}
	return true
}()

type stubWorkerRunner struct{}

func (stubWorkerRunner) ConsoleSessionID() uint32 { return 1 }
func (stubWorkerRunner) StartWorker(context.Context, uint32) (winservice.WorkerProcess, error) {
	return nil, errors.New("unused")
}

type stubServiceSAS struct {
	reconcile, send func() error
}

func (s stubServiceSAS) Reconcile() error { return s.reconcile() }
func (s stubServiceSAS) Send() error      { return s.send() }

type stubSASPipe struct {
	name  string
	close func() error
}

func (p stubSASPipe) Name() string { return p.name }
func (p stubSASPipe) Close() error { return p.close() }

func TestServiceRunRejectsInteractiveNonSCM(t *testing.T) {
	// All mutation seams are intentionally unset. None is needed for rejection.
	err := runServiceWithDeps(context.Background(), serviceRunOptions{}, &bytes.Buffer{}, serviceRunDeps{
		isWindowsService: func() (bool, error) { return false, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "Service Control Manager") {
		t.Fatalf("non-SCM error = %v", err)
	}
}

func TestServiceRunOwnsSASLifecycle(t *testing.T) {
	var order []string
	var out bytes.Buffer
	o := serviceRunOptions{
		serviceName: "LandRemoteTestSvc", stateDir: t.TempDir(),
		worker: filepath.Join(t.TempDir(), "landremote.exe"), sasJournal: filepath.Join(t.TempDir(), "sas.json"),
		allowTempSAS: true, hostLog: filepath.Join(t.TempDir(), "service and host.log"),
	}
	ctx := context.Background()
	runErr := errors.New("SCM run failed")
	closeErr := errors.New("pipe close failed")
	recoveryErr := errors.New("exit reconcile failed")
	var request func() error
	err := runServiceWithDeps(ctx, o, &out, serviceRunDeps{
		isWindowsService: func() (bool, error) { return true, nil },
		newSASController: func(journal string, allowTemp bool, audit func(string)) serviceSASController {
			if journal != o.sasJournal || !allowTemp {
				t.Fatal("wrong SAS controller options")
			}
			return stubServiceSAS{
				reconcile: func() error {
					order = append(order, "reconcile")
					if len(order) != 1 {
						return recoveryErr
					}
					audit("SAS policy restored")
					audit("SAS policy restoration failed: secret on host.example")
					return nil
				},
				send: func() error { order = append(order, "send"); return nil },
			}
		},
		startSASIPC: func(got context.Context, send func() error) (serviceSASIPC, error) {
			if got != ctx {
				t.Fatal("SAS pipe missing service context")
			}
			order = append(order, "pipe")
			request = send
			return stubSASPipe{"system-pipe", func() error { order = append(order, "close"); return closeErr }}, nil
		},
		newWorkerRunner: func(got serviceRunOptions) winservice.WorkerRunner {
			want := []string{"host-daemon", "--state-dir", o.stateDir, "--sas-pipe", "system-pipe", "--host-log", o.hostLog}
			if !slices.Equal(got.workerArgs(), want) {
				t.Fatalf("worker args = %v, want %v", got.workerArgs(), want)
			}
			order = append(order, "runner")
			return stubWorkerRunner{}
		},
		runWindowsService: func(name string, s winservice.Service) error {
			order = append(order, "scm")
			if name != o.serviceName || s.Supervisor.Runner == nil || request() != nil {
				t.Fatal("wrong SCM handler or IPC callback")
			}
			outcome := winservice.WorkerExitOutcome{WorkerEpoch: manageipc.NewID(), ProcessCreated: 42,
				State: winservice.ForcedExited, Cleanup: winservice.CleanupRequired, FailureCode: "worker-exit-nonzero"}
			if err := s.Supervisor.VerifyRecovery(ctx, outcome); !errors.Is(err, recoveryErr) {
				t.Fatalf("failed SAS recovery allowed a replacement: %v", err)
			}
			outcome.State = winservice.ExitUnconfirmed
			if err := s.Supervisor.VerifyRecovery(ctx, outcome); err == nil {
				t.Fatal("unconfirmed exit allowed a replacement")
			}
			s.Supervisor.Report(fmt.Errorf("create worker process on host.example using secret: %w", windows.ERROR_ACCESS_DENIED))
			return runErr
		},
	})
	if want := []string{"reconcile", "pipe", "runner", "scm", "send", "reconcile", "close", "reconcile"}; !slices.Equal(order, want) {
		t.Fatalf("lifecycle order = %v, want %v", order, want)
	}
	if !errors.Is(err, runErr) || !errors.Is(err, closeErr) || !errors.Is(err, recoveryErr) {
		t.Fatalf("missing lifecycle errors: %v", err)
	}
	raw, readErr := os.ReadFile(o.hostLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, log := range []string{out.String(), string(raw)} {
		for _, want := range []string{"service sas audit: SAS policy restored",
			"service sas audit: SAS policy restoration failed",
			"service worker error: create worker process (Win32 5)"} {
			if !strings.Contains(log, want) {
				t.Fatalf("missing %q in log %q", want, log)
			}
		}
		if strings.Contains(log, "secret") || strings.Contains(log, "host.example") {
			t.Fatalf("diagnostic log contains private data: %q", log)
		}
	}
}

func TestServiceRunSASFailsClosed(t *testing.T) {
	failure := errors.New("SAS initialization failed")
	for _, phase := range []string{"journal", "pipe"} {
		t.Run(phase, func(t *testing.T) {
			var reconciles, starts int
			err := runServiceWithDeps(context.Background(), serviceRunOptions{}, nil, serviceRunDeps{
				isWindowsService: func() (bool, error) { return true, nil },
				newSASController: func(string, bool, func(string)) serviceSASController {
					return stubServiceSAS{reconcile: func() error {
						reconciles++
						if phase == "journal" {
							return failure
						}
						return nil
					}}
				},
				startSASIPC: func(context.Context, func() error) (serviceSASIPC, error) {
					starts++
					return nil, failure
				},
			})
			if !errors.Is(err, failure) || phase == "journal" && (reconciles != 1 || starts != 0) ||
				phase == "pipe" && (reconciles != 2 || starts != 1) {
				t.Fatalf("err=%v reconciles=%d pipe starts=%d", err, reconciles, starts)
			}
		})
	}
}

func TestServiceInstallUsesSCMSpec(t *testing.T) {
	dir := t.TempDir()
	worker := filepath.Join(dir, "alternate worker.exe")
	wantErr := errors.New("SCM rejected install")
	hostLog := filepath.Join(dir, "host diagnostics.log")
	args := []string{"--state-dir", dir, "--worker", worker, "--host-log", hostLog, "--start-type", "auto", "--start"}
	err := serviceInstallWith(args, func(spec winservice.ServiceSpec, start bool) error {
		exe, err := os.Executable()
		want := []string{"service-run", "--service-name", defaultServiceName, "--state-dir", dir, "--worker", worker,
			"--sas-journal", filepath.Join(dir, "sas-policy-journal.json"), "--host-log", hostLog}
		if err != nil || !start || !spec.StartAutomatic || spec.ExePath != exe || spec.Name != defaultServiceName ||
			spec.DisplayName == "" || spec.Description == "" || !slices.Equal(spec.Args, want) {
			t.Fatalf("SCM install spec = %+v, start=%t, error=%v", spec, start, err)
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatal(err)
	}
	if serviceInstallWith([]string{"--start-type", "invalid"}, nil) == nil {
		t.Fatal("accepted invalid startup type")
	}
}

func TestServiceActionArguments(t *testing.T) {
	const dir = `C:\A & B\状态 目录\`
	for action, want := range map[string][]string{
		"install":   {"service-install", "--state-dir", dir, "--allow-temp-sas", "--start-type", "auto", "--start"},
		"start":     {"service-start"},
		"restart":   {"service-restart"},
		"stop":      {"service-stop"},
		"uninstall": {"service-uninstall", "--state-dir", dir},
	} {
		got, err := windows.DecomposeCommandLine(windows.ComposeCommandLine(serviceActionArgs(action, dir)))
		if err != nil || !slices.Equal(got, want) {
			t.Fatal(action, got, err)
		}
	}
	if serviceActionArgs("stop --service-name Other", dir) != nil {
		t.Fatal("accepted extra arguments")
	}
}

func TestServiceActionStateDirectory(t *testing.T) {
	dir := t.TempDir()
	cmd := windows.ComposeCommandLine([]string{"landremote.exe", "service-run", "--state-dir", dir})
	if !serviceUsesStateDir(cmd, dir) || serviceUsesStateDir(cmd, t.TempDir()) ||
		serviceUsesStateDir("landremote.exe service-run", dir) {
		t.Fatal("service action must use the guarded state directory")
	}
}

func TestServiceStartAndStopCommands(t *testing.T) {
	for _, command := range []string{"service-start", "service-stop"} {
		t.Run(command, func(t *testing.T) {
			for _, tc := range []struct {
				args []string
				want string
			}{
				{nil, defaultServiceName},
				{[]string{"--service-name", " Custom "}, "Custom"},
			} {
				err := serviceControlWith(command, tc.args, func(name string, timeout time.Duration) error {
					if name != tc.want || timeout != 15*time.Second {
						t.Fatalf("control = %q, %v", name, timeout)
					}
					return windows.ERROR_ACCESS_DENIED
				})
				if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{{"--service-name", " "}, {"--state-dir", "dir"}, {"unexpected"}} {
				if err := serviceControlWith(command, args, nil); err == nil {
					t.Fatal("accepted invalid arguments", args)
				}
			}
			if err := cli(t.Context(), []string{command, "unexpected"}); err == nil || err.Error() != command+" accepts flags only" {
				t.Fatal("wrong command dispatch", err)
			}
		})
	}
}

func TestServiceUninstallReconcilesExistingJournal(t *testing.T) {
	dir := t.TempDir()
	journal := filepath.Join(dir, "sas-policy-journal.json")
	recoveryErr := errors.New("recovery failed")
	for _, tc := range []struct {
		name                       string
		journalExists              bool
		uninstallErr, reconcileErr error
		wantRecovery               bool
	}{
		{"missing journal", false, nil, nil, false},
		{"existing journal", true, nil, nil, true},
		{"SCM failure", true, windows.ERROR_ACCESS_DENIED, nil, false},
		{"retry after deletion", true, windows.ERROR_SERVICE_DOES_NOT_EXIST, nil, true},
		{"recovery failure", true, nil, recoveryErr, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.journalExists {
				if err := os.WriteFile(journal, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(journal)
			}
			uninstalled, reconciled := false, false
			err := serviceUninstallWith([]string{"--service-name", "Custom", "--state-dir", dir},
				func(name string, timeout time.Duration) error {
					if name != "Custom" || timeout != 15*time.Second {
						t.Fatalf("uninstall = %q, %v", name, timeout)
					}
					uninstalled = true
					return tc.uninstallErr
				}, func(path string) error {
					if !uninstalled || path != journal {
						t.Fatalf("unexpected recovery path %q or order", path)
					}
					reconciled = true
					return tc.reconcileErr
				})
			if !uninstalled || reconciled != tc.wantRecovery ||
				(tc.uninstallErr == nil && tc.reconcileErr == nil && err != nil) ||
				(tc.uninstallErr != nil && !errors.Is(err, tc.uninstallErr)) ||
				(tc.reconcileErr != nil && !errors.Is(err, tc.reconcileErr)) {
				t.Fatalf("uninstalled=%v reconciled=%v err=%v", uninstalled, reconciled, err)
			}
		})
	}
}

func TestServiceStatusOutput(t *testing.T) {
	for _, status := range []winservice.ServiceStatusInfo{
		{}, {Installed: true, State: "running", StartType: "manual", BinaryPath: "quoted path"},
	} {
		var out bytes.Buffer
		err := serviceStatusWith(nil, &out, func(name string) (winservice.ServiceStatusInfo, error) {
			if name != defaultServiceName {
				t.Fatal(name)
			}
			return status, nil
		})
		want := defaultServiceName + " is not installed\n"
		if status.Installed {
			want = defaultServiceName + " is installed (running, start type manual)\nBinary path: quoted path\n"
		}
		if err != nil || out.String() != want {
			t.Fatalf("status = %q, %v", out.String(), err)
		}
	}
	for _, args := range [][]string{{"unexpected"}, {"--service-name", ""}} {
		if err := serviceStatusWith(args, &bytes.Buffer{}, nil); err == nil {
			t.Fatal("accepted invalid status arguments", args)
		}
	}
}

func TestResidentActivityWith(t *testing.T) {
	for _, tc := range []struct {
		response string
		want     sessionActivity
	}{
		{"", sessionUnknown}, {"{bad", sessionUnknown},
		{"{\"version\":1,\"busy\":false,\"activeSessions\":0}junk", sessionUnknown},
		{"{\"version\":1,\"devices\":[]}", sessionUnknown},
		{"{\"version\":2,\"busy\":false,\"activeSessions\":0}", sessionUnknown},
		{"{\"version\":1,\"busy\":true,\"activeSessions\":0}", sessionActive},
		{"{\"version\":1,\"busy\":false,\"activeSessions\":1}", sessionActive},
		{"{\"version\":1,\"busy\":false,\"activeSessions\":0,\"complete\":false,\"devices\":[]}", sessionIdle},
	} {
		got := residentActivityWith(t.Context(), t.TempDir(), func(context.Context, string) (net.Conn, error) {
			if tc.response == "" {
				return nil, errors.New("offline")
			}
			c, s := net.Pipe()
			go func() {
				defer s.Close()
				var q statusQuery
				if json.NewDecoder(s).Decode(&q) != nil || q.Version != 1 || q.Refresh || !q.Redact {
					return
				}
				io.WriteString(s, tc.response)
			}()
			return c, nil
		})
		if got != tc.want {
			t.Errorf("response %s returned %d", tc.response, got)
		}
	}
}

func TestLaunchInstallerWith(t *testing.T) {
	file := filepath.Join(t.TempDir(), "package directory", setupName)
	err := launchInstallerWith(file, func(_ windows.Handle, verb, path, args, dir *uint16, show int32) error {
		if windows.UTF16PtrToString(verb) != "open" || windows.UTF16PtrToString(path) != file || windows.UTF16PtrToString(dir) != filepath.Dir(file) || windows.UTF16PtrToString(args) != "/SILENT /CLOSEAPPLICATIONS /NORESTARTAPPLICATIONS /NORESTART /RELAUNCH /MERGETASKS=!desktopicon" || show != windows.SW_SHOWNORMAL {
			t.Fatal("incorrect installer command")
		}
		return windows.ERROR_CANCELLED
	})
	if !errors.Is(err, errInstallCancelled) {
		t.Fatal("wrong UAC result", err)
	}
}

func TestServiceWaitReadyTimeoutBounds(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // Valid deadlines reach the worker wait without a real delay.
	for _, timeout := range []string{"15s", "25s", "30s", "30.001s", "0s", "-1s"} {
		err := serviceWaitReadyCommand(ctx, []string{"--state-dir", dir, "--timeout", timeout})
		valid := timeout == "15s" || timeout == "25s" || timeout == "30s"
		if err == nil || errors.Is(err, context.Canceled) != valid {
			t.Errorf("timeout %s: %v", timeout, err)
		}
	}
}

func TestServiceWaitReady(t *testing.T) {
	dir := t.TempDir()
	wait := func(timeout string) error {
		return serviceWaitReadyCommand(t.Context(), []string{"--state-dir", dir, "--timeout", timeout})
	}
	if err := wait("10ms"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("missing worker", err)
	}
	done := make(chan error, 1)
	go func() { done <- wait("150ms") }()
	select {
	case <-time.After(30 * time.Millisecond):
	case err := <-done:
		t.Fatal("premature readiness", err)
	}
	release, busy, err := residentLock(dir, false)
	if err != nil || busy {
		t.Fatal("probe created a resident", err)
	}
	err = <-done
	release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("mutex without IPC reported ready", err)
	}
	if err := wait("10ms"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("probe retained mutex", err)
	}
}

func TestProtectedResidentMutex(t *testing.T) {
	dir := t.TempDir()
	// Grant only SYNCHRONIZE, as opposed to CreateMutex's full access.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;0x100000;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateMutex(&sa, false, residentMutexName(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := serviceWaitReadyCommand(t.Context(), []string{"--state-dir", dir, "--timeout", "20ms"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if release, busy, err := residentLock(dir, false); err != nil || !busy || release != nil {
		t.Fatal("protected mutex not recognized", err)
	}
}

func TestServiceCLIManagedRoleIsolation(t *testing.T) {
	id := manageipc.NewID()
	original := serviceImageRole
	defer func() { serviceImageRole = original }()
	serviceImageRole = "manager"
	good := []string{"service-manager", "--installation-id", id}
	if startupImageRole("renamed.exe", good) != managerRole {
		t.Fatal("manager rejected fixed SCM arguments")
	}
	for _, argv := range [][]string{nil, {"app"}, {"host-daemon"}, {"service-run"}, {"desktop-bridge"},
		{"managed-worker"}, {"service-recover"}, {"service-manager", "--installation-id", "bad"},
		append(slices.Clone(good), "--state-dir", "alternate")} {
		if startupImageRole("renamed.exe", argv) != 0 {
			t.Fatalf("manager accepted %q", argv)
		}
	}
	serviceImageRole = "application"
	if startupImageRole("landremote.exe", good) != 0 || startupImageRole("LANDREMOTE-SERVICE.EXE", nil) != 0 {
		t.Fatal("unmarked executable accepted as manager or desktop")
	}
	for _, args := range [][]string{{"service-migrate", "--state-dir", t.TempDir()}, {"service-recover", "--transaction-id", "invalid"}} {
		if err := offlineServiceCommand(installationLocator{State: "maintenance"}, args, io.Discard); !errors.Is(err, managedstate.ErrReview) {
			t.Fatalf("accepted offline override: %v", err)
		}
	}
	for _, op := range []string{"app", "host-daemon", "service-run", "desktop-bridge", "service-install", "peers"} {
		if err := dispatchManagedStartup(t.Context(), ManagedClient, clientRole, installationLocator{}, []string{op}, io.Discard); !errors.Is(err, errManagedUnavailable) {
			t.Fatalf("legacy command %q reached from managed mode: %v", op, err)
		}
	}
}

func TestExecutionSnapshotWorkerWire(t *testing.T) {
	worker, service := manageipc.NewID(), manageipc.NewID()
	hello := manageipc.NewHello(manageipc.Worker, manageipc.NewID(), "")
	welcome := manageipc.NewWelcome(hello, service, worker)
	server, err := manageipc.NewSession(hello, welcome, true)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := manageipc.NewSession(hello, welcome, true)
	if err != nil {
		t.Fatal(err)
	}
	gate := newRevocationBarrier(0, windows.DurationSinceBoot, nil, nil)
	if !gate.BindWorker(service, worker) {
		t.Fatal("bind failed")
	}
	h := workerEndpoint{service: service, epoch: worker, userSID: "actor", gate: gate, drain: func(context.Context) ReleaseReceipts {
		checkExecution(t, gate, false)
		return ReleaseReceipts{AudioDone: true, InputNeutral: true}
	}}
	caller := winmanage.Caller{ProcessClass: winmanage.ServiceProcess}
	exchange := func(op, session string, v any) manageipc.Reply {
		t.Helper()
		body, err := jsonv2.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var stream bytes.Buffer
		q := manageipc.Request{Operation: op, TargetSession: session, Body: body}
		if session != "" {
			q.OperationID = manageipc.NewID()
		}
		if err = server.WriteRequest(&stream, manageipc.ToClient, q); err != nil {
			t.Fatal(err)
		}
		cmd, err := receiver.ReadRequest(&stream, manageipc.ToClient)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.Authorize(t.Context(), winmanage.Caller{ProcessClass: winmanage.ConsoleProcess}, cmd); err == nil {
			t.Fatal("non-service caller could push worker authority")
		}
		r := h.Execute(t.Context(), caller, cmd)
		r.Operation, r.OperationID = op, q.OperationID
		if err := receiver.WriteReply(&stream, manageipc.ToServer, r); err != nil {
			t.Fatal(err)
		}
		reply, err := server.ReadReply(&stream, manageipc.ToServer)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	now := windows.DurationSinceBoot()
	snapshot := func(s ExecutionSnapshot, offset time.Duration) {
		s.Lease = winservice.WorkerLease{ServiceEpoch: service, WorkerEpoch: worker, IssuedAt: now - offset, Deadline: now - offset + time.Second}
		s.ServiceEpoch, s.WorkerEpoch = service, worker
		raw, err := jsonv2.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var index uint32
		frame := manageipc.Snapshot{Lease: manageipc.Lease{GrantRevision: &s.GrantRevision, DenyRevision: &s.GrantDenyFloor},
			SnapshotID: manageipc.NewID(), Index: &index, Count: 1, Data: raw}
		r := exchange("state.snapshot", "", frame)
		if r.Code != "ok" || r.Phase != frame.SnapshotID || r.Revision != s.GrantDenyFloor {
			t.Fatalf("snapshot reply %+v", r)
		}
	}
	snapshot(ExecutionSnapshot{GrantDenyFloor: 7}, 2*time.Millisecond)
	checkExecution(t, gate, false)
	grant := testExecutionGrant()
	grant.Session = manageipc.NewID()
	snapshot(grant, time.Millisecond)
	checkExecution(t, gate, true)
	floor := grant.GrantDenyFloor + 1
	ack := exchange("worker.restrict", grant.Session, manageipc.Lease{GrantRevision: &grant.GrantRevision, DenyRevision: &floor})
	if ack.Code != "ok" || ack.Revision != floor || len(ack.Body.Page) != 2 || gate.Snapshot().GrantDenyFloor != floor {
		t.Fatalf("partial ACK: %+v", ack)
	}
	checkExecution(t, gate, false)
}

func TestRevocationBarrierServiceDispatch(t *testing.T) {
	current := managedstate.CurrentGeneration{Schema: 2, InstallationID: manageipc.NewID(), Generation: 1, ManifestSHA256: manageipc.NewNonce(), TransactionID: manageipc.NewID()}
	raw, err := jsonv2.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	db := &denyJournalFixture{current: raw}
	state := managedstate.Snapshot{History: managedstate.HistoryDocument{DenyRevision: 7}, Policy: managedstate.PolicyDocument{
		Schema: 2, Revision: 1, Policies: map[string]managedstate.PolicyRow{managedstate.ControllerPolicy: {UnattendedLogin: true}}}}
	if err = initializeDenials(db, current, state); err != nil {
		t.Fatal(err)
	}
	writer, err := openServiceWriter(db, current, state)
	if err != nil {
		t.Fatal(err)
	}
	s := testExecutionGrant()
	gate := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	if !gate.Publish(s) {
		t.Fatal("grant failed")
	}
	user := winmanage.ConsoleUser{UserSID: "operator", LogonSID: "logon", AuthID: 75, SessionID: 2}
	w := workerControl{serviceEpoch: s.ServiceEpoch, worker: winservice.WorkerExitOutcome{WorkerEpoch: s.WorkerEpoch}, user: user, consoleEpoch: 11, gate: gate, state: state, writer: writer}
	h := serviceDispatch{&w}
	who := winmanage.Caller{ProcessClass: winmanage.ConsoleProcess, AuthID: user.AuthID, UserSID: user.UserSID, LogonSID: user.LogonSID, SessionID: 2, ConsoleEpoch: 11, PID: 9, ProcessCreated: 83}
	rule, _ := manageipc.Lookup(manageipc.Emergency, manageipc.ToServer, "policy.revoke")
	cmd := manageipc.Command{Rule: rule, Request: manageipc.Request{ServiceEpoch: s.ServiceEpoch, Operation: rule.Operation, OperationID: manageipc.NewID()}, Body: manageipc.Empty{}}
	stale := who
	stale.ConsoleEpoch--
	if r := h.Execute(t.Context(), stale, cmd); r.Code != "access-denied" || db.writes != 1 {
		t.Fatal("stale login committed")
	}
	checkExecution(t, gate, true)
	for range 2 {
		r := h.Execute(t.Context(), who, cmd)
		if !r.Committed || r.Applied || r.RuntimeReady || r.Code != "ok" || r.Revision != 8 || db.writes != 3 {
			t.Fatalf("receipt %+v, writes=%d", r, db.writes)
		}
		checkExecution(t, gate, false)
	}
}

func TestServiceCLIManagedEntryBeforeLegacyFlags(t *testing.T) {
	old := managedServiceEntry
	defer func() { managedServiceEntry = old }()
	calls := 0
	managedServiceEntry = func(context.Context, io.Writer) error {
		calls++
		return managedstate.ErrRecovery
	}
	if err := serviceRunCommand(t.Context(), nil, io.Discard); !errors.Is(err, managedstate.ErrRecovery) || calls != 1 {
		t.Fatal("service callback did not receive the prepared invocation", err)
	}
	dir := filepath.Join(t.TempDir(), "alternate")
	if err := serviceRunCommand(t.Context(), []string{"--state-dir", dir}, io.Discard); !errors.Is(err, errManagedUnavailable) || calls != 1 {
		t.Fatal("managed entry parsed legacy flags", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy state discovery ran", err)
	}
}

func TestExecutionSnapshotAdmissionUsesPumpDeadline(t *testing.T) {
	now := time.Second
	s := testExecutionGrant()
	issued := s.Lease
	s.Lease = winservice.WorkerLease{}
	g := newRevocationBarrier(s.GrantDenyFloor, func() time.Duration { return now }, nil, nil)
	if !g.BindWorker(s.ServiceEpoch, s.WorkerEpoch) || g.registerGrant(s, false) {
		t.Fatal("grant accepted before the authenticated control pump")
	}
	if standby, ok := g.heartbeat(issued); !ok || standby.State != executionDisabled {
		t.Fatal("missing standby")
	}
	now += 900 * time.Millisecond
	if g.registerGrant(testExecutionGrant(), false) || !g.registerGrant(s, false) || !g.registerGrant(s, true) {
		t.Fatal("accepted session timestamps or lost the issuer's grant")
	}
	replaced := s
	replaced.Peer = "other"
	if g.registerGrant(replaced, true) || g.Snapshot().Lease.Deadline-now != 100*time.Millisecond {
		t.Fatal("reconnect altered binding or renewed a lease")
	}
	now = issued.Deadline
	issued.IssuedAt, issued.Deadline = now, now+time.Second
	if _, ok := g.heartbeat(issued); ok || g.registerGrant(s, true) {
		t.Fatal("expired session regained authority")
	}
	g.Invalidate()
	if g.registerGrant(s, false) {
		t.Fatal("new admission after fencing")
	}
	checkExecution(t, g, false)
}

func TestStagedCleanupServiceProbe(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "landremote.exe")
	staged := filepath.Join(t.TempDir(), "landremote.exe")
	opts := serviceRunOptions{serviceName: defaultServiceName, stateDir: t.TempDir(),
		worker: exe, sasJournal: filepath.Join(dir, "sas.json"), allowTempSAS: true}
	legacy := append([]string{exe}, opts.serviceArgs()...)
	client := ModeProbe{Role: clientRole, Anchor: absent}
	cleanup := []string{"uninstall-cleanup", "--action", "check-install", "--app-dir", dir}
	mismatch := opts
	mismatch.worker = staged
	other := opts
	other.worker = filepath.Join(dir, "other.exe")
	for _, tc := range []struct {
		name                string
		probe               ModeProbe
		args, argv          []string
		elevated, protected bool
		allow               bool
	}{
		{"check install", client, cleanup, legacy, true, true, true},
		{"uninstall service", client, []string{"service-uninstall"}, legacy, true, true, true},
		{"not elevated", client, cleanup, legacy, false, true, false},
		{"unprotected", client, cleanup, legacy, true, false, false},
		{"empty", client, nil, legacy, true, true, false},
		{"bridge", client, []string{"desktop-bridge"}, legacy, true, true, false},
		{"host", client, []string{"host-daemon"}, legacy, true, true, false},
		{"pair", client, []string{"pair"}, legacy, true, true, false},
		{"anchor", ModeProbe{Role: clientRole, Anchor: present}, cleanup, legacy, true, true, false},
		{"unknown anchor", ModeProbe{Role: clientRole}, cleanup, legacy, true, true, false},
		{"probe error", ModeProbe{Role: clientRole, Anchor: absent, ProbeError: os.ErrPermission}, cleanup, legacy, true, true, false},
		{"worker role", ModeProbe{Role: workerRole, Anchor: absent}, cleanup, legacy, true, true, false},
		{"manager", client, cleanup, []string{exe, "service-manager", "--installation-id", manageipc.NewID()}, true, true, false},
		{"worker mismatch", client, cleanup, append([]string{exe}, mismatch.serviceArgs()...), true, true, false},
		{"wrong image", client, cleanup, append([]string{other.worker}, other.serviceArgs()...), true, true, false},
		{"noncanonical", client, cleanup, append(slices.Clone(legacy), "--allow-temp-sas"), true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.probe
			status := winservice.ServiceStatusInfo{Installed: true, State: "running", BinaryPath: windows.ComposeCommandLine(tc.argv)}
			probeStartupService(&p, status, staged, installationLocator{}, tc.args, func() bool { return tc.elevated },
				func(path string, fresh bool) bool {
					return tc.protected && path == dir && !fresh
				})
			want := present
			if tc.allow {
				want = absent
			}
			if p.Service != want || (DetectManagedMode(p) == Standalone) != tc.allow {
				t.Fatalf("unexpected staged service classification: %+v", p)
			}
		})
	}
}

func TestMandatoryServiceStartupBeforeB2Migration(t *testing.T) {
	exe := "C:\\Program Files\\LandRemote\\landremote.exe"
	opts := serviceRunOptions{serviceName: defaultServiceName, stateDir: t.TempDir(),
		worker: exe, sasJournal: "C:\\ProgramData\\LandRemote\\sas.json", allowTempSAS: true}
	legacy := append([]string{exe}, opts.serviceArgs()...)
	id := manageipc.NewID()
	loc := installationLocator{ID: id, Manager: winmanage.Image{Path: filepath.Join(t.TempDir(), "landremote-service.exe")}}
	managed := ModeProbe{Role: clientRole, Anchor: present, InstallationID: id, MinimumReader: managedstate.MinimumReader, SupportedImage: true, ProtectedAnchor: true}
	cmd := windows.ComposeCommandLine([]string{loc.Manager.Path, "service-manager", "--installation-id", id})
	probeManagedService(&managed, winservice.ServiceStatusInfo{Installed: true, State: "running", BinaryPath: cmd}, exe, loc)
	if DetectManagedMode(managed) != ManagedClient {
		t.Fatal("managed installation did not select B2")
	}

	for _, state := range []string{"running", "start-pending", "stopped"} {
		status := winservice.ServiceStatusInfo{Installed: true, State: state, BinaryPath: windows.ComposeCommandLine(legacy)}
		probe := ModeProbe{Role: clientRole, Anchor: absent}
		probeManagedService(&probe, status, exe, installationLocator{})
		if DetectManagedMode(probe) != Standalone || matchingWorker(status, opts.stateDir) != (state != "stopped") {
			t.Fatalf("pre-B2 service not recognized: %s", state)
		}
	}
	for _, tc := range []struct {
		anchor presence
		role   startupRole
		argv   []string
	}{
		{present, clientRole, legacy},
		{undetermined, clientRole, legacy},
		{absent, workerRole, legacy},
		{absent, managerRole, legacy},
		{absent, clientRole, append([]string{"C:\\other.exe"}, opts.serviceArgs()...)},
		{absent, clientRole, append(slices.Clone(legacy), "--installation-id", manageipc.NewID())},
		{absent, clientRole, []string{exe, "service-run", "--state-dir", opts.stateDir}},
		{absent, clientRole, []string{exe, "service-manager", "--installation-id", manageipc.NewID()}},
	} {
		probe := ModeProbe{Role: tc.role, Anchor: tc.anchor}
		status := winservice.ServiceStatusInfo{Installed: true, State: "running", BinaryPath: windows.ComposeCommandLine(tc.argv)}
		probeManagedService(&probe, status, exe, installationLocator{})
		if probe.Service != present || DetectManagedMode(probe) == Standalone {
			t.Fatalf("ambiguous or managed service fell through: %+v", tc)
		}
	}
}
