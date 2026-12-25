package main

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/wininput"
)

// OpenInputDesktop alone can describe the desktop a disconnected session would
// return to. Only attest Default in this process's active physical console;
// a detach, session 0, another session or failed lookup is never eligible.
func residentDesktopState() string {
	var session uint32
	if windows.ProcessIdToSessionId(uint32(os.Getpid()), &session) != nil || session == 0 {
		return hostDesktopUnknown
	}
	var kind hostaccess.Desktop
	state := consoleDesktopState(session, windows.WTSGetActiveConsoleSessionId, func() bool {
		kind = wininput.DesktopKind()
		return kind == hostaccess.UserDesktop || kind == hostaccess.LoginScreen
	})
	if state == hostOrdinaryDesktop && kind == hostaccess.LoginScreen {
		return hostLoginScreen
	}
	return state
}

func consoleDesktopState(session uint32, console func() uint32, ordinary func() bool) string {
	before := console()
	if before == ^uint32(0) {
		return hostDesktopSwitching
	}
	if before != session || session == 0 {
		return hostDesktopUnknown
	}
	ok := ordinary()
	if console() != before {
		return hostDesktopSwitching
	}
	if !ok {
		return hostDesktopUnknown
	}
	return hostOrdinaryDesktop
}

var stationUser32 = windows.NewLazySystemDLL("user32.dll")
var processStation = stationUser32.NewProc("GetProcessWindowStation")
var stationInfo = stationUser32.NewProc("GetUserObjectInformationW")

func interactiveWindowStation() bool {
	h, _, _ := processStation.Call()
	if h == 0 {
		return false
	}
	var name [64]uint16
	var size uint32
	ok, _, _ := stationInfo.Call(h, 2, uintptr(unsafe.Pointer(&name[0])), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&size)))
	return ok != 0 && strings.EqualFold(windows.UTF16ToString(name[:]), "WinSta0")
}

func hostLogonSession() string { return wininput.LogonSessionInstance() }
