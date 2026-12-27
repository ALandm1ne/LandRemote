//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
	"landremote/internal/transfer"
)

// This is a Windows updater. Explicit roots support local filesystem tests on
// Unix; never persist an unprotected approval where DPAPI is unavailable.
func defaultCacheRoot() (string, error)            { return "", errUnsafeCache }
func protectApproval([]byte, bool) ([]byte, error) { return nil, errNoApproval }

func checkCacheVolume(path string) error {
	if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path || strings.ContainsAny(path, "\\:") {
		return errUnsafeCache
	}
	return nil
}

func cacheFreeSpace(path string) (uint64, error) {
	var fs unix.Statfs_t
	err := unix.Statfs(path, &fs)
	return uint64(fs.Bavail) * uint64(fs.Bsize), err
}

func cacheObjectID(f *os.File, directory bool) (cacheIdentity, error) {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || directory && st.Mode&unix.S_IFMT != unix.S_IFDIR ||
		!directory && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1) {
		return cacheIdentity{}, errUnsafeCache
	}
	return cacheIdentity{uint64(st.Dev), uint64(st.Ino)}, nil
}

func cacheOpenUnix(path string, mode int, directory, private bool) (*os.File, error) {
	f, err := os.OpenFile(path, mode|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if _, err := cacheObjectID(f, directory); err != nil || private && (unix.Fstat(int(f.Fd()), &st) != nil ||
		int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 || st.Mode&0200 == 0) {
		f.Close()
		return nil, errUnsafeCache
	}
	return f, nil
}

func cacheDirectory(path string, private bool) (*os.File, error) {
	return cacheOpenUnix(path, os.O_RDONLY|unix.O_DIRECTORY, true, private)
}

func cacheFile(path string, mode int) (*os.File, error) {
	return cacheOpenUnix(path, mode, false, true)
}

func openCacheLock(path string, create bool) (*os.File, error) {
	mode := os.O_RDWR
	if create {
		mode |= os.O_CREATE
	}
	return cacheFile(path, mode)
}

var cacheTestLeases sync.Map

func tryCacheByte(f *os.File, offset uint64, exclusive bool) (func(), error) {
	if runtime.GOOS == "linux" {
		// F_OFD_SETLK binds leases to individual open file descriptions.
		// Traditional process-wide record locks are dropped on any close.
		const setOFDLock = 37
		fl := unix.Flock_t{Type: unix.F_RDLCK, Start: int64(offset), Len: 1}
		if exclusive {
			fl.Type = unix.F_WRLCK
		}
		if err := unix.FcntlFlock(f.Fd(), setOFDLock, &fl); err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
				return nil, errControlBusy
			}
			return nil, err
		}
		return func() { fl.Type = unix.F_UNLCK; unix.FcntlFlock(f.Fd(), setOFDLock, &fl) }, nil
	}
	// Other Unix test hosts do not provide DPAPI or offline recovery.
	key := struct {
		file   string
		offset uint64
	}{f.Name(), offset}
	value, _ := cacheTestLeases.LoadOrStore(key, new(sync.RWMutex))
	mu := value.(*sync.RWMutex)
	if exclusive && mu.TryLock() {
		return mu.Unlock, nil
	}
	if !exclusive && mu.TryRLock() {
		return mu.RUnlock, nil
	}
	return nil, errControlBusy
}

func cacheRenameExclusive(from, to string, id cacheIdentity, directory bool) error {
	src, err := cacheOpenUnix(from, os.O_RDONLY, directory, true)
	if err != nil {
		return err
	}
	defer src.Close()
	if got, err := cacheObjectID(src, directory); err != nil || got != id {
		return errUnsafeCache
	}
	if !directory {
		if err := os.Link(from, to); err != nil {
			return err
		}
		return os.Remove(from)
	}
	// Reuse the project's platform-specific no-replace rename (renameat2
	// on Linux and renameatx_np on macOS) rooted at the cache directory.
	root := filepath.Dir(filepath.Dir(from))
	service, err := transfer.NewDirService(root)
	if err != nil {
		return err
	}
	defer service.Close()
	source, err := filepath.Rel(root, from)
	if err != nil {
		return err
	}
	dest, err := filepath.Rel(root, to)
	if err != nil {
		return err
	}
	result := service.Do(transfer.DirRequest{Op: transfer.DirRename, Path: source, Destination: dest, ConflictPolicy: transfer.ConflictSkip})
	if result.Skipped || result.Renamed || result.Error != "" {
		return errUnsafeCache
	}
	return nil
}

func removeCacheObject(path string, id cacheIdentity, directory bool) error {
	f, err := cacheOpenUnix(path, os.O_RDONLY, directory, true)
	if err != nil {
		return err
	}
	defer f.Close()
	if got, err := cacheObjectID(f, directory); err != nil || got != id {
		return errUnsafeCache
	}
	return os.Remove(path)
}
