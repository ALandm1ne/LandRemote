//go:build windows

package wininput

import (
	"testing"

	"landremote/internal/hostaccess"
)

func TestCertifyTextTargetPolicies(t *testing.T) {
	const (
		mediumRID = 0x2000
		highRID   = 0x3000
	)
	baseID := FocusIdentity{
		Logon:      "logon-1",
		Desktop:    hostaccess.UserDesktop,
		Foreground: 100,
		Child:      101,
		PID:        4242,
		Thread:     77,
		Created:    999,
	}
	baseProbe := func() targetProbe {
		return targetProbe{
			desktopActive: func(logon string) bool { return logon == "logon-1" },
			windowClass: func(hwnd uintptr) (string, bool) {
				if hwnd == 100 {
					return "Notepad", true
				}
				return "Edit", true
			},
			windowStyle: func(uintptr) (uint32, bool) { return 0x50000000, true },
			processInfo: func(uint32) (string, uint32, bool) { return "notepad.exe", mediumRID, true },
			selfAccess:  func() (uint32, bool, bool) { return mediumRID, false, true },
		}
	}

	if !certifyTextTarget(baseID, baseProbe()) {
		t.Fatal("ordinary Notepad edit target should be certified")
	}

	// Reject ES_PASSWORD edit controls.
	p := baseProbe()
	p.windowStyle = func(uintptr) (uint32, bool) { return 0x50000000 | esPassword, true }
	if certifyTextTarget(baseID, p) {
		t.Fatal("password edit field must be rejected")
	}

	// Reject RichEdit password field.
	p = baseProbe()
	p.windowClass = func(hwnd uintptr) (string, bool) {
		if hwnd == 101 {
			return "RichEditD2DPT", true
		}
		return "ApplicationFrameWindow", true
	}
	p.windowStyle = func(uintptr) (uint32, bool) { return esPassword, true }
	if certifyTextTarget(baseID, p) {
		t.Fatal("richedit password field must be rejected")
	}

	// Reject credential dialog window class.
	p = baseProbe()
	p.windowClass = func(uintptr) (string, bool) { return "Credential Dialog Xaml Host", true }
	if certifyTextTarget(baseID, p) {
		t.Fatal("credential dialog class must be rejected")
	}

	// Reject restricted credential/security processes.
	for _, img := range []string{"CredentialUIBroker.exe", "consent.exe", "LogonUI.exe", "LockApp.exe"} {
		p = baseProbe()
		p.processInfo = func(uint32) (string, uint32, bool) { return img, mediumRID, true }
		if certifyTextTarget(baseID, p) {
			t.Fatalf("restricted process %s must be rejected", img)
		}
	}

	// Reject higher-integrity UIPI target when host lacks UIAccess.
	p = baseProbe()
	p.processInfo = func(uint32) (string, uint32, bool) { return "cmd.exe", highRID, true }
	if certifyTextTarget(baseID, p) {
		t.Fatal("elevated target without UIAccess must be rejected")
	}

	// Allow higher-integrity target when host holds UIAccess.
	p.selfAccess = func() (uint32, bool, bool) { return mediumRID, true, true }
	if !certifyTextTarget(baseID, p) {
		t.Fatal("elevated target with UIAccess should be allowed")
	}

	// Reject non-ordinary desktop or inactive logon session.
	badDesktop := baseID
	badDesktop.Desktop = hostaccess.LoginScreen
	if certifyTextTarget(badDesktop, baseProbe()) {
		t.Fatal("login screen desktop must be rejected")
	}
	p = baseProbe()
	p.desktopActive = func(string) bool { return false }
	if certifyTextTarget(baseID, p) {
		t.Fatal("inactive logon desktop must be rejected")
	}

	// Fail closed when process info cannot be queried.
	p = baseProbe()
	p.processInfo = func(uint32) (string, uint32, bool) { return "", 0, false }
	if certifyTextTarget(baseID, p) {
		t.Fatal("unreadable process info must fail closed")
	}
}
