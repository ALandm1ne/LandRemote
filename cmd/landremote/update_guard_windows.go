package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

var errUpdateMaintenanceActive = errors.New("正在安装更新，暂时无法建立远程会话")

const (
	sessionLifetimeByte  = 0 // shared by sessions, exclusive for installer handoff
	sessionAdmissionByte = 1 // shared during admission, exclusive during maintenance
)

// Denying FILE_SHARE_DELETE prevents replacing the file under a live lease.
func lockSessionActivity(dir string, offset uint32, exclusive bool) (func(), error) {
	if dir == "" {
		return nil, windows.ERROR_PATH_NOT_FOUND
	}
	name, err := windows.UTF16PtrFromString(filepath.Join(dir, "session-activity.lock"))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ov := windows.Overlapped{Offset: offset}
	if err = windows.LockFileEx(h, flags, 0, 1, 0, &ov); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return sync.OnceFunc(func() {
		windows.UnlockFileEx(h, 0, 1, 0, &ov)
		windows.CloseHandle(h)
	}), nil
}

func acquireSessionAdmission(dir string) (func(), error) {
	release, err := lockSessionActivity(dir, sessionAdmissionByte, false)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, errUpdateMaintenanceActive
	}
	return release, err
}

func acquireMaintenanceAdmissionLock(dir string) (func(), error) {
	return lockSessionActivity(dir, sessionAdmissionByte, true)
}

// This is only a snapshot. Admission itself must hold the shared lock.
func isMaintenanceAdmissionActive(dir string) bool {
	release, err := acquireSessionAdmission(dir)
	if err != nil {
		return true // An unreadable lock is not evidence of an idle updater.
	}
	release()
	return false
}

func acquireSessionLease(dir string) (func(), error) {
	releaseAdmission, err := acquireSessionAdmission(dir)
	if err != nil {
		return nil, err
	}
	// Maintenance cannot start until this session is visible on byte 0.
	defer releaseAdmission()
	release, err := lockSessionActivity(dir, sessionLifetimeByte, false)
	if err != nil {
		return nil, err
	}
	localSessions.Add(1)
	return sync.OnceFunc(func() {
		release()
		localSessions.Add(-1)
	}), nil
}

func acquireExclusiveSessionGuard(dir string) (func(), error) {
	return lockSessionActivity(dir, sessionLifetimeByte, true)
}

func guardUpdate(dir string) (func(), sessionActivity) {
	release, err := acquireExclusiveSessionGuard(dir)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, sessionActive
	}
	if err != nil {
		return nil, sessionUnknown
	}
	return release, sessionIdle
}

// Deny writes and replacement from the second hash through ShellExecute.
func openUpdateInstaller(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}
