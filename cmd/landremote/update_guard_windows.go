package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
)

var errUpdateMaintenanceActive = errors.New("正在安装更新，暂时无法建立远程会话")

var knownProgramData = func() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
}

const (
	sessionLifetimeByte  = 0 // shared by sessions, exclusive for installer handoff
	sessionAdmissionByte = 1 // shared during admission, exclusive during maintenance
)

// This is the legacy, private backend. Both discovery failures and a positive
// managed installation fence every legacy open, including read-only probes.
// Keep the directory chain pinned while resolving and holding the lock so a
// reparse point or parent swap cannot send OPEN_ALWAYS into a machine store.
func standaloneActivityFile(dir string) (*os.File, func(), error) {
	if !standaloneDomain() {
		return nil, nil, errManagedUnavailable
	}
	if dir == "" {
		return nil, nil, windows.ERROR_PATH_NOT_FOUND
	}
	// canonicalStorePath uses GetFinalPathNameByHandle. Accept its extended
	// local drive syntax only after validating every ordinary component.
	dir, err := filepath.Abs(strings.TrimPrefix(dir, `\\?\`))
	if err != nil || !validCachePath(dir) {
		return nil, nil, windows.ERROR_ACCESS_DENIED
	}
	machine, err := knownProgramData()
	if err != nil || machine == "" {
		return nil, nil, windows.ERROR_ACCESS_DENIED
	}
	// The classic service and desktop share exactly this state directory.
	if inProgramData(machine, dir) && !strings.EqualFold(comparisonPath(dir), comparisonPath(filepath.Join(machine, "LandRemote"))) {
		return nil, nil, windows.ERROR_ACCESS_DENIED
	}
	if filepath.Dir(dir) == dir {
		return nil, nil, windows.ERROR_ACCESS_DENIED
	}
	var parents []string
	for p := dir; ; p = filepath.Dir(p) {
		parents = append(parents, p)
		if p == filepath.Dir(p) {
			break
		}
	}
	var pins []*os.File
	unpin := func() {
		for i := len(pins) - 1; i >= 0; i-- {
			pins[i].Close()
		}
	}
	var parent *os.File
	for i := len(parents) - 1; i >= 0; i-- {
		if i == 0 {
			parent, err = cacheDirectory(dir, false)
		} else {
			parent, err = openUpdateParent(parent, parents[i])
		}
		if err != nil {
			unpin()
			return nil, nil, err
		}
		pins = append(pins, parent)
	}
	f, err := cacheHandle(filepath.Join(dir, "session-activity.lock"), windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_ALWAYS, false, false)
	if err != nil {
		unpin()
		return nil, nil, err
	}
	return f, func() { f.Close(); unpin() }, nil
}

func lockSessionActivity(dir string, offset uint32, exclusive bool) (func(), error) {
	f, closeFile, err := standaloneActivityFile(dir)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ov := windows.Overlapped{Offset: offset}
	if err = windows.LockFileEx(h, flags, 0, 1, 0, &ov); err != nil {
		closeFile()
		return nil, err
	}
	return sync.OnceFunc(func() {
		windows.UnlockFileEx(h, 0, 1, 0, &ov)
		closeFile()
	}), nil
}

// The authenticated manager supplies a single launch record. winmanage
// independently pins the worker, verifies its parent, image and creation
// time, and only then discloses the one-use route credential.
func dialManagedView(ctx context.Context, loc installationLocator, reply manageipc.Reply) (managedViewConnection, error) {
	if reply.Code != "ok" || len(reply.Body.Page) != 1 || !manageipc.ValidID(reply.Body.RouteID) ||
		!manageipc.ValidNonce(reply.Body.RouteToken) || !manageipc.ValidID(reply.ServiceEpoch) {
		return nil, winmanage.ErrIdentity
	}
	worker := reply.Body.Page[0]
	pid, err := strconv.ParseUint(worker.Status, 10, 32)
	if err != nil || pid == 0 || worker.Revision == 0 || !manageipc.ValidID(worker.ID) {
		return nil, winmanage.ErrIdentity
	}
	manager, err := managerBinding(loc)
	if err != nil {
		return nil, err
	}
	user, err := winservice.CurrentConsoleUser()
	if err != nil {
		return nil, err
	}
	var console winmanage.Console
	console.Update(user)
	cfg := winmanage.ClientConfig{
		Endpoint: winmanage.Endpoint{Channel: manageipc.View, InstallationID: loc.ID, InstanceID: reply.Body.RouteID},
		Server: winmanage.Binding{Class: winmanage.WorkerProcess, InstallationID: loc.ID, PID: uint32(pid),
			ParentPID: manager.PID, ProcessCreated: worker.Revision, SessionID: user.SessionID, Image: loc.Worker},
		Console: &console, ServiceEpoch: reply.ServiceEpoch, WorkerEpoch: worker.ID, RouteToken: reply.Body.RouteToken, Persistent: true,
	}
	// A new Worker can return the ticket just before creating the listener.
	// Retry only a missing pipe. Once HELLO is sent the token is spent.
	ctx, cancel := context.WithTimeout(ctx, workbenchTimeout)
	defer cancel()
	for {
		conn, err := winmanage.Dial(ctx, cfg)
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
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
