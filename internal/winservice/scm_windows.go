//go:build windows

package winservice

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

type ServiceSpec struct {
	Name, DisplayName, Description string
	ExePath                        string
	Args                           []string
	StartAutomatic                 bool
	PreserveStartType              bool
}

type ServiceStatusInfo struct {
	Installed                    bool
	DelayedAutoStart             bool
	State, BinaryPath, StartType string
}

type scmService interface {
	Start(...string) error
	Control(svc.Cmd) (svc.Status, error)
	Query() (svc.Status, error)
	Config() (mgr.Config, error)
	UpdateConfig(mgr.Config) error
	Delete() error
	Close() error
}

type scmOps interface {
	create(string, string, mgr.Config, ...string) (scmService, error)
	open(string, uint32) (scmService, error)
	close() error
}

type connectSCM func(access uint32) (scmOps, error)

type windowsSCM struct{ manager *mgr.Mgr }

func openWindowsSCM(access uint32) (scmOps, error) {
	h, err := windows.OpenSCManager(nil, nil, access)
	if err != nil {
		return nil, fmt.Errorf("open Service Control Manager: %w", err)
	}
	return windowsSCM{&mgr.Mgr{Handle: h}}, nil
}

func (m windowsSCM) create(name, exe string, cfg mgr.Config, args ...string) (scmService, error) {
	return m.manager.CreateService(name, exe, cfg, args...)
}

func (m windowsSCM) open(name string, access uint32) (scmService, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.OpenService(m.manager.Handle, n, access)
	if err != nil {
		return nil, err
	}
	return &mgr.Service{Name: name, Handle: h}, nil
}

func (m windowsSCM) close() error { return m.manager.Disconnect() }

func InstallService(spec ServiceSpec, startNow bool) error {
	return installService(openWindowsSCM, spec, startNow)
}

func installService(connect connectSCM, spec ServiceSpec, startNow bool) error {
	if strings.TrimSpace(spec.Name) == "" || !filepath.IsAbs(spec.ExePath) {
		return errors.New("installation requires a service name and an absolute executable path")
	}
	access := uint32(windows.SC_MANAGER_CONNECT)
	if !spec.PreserveStartType {
		access |= windows.SC_MANAGER_CREATE_SERVICE
	}
	scm, err := connect(access)
	if err != nil {
		return err
	}
	defer scm.close()
	cfg := mgr.Config{
		DisplayName: spec.DisplayName, Description: spec.Description,
		StartType: mgr.StartManual, ErrorControl: mgr.ErrorNormal,
	}
	if spec.StartAutomatic {
		cfg.StartType = mgr.StartAutomatic
	}
	// The default service account for an empty ServiceStartName is LocalSystem.
	// A missing service in a preserve operation means the SCM snapshot
	// changed during the upgrade. Never recreate it with a guessed policy.
	var service scmService
	if !spec.PreserveStartType {
		service, err = scm.create(spec.Name, spec.ExePath, cfg, spec.Args...)
	}
	if spec.PreserveStartType || errors.Is(err, windows.ERROR_SERVICE_EXISTS) {
		access := uint32(windows.SERVICE_QUERY_CONFIG | windows.SERVICE_CHANGE_CONFIG)
		if startNow {
			access |= windows.SERVICE_START | windows.SERVICE_QUERY_STATUS
		}
		service, err = scm.open(spec.Name, access)
		if err != nil {
			return fmt.Errorf("open service %q for upgrade: %w", spec.Name, err)
		}
		defer service.Close()
		current, err := service.Config()
		if err != nil {
			return fmt.Errorf("read service %q configuration: %w", spec.Name, err)
		}
		current.BinaryPathName = windows.ComposeCommandLine(append([]string{spec.ExePath}, spec.Args...))
		current.DisplayName, current.Description = cfg.DisplayName, cfg.Description
		if !spec.PreserveStartType {
			current.StartType, current.DelayedAutoStart = cfg.StartType, false
		}
		current.ServiceStartName = "" // nil in ChangeServiceConfig keeps the existing account
		if err := service.UpdateConfig(current); err != nil {
			return fmt.Errorf("upgrade service %q: %w", spec.Name, err)
		}
	} else if err != nil {
		return fmt.Errorf("install service %q: %w", spec.Name, err)
	} else {
		defer service.Close()
	}
	if !startNow {
		return nil
	}
	if err := service.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return fmt.Errorf("service %q installed but could not start: %w", spec.Name, err)
	}
	if err := waitForRunning(service, 5*time.Second); err != nil {
		return fmt.Errorf("service %q installed but startup could not be confirmed: %w", spec.Name, err)
	}
	return nil
}

func withService(connect connectSCM, name string, access uint32, action func(scmService) error) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("service name must not be empty")
	}
	scm, err := connect(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer scm.close()
	service, err := scm.open(name, access)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return fmt.Errorf("service %q is not installed: %w", name, err)
	}
	if err != nil {
		return fmt.Errorf("open service %q: %w", name, err)
	}
	defer service.Close()
	return action(service)
}

func StartService(name string, timeout time.Duration) error {
	return startService(openWindowsSCM, name, timeout)
}

func startService(connect connectSCM, name string, timeout time.Duration) error {
	const access = windows.SERVICE_QUERY_STATUS | windows.SERVICE_QUERY_CONFIG | windows.SERVICE_START
	return withService(connect, name, access, func(service scmService) error {
		cfg, err := service.Config()
		if err != nil {
			return fmt.Errorf("read service %q configuration: %w", name, err)
		}
		if cfg.StartType == mgr.StartDisabled {
			return fmt.Errorf("service %q is disabled: %w", name, windows.ERROR_SERVICE_DISABLED)
		}
		status, err := service.Query()
		if err != nil {
			return fmt.Errorf("query service %q status: %w", name, err)
		}
		if status.State == svc.Running {
			return nil
		}
		if status.State != svc.StartPending {
			if err := service.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
				return fmt.Errorf("start service %q: %w", name, err)
			}
		}
		return waitForRunning(service, timeout)
	})
}

func waitForRunning(service scmService, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		status, err := service.Query()
		if err != nil {
			return err
		}
		switch status.State {
		case svc.Running:
			return nil
		case svc.Stopped:
			return fmt.Errorf("service stopped during startup (Windows exit code %d, service exit code %d)", status.Win32ExitCode, status.ServiceSpecificExitCode)
		}
		if err := pollService(deadline, status.State); err != nil {
			return err
		}
	}
}

func StopService(name string, timeout time.Duration) error {
	return stopServiceByName(openWindowsSCM, name, timeout)
}

func stopServiceByName(connect connectSCM, name string, timeout time.Duration) error {
	return withService(connect, name, windows.SERVICE_QUERY_STATUS|windows.SERVICE_STOP, func(service scmService) error {
		return stopService(service, timeout)
	})
}

func UninstallService(name string, stopTimeout time.Duration) error {
	return uninstallService(openWindowsSCM, name, stopTimeout)
}

func uninstallService(connect connectSCM, name string, stopTimeout time.Duration) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("service name must not be empty")
	}
	scm, err := connect(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer scm.close()
	service, err := scm.open(name, windows.SERVICE_QUERY_STATUS|windows.SERVICE_STOP|windows.DELETE)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return fmt.Errorf("service %q is not installed: %w", name, err)
	}
	if err != nil {
		return fmt.Errorf("open service %q for uninstall: %w", name, err)
	}
	defer service.Close()
	if err := stopService(service, stopTimeout); err != nil {
		return fmt.Errorf("stop service %q: %w", name, err)
	}
	if err := service.Delete(); err != nil {
		return fmt.Errorf("delete service %q: %w", name, err)
	}
	return nil
}

func stopService(service scmService, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	sentStop := false
	for {
		status, err := service.Query()
		if err != nil {
			return err
		}
		switch status.State {
		case svc.Stopped:
			return nil
		case svc.Running, svc.Paused:
			if !sentStop {
				_, err := service.Control(svc.Stop)
				if err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
					return err
				}
				sentStop = true
				continue
			}
		}
		if err := pollService(deadline, status.State); err != nil {
			return err
		}
	}
}

func pollService(deadline time.Time, state svc.State) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("timed out waiting for service (state %s)", serviceStateName(state))
	}
	time.Sleep(min(remaining, 100*time.Millisecond))
	return nil
}

func QueryServiceStatus(name string) (ServiceStatusInfo, error) {
	return queryServiceStatus(openWindowsSCM, name)
}

func queryServiceStatus(connect connectSCM, name string) (ServiceStatusInfo, error) {
	if strings.TrimSpace(name) == "" {
		return ServiceStatusInfo{}, errors.New("service name must not be empty")
	}
	scm, err := connect(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return ServiceStatusInfo{}, err
	}
	defer scm.close()
	service, err := scm.open(name, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return ServiceStatusInfo{}, nil
	}
	if err != nil {
		return ServiceStatusInfo{}, fmt.Errorf("open service %q for status: %w", name, err)
	}
	defer service.Close()
	status, err := service.Query()
	if err != nil {
		return ServiceStatusInfo{}, fmt.Errorf("query service %q status: %w", name, err)
	}
	// mgr.Service.Config queries SERVICE_CONFIG_DELAYED_AUTO_START_INFO
	// via QueryServiceConfig2 as part of the same read-only operation.
	cfg, err := service.Config()
	if err != nil {
		return ServiceStatusInfo{}, fmt.Errorf("query service %q configuration: %w", name, err)
	}
	return ServiceStatusInfo{
		Installed: true, State: serviceStateName(status.State), BinaryPath: cfg.BinaryPathName,
		StartType: serviceStartTypeName(cfg), DelayedAutoStart: cfg.DelayedAutoStart,
	}, nil
}

func serviceStateName(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "stopped"
	case svc.StartPending:
		return "start-pending"
	case svc.StopPending:
		return "stop-pending"
	case svc.Running:
		return "running"
	case svc.ContinuePending:
		return "continue-pending"
	case svc.PausePending:
		return "pause-pending"
	case svc.Paused:
		return "paused"
	default:
		return fmt.Sprintf("unknown (%d)", state)
	}
}

func serviceStartTypeName(cfg mgr.Config) string {
	switch cfg.StartType {
	case mgr.StartManual:
		return "manual"
	case mgr.StartAutomatic:
		if cfg.DelayedAutoStart {
			return "delayed-auto"
		}
		return "auto"
	case mgr.StartDisabled:
		return "disabled"
	case windows.SERVICE_BOOT_START:
		return "boot"
	case windows.SERVICE_SYSTEM_START:
		return "system"
	default:
		return fmt.Sprintf("unknown (%d)", cfg.StartType)
	}
}
