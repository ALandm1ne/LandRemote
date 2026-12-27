package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	hostAudioWTSChange     = 0x02b1 // WM_WTSSESSION_CHANGE
	hostAudioPower         = 0x0218 // WM_POWERBROADCAST
	hostAudioDesktopSwitch = 0x0020 // EVENT_SYSTEM_DESKTOPSWITCH
)

// Reuse the two callback thunks for the lifetime of the process. Windows
// callbacks allocated for each grant would never be reclaimed.
var (
	hostAudioWindows     sync.Map // HWND -> func()
	hostAudioHooks       sync.Map // HWINEVENTHOOK -> func()
	hostAudioDesktopProc = windows.NewCallback(hostAudioDesktopEvent)
	hostAudioWindowClass = sync.OnceValue(func() *trayClass {
		instance, _, _ := trayKernel.NewProc("GetModuleHandleW").Call(0)
		wc := &trayClass{Proc: windows.NewCallback(hostAudioWindowEvent), Instance: instance, Name: wide("LandRemoteHostAudioSession")}
		wc.Size = uint32(unsafe.Sizeof(*wc))
		if atom, _, _ := trayUser.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(wc))); atom == 0 {
			return nil
		}
		return wc
	})
)

func hostAudioDesktopEvent(hook, event, hwnd, object, child, thread, timestamp uintptr) uintptr {
	if event == hostAudioDesktopSwitch {
		if revoke, ok := hostAudioHooks.Load(hook); ok {
			revoke.(func())()
		}
	}
	return 0
}

func hostAudioWindowEvent(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case hostAudioWTSChange, hostAudioPower, 0x0011, 0x0016, 0x0010, 0x0002: // query/end session, close, destroy
		if revoke, ok := hostAudioWindows.Load(hwnd); ok {
			revoke.(func())()
		}
		if msg == hostAudioPower {
			return 1
		}
		if msg == hostAudioWTSChange || msg == 0x0010 {
			return 0
		}
	}
	result, _, _ := defProc.Call(hwnd, msg, wparam, lparam)
	return result
}

// revoke synchronously closes admission and must never wait for cleanup.
// Registration completes before the caller starts the identity check.
func watchHostConsole(revoke func()) (stop func(), err error) {
	if revoke == nil {
		return nil, errHostConsole
	}
	ready := make(chan uintptr)
	stopping, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(ready)
		// Out-of-context hooks can reenter the message loop.
		var revoked atomic.Bool
		pumpHostAudioEvents(ready, stopping, func() {
			if revoked.CompareAndSwap(false, true) {
				revoke()
			}
		})
	}()
	hwnd := <-ready
	if hwnd == 0 {
		<-done
		return nil, errHostConsole
	}
	return sync.OnceFunc(func() {
		close(stopping)
		postMessage.Call(hwnd, 0, 0, 0) // WM_NULL wakes the pump immediately.
		<-done
	}), nil
}

func pumpHostAudioEvents(ready chan<- uintptr, stopping <-chan struct{}, revoke func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	wc := hostAudioWindowClass()
	if wc == nil {
		return
	}
	// A hidden top-level window also receives the power broadcasts.
	hwnd, _, _ := trayUser.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(wc.Name)), 0, 0, 0, 0, 0, 0, 0, 0, wc.Instance, 0)
	if hwnd == 0 {
		return
	}
	defer destroyWindow.Call(hwnd)
	hostAudioWindows.Store(hwnd, revoke)
	defer hostAudioWindows.Delete(hwnd)
	if ok, _, _ := audioRegisterSession.Call(hwnd, 1 /* NOTIFY_FOR_ALL_SESSIONS */); ok == 0 {
		return
	}
	defer audioUnregisterSession.Call(hwnd)
	hook, _, _ := trayUser.NewProc("SetWinEventHook").Call(hostAudioDesktopSwitch, hostAudioDesktopSwitch,
		0, hostAudioDesktopProc, 0, 0, 0 /* WINEVENT_OUTOFCONTEXT */)
	if hook == 0 {
		return
	}
	defer trayUser.NewProc("UnhookWinEvent").Call(hook)
	hostAudioHooks.Store(hook, revoke)
	defer hostAudioHooks.Delete(hook)
	ready <- hwnd

	// An unresponsive message thread must also revoke a grant whose WTS
	// snapshots are still arriving. Wake every 50 ms even without traffic.
	expired := make(chan struct{})
	heartbeat := time.AfterFunc(hostAudioLeaseDuration, sync.OnceFunc(func() {
		revoke()
		close(expired)
	}))
	defer func() {
		if !heartbeat.Stop() {
			<-expired
		}
	}()
	wait := trayUser.NewProc("MsgWaitForMultipleObjectsEx")
	peek := trayUser.NewProc("PeekMessageW")
	dispatch := trayUser.NewProc("DispatchMessageW")
	var msg trayMsg
	for {
		select {
		case <-stopping:
			return
		default:
		}
		status, _, _ := wait.Call(0, 0, 50, 0x04ff /* QS_ALLINPUT */, 4 /* MWMO_INPUTAVAILABLE */)
		if status != 0 && status != 258 /* WAIT_TIMEOUT */ {
			revoke()
			return
		}
		if ok, _, _ := peek.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1 /* PM_REMOVE */); ok != 0 {
			if msg.Message == 0x0012 { // WM_QUIT
				revoke()
				return
			}
			dispatch.Call(uintptr(unsafe.Pointer(&msg)))
		}
		if !heartbeat.Reset(hostAudioLeaseDuration) {
			<-expired
			return
		}
	}
}
