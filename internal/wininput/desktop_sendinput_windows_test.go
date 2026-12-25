package wininput

import (
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

func TestOrdinaryInputDesktopGate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after hostaccess.Desktop
		sent          uintptr
		ok            bool
	}{
		{"ordinary", hostaccess.UserDesktop, hostaccess.UserDesktop, 1, true},
		{"lock", hostaccess.LoginScreen, hostaccess.LoginScreen, 1, false},
		{"unclassified", hostaccess.Unknown, hostaccess.Unknown, 1, false},
		{"switch during submit", hostaccess.UserDesktop, hostaccess.LoginScreen, 1, false},
		{"short write", hostaccess.UserDesktop, hostaccess.UserDesktop, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desktop := tc.before
			var submissions, reads int
			d := ordinarySendInput(func() bool { return desktop == hostaccess.UserDesktop },
				func([]nativeInput) uintptr { submissions++; desktop = tc.after; return tc.sent },
				func(uintptr) uintptr { reads++; desktop = tc.after; return 1 })
			if err := d.submit([]Action{{Type: keyboard}}); (err == nil) != tc.ok || err != nil && err != input.ErrDevice {
				t.Fatalf("submission: %v", err)
			}
			desktop = tc.before
			bits, err := d.readLocks()
			if tc.before != hostaccess.UserDesktop && (submissions != 0 || reads != 0) {
				t.Fatal("called backend on ineligible desktop")
			}
			if tc.before == hostaccess.UserDesktop && tc.after == hostaccess.UserDesktop {
				if bits != 7 || err != nil {
					t.Fatalf("ordinary lock state = %d, %v", bits, err)
				}
			} else if bits != 0 || err != input.ErrDevice {
				t.Fatal("returned ineligible lock state")
			}
		})
	}
}

func TestDesktopSendInputAuthorizedLoginScreenAndGuards(t *testing.T) {
	const (
		prevDesk uintptr = 0x10
		winlDesk uintptr = 0x20
	)
	for _, tc := range []struct {
		name         string
		before       hostaccess.Desktop
		after        hostaccess.Desktop
		allowBefore  bool
		allowAfter   bool
		openAccessOK bool
		openedName   string
		setWinlogon  bool
		restorePrev  bool
		sent         uintptr
		wantOK       bool
		wantSetCalls []uintptr
		wantSubmits  int
		wantCloses   int
	}{
		{
			name:        "ordinary desktop bypasses SetThreadDesktop",
			before:      hostaccess.UserDesktop,
			after:       hostaccess.UserDesktop,
			allowBefore: false,
			allowAfter:  false,
			sent:        1,
			wantOK:      true,
			wantSubmits: 1,
			wantCloses:  0,
		},
		{
			name:         "login screen denied when UnattendedLogin false",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  false,
			allowAfter:   false,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSubmits:  0,
			wantCloses:   0,
		},
		{
			name:         "login screen authorized switches to Winlogon and restores",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       true,
			wantSetCalls: []uintptr{winlDesk, prevDesk},
			wantSubmits:  1,
			wantCloses:   1,
		},
		{
			name:         "login screen rejects mismatched UOI_NAME",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Default",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSubmits:  0,
			wantCloses:   1,
		},
		{
			name:         "login screen rejects SetThreadDesktop failure",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  false,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSetCalls: []uintptr{winlDesk},
			wantSubmits:  0,
			wantCloses:   1,
		},
		{
			name:         "login screen rejects mid-submit desktop switch and restores",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.UserDesktop,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSetCalls: []uintptr{winlDesk, prevDesk},
			wantSubmits:  1,
			wantCloses:   1,
		},
		{
			name:         "login screen rejects mid-submit revocation and restores",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  true,
			allowAfter:   false,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSetCalls: []uintptr{winlDesk, prevDesk},
			wantSubmits:  1,
			wantCloses:   1,
		},
		{
			name:         "login screen fails closed when restore fails",
			before:       hostaccess.LoginScreen,
			after:        hostaccess.LoginScreen,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  false,
			sent:         1,
			wantOK:       false,
			wantSetCalls: []uintptr{winlDesk, prevDesk},
			wantSubmits:  1,
			wantCloses:   1,
		},
		{
			name:         "unknown desktop never touches OpenInputDesktop or SendInput",
			before:       hostaccess.Unknown,
			after:        hostaccess.Unknown,
			allowBefore:  true,
			allowAfter:   true,
			openAccessOK: true,
			openedName:   "Winlogon",
			setWinlogon:  true,
			restorePrev:  true,
			sent:         1,
			wantOK:       false,
			wantSubmits:  0,
			wantCloses:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desktop := tc.before
			allow := tc.allowBefore
			var setCalls []uintptr
			var submits, closes, reads int
			var gotAccess uint32
			closed := make(chan struct{}, 2)

			ops := desktopSendInputOps{
				submit: func([]nativeInput) uintptr {
					submits++
					desktop = tc.after
					allow = tc.allowAfter
					return tc.sent
				},
				keyState: func(uintptr) uintptr {
					reads++
					desktop = tc.after
					allow = tc.allowAfter
					return 1
				},
				currentThreadDesktop: func() uintptr { return prevDesk },
				inputDesktopActive: func(desk uintptr) bool {
					return desk == winlDesk && desktop == hostaccess.LoginScreen || desk == prevDesk && desktop == hostaccess.UserDesktop
				},
				openInputDesktop: func(access uint32) uintptr {
					gotAccess = access
					if !tc.openAccessOK {
						return 0
					}
					return winlDesk
				},
				desktopName: func(desk uintptr) (string, bool) {
					if desk != winlDesk {
						return "", false
					}
					return tc.openedName, true
				},
				setThreadDesktop: func(desk uintptr) bool {
					setCalls = append(setCalls, desk)
					if desk == winlDesk {
						return tc.setWinlogon
					}
					return tc.restorePrev
				},
				closeDesktop: func(desk uintptr) {
					if desk == winlDesk {
						closes++
						closed <- struct{}{}
					}
				},
			}

			d := desktopSendInput(func() hostaccess.Desktop { return desktop }, nil, func() bool { return allow }, ops)
			err := d.submit([]Action{{Type: keyboard}})
			// A successful request holds Winlogon until detach. Restore errors now
			// surface at that boundary, and the handle closes after thread exit.
			if !d.detach() {
				err = input.ErrDevice
			}
			if tc.wantCloses != 0 {
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("desktop handle was not closed")
				}
			}
			if (err == nil) != tc.wantOK || (err != nil && err != input.ErrDevice) {
				t.Fatalf("submit err=%v wantOK=%t", err, tc.wantOK)
			}
			if submits != tc.wantSubmits {
				t.Fatalf("submits=%d want=%d", submits, tc.wantSubmits)
			}
			if closes != tc.wantCloses {
				t.Fatalf("closes=%d want=%d", closes, tc.wantCloses)
			}
			if !slices.Equal(setCalls, tc.wantSetCalls) {
				t.Fatalf("setCalls=%v want=%v", setCalls, tc.wantSetCalls)
			}
			if tc.wantCloses > 0 && gotAccess != loginDesktopAccess {
				t.Fatalf("OpenInputDesktop access=0x%x want=0x%x", gotAccess, loginDesktopAccess)
			}

			// Verify readLocks enforces the same desktop switch & guards.
			desktop = tc.before
			allow = tc.allowBefore
			setCalls = nil
			closes = 0
			reads = 0
			bits, lockErr := d.readLocks()
			if !d.detach() {
				bits, lockErr = 0, input.ErrDevice
			}
			if tc.wantOK {
				if lockErr != nil || bits != 7 {
					t.Fatalf("readLocks = (%d, %v), want (7, nil)", bits, lockErr)
				}
			} else if lockErr != input.ErrDevice || bits != 0 {
				t.Fatalf("readLocks = (%d, %v), want (0, ErrDevice)", bits, lockErr)
			}
		})
	}
}

func TestDesktopSendInputRejectsGrantDesktopMismatch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		granted, live hostaccess.Desktop
	}{
		{"unlock", hostaccess.LoginScreen, hostaccess.UserDesktop},
		{"lock", hostaccess.UserDesktop, hostaccess.LoginScreen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var submits, opens, reads int
			d := desktopSendInput(
				func() hostaccess.Desktop { return tc.live },
				func() hostaccess.Desktop { return tc.granted }, nil,
				desktopSendInputOps{
					submit:               func([]nativeInput) uintptr { submits++; return 1 },
					currentThreadDesktop: func() uintptr { return 1 },
					openInputDesktop:     func(uint32) uintptr { opens++; return 0 },
					keyState:             func(uintptr) uintptr { reads++; return 1 },
				})
			if err := d.Apply(input.Event{Kind: input.Key, Code: 4, Down: true}); err != input.ErrDevice {
				t.Fatalf("submission error = %v", err)
			}
			if _, err := d.readLocks(); err != input.ErrDevice {
				t.Fatalf("lock state error = %v", err)
			}
			if submits != 0 || opens != 0 || reads != 0 {
				t.Fatalf("mismatched grant reached native calls: submits = %d, opens = %d, reads = %d", submits, opens, reads)
			}
		})
	}
}

func TestWinlogonWorkerReuseAndDesktopTransitions(t *testing.T) {
	for _, next := range []hostaccess.Desktop{hostaccess.UserDesktop, hostaccess.Unknown} {
		live, grant := hostaccess.LoginScreen, hostaccess.LoginScreen
		var switches []uintptr
		var probes, opens, closes, moves, reads int
		var attachedThread uint32
		sameThread := true
		d := desktopSendInput(func() hostaccess.Desktop { probes++; return live },
			func() hostaccess.Desktop { return grant }, nil, desktopSendInputOps{
				currentThreadDesktop: func() uintptr { return 1 },
				openInputDesktop:     func(uint32) uintptr { opens++; return 2 },
				desktopName:          func(uintptr) (string, bool) { return "Winlogon", true },
				inputDesktopActive: func(desk uintptr) bool {
					return (desk == 2 && live == hostaccess.LoginScreen) || (desk == 1 && live == hostaccess.UserDesktop)
				},
				setThreadDesktop: func(desk uintptr) bool {
					switches = append(switches, desk)
					if desk == 2 {
						attachedThread = windows.GetCurrentThreadId()
					} else {
						sameThread = sameThread && windows.GetCurrentThreadId() == attachedThread
					}
					return true
				},
				closeDesktop: func(uintptr) { closes++ },
				submit: func([]nativeInput) uintptr {
					if live == hostaccess.LoginScreen {
						sameThread = sameThread && windows.GetCurrentThreadId() == attachedThread
					} else if closes != 1 {
						return 0
					}
					moves++
					return 1
				},
				keyState: func(uintptr) uintptr {
					sameThread = sameThread && windows.GetCurrentThreadId() == attachedThread
					reads++
					return 1
				},
			})
		move := input.Event{Kind: input.Absolute, X: 75, Y: 40}
		for range 16 {
			if err := d.Apply(move); err != nil {
				t.Fatal(err)
			}
		}
		if bits, err := d.readLocks(); bits != 7 || err != nil {
			t.Fatalf("locks = %d, %v", bits, err)
		}
		if probes != 1 || opens != 1 || closes != 0 || reads != 3 || moves != 16 || !slices.Equal(switches, []uintptr{2}) {
			t.Fatalf("Winlogon burst: probes=%d opens=%d closes=%d moves=%d reads=%d switches=%v", probes, opens, closes, moves, reads, switches)
		}
		grant = next
		if next == hostaccess.UserDesktop {
			live = next
		}
		err := d.Apply(move)
		if next == hostaccess.UserDesktop && (err != nil || moves != 17 || probes != 2) ||
			next == hostaccess.Unknown && (err != input.ErrDevice || moves != 16) ||
			closes != 1 || !sameThread || !slices.Equal(switches, []uintptr{2, 1}) {
			t.Fatalf("transition to %v: err=%v closes=%d probes=%d moves=%d sameThread=%t switches=%v", next, err, closes, probes, moves, sameThread, switches)
		}
	}
}

func TestWinlogonWorkerIdleAndFailedRestore(t *testing.T) {
	for _, restore := range []bool{true, false} {
		closed := make(chan struct{}, 1)
		var thread windows.Handle
		w := winlogonWorker{idle: 20 * time.Millisecond, kind: func() hostaccess.Desktop { return hostaccess.LoginScreen },
			allowed: func() bool { return true }, ops: desktopSendInputOps{
				currentThreadDesktop: func() uintptr { return 1 },
				openInputDesktop:     func(uint32) uintptr { return 2 },
				desktopName:          func(uintptr) (string, bool) { return "Winlogon", true },
				inputDesktopActive:   func(uintptr) bool { return true },
				setThreadDesktop:     func(desk uintptr) bool { return desk == 2 || restore },
				closeDesktop:         func(uintptr) { closed <- struct{}{} },
			}}
		if !w.call(func() bool {
			var err error
			thread, err = windows.OpenThread(windows.SYNCHRONIZE, false, windows.GetCurrentThreadId())
			return err == nil
		}) {
			t.Fatal("worker failed to attach")
		}
		defer windows.CloseHandle(thread)
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("idle worker kept its desktop")
		}
		if w.call(nil) != restore {
			t.Fatalf("idle detach result, restore=%v", restore)
		}
		if !restore {
			if status, err := windows.WaitForSingleObject(thread, 0); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("tainted thread still running: status=%d err=%v", status, err)
			}
		}
	}
}

func TestDesktopSendInputOrdinaryMidSubmitChange(t *testing.T) {
	for _, change := range []string{"grant", "desktop"} {
		t.Run(change, func(t *testing.T) {
			live, granted := hostaccess.UserDesktop, hostaccess.UserDesktop
			var probes, submits int
			d := desktopSendInput(func() hostaccess.Desktop { probes++; return live },
				func() hostaccess.Desktop { return granted }, nil, desktopSendInputOps{
					currentThreadDesktop: func() uintptr { return 1 },
					inputDesktopActive:   func(desk uintptr) bool { return desk == 1 && live == hostaccess.UserDesktop },
					submit: func([]nativeInput) uintptr {
						submits++
						if change == "grant" {
							granted = hostaccess.Unknown
						} else {
							live = hostaccess.LoginScreen
						}
						return 1
					},
				})
			if err := d.Apply(input.Event{Kind: input.Absolute}); err != input.ErrDevice || probes != 1 || submits != 1 {
				t.Fatalf("err=%v full desktop probes=%d submissions=%d", err, probes, submits)
			}
		})
	}
}
