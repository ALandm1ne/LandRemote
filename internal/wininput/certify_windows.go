//go:build windows

package wininput

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
)

const (
	gwlStyle   = ^uintptr(15) // GWL_STYLE (-16)
	esPassword = 0x0020       // ES_PASSWORD
)

var (
	getClassNameW   = user32.NewProc("GetClassNameW")
	getWindowLongW  = user32.NewProc("GetWindowLongW")
	selfAccessOnce  sync.Once
	selfIntegrity   uint32
	selfHasUIAccess bool
	selfAccessOK    bool
)

type targetProbe struct {
	desktopActive func(logon string) bool
	windowClass   func(hwnd uintptr) (string, bool)
	windowStyle   func(hwnd uintptr) (uint32, bool)
	processInfo   func(pid uint32) (imageBase string, integrityRID uint32, ok bool)
	selfAccess    func() (integrityRID uint32, uiAccess bool, ok bool)
}

// DefaultTextTargetCertification returns a production Windows text target
// certifier that verifies ordinary-desktop liveness, rejects password edits
// and credential/security dialogs, and checks UIPI integrity compatibility.
func DefaultTextTargetCertification() TargetCertification {
	p := targetProbe{
		desktopActive: MobileDesktopActive,
		windowClass:   queryWindowClass,
		windowStyle:   queryWindowStyle,
		processInfo:   queryProcessAccessInfo,
		selfAccess:    currentProcessAccess,
	}
	return func(id FocusIdentity) bool {
		return certifyTextTarget(id, p)
	}
}

func certifyTextTarget(id FocusIdentity, p targetProbe) bool {
	if id.Logon == "" || id.Desktop != hostaccess.UserDesktop || id.Foreground == 0 || id.Child == 0 || id.PID == 0 || id.Thread == 0 || id.Created == 0 {
		return false
	}
	if p.desktopActive == nil || !p.desktopActive(id.Logon) {
		return false
	}
	fgClass, fgOK := p.windowClass(id.Foreground)
	if !fgOK || isRestrictedWindowClass(fgClass) {
		return false
	}
	childClass := fgClass
	if id.Child != id.Foreground {
		var ok bool
		childClass, ok = p.windowClass(id.Child)
		if !ok || isRestrictedWindowClass(childClass) {
			return false
		}
	}
	if isEditControlClass(childClass) {
		style, ok := p.windowStyle(id.Child)
		if !ok || style&esPassword != 0 {
			return false
		}
	}
	imageBase, targetRID, ok := p.processInfo(id.PID)
	if !ok || isRestrictedProcessImage(imageBase) {
		return false
	}
	selfRID, uiAccess, selfOK := p.selfAccess()
	if !selfOK {
		return false
	}
	if targetRID > selfRID && !uiAccess {
		return false
	}
	return true
}

func isEditControlClass(className string) bool {
	upper := strings.ToUpper(strings.TrimSpace(className))
	return upper == "EDIT" || strings.HasPrefix(upper, "RICHEDIT")
}

func isRestrictedWindowClass(className string) bool {
	switch strings.ToLower(strings.TrimSpace(className)) {
	case "", "credential dialog xaml host", "creddialog", "lockscreencontrollerproxywindow":
		return true
	default:
		return false
	}
}

func isRestrictedProcessImage(imageBase string) bool {
	switch strings.ToLower(strings.TrimSpace(imageBase)) {
	case "", "credentialuibroker.exe", "consent.exe", "logonui.exe", "lockapp.exe":
		return true
	default:
		return false
	}
}

func queryWindowClass(hwnd uintptr) (string, bool) {
	if hwnd == 0 {
		return "", false
	}
	var buf [128]uint16
	n, _, _ := getClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	runtime.KeepAlive(&buf)
	if n == 0 || int(n) >= len(buf) {
		return "", false
	}
	return windows.UTF16ToString(buf[:n]), true
}

func queryWindowStyle(hwnd uintptr) (uint32, bool) {
	if hwnd == 0 {
		return 0, false
	}
	style, _, err := getWindowLongW.Call(hwnd, gwlStyle)
	if style == 0 && err != windows.ERROR_SUCCESS {
		return 0, false
	}
	return uint32(style), true
}

func queryProcessAccessInfo(pid uint32) (string, uint32, bool) {
	if pid == 0 {
		return "", 0, false
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", 0, false
	}
	defer windows.CloseHandle(proc)

	var buf [windows.MAX_LONG_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(proc, 0, &buf[0], &size); err != nil || size == 0 {
		return "", 0, false
	}
	imageBase := filepath.Base(windows.UTF16ToString(buf[:size]))

	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
		return "", 0, false
	}
	defer tok.Close()

	rid, ok := tokenIntegrityRID(tok)
	if !ok {
		return "", 0, false
	}
	return imageBase, rid, true
}

func currentProcessAccess() (uint32, bool, bool) {
	selfAccessOnce.Do(func() {
		var tok windows.Token
		if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
			return
		}
		defer tok.Close()
		rid, ok := tokenIntegrityRID(tok)
		if !ok {
			return
		}
		var uiAccess uint32
		var outLen uint32
		if err := windows.GetTokenInformation(tok, windows.TokenUIAccess, (*byte)(unsafe.Pointer(&uiAccess)), uint32(unsafe.Sizeof(uiAccess)), &outLen); err == nil {
			selfHasUIAccess = uiAccess != 0
		}
		selfIntegrity = rid
		selfAccessOK = true
	})
	return selfIntegrity, selfHasUIAccess, selfAccessOK
}

func tokenIntegrityRID(tok windows.Token) (uint32, bool) {
	var needed uint32
	err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &needed)
	if err != windows.ERROR_INSUFFICIENT_BUFFER || needed == 0 {
		return 0, false
	}
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], needed, &needed); err != nil {
		return 0, false
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	if label.Label.Sid == nil {
		return 0, false
	}
	count := label.Label.Sid.SubAuthorityCount()
	if count == 0 {
		return 0, false
	}
	rid := label.Label.Sid.SubAuthority(uint32(count - 1))
	runtime.KeepAlive(buf)
	return rid, true
}
