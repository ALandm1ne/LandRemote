//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	"landremote/internal/winservice"
)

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
			s.Supervisor.Report(fmt.Errorf("create worker process on host.example using secret: %w", windows.ERROR_ACCESS_DENIED))
			return runErr
		},
	})
	if want := []string{"reconcile", "pipe", "runner", "scm", "send", "close", "reconcile"}; !slices.Equal(order, want) {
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
