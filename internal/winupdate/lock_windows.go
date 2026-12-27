package winupdate

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	activeByte    = 0
	admissionByte = 1
)

type maintenanceLock struct {
	pins stagePins
	file windows.Handle
	held [2]bool
}

// Keep the directory chain pinned as well as denying FILE_SHARE_DELETE on
// the lease file. Neither a rename nor a junction may split the lock domain.
func openMaintenance(dir string) (*maintenanceLock, error) {
	pins, err := stagePinDirectory(dir)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(filepath.Join(dir, "session-activity.lock"))
	if err != nil {
		pins.close()
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		pins.close()
		return nil, err
	}
	lock := &maintenanceLock{pins: pins, file: h}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.NumberOfLinks != 1 {
		lock.close()
		return nil, errors.Join(err, errors.New("unsafe session lock file"))
	}
	return lock, nil
}

func (l *maintenanceLock) tryLock(offset, flags uint32) error {
	ov := windows.Overlapped{Offset: offset}
	err := windows.LockFileEx(l.file, flags|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov)
	if err == nil {
		l.held[offset] = true
	}
	return err
}

// LockMaintenanceRecovery proves that neither the helper nor Setup owns
// the gate. Keep both shared locks through the resident's state transition.
// Existing sessions can still hold shared byte 0 while finishing cleanup.
func LockMaintenanceRecovery(dir string) (func(), error) {
	l, err := openMaintenance(statePath(dir))
	if err != nil {
		return nil, err
	}
	for _, offset := range [...]uint32{admissionByte, activeByte} {
		if err := l.tryLock(offset, 0); err != nil {
			l.close()
			return nil, err
		}
	}
	return sync.OnceFunc(func() { l.close() }), nil
}

func (l *maintenanceLock) acquire(offset uint32, deadline time.Time) error {
	for {
		err := l.tryLock(offset, windows.LOCKFILE_EXCLUSIVE_LOCK)
		if err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) || !time.Now().Before(deadline) {
			return fmt.Errorf("session lock byte %d unavailable: %w", offset, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *maintenanceLock) release(offset uint32) error {
	if !l.held[offset] {
		return nil
	}
	if err := windows.UnlockFileEx(l.file, 0, 1, 0, &windows.Overlapped{Offset: offset}); err != nil {
		return err
	}
	l.held[offset] = false
	return nil
}

func (l *maintenanceLock) close() error {
	if l.file == 0 {
		return nil
	}
	err := errors.Join(l.release(activeByte), l.release(admissionByte), windows.CloseHandle(l.file))
	l.file = 0
	l.pins.close()
	return err
}

type maintenanceLocks []*maintenanceLock

// Resolve long names before sorting. In particular a short 8.3 alias must
// never cause the same byte to be acquired twice with two file handles.
func physicalDir(dir string) (string, error) {
	pins, err := stagePinDirectory(statePath(dir))
	if err != nil {
		return "", err
	}
	defer pins.close()
	var buf [32768]uint16
	n, err := windows.GetFinalPathNameByHandle(pins.last(), &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", errors.New("cannot confirm maintenance directory")
	}
	return statePath(windows.UTF16ToString(buf[:n])), nil
}

// MaintenanceDirs projects only the physical lock domains, never the SCM
// command line. The elevated process repeats the check under the lock.
func MaintenanceDirs(desktop string) ([]string, error) {
	service, err := snapshotService()
	if err != nil {
		return nil, err
	}
	return maintenanceDirs(desktop, service)
}

func maintenanceDirs(desktop string, service serviceSnapshot) ([]string, error) {
	dir, err := physicalDir(desktop)
	if err != nil {
		return nil, err
	}
	dirs := []string{dir}
	if service.Installed {
		other, err := physicalDir(workerStateDir(service.BinaryPath, ""))
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(dir, other) {
			dirs = append(dirs, other)
			slices.SortFunc(dirs, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
		}
	}
	return dirs, nil
}

// A controller using a custom state directory can coexist with a service
// using a different one. Protect both before telling the bridge to drain.
func reserveMaintenance(dir string, service serviceSnapshot, expected ...string) (maintenanceLocks, error) {
	dirs, err := maintenanceDirs(dir, service)
	if err != nil {
		return nil, err
	}
	if len(expected) > 0 && !slices.EqualFunc(dirs, expected, func(a, b string) bool {
		return strings.EqualFold(a, statePath(b))
	}) {
		return nil, errors.New("maintenance domains changed")
	}
	var locks maintenanceLocks
	for _, path := range dirs {
		l, err := openMaintenance(path)
		if err == nil {
			locks = append(locks, l)
			err = l.acquire(admissionByte, time.Now().Add(time.Second))
		}
		if err != nil {
			locks.close()
			return nil, err
		}
	}
	return locks, nil
}

func (locks maintenanceLocks) close() error {
	var err error
	for i := len(locks) - 1; i >= 0; i-- {
		err = errors.Join(err, locks[i].close())
	}
	return err
}
