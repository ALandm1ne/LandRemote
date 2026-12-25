//go:build windows

package winupdate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"landremote/internal/winservice"
)

const serviceName = "LandRemoteService"

// The snapshot includes the pre-Setup SCM state. Never send BinaryPath over
// IPC: it may contain signaling options or the enrollment token file path.
type serviceSnapshot = winservice.ServiceStatusInfo

func snapshotService() (serviceSnapshot, error) {
	return winservice.QueryServiceStatus(serviceName)
}

func startService(ctx context.Context) error {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer windows.CloseServiceHandle(scm)
	name, _ := windows.UTF16PtrFromString(serviceName)
	service, err := windows.OpenService(scm, name, windows.SERVICE_START)
	if err != nil {
		return err
	}
	// StartService can block behind another service's control handler for
	// longer than the recovery budget. The goroutine owns the service handle.
	done := make(chan error, 1)
	go func() {
		defer windows.CloseServiceHandle(service)
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- windows.StartService(service, 0, nil)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The installed worker can use a different directory from a standalone Qt
// instance. service-install stores an absolute path in the SCM command line.
func workerStateDir(command, fallback string) string {
	args, err := windows.DecomposeCommandLine(command)
	if err != nil || len(args) < 3 || args[1] != "service-run" {
		return fallback
	}
	for i := 2; i < len(args); i++ {
		key, dir, inline := strings.Cut(args[i], "=")
		if key != "--state-dir" && key != "-state-dir" {
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			dir = args[i]
		}
		if filepath.IsAbs(dir) {
			return dir
		}
	}
	return fallback
}

type serviceRecovery struct {
	query func() (serviceSnapshot, error)
	start func(context.Context) error
	probe func(context.Context, string) error
}

func recoverService(ctx context.Context, before serviceSnapshot, req TransactionRequest, probe func(context.Context, string) error) error {
	return (serviceRecovery{query: snapshotService, start: startService, probe: probe}).run(ctx, before, req.StateDir)
}

func (r serviceRecovery) run(ctx context.Context, before serviceSnapshot, stateDir string) error {
	required := before.Installed
	started := false
	var last serviceSnapshot
	for ctx.Err() == nil {
		current, err := r.query()
		if err != nil {
			return fmt.Errorf("query %s after Setup: %w", serviceName, err)
		}
		if !current.Installed {
			if required {
				return fmt.Errorf("%s missing after Setup: %w", serviceName, windows.ERROR_SERVICE_DOES_NOT_EXIST)
			}
			return nil
		}
		required, last = true, current
		switch current.State {
		case "stopped":
			if !started {
				if err := r.start(ctx); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
					return fmt.Errorf("start %s after Setup: %w", serviceName, err)
				}
				started = true
			}
		case "running":
			if r.probe(ctx, workerStateDir(current.BinaryPath, stateDir)) == nil {
				return nil
			}
		}
		// Recheck SCM even after a failed probe. Only a stopped service may
		// need starting. A slow worker is never grounds to restart a service.
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	if last.State == "running" {
		return fmt.Errorf("%s running, worker readiness unconfirmed: %w", serviceName, ctx.Err())
	}
	return fmt.Errorf("%s did not reach running state: %w", serviceName, ctx.Err())
}

// Called only in user-watch. The SYSTEM workbench authenticates the console
// user, who may differ from the administrator that granted UAC. The CLI
// requests a local snapshot and never waits for a signaling connection.
func waitWorker(ctx context.Context, installDir, stateDir string) error {
	if !filepath.IsAbs(installDir) || !filepath.IsAbs(stateDir) {
		return errors.New("worker readiness requires absolute paths")
	}
	// Five-second attempts also work with the old binary after a rollback.
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(installDir, "landremote.exe"),
		"service-wait-ready", "--state-dir", stateDir, "--timeout", "5s")
	cmd.Dir = installDir
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}
