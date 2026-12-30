//go:build windows

package wintransfer

import (
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/wininput"
)

// A console number and account SID can both survive a logout/login cycle.
type frameLogin struct {
	dropUser
	logonSID string
	auth     windows.LUID
}

func verifiedLogin(token windows.Token) (frameLogin, error) {
	user := dropTokenUser(token)
	if !user.matches(user, windows.WTSGetActiveConsoleSessionId()) {
		return frameLogin{}, ErrDropSessionMismatch
	}
	var n uint32
	for _, field := range []struct{ class, want uint32 }{
		{windows.TokenType, windows.TokenPrimary}, {windows.TokenElevation, 0}, {windows.TokenUIAccess, 0},
	} {
		var got uint32
		if windows.GetTokenInformation(token, field.class, (*byte)(unsafe.Pointer(&got)), 4, &n) != nil || n != 4 || got != field.want {
			return frameLogin{}, ErrDropSessionMismatch
		}
	}
	var label struct {
		windows.Tokenmandatorylabel
		sid [8 + 15*4]byte
	}
	if windows.GetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), uint32(unsafe.Sizeof(label)), &n) != nil ||
		label.Label.Sid == nil || !label.Label.Sid.IsValid() || label.Label.Sid.String() != "S-1-16-8192" {
		return frameLogin{}, ErrDropSessionMismatch
	}
	var stats struct {
		ID, Auth                                            windows.LUID
		Expiry                                              int64
		Type, Level, Charged, Available, Groups, Privileges uint32
		Modified                                            windows.LUID
	}
	size := uint32(unsafe.Sizeof(stats))
	if windows.GetTokenInformation(token, windows.TokenStatistics, (*byte)(unsafe.Pointer(&stats)), size, &n) != nil || n != size || stats.Auth == (windows.LUID{}) {
		return frameLogin{}, ErrDropSessionMismatch
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return frameLogin{}, ErrDropSessionMismatch
	}
	var logon string
	var interactive bool
	for _, g := range groups.AllGroups() {
		if g.Sid.IsWellKnown(windows.WinInteractiveSid) && g.Attributes&windows.SE_GROUP_ENABLED != 0 {
			interactive = true
		}
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			if logon != "" || !g.Sid.IsWellKnown(windows.WinLogonIdsSid) {
				return frameLogin{}, ErrDropSessionMismatch
			}
			logon = g.Sid.String()
		}
	}
	if !interactive || logon == "" {
		return frameLogin{}, ErrDropSessionMismatch
	}
	return frameLogin{user, logon, stats.Auth}, nil
}

func (l frameLogin) owner(h uintptr) (uint32, error) {
	pid := windowPID(h)
	if pid == 0 {
		return 0, ErrDropSessionMismatch
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, ErrDropSessionMismatch
	}
	defer windows.CloseHandle(p)
	if err := l.verifyProcess(p); err != nil || windowPID(h) != pid {
		return 0, ErrDropSessionMismatch
	}
	return pid, nil
}

func (l frameLogin) verifyProcess(p windows.Handle) error {
	var token windows.Token
	if windows.OpenProcessToken(p, windows.TOKEN_QUERY, &token) != nil {
		return ErrDropSessionMismatch
	}
	defer token.Close()
	if got, err := verifiedLogin(token); err != nil || got != l {
		return ErrDropSessionMismatch
	}
	return nil
}

// VerifyDropLogin checks the pinned process handle against the agent's
// primary token and the interactive shell. Run in the user agent, without
// impersonation. A session switch or non-ordinary desktop denies handoff.
func VerifyDropLogin(process windows.Handle) (session uint32, err error) {
	if !wininput.OrdinaryDesktopActive() {
		return 0, ErrDropSessionMismatch
	}
	login, err := verifiedLogin(windows.GetCurrentProcessToken())
	if err != nil || login.verifyProcess(process) != nil {
		return 0, ErrDropSessionMismatch
	}
	shell := windows.GetShellWindow()
	if _, err := login.owner(uintptr(shell)); err != nil || shell != windows.GetShellWindow() || !wininput.OrdinaryDesktopActive() {
		return 0, ErrDropSessionMismatch
	}
	return login.session, nil
}

// Called only inside WithUserImpersonation. The primary token is the pinned
// interactive token even for a service process. Recheck the shell owner too.
func (u *UserContext) frameSession() (frameLogin, error) {
	s, err := u.dropSession()
	if err != nil {
		return frameLogin{}, err
	}
	token := u.token
	if token == 0 {
		token = windows.GetCurrentProcessToken()
	}
	l, err := verifiedLogin(token)
	if err != nil || l.dropUser != s.dropUser {
		return frameLogin{}, ErrDropSessionMismatch
	}
	if pid, err := l.owner(uintptr(windows.GetShellWindow())); err != nil || pid != s.shellPID {
		return frameLogin{}, ErrDropSessionMismatch
	}
	return l, nil
}

type frameHit struct {
	hit, root       uintptr
	hitPID, rootPID uint32
	candidate       dropCandidate
	disposition     TargetDisposition
}

func (u *UserContext) frameHit(l frameLogin, point dropPoint) (frameHit, error) {
	hit := point.window()
	if hit == 0 {
		return frameHit{}, ErrNoDropRoute
	}
	root, _, _ := ancestor.Call(hit, 2)
	pid, err := l.owner(root)
	if err != nil {
		return frameHit{}, err
	}
	h := frameHit{hit: hit, root: root, rootPID: pid, hitPID: pid}
	if hit != root {
		h.hitPID, err = l.owner(hit)
		if err != nil {
			return frameHit{}, err
		}
	}
	kind := windowKind(root)
	switch kind {
	case "":
		return frameHit{}, ErrNoDropRoute
	case "desktop", "explorer":
		var dir string
		if kind == "desktop" {
			if pid != windowPID(uintptr(windows.GetShellWindow())) {
				return frameHit{}, ErrDropSessionMismatch
			}
			dir, err = u.token.KnownFolderPath(windows.FOLDERID_Desktop, 0)
		} else {
			dir = explorerFolder(root, hit)
		}
		if err != nil || dir == "" {
			return frameHit{}, ErrNoDropRoute
		}
		h.disposition = TargetDirectory
		h.candidate = dropCandidate{kind: kind, dir: dir}
	default:
		h.candidate, err = findOLEWindow(hit, root, l.owner, oleDropHint, func(hwnd uintptr) uintptr {
			p, _, _ := ancestor.Call(hwnd, 1)
			return p
		})
		if err != nil {
			return frameHit{}, err
		}
		h.disposition = TargetNoCompatibleApplication
		if h.candidate.window != 0 {
			h.disposition = TargetOLECandidate
		}
	}
	return h, nil
}

func (u *UserContext) inspectFrame(b *frameBinding, point dropPoint, ready, downloads bool) (FrameDropTarget, error) {
	var t FrameDropTarget
	err := WithUserImpersonation(u, func() error {
		login, err := u.frameSession()
		if err != nil {
			return err
		}
		hit, err := u.frameHit(login, point)
		if err != nil {
			return err
		}
		route, err := PlanFrameDrop(hit.disposition, ready, downloads)
		if err != nil {
			return err
		}
		t.X, t.Y, t.Hit, t.Root = point.x, point.y, hit.hit, hit.root
		t.Route = route
		validateSession := func() error {
			if cur, err := u.frameSession(); err != nil || cur != login {
				return ErrDropSessionMismatch
			}
			return nil
		}
		if route == DropTargetOLEWindow {
			t.Window, t.ProcessID = hit.candidate.window, hit.candidate.pid
		} else {
			t.Kind, t.Dir = hit.candidate.kind, hit.candidate.dir
			if route == DropTargetFallbackDownloads {
				t.Kind = "downloads"
				t.Dir, err = u.token.KnownFolderPath(windows.FOLDERID_Downloads, 0)
				if err != nil {
					return err
				}
			}
			b.pin, err = pinDirectory(u, t.Dir, validateSession)
			if err != nil {
				return err
			}
		}
		b.recheck = func() error {
			return WithUserImpersonation(u, func() error {
				if err := validateSession(); err != nil {
					return err
				}
				if cur, err := u.frameHit(login, point); err != nil || cur != hit {
					return ErrNoDropRoute
				}
				if route == DropTargetFallbackDownloads {
					if dir, err := u.token.KnownFolderPath(windows.FOLDERID_Downloads, 0); err != nil || dir != t.Dir {
						return ErrNoDropRoute
					}
				}
				if b.pin != nil {
					if err := b.pin.validate(); err != nil {
						return err
					}
				} else if err := validateSession(); err != nil {
					return err
				}
				// Shell view and mount lookups may have blocked while the
				// foreground application changed under the point.
				if point.window() != hit.hit || windowPID(hit.hit) != hit.hitPID || windowPID(hit.root) != hit.rootPID {
					return ErrNoDropRoute
				}
				return nil
			})
		}
		return nil
	})
	return t, err
}
