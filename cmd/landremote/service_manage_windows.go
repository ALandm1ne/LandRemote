//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/winservice"
)

type serviceShellExecuteInfo struct {
	Size, Mask                        uint32
	Window                            windows.Handle
	Verb, File, Parameters, Directory *uint16
	Show                              int32
	Instance                          windows.Handle
	IDList                            uintptr
	Class                             *uint16
	ClassKey                          windows.Handle
	HotKey                            uint32
	Icon, Process                     windows.Handle
}

var serviceShellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

func serviceActionArgs(action, dir string) []string {
	switch action {
	case "install":
		return []string{"service-install", "--state-dir", dir, "--allow-temp-sas", "--start-type", "auto", "--start"}
	case "start":
		return []string{"service-start"}
	case "restart":
		return []string{"service-restart"}
	case "stop":
		return []string{"service-stop"}
	case "uninstall":
		return []string{"service-uninstall", "--state-dir", dir}
	}
	return nil
}

func repairWorkerFirewall(ctx context.Context) desktopReply {
	return localFirewall.actionWith(ctx, true, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return withFirewallStore(func(store firewallStore) error {
			return setupFirewallWithStore(store, filepath.Dir(exe))
		})
	})
}

func elevateServiceAction(ctx context.Context, action, dir string) error {
	args := serviceActionArgs(action, dir)
	if args == nil {
		return errors.New("unknown service action")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A display snapshot can report "not installed" on an SCM error. Also
	// ensure the session guard covers the service's actual state directory.
	s, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil || !serviceActionAllowed(action, s.Installed, s.State == "running") ||
		s.Installed && !serviceUsesStateDir(s.BinaryPath, dir) {
		return errors.New("cannot confirm service ownership")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	const noCloseProcess, noAsync, noUI = 0x40, 0x100, 0x400
	si := serviceShellExecuteInfo{Mask: noCloseProcess | noAsync | noUI, Show: windows.SW_HIDE}
	si.Size = uint32(unsafe.Sizeof(si))
	si.Verb, _ = windows.UTF16PtrFromString("runas")
	si.File, _ = windows.UTF16PtrFromString(exe)
	si.Directory, _ = windows.UTF16PtrFromString(filepath.Dir(exe))
	si.Parameters, err = windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(1) {
		return err
	}
	defer windows.CoUninitialize()
	ok, _, err := serviceShellExecuteEx.Call(uintptr(unsafe.Pointer(&si)))
	if ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return errServiceCancelled
		}
		return err
	}
	if si.Process == 0 {
		return errors.New("missing elevated service process handle")
	}
	defer windows.CloseHandle(si.Process)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		state, err := windows.WaitForSingleObject(si.Process, 100)
		if err != nil {
			return err
		}
		if state == windows.WAIT_OBJECT_0 {
			var code uint32
			if err := windows.GetExitCodeProcess(si.Process, &code); err != nil {
				return err
			}
			if code != 0 {
				return errors.New("elevated service command failed")
			}
			return nil
		}
	}
	return ctx.Err()
}
