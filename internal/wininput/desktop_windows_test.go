package wininput

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
)

func TestDesktopObservation(t *testing.T) {
	const id = 7
	for _, tc := range []struct {
		name                  string
		console, after, proc  uint32
		err                   error
		beforeName, afterName string
		want                  hostaccess.Desktop
		diag                  string
	}{
		{"ordinary", id, id, id, nil, "Default", "DEFAULT", hostaccess.UserDesktop, ""},
		{"lock sign-in or UAC", id, id, id, nil, "WINLOGON", "Winlogon", hostaccess.LoginScreen, ""},
		{"no console", 0, 0, 0, nil, "", "", hostaccess.Unknown, "console=invalid"},
		{"detached", ^uint32(0), 0, 0, nil, "", "", hostaccess.Unknown, "console=invalid"},
		{"disconnected worker", id, id, 8, nil, "", "", hostaccess.Unknown, "session_mismatch(proc=8,console=7)"},
		{"process query failed", id, id, id, windows.ERROR_ACCESS_DENIED, "", "", hostaccess.Unknown, "process_session_err=5"},
		{"console switched", id, 8, id, nil, "Default", "Default", hostaccess.Unknown, "desktop_switching"},
		{"desktop switched", id, id, id, nil, "Winlogon", "Default", hostaccess.Unknown, "desktop_switching"},
		{"screensaver", id, id, id, nil, "Screen-Saver", "", hostaccess.Unknown, "unsupported_desktop=Screen-saver"},
		{"disconnect", id, id, id, nil, "disconnect", "", hostaccess.Unknown, "unsupported_desktop=Disconnect"},
		{"redacted second observation", id, id, id, nil, "Default", "private-host-name", hostaccess.Unknown, "unsupported_desktop=other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, name := tc.console, tc.beforeName
			console := func() uint32 {
				before := id
				id = tc.after
				return before
			}
			session := func() (uint32, error) { return tc.proc, tc.err }
			desktop := func() (hostaccess.Desktop, string) {
				if name == "" {
					t.Fatal("unexpected desktop probe")
				}
				v := name
				name = tc.afterName
				return classifyDesktop(v)
			}
			got, diag := observeDesktop(console, session, desktop)
			if got != tc.want || diag != tc.diag {
				t.Fatalf("got (%v, %q), want (%v, %q)", got, diag, tc.want, tc.diag)
			}
		})
	}
}

// Opt-in, read-only latency/ABI smoke. Never log session or desktop data.
func BenchmarkOrdinaryDesktopReadOnly(b *testing.B) {
	if os.Getenv("LANDREMOTE_DESKTOP_READONLY_BENCH") != "1" {
		b.Skip("read-only smoke not enabled")
	}
	if !OrdinaryDesktopActive() {
		b.Skip("no eligible desktop")
	}
	for b.Loop() {
		if !OrdinaryDesktopActive() {
			b.Fatal("desktop no longer eligible")
		}
	}
}

// Fill synthetic SDK-shaped buffers. Nothing queries the actual host or prints its identifiers.
func TestLogonSessionInstance(t *testing.T) {
	var session uint32 = 7
	var luid = windows.LUID{LowPart: 2, HighPart: -1}
	var truncated, failed uint32
	query := func(_ windows.Token, class uint32, dest *byte, size uint32, returned *uint32) error {
		if class == failed {
			return windows.ERROR_ACCESS_DENIED
		}
		*returned = size
		switch class {
		case windows.TokenSessionId:
			if size != 4 {
				t.Fatal("invalid session buffer")
			}
			*(*uint32)(unsafe.Pointer(dest)) = session
		case windows.TokenStatistics:
			if size != 56 || unsafe.Offsetof(tokenStatistics{}.authenticationID) != 8 {
				t.Fatal("invalid TOKEN_STATISTICS layout")
			}
			(*tokenStatistics)(unsafe.Pointer(dest)).authenticationID = luid
		default:
			t.Fatal("unexpected token query")
		}
		if class == truncated {
			*returned = size - 1
		}
		return nil
	}
	id := func() string { return logonSessionInstance(0, query) }
	first := id()
	if first == "" || id() != first {
		t.Fatal("unstable instance")
	}
	luid.LowPart++
	second := id()
	if second == "" || first == second {
		t.Fatal("logon replacement reused instance")
	}
	session++
	third := id()
	if third == "" || third == second {
		t.Fatal("different session reused instance")
	}
	for _, class := range []uint32{windows.TokenSessionId, windows.TokenStatistics} {
		truncated, failed = class, 0
		if id() != "" {
			t.Fatal("accepted truncated token information")
		}
		failed, truncated = class, 0
		if id() != "" {
			t.Fatal("accepted failed token query")
		}
	}
	failed = 0
	session = 0
	if id() != "" {
		t.Fatal("accepted session zero")
	}
	session, luid = 7, windows.LUID{}
	if id() != "" {
		t.Fatal("accepted empty authentication LUID")
	}
}
