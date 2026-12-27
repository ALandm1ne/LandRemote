package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errQtIdentity = errors.New("Qt viewer: process identity unavailable or changed")

type qtProcessInfo struct {
	pid, session       uint32
	created            uint64
	user, logon, image string
}

func qtProcess(h windows.Handle) (qtProcessInfo, error) {
	var info qtProcessInfo
	pid, err := windows.GetProcessId(h)
	if err != nil || pid == 0 || windows.ProcessIdToSessionId(pid, &info.session) != nil {
		return info, errQtIdentity
	}
	info.pid = pid
	var start, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &start, &exit, &kernel, &user) != nil {
		return info, errQtIdentity
	}
	info.created = uint64(start.HighDateTime)<<32 | uint64(start.LowDateTime)
	info.user, info.image, err = viewerProcessUserAndPath(h)
	if err != nil {
		return info, err
	}
	var token windows.Token
	if err = windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token); err != nil {
		return info, err
	}
	defer token.Close()
	info.logon, err = viewerLogonSID(token)
	return info, err
}

// A parent PID from process information alone may already have been recycled.
// Require creation order as well as the two distinct roles in one installation.
func qtParentMatches(parent, bridge qtProcessInfo, ppid uint32) bool {
	return parent.pid != 0 && parent.pid == ppid && parent.pid != bridge.pid &&
		parent.created != 0 && parent.created <= bridge.created &&
		parent.session != 0 && parent.session != ^uint32(0) && parent.session == bridge.session &&
		parent.user != "" && parent.user == bridge.user && parent.logon != "" && parent.logon == bridge.logon &&
		strings.EqualFold(filepath.Base(bridge.image), "landremote.exe") &&
		strings.EqualFold(parent.image, filepath.Join(filepath.Dir(bridge.image), "landremote-qt.exe"))
}

var qtQuerySession = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// An active interactive logon may be an RDP session as well as the console.
func qtSessionActive(session uint32) bool {
	const wtsConnectState = 8
	var state *uint32
	var size uint32
	ok, _, _ := qtQuerySession.Call(0, uintptr(session), wtsConnectState,
		uintptr(unsafe.Pointer(&state)), uintptr(unsafe.Pointer(&size)))
	if state == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(state)))
	return ok != 0 && size == 4 && *state == windows.WTSActive
}

// Shared by the stdio lease and its viewers. Never reopen a process by a
// client-supplied PID. A signaled handle remains invalid even after PID reuse.
type qtViewerIdentity struct {
	mu     sync.RWMutex
	handle windows.Handle
	parent qtProcessInfo
}

func pinQtParent() (*qtViewerIdentity, error) {
	ppid := uint32(os.Getppid())
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, ppid)
	if err != nil {
		return nil, errQtIdentity
	}
	parent, err := qtProcess(h)
	bridge, selfErr := qtProcess(windows.CurrentProcess())
	id := &qtViewerIdentity{handle: h, parent: parent}
	if err != nil || selfErr != nil || !qtParentMatches(parent, bridge, ppid) || !qtSessionActive(parent.session) || !id.live() {
		id.close()
		return nil, errQtIdentity
	}
	return id, nil
}

func (id *qtViewerIdentity) close() {
	id.mu.Lock()
	defer id.mu.Unlock()
	if id.handle != 0 {
		windows.CloseHandle(id.handle)
		id.handle = 0
	}
}

func (id *qtViewerIdentity) live() bool {
	if id == nil {
		return false
	}
	id.mu.RLock()
	defer id.mu.RUnlock()
	if id.handle == 0 {
		return false
	}
	status, err := windows.WaitForSingleObject(id.handle, 0)
	return err == nil && status == uint32(windows.WAIT_TIMEOUT)
}

func (id *qtViewerIdentity) verifyClient(c net.Conn) bool {
	pid, err := viewerPipePID(c, windows.GetNamedPipeClientProcessId)
	if err != nil || !id.live() || pid != id.parent.pid || !qtSessionActive(id.parent.session) {
		return false
	}
	id.mu.RLock()
	defer id.mu.RUnlock()
	if id.handle == 0 {
		return false
	}
	info, err := qtProcess(id.handle)
	return err == nil && info == id.parent
}
