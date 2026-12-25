//go:build windows

package winservice

import (
	"errors"
	"os"
	"reflect"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCurrentClipboardToken(t *testing.T) {
	info, err := CurrentClipboardToken()
	if err != nil || info.UserSID == "" || !info.Primary {
		t.Fatal("current process token unavailable", err)
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil || session != info.SessionID {
		t.Fatal("session mismatch", err)
	}
	want := info.IsInteractiveMedium() && info.SessionID == windows.WTSGetActiveConsoleSessionId()
	if (CheckClipboardAgentSelf() == nil) != want {
		t.Fatal("agent self check")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	a := ClipboardAgent{Handle: h, PID: uint32(os.Getpid()), SessionID: session, UserSID: info.UserSID, ImagePath: exe}
	if err := a.VerifyProcess(a.PID); (err == nil) != want {
		t.Fatal("current process check", err)
	}
	if a.VerifyProcess(a.PID+1) == nil {
		t.Fatal("wrong client PID")
	}
}

func mediumTestUser() ClipboardTokenInfo {
	return ClipboardTokenInfo{UserSID: "S-1-5-21-1-2-3-1001", SessionID: 2, Integrity: IntegrityMedium, Interactive: true, Primary: true}
}

func TestClipboardAgentIdentity(t *testing.T) {
	user := mediumTestUser()
	a := ClipboardAgent{PID: 11, SessionID: 2, UserSID: user.UserSID, ImagePath: `C:\Program Files\LandRemote\landremote.exe`}
	if a.match(11, 2, a.ImagePath, user) != nil {
		t.Fatal("valid agent")
	}
	if a.match(12, 2, a.ImagePath, user) == nil || a.match(11, 3, a.ImagePath, user) == nil || a.match(11, 2, `C:\Temp\landremote.exe`, user) == nil {
		t.Fatal("mismatched process")
	}
	for _, change := range []func(*ClipboardTokenInfo){
		func(u *ClipboardTokenInfo) { u.UserSID = systemSID }, func(u *ClipboardTokenInfo) { u.UserSID = "" }, func(u *ClipboardTokenInfo) { u.SessionID = 0 },
		func(u *ClipboardTokenInfo) { u.Interactive = false }, func(u *ClipboardTokenInfo) { u.Elevated = true }, func(u *ClipboardTokenInfo) { u.Primary = false },
		func(u *ClipboardTokenInfo) { u.UIAccess = true }, func(u *ClipboardTokenInfo) { u.Integrity = IntegrityLow }, func(u *ClipboardTokenInfo) { u.Integrity = IntegrityHigh },
		func(u *ClipboardTokenInfo) { u.Integrity = IntegritySystem }, func(u *ClipboardTokenInfo) { u.Integrity = 0x2100 },
	} {
		bad := user
		change(&bad)
		if bad.IsInteractiveMedium() || a.match(11, 2, a.ImagePath, bad) == nil {
			t.Fatal("accepted untrusted agent")
		}
	}
	user.UserSID += "1"
	if a.match(11, 2, a.ImagePath, user) == nil {
		t.Fatal("different interactive user")
	}
}

func TestClipboardUserLaunch(t *testing.T) {
	const exe = `C:\Program Files\LandRemote\landremote.exe`
	const pipe = `\\.\pipe\clipboard test`
	for _, failure := range []string{"", "host", "query", "inspect", "session", "high", "system", "ui", "env", "switch", "spawn", "pid"} {
		t.Run("case-"+failure, func(t *testing.T) {
			var closed []windows.Handle
			var queried, inspected, created, freed, launched, terminated, tokenClosed bool
			var env uint16
			fail := errors.New("injected")
			var ops clipboardLaunchOps
			ops.consoleSessionID = func() uint32 {
				if created && failure == "switch" {
					return 3
				}
				return 2
			}
			ops.current = func() (ClipboardTokenInfo, error) {
				if failure == "host" {
					return mediumTestUser(), nil
				}
				return ClipboardTokenInfo{UserSID: systemSID, SessionID: 2, Integrity: IntegritySystem, Primary: true}, nil
			}
			ops.query = func(s uint32, tok *windows.Token) error {
				if s != 2 {
					t.Fatal(s)
				}
				if failure == "query" {
					return fail
				}
				queried = true
				*tok = 7
				return nil
			}
			ops.closeToken = func(tok windows.Token) error {
				if tok != 7 {
					t.Fatal(tok)
				}
				tokenClosed = true
				return nil
			}
			ops.inspect = func(tok windows.Token) (ClipboardTokenInfo, error) {
				if tok != 7 {
					t.Fatal(tok)
				}
				u := mediumTestUser()
				inspected = true
				switch failure {
				case "inspect":
					return u, fail
				case "session":
					u.SessionID++
				case "high":
					u.Integrity = IntegrityHigh
				case "system":
					u.UserSID = systemSID
				case "ui":
					u.UIAccess = true
				}
				return u, nil
			}
			ops.createEnvironment = func(tok windows.Token) (*uint16, error) {
				if tok != 7 {
					t.Fatal(tok)
				}
				if failure == "env" {
					return nil, fail
				}
				created = true
				return &env, nil
			}
			ops.destroyEnvironment = func(p *uint16) error {
				if p != &env {
					t.Fatal("wrong environment")
				}
				freed = true
				return nil
			}
			ops.createProcessAsUser = func(tok windows.Token, app, cmd, desk, dir string, p *uint16, flags uint32) (windows.Handle, windows.Handle, error) {
				launched = true
				if tok != 7 || app != exe || cmd != windows.ComposeCommandLine([]string{exe, "clipboard-agent", "--pipe", pipe}) || desk != `winsta0\default` || dir != `C:\Program Files\LandRemote` || p != &env || flags != windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW {
					t.Fatal("unsafe launch")
				}
				if failure == "spawn" {
					return 0, 0, fail
				}
				return 8, 9, nil
			}
			ops.closeHandle = func(h windows.Handle) error { closed = append(closed, h); return nil }
			ops.pid = func(h windows.Handle) (uint32, error) {
				if h != 8 {
					t.Fatal(h)
				}
				if failure == "pid" {
					return 0, fail
				}
				return 11, nil
			}
			ops.terminateProcess = func(h windows.Handle, code uint32) error {
				if h != 8 {
					t.Fatal(h)
				}
				terminated = true
				return nil
			}
			a, err := launchClipboardAgent(exe, pipe, ops)
			if (err == nil) != (failure == "") || queried != tokenClosed || inspected != queried || created != freed || launched != (failure == "" || failure == "pid" || failure == "spawn") || terminated != (failure == "pid") {
				t.Fatal("launch or cleanup", err)
			}
			if failure == "" && (a == nil || a.Handle != 8 || a.PID != 11 || a.SessionID != 2 || a.UserSID != mediumTestUser().UserSID || a.ImagePath != exe || !reflect.DeepEqual(closed, []windows.Handle{9})) {
				t.Fatal("missing binding")
			}
			if failure == "pid" && !reflect.DeepEqual(closed, []windows.Handle{9, 8}) {
				t.Fatal(closed)
			}
		})
	}
}
