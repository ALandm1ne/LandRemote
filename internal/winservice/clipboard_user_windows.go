//go:build windows

package winservice

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// IntegrityLevel is the mandatory label RID. Keep the exact RID so a
// Medium Plus token cannot be mistaken for an ordinary Medium token.
type IntegrityLevel uint32

const (
	IntegrityLow    IntegrityLevel = 0x1000
	IntegrityMedium IntegrityLevel = 0x2000
	IntegrityHigh   IntegrityLevel = 0x3000
	IntegritySystem IntegrityLevel = 0x4000
	systemSID                      = "S-1-5-18"
)

type ClipboardTokenInfo struct {
	UserSID                                  string
	SessionID                                uint32
	Integrity                                IntegrityLevel
	Interactive, Elevated, UIAccess, Primary bool
}

func (t ClipboardTokenInfo) IsInteractiveMedium() bool {
	return t.Primary && t.Interactive && !t.UIAccess && !t.Elevated && t.Integrity == IntegrityMedium &&
		t.SessionID != 0 && t.SessionID != invalidConsoleSession && t.UserSID != "" && t.UserSID != systemSID
}

var errClipboardIdentity = errors.New("clipboard agent identity rejected")

func tokenDWORD(token windows.Token, class uint32) (uint32, error) {
	var value, n uint32
	if err := windows.GetTokenInformation(token, class, (*byte)(unsafe.Pointer(&value)), 4, &n); err != nil {
		return 0, err
	}
	if n != 4 {
		return 0, errClipboardIdentity
	}
	return value, nil
}

func inspectClipboardToken(token windows.Token) (ClipboardTokenInfo, error) {
	var info ClipboardTokenInfo
	user, err := token.GetTokenUser()
	if err != nil {
		return info, err
	}
	if user.User.Sid == nil || !user.User.Sid.IsValid() {
		return info, errClipboardIdentity
	}
	info.UserSID = user.User.Sid.String()
	if info.UserSID == "" {
		return info, errClipboardIdentity
	}
	var label struct {
		windows.Tokenmandatorylabel
		sid [8 + 15*4]byte // SID header and at most 15 subauthorities
	}
	var n uint32
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), uint32(unsafe.Sizeof(label)), &n); err != nil {
		return info, err
	}
	sid := label.Label.Sid
	if sid == nil || !sid.IsValid() {
		return info, errClipboardIdentity
	}
	// Parse the canonical single-RID label. x/sys's IdentifierAuthority
	// returns an interior pointer into a Go token buffer across a syscall.
	level, ok := strings.CutPrefix(sid.String(), "S-1-16-")
	rid, err := strconv.ParseUint(level, 10, 32)
	if !ok || err != nil {
		return info, errClipboardIdentity
	}
	info.Integrity = IntegrityLevel(rid)
	if info.SessionID, err = tokenDWORD(token, windows.TokenSessionId); err != nil {
		return info, err
	}
	typ, err := tokenDWORD(token, windows.TokenType)
	if err != nil {
		return info, err
	}
	info.Primary = typ == windows.TokenPrimary
	elevated, err := tokenDWORD(token, windows.TokenElevation)
	if err != nil {
		return info, err
	}
	info.Elevated = elevated != 0
	ui, err := tokenDWORD(token, windows.TokenUIAccess)
	if err != nil {
		return info, err
	}
	info.UIAccess = ui != 0
	groups, err := token.GetTokenGroups()
	if err != nil {
		return info, err
	}
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_ENABLED != 0 && g.Sid.IsWellKnown(windows.WinInteractiveSid) {
			info.Interactive = true
			break
		}
	}
	return info, nil
}

func processClipboardToken(h windows.Handle) (ClipboardTokenInfo, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token); err != nil {
		return ClipboardTokenInfo{}, err
	}
	defer token.Close()
	return inspectClipboardToken(token)
}

func CurrentClipboardToken() (ClipboardTokenInfo, error) {
	return processClipboardToken(windows.CurrentProcess())
}

// CheckClipboardAgentSelf must succeed before the helper opens a pipe or
// creates any clipboard windows.
func CheckClipboardAgentSelf() error {
	t, err := CurrentClipboardToken()
	if err != nil {
		return err
	}
	if !t.IsInteractiveMedium() || t.SessionID != windows.WTSGetActiveConsoleSessionId() {
		return errClipboardIdentity
	}
	return nil
}

// ClipboardAgent retains the original process handle to pin the PID. The
// caller owns Handle and must close it after the last pipe authentication.
type ClipboardAgent struct {
	Handle             windows.Handle
	PID, SessionID     uint32
	UserSID, ImagePath string
}

type clipboardLaunchOps struct {
	winlogonOps
	current func() (ClipboardTokenInfo, error)
	query   func(uint32, *windows.Token) error
	inspect func(windows.Token) (ClipboardTokenInfo, error)
	pid     func(windows.Handle) (uint32, error)
}

// LaunchClipboardAgent runs this same executable on the active user's
// desktop. No token duplication, session reassignment, or UIAccess changes.
func LaunchClipboardAgent(pipe string) (*ClipboardAgent, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return launchClipboardAgent(exe, pipe, clipboardLaunchOps{
		winlogonOps: defaultWinlogonOps(), current: CurrentClipboardToken, query: windows.WTSQueryUserToken, inspect: inspectClipboardToken, pid: windows.GetProcessId,
	})
}

func launchClipboardAgent(exe, pipe string, ops clipboardLaunchOps) (*ClipboardAgent, error) {
	if !filepath.IsAbs(exe) || strings.TrimSpace(pipe) == "" || strings.ContainsRune(pipe, 0) {
		return nil, errors.New("invalid clipboard agent arguments")
	}
	session := ops.consoleSessionID()
	host, err := ops.current()
	if err != nil {
		return nil, err
	}
	if session == 0 || session == invalidConsoleSession || host.SessionID != session || host.UserSID != systemSID || host.Integrity != IntegritySystem || !host.Primary || host.UIAccess {
		return nil, errClipboardIdentity
	}
	var token windows.Token
	if err := ops.query(session, &token); err != nil {
		return nil, fmt.Errorf("query console user: %w", err)
	}
	if token == 0 {
		return nil, errClipboardIdentity
	}
	defer ops.closeToken(token)
	user, err := ops.inspect(token)
	if err != nil {
		return nil, err
	}
	if !user.IsInteractiveMedium() || user.SessionID != session {
		return nil, errClipboardIdentity
	}
	block, err := ops.createEnvironment(token)
	if err != nil {
		return nil, fmt.Errorf("create clipboard environment: %w", err)
	}
	if block == nil {
		return nil, errors.New("missing clipboard user environment")
	}
	defer ops.destroyEnvironment(block)
	if ops.consoleSessionID() != session {
		return nil, errClipboardIdentity
	}
	cmd := windows.ComposeCommandLine([]string{exe, "clipboard-agent", "--pipe", pipe})
	// Shared CreateProcessAsUser wrapper always sets bInheritHandles to FALSE.
	h, thread, err := ops.createProcessAsUser(token, exe, cmd, workerDesktopName, filepath.Dir(exe), block, workerCreateFlagsEnv)
	if err != nil {
		return nil, fmt.Errorf("start clipboard agent: %w", err)
	}
	if thread != 0 {
		_ = ops.closeHandle(thread)
	}
	if h == 0 {
		return nil, errClipboardIdentity
	}
	pid, err := ops.pid(h)
	if err != nil || pid == 0 || session != ops.consoleSessionID() {
		_ = ops.terminateProcess(h, 1)
		_ = ops.closeHandle(h)
		if err != nil {
			return nil, err
		}
		return nil, errClipboardIdentity
	}
	return &ClipboardAgent{Handle: h, PID: pid, SessionID: session, UserSID: user.UserSID, ImagePath: exe}, nil
}

func (a *ClipboardAgent) match(pid, session uint32, image string, t ClipboardTokenInfo) error {
	if a.PID == 0 || a.PID != pid || a.SessionID != session || t.SessionID != session || !t.IsInteractiveMedium() || a.UserSID != t.UserSID ||
		!filepath.IsAbs(image) || !strings.EqualFold(filepath.Clean(image), filepath.Clean(a.ImagePath)) {
		return errClipboardIdentity
	}
	return nil
}

// VerifyPipeClient uses the kernel-reported client PID, never a value from
// the peer. Call on each connection before exchanging any clipboard data.
func (a *ClipboardAgent) VerifyPipeClient(pipe windows.Handle) error {
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(pipe, &pid); err != nil {
		return err
	}
	return a.VerifyProcess(pid)
}

func (a *ClipboardAgent) VerifyProcess(pid uint32) error {
	if a == nil || pid == 0 || pid != a.PID || a.Handle == 0 {
		return errClipboardIdentity
	}
	actual, err := windows.GetProcessId(a.Handle)
	if err != nil {
		return err
	}
	if actual != pid {
		return errClipboardIdentity
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(pid, &session); err != nil {
		return err
	}
	if session != windows.WTSGetActiveConsoleSessionId() {
		return errClipboardIdentity
	}
	var buf [32768]uint16
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(a.Handle, 0, &buf[0], &n); err != nil {
		return err
	}
	t, err := processClipboardToken(a.Handle)
	if err != nil {
		return err
	}
	if err := a.match(pid, session, windows.UTF16ToString(buf[:n]), t); err != nil {
		return err
	}
	status, err := windows.WaitForSingleObject(a.Handle, 0)
	if err != nil {
		return err
	}
	if status != uint32(windows.WAIT_TIMEOUT) {
		return errClipboardIdentity
	}
	return nil
}
