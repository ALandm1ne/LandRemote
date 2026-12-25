package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Opening the directory directly follows junctions without listing each
// ancestor, which a restricted user may traverse without read access.
func policyDirectoryPath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

func canonicalStorePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// Resolve the first existing ancestor; the state directory itself can be
	// created by this write under a junction spelled differently by the CLI.
	for dir := filepath.Dir(abs); ; dir = filepath.Dir(dir) {
		real, err := policyDirectoryPath(dir)
		if err == nil {
			tail, err := filepath.Rel(dir, abs)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, tail), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", fmt.Errorf("resolve local policy directory: %w", err)
		}
	}
}

// MoveFileEx may refuse to replace a policy while an authorizer has its
// previous generation open. Retry just the atomic publication, under the
// writer lease. Routine frame and input checks only have to read the file.
func publishPolicy(from, to string) error {
	return publishPolicyIf(from, to, nil)
}

func publishPolicyIf(from, to string, allowed func() bool) error {
	deadline := time.Now().Add(time.Second)
	for {
		if allowed != nil && !allowed() {
			return context.Canceled
		}
		err := os.Rename(from, to)
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Authorization checks take this lease frequently, including during input.
// Both principals may create it first. Grant only wait/release to interactive
// users, even when the creator has a higher integrity level.
var policyMutexSecurity = sync.OnceValues(func() (*windows.SECURITY_DESCRIPTOR, error) {
	return windows.SecurityDescriptorFromString("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x100001;;;IU)(A;;0x100001;;;OW)S:(ML;;NW;;;ME)")
})

// One mutex for this canonical path across Windows logon sessions. An abandoned
// owner is safe because peer and policy writes publish complete files by rename.
func lockStore(path string) (func(), error) {
	name, err := windows.UTF16PtrFromString(`Global\LandRemotePolicyWriter-` + stateHash(path))
	if err != nil {
		return nil, err
	}
	sd, err := policyMutexSecurity()
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateMutexEx(&sa, name, 0, windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, fmt.Errorf("open local policy mutex: %w", err)
	}

	runtime.LockOSThread() // Win32 mutex ownership belongs to the waiting thread
	result, err := windows.WaitForSingleObject(h, 2000)
	if err != nil || result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED {
		windows.CloseHandle(h)
		runtime.UnlockOSThread()
		if err != nil {
			return nil, fmt.Errorf("wait for local policy mutex: %w", err)
		}
		return nil, errors.New("local policy writer is busy")
	}
	return func() {
		windows.ReleaseMutex(h)
		windows.CloseHandle(h)
		runtime.UnlockOSThread()
	}, nil
}
