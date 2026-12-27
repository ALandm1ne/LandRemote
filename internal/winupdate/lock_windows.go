package winupdate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	activeByte    = 0
	admissionByte = 1
)

type maintenanceLock struct {
	pins stagePins
	file windows.Handle
	id   LockIdentity
	held [2]bool
}

// Keep the directory chain pinned as well as denying FILE_SHARE_DELETE on
// the lease file. Neither a rename nor a junction may split the lock domain.
func openMaintenance(dir string) (*maintenanceLock, error) {
	return pinMaintenance(dir, true)
}

// Only standalone preflight may create a missing legacy lock. In particular
// the elevated reopen never "repairs" a changed domain with OPEN_ALWAYS.
func pinMaintenance(dir string, create bool) (*maintenanceLock, error) {
	pins, err := stagePinDirectory(dir)
	if err != nil {
		return nil, err
	}
	name, err := windows.NewNTUnicodeString("session-activity.lock")
	if err != nil {
		pins.close()
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: pins.last(), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	disposition := uint32(windows.FILE_OPEN)
	if create {
		disposition = windows.FILE_OPEN_IF
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE, &attrs, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disposition,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		pins.close()
		return nil, err
	}
	lock := &maintenanceLock{pins: pins, file: h}
	lock.id, err = identifyFile(h)
	if err != nil {
		return nil, errors.Join(err, lock.close())
	}
	return lock, nil
}

func identifyFile(h windows.Handle) (LockIdentity, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		info.NumberOfLinks != 1 || info.FileIndexHigh|info.FileIndexLow == 0 {
		return LockIdentity{}, errors.Join(err, errors.New("unsafe update file identity"))
	}
	return LockIdentity{info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, nil
}

func (l *maintenanceLock) tryLock(offset, flags uint32) error {
	if id, err := identifyFile(l.file); err != nil || id != l.id {
		return errors.Join(err, errors.New("maintenance lock identity changed"))
	}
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
	return reserveBoundMaintenance(dir, service, nil, expected...)
}

func reserveBoundMaintenance(dir string, service serviceSnapshot, expectedIDs []LockIdentity, expected ...string) (maintenanceLocks, error) {
	dirs, err := maintenanceDirs(dir, service)
	if err != nil {
		return nil, err
	}
	if len(expected) > 0 && !slices.EqualFunc(dirs, expected, func(a, b string) bool {
		return strings.EqualFold(a, statePath(b))
	}) {
		return nil, errors.New("maintenance domains changed")
	}
	locks, err := pinDomains(dirs, len(expectedIDs) == 0)
	if err != nil {
		return nil, err
	}
	if len(expectedIDs) > 0 && !slices.Equal(locks.identities(), expectedIDs) {
		return nil, errors.Join(errors.New("maintenance object replaced after preflight"), locks.close())
	}
	// Bind each identity to its directory *before* imposing the global
	// lock order. Otherwise swapping two lock files preserves the ID set.
	slices.SortFunc(locks, func(a, b *maintenanceLock) int {
		return cmp.Or(cmp.Compare(a.id.Volume, b.id.Volume), cmp.Compare(a.id.Index, b.id.Index))
	})
	for _, l := range locks {
		if err := l.acquire(admissionByte, time.Now().Add(time.Second)); err != nil {
			return nil, errors.Join(err, locks.close())
		}
	}
	return locks, nil
}

func (locks maintenanceLocks) identities() []LockIdentity {
	ids := make([]LockIdentity, len(locks))
	for i, l := range locks {
		ids[i] = l.id
	}
	return ids
}

func pinDomains(dirs []string, create bool) (maintenanceLocks, error) {
	var locks maintenanceLocks
	seen := make(map[LockIdentity]bool, len(dirs))
	for _, dir := range dirs {
		l, err := pinMaintenance(statePath(dir), create)
		if err != nil {
			return nil, errors.Join(err, locks.close())
		}
		locks = append(locks, l)
		if seen[l.id] {
			return nil, errors.Join(errors.New("duplicate maintenance object"), locks.close())
		}
		seen[l.id] = true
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
