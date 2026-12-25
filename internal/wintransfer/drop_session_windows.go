//go:build windows

package wintransfer

import (
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/wininput"
)

type dropUser struct {
	session uint32
	sid     string
}

func (user dropUser) matches(other dropUser, console uint32) bool {
	return console != 0 && console != ^uint32(0) && user.session == console &&
		user.sid != "" && user == other
}

// An unreadable token yields an invalid identity, never a wildcard.
func dropTokenUser(t windows.Token) dropUser {
	var session, size uint32
	if windows.GetTokenInformation(t, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4, &size) != nil || size != 4 {
		return dropUser{}
	}
	user, err := t.GetTokenUser()
	if err != nil || user.User.Sid == nil || !user.User.Sid.IsValid() || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return dropUser{}
	}
	return dropUser{session, user.User.Sid.String()}
}

func windowPID(hwnd uintptr) uint32 {
	var pid uint32
	if tid, _ := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid); tid == 0 {
		return 0
	}
	return pid
}

func (user dropUser) windowOwner(hwnd uintptr) (uint32, error) {
	pid := windowPID(hwnd)
	if pid == 0 {
		return 0, ErrDropSessionMismatch
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, ErrDropSessionMismatch
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return 0, ErrDropSessionMismatch
	}
	defer token.Close()
	if !user.matches(dropTokenUser(token), windows.WTSGetActiveConsoleSessionId()) || windowPID(hwnd) != pid {
		return 0, ErrDropSessionMismatch
	}
	return pid, nil
}

type dropSession struct {
	dropUser
	shellPID uint32
}

// Called while impersonating. A matching session number alone does not prove
// that a run-as process or a cached user token belongs to the console user.
func (u *UserContext) dropSession() (dropSession, error) {
	if !wininput.OrdinaryDesktopActive() {
		return dropSession{}, ErrDropSessionMismatch
	}
	token := u.token
	if token == 0 {
		token = windows.GetCurrentProcessToken()
	}
	user := dropTokenUser(token)
	if !user.matches(dropTokenUser(windows.GetCurrentThreadEffectiveToken()), windows.WTSGetActiveConsoleSessionId()) {
		return dropSession{}, ErrDropSessionMismatch
	}
	pid, err := user.windowOwner(uintptr(windows.GetShellWindow()))
	if err != nil {
		return dropSession{}, err
	}
	return dropSession{user, pid}, nil
}
