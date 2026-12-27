package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// Pin the physical directory and the lock file without FILE_SHARE_DELETE.
// Reject redirected ancestors as well as a junction at the last component.
func openUpdateHandle(path string, directory bool) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, errUpdateConfig
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	access, mode := uint32(windows.GENERIC_READ|windows.GENERIC_WRITE), uint32(windows.OPEN_ALWAYS)
	if directory {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
		access, mode = windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, mode, flags, 0)
	if err != nil {
		return 0, errUpdateConfig
	}
	var info windows.ByHandleFileInformation
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) || !strings.EqualFold(comparisonPath(windows.UTF16ToString(buf[:n])), comparisonPath(path)) ||
		windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory || !directory && info.NumberOfLinks != 1 {
		windows.CloseHandle(h)
		return 0, errUpdateConfig
	}
	return h, nil
}

func validUpdateDomain(file string) bool {
	real, err := canonicalStorePath(file)
	return err == nil && strings.EqualFold(comparisonPath(real), comparisonPath(file))
}

func tryUpdateLock(file string, offset uint32, exclusive bool) (func(), error) {
	dir := filepath.Dir(file)
	if !validUpdateDomain(file) || prepareUpdateDir(dir) != nil {
		return nil, errUpdateConfig
	}
	parent, err := openUpdateHandle(dir, true)
	if err != nil {
		return nil, err
	}
	h, err := openUpdateHandle(filepath.Join(dir, "update-control.lock"), false)
	if err != nil {
		windows.CloseHandle(parent)
		return nil, err
	}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ov := windows.Overlapped{Offset: offset}
	if err = windows.LockFileEx(h, flags, 0, 1, 0, &ov); err != nil {
		windows.CloseHandle(h)
		windows.CloseHandle(parent)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errControlBusy
		}
		return nil, errUpdateConfig
	}
	return sync.OnceFunc(func() {
		windows.UnlockFileEx(h, 0, 1, 0, &ov)
		windows.CloseHandle(h)
		windows.CloseHandle(parent)
	}), nil
}

func replaceUpdateFile(from, to string) error { return publishPolicy(from, to) }

func regularUpdateFile(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	a, err := windows.GetFileAttributes(p)
	return errors.Is(err, os.ErrNotExist) || err == nil && a&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0
}
