package wininput

import (
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
)

const loginDesktopAccess uint32 = 0x400001cf

type mouseInput struct {
	X, Y              int32
	Data, Flags, Time uint32
	Extra             uintptr
}
type keyboardInput struct {
	VK, Scan    uint16
	Flags, Time uint32
	Extra       uintptr
}

// The Win32 union is aligned to ULONG_PTR (40-byte INPUT on x64; 28 on x86).
type nativeInput struct {
	Type  uint32
	Union mouseInput
}

func nativeRecords(actions []Action) []nativeInput {
	records := make([]nativeInput, len(actions))
	fillNativeRecords(records, actions)
	return records
}

func fillNativeRecords(records []nativeInput, actions []Action) {
	for i, a := range actions {
		r := &records[i]
		*r = nativeInput{Type: a.Type}
		if a.Type == keyboard {
			k := (*keyboardInput)(unsafe.Pointer(&r.Union))
			k.VK, k.Scan, k.Flags = a.VK, a.Scan, a.Flags
		} else {
			r.Union = mouseInput{X: a.X, Y: a.Y, Data: a.Data, Flags: a.Flags}
		}
	}
}

// Only the host's explicit interactive desktop-control path constructs this
// backend. Neither package initialization nor any test resolves this syscall.
func NewSendInput() *SendInputDevice { return newOrdinaryDevice(OrdinaryDesktopActive) }

// A mobile device can never acquire the Winlogon worker, including during
// release retries after the original session grant has gone away.
func NewMobileSendInput(logon string) *SendInputDevice {
	return newOrdinaryDevice(func() bool { return MobileDesktopActive(logon) })
}
func newOrdinaryDevice(ordinary func() bool) *SendInputDevice {
	procSendInput := user32.NewProc("SendInput")
	state := user32.NewProc("GetKeyState")
	return ordinarySendInput(ordinary, func(in []nativeInput) uintptr {
		sent, _, _ := procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
		runtime.KeepAlive(in)
		return sent
	}, func(vk uintptr) uintptr {
		v, _, _ := state.Call(vk)
		return v
	})
}

type desktopSendInputOps struct {
	submit               func([]nativeInput) uintptr
	gameOwner            func() bool
	keyState             func(uintptr) uintptr
	currentThreadDesktop func() uintptr
	inputDesktopActive   func(uintptr) bool
	openInputDesktop     func(access uint32) uintptr
	desktopName          func(desk uintptr) (string, bool)
	setThreadDesktop     func(desk uintptr) bool
	closeDesktop         func(desk uintptr)
}

// NewDesktopSendInput targets Winlogon (lock, sign-in or UAC secure desktop)
// only while allowLogin authorizes it and DesktopKind confirms the target.
func NewDesktopSendInput(allowLogin func() bool) *SendInputDevice {
	if allowLogin == nil {
		return NewSendInput()
	}
	return newDesktopSendInput(nil, allowLogin)
}

// NewAuthorizedDesktopSendInput binds every operation to the grant's desktop.
// The callback returns Unknown while there is no active grant.
func NewAuthorizedDesktopSendInput(authorizedDesktop func() hostaccess.Desktop) *SendInputDevice {
	if authorizedDesktop == nil {
		return NewSendInputWithSubmit(nil)
	}
	return newDesktopSendInput(authorizedDesktop, nil)
}

func newDesktopSendInput(authorizedDesktop func() hostaccess.Desktop, allowLogin func() bool) *SendInputDevice {
	procSendInput := user32.NewProc("SendInput")
	procKeyState := user32.NewProc("GetKeyState")
	procGetThreadDesktop := user32.NewProc("GetThreadDesktop")
	procSetThreadDesktop := user32.NewProc("SetThreadDesktop")
	session, sessionErr := processSessionID()
	var logon string
	if authorizedDesktop != nil {
		logon = LogonSessionInstance()
	}
	return desktopSendInput(DesktopKind, authorizedDesktop, allowLogin, desktopSendInputOps{
		gameOwner: func() bool {
			// Resolve the procedure before the Host's final commit gate.
			return logon != "" && LogonSessionInstance() == logon && procSendInput.Find() == nil
		},
		submit: func(in []nativeInput) uintptr {
			sent, _, _ := procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
			runtime.KeepAlive(in)
			return sent
		},
		keyState: func(vk uintptr) uintptr {
			v, _, _ := procKeyState.Call(vk)
			return v
		},
		currentThreadDesktop: func() uintptr {
			h, _, _ := procGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
			return h
		},
		inputDesktopActive: func(desk uintptr) bool {
			if desk == 0 || sessionErr != nil || session == 0 || session == ^uint32(0) || windows.WTSGetActiveConsoleSessionId() != session {
				return false
			}
			var active, size uint32
			ok, _, _ := objectInfo.Call(desk, 6 /* UOI_IO */, uintptr(unsafe.Pointer(&active)), unsafe.Sizeof(active), uintptr(unsafe.Pointer(&size)))
			return ok != 0 && active != 0
		},
		openInputDesktop: func(access uint32) uintptr {
			h, _, _ := openInputDesktop.Call(0, 0, uintptr(access))
			return h
		},
		desktopName: func(desk uintptr) (string, bool) {
			name, err := queryDesktopName(desk)
			return name, err == nil
		},
		setThreadDesktop: func(desk uintptr) bool {
			ok, _, _ := procSetThreadDesktop.Call(desk)
			return ok != 0
		},
		closeDesktop: func(desk uintptr) {
			if desk != 0 {
				_, _, _ = closeDesktop.Call(desk)
			}
		},
	})
}

func ordinarySendInput(ordinary func() bool, submit func([]nativeInput) uintptr, keyState func(uintptr) uintptr) *SendInputDevice {
	d := NewSendInputWithSubmit(func(actions []Action) error {
		in := nativeRecords(actions)
		if len(in) == 0 {
			return nil
		}
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if !ordinary() || submit(in) != uintptr(len(in)) || !ordinary() {
			return input.ErrDevice
		}
		return nil
	})
	// This is a calling-thread snapshot, not a global LED query. In particular,
	// a successful SendInput does not synchronize this worker's input queue.
	// GetAsyncKeyState's low bit is "pressed since last call", not "toggled".
	d.readLocks = func() (input.LockKeys, error) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if !ordinary() {
			return 0, input.ErrDevice
		}
		var bits input.LockKeys
		for i, vk := range [...]uintptr{0x14, 0x90, 0x91} {
			v := keyState(vk)
			bits |= input.LockKeys(v&1) << i
		}
		if !ordinary() {
			return 0, input.ErrDevice
		}
		return bits, nil
	}
	return d
}

// Calls into an input.Device are serialized by Host. A nil request asks the
// worker to restore its previous desktop before the caller continues.
type winlogonWorker struct {
	thread  *winlogonThread
	ops     desktopSendInputOps
	kind    func() hostaccess.Desktop
	allowed func() bool
	idle    time.Duration
}

type winlogonThread struct {
	request chan func() bool
	success chan struct{}
	done    chan struct{}
	ok      bool // terminal result, published by closing done
}

func (w *winlogonWorker) call(fn func() bool) bool {
	t := w.thread
	if t != nil {
		select {
		case t.request <- fn:
		case <-t.done: // idle timeout won the race with this request
			w.thread = nil
			if !t.ok {
				return false
			}
			t = nil
		}
	}
	if t == nil {
		if fn == nil {
			return true
		}
		if w.allowed == nil || !w.allowed() || w.kind() != hostaccess.LoginScreen {
			return false
		}
		t = &winlogonThread{request: make(chan func() bool), success: make(chan struct{}), done: make(chan struct{})}
		w.thread = t
		go w.serve(t, fn)
	}
	select {
	case <-t.success:
		return true
	case <-t.done:
		w.thread = nil
		return t.ok
	}
}

// Go parks the startup thread when a locked goroutine exits on it. Use a
// different thread so a failed restore always permits post-exit handle cleanup.
var startupThreadID = windows.GetCurrentThreadId()

func (w *winlogonWorker) serve(t *winlogonThread, fn func() bool) {
	runtime.LockOSThread()
	if windows.GetCurrentThreadId() == startupThreadID {
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			close(ready)
			w.serveLocked(t, fn)
		}()
		<-ready
		runtime.UnlockOSThread()
		return
	}
	w.serveLocked(t, fn)
}

func (w *winlogonWorker) serveLocked(t *winlogonThread, fn func() bool) {
	restored := true
	defer func() {
		if restored {
			runtime.UnlockOSThread()
		}
		close(t.done)
	}()
	ops := w.ops
	prev := ops.currentThreadDesktop()
	if prev == 0 {
		return
	}
	desk := ops.openInputDesktop(loginDesktopAccess)
	if desk == 0 {
		return
	}
	var thread windows.Handle
	defer func() {
		closeHandles := func() {
			ops.closeDesktop(desk)
			if thread != 0 {
				windows.CloseHandle(thread)
			}
		}
		if restored {
			closeHandles()
			return
		}
		// CloseDesktop fails while a live thread still has this handle assigned.
		go func() {
			windows.WaitForSingleObject(thread, windows.INFINITE)
			closeHandles()
		}()
	}()
	name, ok := ops.desktopName(desk)
	if !ok || !strings.EqualFold(name, "Winlogon") {
		return
	}
	thread, err := windows.OpenThread(windows.SYNCHRONIZE, false, windows.GetCurrentThreadId())
	if err != nil || !ops.setThreadDesktop(desk) {
		return
	}
	defer func() {
		restored = ops.setThreadDesktop(prev)
		t.ok = t.ok && restored
	}()
	active := func() bool { return ops.inputDesktopActive(desk) && w.allowed() }
	timer := time.NewTimer(w.idle)
	defer timer.Stop()
	for fn != nil {
		if !active() || !fn() || !active() {
			return
		}
		t.success <- struct{}{}
		timer.Reset(w.idle)
		select {
		case fn = <-t.request:
		case <-timer.C:
			fn = nil
		}
	}
	t.ok = true
}

func desktopSendInput(
	desktopKind func() hostaccess.Desktop,
	authorizedDesktop func() hostaccess.Desktop,
	allowLogin func() bool,
	ops desktopSendInputOps,
) *SendInputDevice {
	target := authorizedDesktop
	if target == nil {
		target = desktopKind
	} else {
		allowLogin = func() bool { return authorizedDesktop() == hostaccess.LoginScreen }
	}
	worker := winlogonWorker{ops: ops, kind: desktopKind, allowed: allowLogin, idle: 2 * time.Second}
	run := func(game bool, fn func() bool) bool {
		kind := target()
		if kind == hostaccess.LoginScreen {
			return !game && worker.call(fn)
		}
		if !worker.call(nil) || kind != hostaccess.UserDesktop {
			return false
		}
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if desktopKind() != hostaccess.UserDesktop {
			return false
		}
		desk := ops.currentThreadDesktop()
		active := func() bool {
			return (!game || ops.gameOwner()) && ops.inputDesktopActive(desk) && (authorizedDesktop == nil || authorizedDesktop() == hostaccess.UserDesktop)
		}
		return active() && fn() && active()
	}
	d := NewSendInputWithSubmit(func(actions []Action) error {
		in := nativeRecords(actions)
		if len(in) != 0 && !run(false, func() bool { return ops.submit(in) == uintptr(len(in)) }) {
			return input.ErrDevice
		}
		return nil
	})
	if authorizedDesktop != nil && ops.gameOwner != nil {
		var records [3]nativeInput
		d.game.submit = func(actions []Action, claim func() bool, down *bool) bool {
			in := records[:len(actions)]
			fillNativeRecords(in, actions)
			return run(true, func() bool {
				if !claim() {
					return false
				}
				// The prefix may be unknown on a short write, panic or loss
				// of authorization while inside USER. Track possible Downs
				// only after the claim, before entering the native API.
				if down != nil {
					*down, d.game.held = true, true
				}
				return len(in) == 0 || ops.submit(in) == uintptr(len(in))
			})
		}
	}
	d.readLocks = func() (input.LockKeys, error) {
		var bits input.LockKeys
		if !run(false, func() bool {
			for i, vk := range [...]uintptr{0x14, 0x90, 0x91} {
				bits |= input.LockKeys(ops.keyState(vk)&1) << i
			}
			return true
		}) {
			return 0, input.ErrDevice
		}
		return bits, nil
	}
	d.detach = func() bool { return worker.call(nil) }
	return d
}
