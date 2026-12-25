//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

var errUpdateMaintenanceActive = errors.New("正在安装更新，暂时无法建立远程会话")

// Non-Windows builds track only this process's sessions. guardUpdate must
// still report unknown because we cannot attest to cross-process inactivity.
type localSessionLocks struct {
	admission, lifetime sync.RWMutex
}

var localLocksByDir sync.Map

func locksForDir(dir string) *localSessionLocks {
	locks, _ := localLocksByDir.LoadOrStore(filepath.Clean(dir), &localSessionLocks{})
	return locks.(*localSessionLocks)
}

func acquireSessionAdmission(dir string) (func(), error) {
	locks := locksForDir(dir)
	if !locks.admission.TryRLock() {
		return nil, errUpdateMaintenanceActive
	}
	return sync.OnceFunc(locks.admission.RUnlock), nil
}

func acquireMaintenanceAdmissionLock(dir string) (func(), error) {
	locks := locksForDir(dir)
	if !locks.admission.TryLock() {
		return nil, errUpdateMaintenanceActive
	}
	return sync.OnceFunc(locks.admission.Unlock), nil
}

func isMaintenanceAdmissionActive(dir string) bool {
	release, err := acquireSessionAdmission(dir)
	if err != nil {
		return true
	}
	release()
	return false
}

func acquireSessionLease(dir string) (func(), error) {
	releaseAdmission, err := acquireSessionAdmission(dir)
	if err != nil {
		return nil, err
	}
	defer releaseAdmission()
	locks := locksForDir(dir)
	if !locks.lifetime.TryRLock() {
		return nil, errors.New("session guard busy")
	}
	localSessions.Add(1)
	return sync.OnceFunc(func() {
		locks.lifetime.RUnlock()
		localSessions.Add(-1)
	}), nil
}

func acquireExclusiveSessionGuard(dir string) (func(), error) {
	locks := locksForDir(dir)
	if !locks.lifetime.TryLock() {
		return nil, errors.New("session guard busy")
	}
	return sync.OnceFunc(locks.lifetime.Unlock), nil
}

func guardUpdate(string) (func(), sessionActivity) { return nil, sessionUnknown }

func openUpdateInstaller(path string) (*os.File, error) { return os.Open(path) }
