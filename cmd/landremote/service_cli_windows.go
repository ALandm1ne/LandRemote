//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"landremote/internal/winservice"
)

func init() {
	// main.go starts all Windows roles through the same legacy CLI. Resolve
	// the process role before installing even the desktop service adapters.
	// SCM callbacks from native threads need package initialization to have
	// finished. Capture the validated invocation and use main's service entry
	// for dispatch. No managed argument reaches the legacy CLI parser.
	args := os.Args[1:]
	probe, locator := processProbe(args)
	err := selectStartup(probe, func() error { return nil }, func(mode ManagedMode) error {
		managedServiceEntry = func(ctx context.Context, out io.Writer) error {
			if err := dispatchManagedStartup(ctx, mode, probe.Role, locator, args, out); err != nil {
				return errors.New(managedStartupFailure(err))
			}
			return nil
		}
		os.Args = []string{os.Args[0], "service-run"}
		return nil
	})
	if err != nil {
		// Never print protected paths, values or wrapped syscall details.
		fmt.Fprintln(os.Stderr, managedStartupFailure(err))
		os.Exit(1)
	}
	if managedServiceEntry != nil {
		return
	}
	desktopWorker = func(dir string) workbenchDialer {
		info, err := winservice.QueryServiceStatus(defaultServiceName)
		if err == nil && matchingWorker(info, dir) {
			return workbenchDial(dir, systemServer)
		}
		return nil
	}
	desktopServiceStatus = func() (bool, bool) {
		s, err := winservice.QueryServiceStatus(defaultServiceName)
		return err == nil && s.Installed, err == nil && s.Installed && s.State == "running"
	}
	launchInstaller = func(path string) error { return launchInstallerWith(path, windows.ShellExecute) }
	queryResidentActive = queryResidentStatus
}

func launchInstallerWith(path string, execute func(windows.Handle, *uint16, *uint16, *uint16, *uint16, int32) error) error {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("open")
	args, _ := windows.UTF16PtrFromString("/SILENT /CLOSEAPPLICATIONS /NORESTARTAPPLICATIONS /NORESTART /RELAUNCH /MERGETASKS=!desktopicon")
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(path))
	err = execute(0, verb, file, args, dir, windows.SW_SHOWNORMAL)
	if errors.Is(err, windows.ERROR_CANCELLED) {
		return errInstallCancelled
	}
	return err
}

// Ask for the cached read-only snapshot without refreshing signaling. Older
// residents expose peer readiness only. Waiting peers do not imply local control.
func queryResidentStatus(ctx context.Context, dir string) sessionActivity {
	return residentActivityWith(ctx, dir, winio.DialPipeContext)
}

func residentActivityWith(ctx context.Context, dir string, dial func(context.Context, string) (net.Conn, error)) sessionActivity {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c, err := dial(ctx, statusPipe(dir))
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// The managed worker only grants its own (SYSTEM) SID access.
		user, tokenErr := windows.GetCurrentProcessToken().GetTokenUser()
		if tokenErr == nil && !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
			return sessionPipeDenied
		}
	}
	if err != nil {
		return sessionUnknown
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil || json.NewEncoder(c).Encode(statusQuery{Version: statusJSONVersion, Redact: true}) != nil {
		return sessionUnknown
	}
	var s struct {
		Version        int
		Busy           *bool
		ActiveSessions *int
	}
	data, err := readUpdateData(c, 1<<20)
	if err != nil || json.Unmarshal(data, &s) != nil || s.Version != statusJSONVersion {
		return sessionUnknown
	}
	if s.Busy != nil && *s.Busy || s.ActiveSessions != nil && *s.ActiveSessions > 0 {
		return sessionActive
	}
	if s.Busy == nil || s.ActiveSessions == nil || *s.ActiveSessions < 0 {
		return sessionUnknown
	}
	return sessionIdle
}

type serviceSASController interface {
	Reconcile() error
	Send() error
}

type serviceSASIPC interface {
	Name() string
	Close() error
}

func newServiceSASController(journalPath string, allowTemp bool, audit func(string)) *winservice.SASController {
	return &winservice.SASController{
		Backend:              winservice.NewWindowsSASBackend(audit),
		Journal:              &winservice.FilePolicyJournal{Path: journalPath},
		AllowTemporaryPolicy: allowTemp,
	}
}

type serviceRunDeps struct {
	isWindowsService  func() (bool, error)
	newSASController  func(journalPath string, allowTemp bool, audit func(string)) serviceSASController
	startSASIPC       func(context.Context, func() error) (serviceSASIPC, error)
	newWorkerRunner   func(o serviceRunOptions) winservice.WorkerRunner
	runWindowsService func(name string, s winservice.Service) error
}

func defaultServiceRunDeps() serviceRunDeps {
	return serviceRunDeps{
		isWindowsService: winservice.IsWindowsService,
		newSASController: func(journalPath string, allowTemp bool, audit func(string)) serviceSASController {
			return newServiceSASController(journalPath, allowTemp, audit)
		},
		startSASIPC: func(ctx context.Context, send func() error) (serviceSASIPC, error) {
			return winservice.StartSASIPCServer(ctx, send)
		},
		newWorkerRunner: func(o serviceRunOptions) winservice.WorkerRunner {
			return winservice.NewWinlogonWorkerRunner(o.worker, o.workerArgs(), filepath.Dir(o.worker))
		},
		runWindowsService: winservice.RunWindowsService,
	}
}

func runServiceCommand(ctx context.Context, o serviceRunOptions, out io.Writer) error {
	return runServiceWithDeps(ctx, o, out, defaultServiceRunDeps())
}

func serviceSASAuditDetail(event string) string {
	switch event {
	case "SAS policy restored", "setting temporary SAS policy", "requesting service SAS":
		return event
	}
	if strings.HasPrefix(event, "SAS policy restoration failed:") {
		return "SAS policy restoration failed"
	}
	return "event recorded"
}

func serviceWorkerErrorDetail(err error) string {
	// Launcher errors can wrap paths and other machine-local data. Retain
	// the operation and numeric Win32 status when present.
	detail, message := "worker launch failed", err.Error()
	for _, phase := range [...]string{"find winlogon.exe", "open winlogon.exe process", "open winlogon.exe token",
		"duplicate primary token", "set token session", "generate stop event name", "create worker stop event",
		"create worker process"} {
		if strings.HasPrefix(message, phase+" ") || strings.HasPrefix(message, phase+":") {
			detail = phase
			break
		}
	}
	var code windows.Errno
	if errors.As(err, &code) {
		detail += fmt.Sprintf(" (Win32 %d)", uint32(code))
	}
	return detail
}

func runServiceWithDeps(ctx context.Context, o serviceRunOptions, out io.Writer, deps serviceRunDeps) (err error) {
	isSvc, err := deps.isWindowsService()
	if err != nil {
		return fmt.Errorf("detect Windows service context: %w", err)
	}
	if !isSvc {
		return errors.New("service-run must be started by the Windows Service Control Manager")
	}
	diagOut, closeDiag := openHostDiagLog(o.hostLog)
	defer closeDiag()
	logLine := func(msg string) {
		if out != nil {
			fmt.Fprintln(out, msg)
		}
		if diagOut != nil {
			fmt.Fprintln(diagOut, msg)
		}
	}
	ctl := deps.newSASController(o.sasJournal, o.allowTempSAS, func(ev string) {
		logLine("service sas audit: " + serviceSASAuditDetail(ev))
	})
	if err := ctl.Reconcile(); err != nil {
		return fmt.Errorf("reconcile SAS recovery journal: %w", err)
	}
	defer func() {
		if reconcileErr := ctl.Reconcile(); reconcileErr != nil {
			err = errors.Join(err, fmt.Errorf("reconcile SAS recovery journal on exit: %w", reconcileErr))
		}
	}()
	pipe, err := deps.startSASIPC(ctx, func() error {
		err := ctl.Send()
		if err != nil {
			logLine("service sas error: request failed")
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("start SAS IPC: %w", err)
	}
	defer func() {
		if closeErr := pipe.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close SAS IPC: %w", closeErr))
		}
	}()
	o.sasPipe = pipe.Name()
	runner := deps.newWorkerRunner(o)
	svcHandler := winservice.Service{
		Supervisor: winservice.Supervisor{
			Runner: runner,
			Policy: winservice.DefaultRestartPolicy(),
			// Only the pre-B2 service owns this SAS journal. Its next worker
			// performs display recovery before admitting a session.
			VerifyRecovery: func(ctx context.Context, out winservice.WorkerExitOutcome) error {
				if !out.Confirmed() || out.State != winservice.ForcedExited ||
					(out.FailureCode != "worker-exit-nonzero" && out.FailureCode != "worker-terminated") {
					return errors.New("worker cleanup cannot be verified")
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				return ctl.Reconcile()
			},
			Report: func(err error) {
				if err != nil {
					logLine("service worker error: " + serviceWorkerErrorDetail(err))
				}
			},
		},
	}
	return deps.runWindowsService(o.serviceName, svcHandler)
}

func serviceInstallCommand(args []string) error {
	return serviceInstallWith(args, winservice.InstallService)
}

func serviceInstallWith(args []string, install func(winservice.ServiceSpec, bool) error) error {
	o, preserve, err := parseWindowsInstallOptions(args)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return err
	}
	return install(winservice.ServiceSpec{
		Name: o.serviceName, DisplayName: "LandRemote Service",
		Description: "Runs the LandRemote console-session host worker.",
		ExePath:     exe, Args: o.serviceArgs(), StartAutomatic: o.automatic,
		PreserveStartType: preserve,
	}, o.start)
}

func parseWindowsInstallOptions(args []string) (serviceInstallOptions, bool, error) {
	for _, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		if key != "--preserve-start-type" && key != "-preserve-start-type" {
			continue
		}
		// Upgrade mode is mutually exclusive with --start-type. Parse the
		// original argument vector so flag-like option values stay intact.
		var o serviceInstallOptions
		f := flag.NewFlagSet("service-install", flag.ContinueOnError)
		o.bindFlags(f)
		preserve := f.Bool("preserve-start-type", false, "preserve the existing service startup policy")
		f.BoolVar(&o.start, "start", false, "start the service after installation")
		if err := parseServiceManagementFlags(f, args, &o.serviceName); err != nil {
			return o, false, err
		}
		var err error
		o.serviceRunOptions, err = resolveServiceRunOptions(o.serviceRunOptions)
		return o, *preserve, err
	}
	o, err := parseServiceInstallOptions(args)
	return o, false, err
}

func serviceStartCommand(args []string) error {
	return serviceControlWith("service-start", args, winservice.StartService)
}

func serviceStopCommand(args []string) error {
	return serviceControlWith("service-stop", args, winservice.StopService)
}

func serviceControlWith(command string, args []string, control func(string, time.Duration) error) error {
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	name := f.String("service-name", defaultServiceName, "Windows SCM service name")
	if err := parseServiceManagementFlags(f, args, name); err != nil {
		return err
	}
	return control(*name, 15*time.Second)
}

func serviceUninstallCommand(args []string, out io.Writer) error {
	return serviceUninstallWith(args, winservice.UninstallService, func(path string) error {
		ctl := newServiceSASController(path, false, func(ev string) {
			if out != nil {
				fmt.Fprintln(out, "service sas audit: "+ev)
			}
		})
		return ctl.Reconcile()
	})
}

func serviceUninstallWith(args []string, uninstall func(string, time.Duration) error, reconcile func(string) error) error {
	f := flag.NewFlagSet("service-uninstall", flag.ContinueOnError)
	name := f.String("service-name", defaultServiceName, "Windows SCM service name")
	dir := f.String("state-dir", "", "device state directory")
	journal := f.String("sas-journal", "", "SAS temporary-policy recovery journal path")
	if err := parseServiceManagementFlags(f, args, name); err != nil {
		return err
	}
	path, err := resolveSASJournal(*dir, *journal)
	if err != nil {
		return err
	}
	uninstallErr := uninstall(*name, 15*time.Second)
	// An earlier uninstall may have deleted the service before recovery failed.
	// For any other SCM error, the service might still own the journal.
	if uninstallErr != nil && !errors.Is(uninstallErr, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return uninstallErr
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return uninstallErr
	} else if err != nil {
		return errors.Join(uninstallErr, fmt.Errorf("inspect SAS recovery journal: %w", err))
	}
	if err := reconcile(path); err != nil {
		return errors.Join(uninstallErr, fmt.Errorf("reconcile SAS recovery journal: %w", err))
	}
	return uninstallErr
}

func serviceStatusCommand(args []string, out io.Writer) error {
	return serviceStatusWith(args, out, winservice.QueryServiceStatus)
}

func serviceStatusWith(args []string, out io.Writer, query func(string) (winservice.ServiceStatusInfo, error)) error {
	f := flag.NewFlagSet("service-status", flag.ContinueOnError)
	name := f.String("service-name", defaultServiceName, "Windows SCM service name")
	if err := parseServiceManagementFlags(f, args, name); err != nil {
		return err
	}
	status, err := query(*name)
	if err != nil {
		return err
	}
	if !status.Installed {
		_, err = fmt.Fprintf(out, "%s is not installed\n", *name)
	} else {
		_, err = fmt.Fprintf(out, "%s is installed (%s, start type %s)\nBinary path: %s\n",
			*name, status.State, status.StartType, status.BinaryPath)
	}
	return err
}

func matchingWorker(s winservice.ServiceStatusInfo, dir string) bool {
	return s.Installed && (s.State == "running" || s.State == "start-pending") && serviceUsesStateDir(s.BinaryPath, dir)
}

// Parse SCM configuration without resolving defaults or opening user state.
func installedServiceOptions(argv []string) (serviceRunOptions, bool) {
	var opts serviceRunOptions
	if len(argv) < 3 || argv[1] != "service-run" {
		return opts, false
	}
	flags := flag.NewFlagSet("service-run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	opts.bindFlags(flags)
	ok := flags.Parse(argv[2:]) == nil && flags.NArg() == 0 && filepath.IsAbs(opts.stateDir)
	return opts, ok
}

func serviceUsesStateDir(binaryPath, dir string) bool {
	argv, err := windows.DecomposeCommandLine(binaryPath)
	opts, ok := installedServiceOptions(argv)
	if err != nil || !ok {
		return false
	}
	a, err := canonicalWorkbenchDir(opts.stateDir)
	if err != nil {
		return false
	}
	b, err := canonicalWorkbenchDir(dir)
	return err == nil && strings.EqualFold(a, b)
}

// SCM Running and a held mutex can both precede authenticated IPC.
func serviceWaitReadyCommand(parent context.Context, args []string) error {
	f := flag.NewFlagSet("service-wait-ready", flag.ContinueOnError)
	dir := f.String("state-dir", "", "managed state directory")
	timeout := f.Duration("timeout", 5*time.Second, "worker readiness deadline")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || !filepath.IsAbs(*dir) || *timeout <= 0 || *timeout > 30*time.Second {
		return errors.New("expected an absolute state directory and a timeout up to 30s")
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	return waitWorker(ctx, workbenchDial(*dir, systemServer))
}

func waitWorker(ctx context.Context, dial workbenchDialer) error {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		if s, code := workerSnapshot(ctx, dial, workbenchRequest{Op: "snapshot"}); s != nil && code == "ok" {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return ctx.Err()
}
