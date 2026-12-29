package wininput

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	openInputDesktop = user32.NewProc("OpenInputDesktop")
	closeDesktop     = user32.NewProc("CloseDesktop")
	objectInfo       = user32.NewProc("GetUserObjectInformationW")
)

// DesktopObservation samples the input desktop in this process's active console.
// Unknown observations carry only fixed labels, numeric session IDs or Win32 codes.
func DesktopObservation() (hostaccess.Desktop, string) {
	return observeDesktop(windows.WTSGetActiveConsoleSessionId, processSessionID, inputDesktopObservation)
}

func DesktopKind() hostaccess.Desktop {
	kind, _ := DesktopObservation()
	return kind
}

func MobileDesktopActive(logon string) bool {
	return logon != "" && LogonSessionInstance() == logon && OrdinaryDesktopActive()
}

func OrdinaryDesktopActive() bool { return DesktopKind() == hostaccess.UserDesktop }

func processSessionID() (uint32, error) {
	var id uint32
	err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &id)
	return id, err
}

func observeDesktop(console func() uint32, session func() (uint32, error), desktop func() (hostaccess.Desktop, string)) (hostaccess.Desktop, string) {
	id := console()
	if id == 0 || id == ^uint32(0) {
		return hostaccess.Unknown, "console=invalid"
	}
	proc, err := session()
	if err != nil {
		return hostaccess.Unknown, probeError("process_session_err", err)
	}
	if proc != id {
		return hostaccess.Unknown, fmt.Sprintf("session_mismatch(proc=%d,console=%d)", proc, id)
	}
	first, diag := desktop()
	if first == hostaccess.Unknown {
		return first, diag
	}
	last, diag := desktop()
	if console() != id {
		return hostaccess.Unknown, "desktop_switching"
	}
	if last == hostaccess.Unknown {
		return last, diag
	}
	if first != last {
		return hostaccess.Unknown, "desktop_switching"
	}
	return first, ""
}

func probeError(stage string, err error) string {
	if code, ok := err.(syscall.Errno); ok {
		return fmt.Sprintf("%s=%d", stage, uint32(code))
	}
	return stage + "=unknown"
}

func queryDesktopName(desk uintptr) (string, error) {
	var name [64]uint16
	var needed uint32
	ok, _, err := objectInfo.Call(desk, 2 /* UOI_NAME */, uintptr(unsafe.Pointer(&name[0])), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&needed)))
	runtime.KeepAlive(&name)
	if ok == 0 {
		return "", err
	}
	return windows.UTF16ToString(name[:]), nil
}

func inputDesktopObservation() (hostaccess.Desktop, string) {
	desk, _, err := openInputDesktop.Call(0, 0, 1 /* DESKTOP_READOBJECTS */)
	if desk == 0 {
		return hostaccess.Unknown, probeError("open_input_desktop_err", err)
	}
	defer closeDesktop.Call(desk)
	name, err := queryDesktopName(desk)
	if err != nil {
		return hostaccess.Unknown, probeError("query_desktop_name_err", err)
	}
	return classifyDesktop(name)
}

func classifyDesktop(name string) (hostaccess.Desktop, string) {
	switch {
	case strings.EqualFold(name, "Default"):
		return hostaccess.UserDesktop, ""
	case strings.EqualFold(name, "Winlogon"):
		return hostaccess.LoginScreen, "" // lock, sign-in and UAC secure desktop
	case strings.EqualFold(name, "Screen-saver"):
		return hostaccess.Unknown, "unsupported_desktop=Screen-saver"
	case strings.EqualFold(name, "Disconnect"):
		return hostaccess.Unknown, "unsupported_desktop=Disconnect"
	default:
		return hostaccess.Unknown, "unsupported_desktop=other"
	}
}

// TOKEN_STATISTICS has the same fixed layout for 32-bit and 64-bit callers.
type tokenStatistics struct {
	tokenID, authenticationID windows.LUID
	_                         int64        // ExpirationTime
	_                         [6]uint32    // type, impersonation level, quota and group/privilege counts
	_                         windows.LUID // ModifiedId
}

// LogonSessionInstance binds the primary process token's Windows session and
// logon LUID. Empty means that the host could not verify its target.
func LogonSessionInstance() string {
	return logonSessionInstance(windows.GetCurrentProcessToken(), windows.GetTokenInformation)
}

func logonSessionInstance(token windows.Token, query func(windows.Token, uint32, *byte, uint32, *uint32) error) string {
	var session, size uint32
	const sessionBytes = uint32(unsafe.Sizeof(session))
	if err := query(token, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), sessionBytes, &size); err != nil || size != sessionBytes || session == 0 || session == ^uint32(0) {
		return ""
	}
	var stats tokenStatistics
	const statsBytes = uint32(unsafe.Sizeof(stats))
	size = 0
	if err := query(token, windows.TokenStatistics, (*byte)(unsafe.Pointer(&stats)), statsBytes, &size); err != nil || size != statsBytes || stats.authenticationID == (windows.LUID{}) {
		return ""
	}
	return fmt.Sprintf("%08x-%08x%08x", session, uint32(stats.authenticationID.HighPart), stats.authenticationID.LowPart)
}
