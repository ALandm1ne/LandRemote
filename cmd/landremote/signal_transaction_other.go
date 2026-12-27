//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"landremote/internal/rendezvous"
)

// Non-Windows development builds support the standalone store only.
func managedWorkerSignal(context.Context) (*signalRuntimeSnapshot, error) { return nil, nil }
func standaloneSignalOwner() bool                                         { return true }
func signalStatePath(dir string) (string, error)                          { return filepath.Abs(dir) }

func signalSubject(namespace string, managed bool) (string, error) {
	if managed {
		return "", errManagedUnavailable
	}
	return signalDigest([]byte("LandRemote/signaling/v2\x00" + namespace + "\x00" + strconv.Itoa(os.Geteuid()))), nil
}

type unixSignalFiles struct {
	dir, secrets, lock *os.File
	seen               map[string]os.FileInfo
	listed             map[string]os.FileInfo
}

// Resolve each component once. No openat call traverses a symlink, including
// when an existing directory races creation of a missing component.
func signalDirectory(path string, create bool) (*os.File, error) {
	path, err := filepath.Abs(path)
	if err != nil || path == "/" {
		return nil, errSignalConfig
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(path[1:], "/") {
		const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, e := unix.Openat(fd, name, flags, 0)
		if create && errors.Is(e, os.ErrNotExist) {
			if e = unix.Mkdirat(fd, name, 0700); e == nil || errors.Is(e, os.ErrExist) {
				next, e = unix.Openat(fd, name, flags, 0)
			}
		}
		unix.Close(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 {
		unix.Close(fd)
		return nil, errSignalConfig
	}
	return os.NewFile(uintptr(fd), path), nil
}

func signalOpenAt(dir *os.File, name string, flags int) (*os.File, error) {
	if !filepath.IsLocal(name) || strings.Contains(name, "/") || name == "." {
		return nil, errSignalConfig
	}
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 ||
		int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 || validSignalHash(name) && st.Mode&0077 != 0 {
		unix.Close(fd)
		return nil, errSignalConfig
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openStandaloneSignalFiles(ctx context.Context, dir, secrets string) (signalFiles, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f := &unixSignalFiles{seen: make(map[string]os.FileInfo)}
	var err error
	f.dir, err = signalDirectory(dir, true)
	if err != nil {
		return nil, err
	}
	f.secrets, err = signalDirectory(secrets, true)
	if err == nil {
		f.lock, err = signalOpenAt(f.dir, "signal-profiles.lock", os.O_RDWR|os.O_CREATE)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		err = unix.Flock(int(f.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	f.Close()
	return nil, ctx.Err()
}

func (f *unixSignalFiles) Close() error {
	var err error
	for _, file := range []*os.File{f.lock, f.secrets, f.dir} {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
	}
	return err
}

// flock is per open file description. Keep the shared runtime lease on a
// separate file so the writer can close without releasing that lease.
func (f *unixSignalFiles) runtimeLease(mode int) (func(), error) {
	file, err := signalOpenAt(f.dir, "signal-runtime.lock", os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), mode|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return sync.OnceFunc(func() { file.Close() }), nil
}

func (f *unixSignalFiles) HoldRuntime() (func(), error) { return f.runtimeLease(unix.LOCK_SH) }
func (f *unixSignalFiles) NoRuntime() bool {
	release, err := f.runtimeLease(unix.LOCK_EX)
	if err != nil {
		return false
	}
	release()
	return true
}

func readStandaloneSignalFile(dir, name string, limit int) ([]byte, error) {
	root, err := signalDirectory(dir, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return (&unixSignalFiles{dir: root}).Read(name, limit)
}

func (f *unixSignalFiles) open(dir *os.File, name string) (*os.File, error) {
	file, err := signalOpenAt(dir, name, os.O_RDONLY)
	var info os.FileInfo
	if err == nil {
		info, err = file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if f.seen != nil {
		if prev, ok := f.seen[name]; ok && ((prev == nil) != (info == nil) || prev != nil && !os.SameFile(prev, info)) {
			if file != nil {
				file.Close()
			}
			return nil, errSignalConflict
		}
		f.seen[name] = info
	}
	return file, err
}

func (f *unixSignalFiles) read(dir *os.File, name string, limit int) ([]byte, error) {
	file, err := f.open(dir, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errSignalConfig
	}
	return data, nil
}

func (f *unixSignalFiles) Read(name string, limit int) ([]byte, error) {
	return f.read(f.dir, name, limit)
}

func (f *unixSignalFiles) ReadSecret(ref string, limit int) ([]byte, error) {
	if !validSignalHash(ref) {
		return nil, errSignalSecret
	}
	return f.read(f.secrets, ref, limit)
}

func (f *unixSignalFiles) write(dir *os.File, name string, data []byte, replace, secret bool) error {
	tmp := name
	fd := int(dir.Fd())
	if !secret {
		existing, err := f.open(dir, name)
		if err == nil {
			existing.Close()
			if !replace || name == signalDowngrade {
				return os.ErrExist
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		nonce, err := rendezvous.RandomHex(16)
		if err != nil {
			return err
		}
		tmp = "signal-staging-" + nonce
	}
	file, err := signalOpenAt(dir, tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return err
	}
	defer file.Close()
	staged := !secret
	defer func() {
		if staged {
			unix.Unlinkat(fd, tmp, 0)
		}
	}()
	if _, err = file.Write(data); err != nil {
		return err
	}
	if name == signalDowngrade {
		if err = file.Chmod(0400); err != nil {
			return err
		}
	}
	if err = file.Sync(); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !secret {
		if replace && name != signalDowngrade {
			err = unix.Renameat(fd, tmp, fd, name)
		} else if err = unix.Linkat(fd, tmp, fd, name, 0); err == nil {
			err = unix.Unlinkat(fd, tmp, 0)
		}
		if err != nil {
			return err
		}
		staged = false
	}
	if err = dir.Sync(); err != nil {
		return err
	}
	f.seen[name] = info
	got, err := f.read(dir, name, len(data))
	defer clear(got)
	if err != nil || !bytes.Equal(got, data) {
		return errSignalRecovery
	}
	return nil
}

func (f *unixSignalFiles) Publish(name string, data []byte, replace bool) error {
	switch name {
	case signalCurrent, signalPrevious, signalDowngrade, signalJournal, "signal-config.json":
		return f.write(f.dir, name, data, replace, false)
	}
	return errSignalConfig
}

func (f *unixSignalFiles) CreateSecret(ref string, data []byte) error {
	if !validSignalHash(ref) {
		return errSignalSecret
	}
	return f.write(f.secrets, ref, data, false, true)
}

func (f *unixSignalFiles) Secrets() (map[string]time.Time, error) {
	if _, err := f.secrets.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := f.secrets.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	created := make(map[string]time.Time)
	f.listed = make(map[string]os.FileInfo)
	for _, ref := range names {
		if !validSignalHash(ref) {
			continue
		}
		file, err := f.open(f.secrets, ref)
		if err != nil {
			return nil, err
		}
		var st unix.Stat_t
		err = unix.Fstat(int(file.Fd()), &st)
		file.Close()
		if err != nil {
			return nil, err
		}
		// Metadata change time conservatively delays collection on hosts
		// without a portable creation timestamp.
		created[ref] = time.Unix(st.Ctim.Unix())
		f.listed[ref] = f.seen[ref]
	}
	return created, nil
}

func (f *unixSignalFiles) remove(dir *os.File, name string) error {
	file, err := f.open(dir, name)
	if err != nil {
		return err
	}
	defer file.Close()
	if err = unix.Unlinkat(int(dir.Fd()), name, 0); err != nil {
		return err
	}
	f.seen[name] = nil
	return dir.Sync()
}

func (f *unixSignalFiles) Remove(name string) error {
	if name != signalJournal {
		return errSignalConfig
	}
	return f.remove(f.dir, name)
}

func (f *unixSignalFiles) RemoveSecret(ref string) error {
	if f.listed[ref] == nil || !os.SameFile(f.listed[ref], f.seen[ref]) {
		return errSignalSecret
	}
	return f.remove(f.secrets, ref)
}

func (f *unixSignalFiles) RetireSecret(ref, retired string) error {
	if !validSignalHash(ref) || !validSignalHash(retired) {
		return errSignalSecret
	}
	file, err := f.open(f.secrets, ref)
	if err != nil {
		return err
	}
	defer file.Close()
	fd := int(f.secrets.Fd())
	if err = unix.Linkat(fd, ref, fd, retired, 0); err != nil {
		return err
	}
	if err = unix.Unlinkat(fd, ref, 0); err != nil {
		return err
	}
	f.seen[retired], f.seen[ref] = f.seen[ref], nil
	return f.secrets.Sync()
}
