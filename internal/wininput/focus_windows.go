package wininput

import (
	"context"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
)

var (
	foregroundWindow = user32.NewProc("GetForegroundWindow")
	guiThreadInfo    = user32.NewProc("GetGUIThreadInfo")
	windowProcess    = user32.NewProc("GetWindowThreadProcessId")
	focusHooks       sync.Map
	focusCallback    = windows.NewCallback(func(h, event, hwnd, obj, child, thread, at uintptr) uintptr {
		if o, ok := focusHooks.Load(h); ok {
			o.(*FocusObserver).invalidate()
		}
		return 0
	})
)

type guiInfo struct {
	Size, Flags                               uint32
	Active, Focus, Capture, Menu, Move, Caret uintptr
	Rect                                      [4]int32
}

func readFocus(logon string) FocusIdentity {
	if !MobileDesktopActive(logon) {
		return FocusIdentity{}
	}
	hwnd, _, _ := foregroundWindow.Call()
	var pid, childPID uint32
	tid, _, _ := windowProcess.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	var info guiInfo
	info.Size = uint32(unsafe.Sizeof(info))
	ok, _, _ := guiThreadInfo.Call(tid, uintptr(unsafe.Pointer(&info)))
	if ok == 0 || hwnd == 0 || tid == 0 || info.Active != hwnd || info.Focus == 0 {
		return FocusIdentity{}
	}
	childThread, _, _ := windowProcess.Call(info.Focus, uintptr(unsafe.Pointer(&childPID)))
	if childThread != tid || childPID != pid {
		return FocusIdentity{}
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return FocusIdentity{}
	}
	defer windows.CloseHandle(process)
	var created, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &created, &exit, &kernel, &user) != nil || !MobileDesktopActive(logon) {
		return FocusIdentity{}
	}
	return FocusIdentity{Logon: logon, Desktop: hostaccess.UserDesktop, Foreground: hwnd, Child: info.Focus, Thread: uint32(tid), PID: pid, Created: uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)}
}

// Out-of-context hooks require a message pump on the installing thread.
// Invalidate even on an A -> B -> A excursion between two samples.
func (o *FocusObserver) Watch(ctx context.Context, logon string, certify TargetCertification) {
	if certify == nil {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer o.invalidate()
	hook, unhook, peek := user32.NewProc("SetWinEventHook"), user32.NewProc("UnhookWinEvent"), user32.NewProc("PeekMessageW")
	for _, event := range []uintptr{3, 0x8005, 0x0020} { // foreground, object focus, desktop switch
		h, _, _ := hook.Call(event, event, 0, focusCallback, 0, 0, 0)
		if h == 0 {
			return
		}
		focusHooks.Store(h, o)
		defer focusHooks.Delete(h)
		defer unhook.Call(h)
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var sample time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			var msg [8]uintptr
			peek.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0, 1)
			if !now.Before(sample) {
				sample = now.Add(100 * time.Millisecond)
				o.Observe(now, readFocus(logon), certify)
			}
		}
	}
}
func (o *FocusObserver) Matches(logon string, generation uint64, certify TargetCertification) bool {
	if generation == 0 || o.Current(time.Now()) != generation {
		return false
	}
	id := readFocus(logon)
	if certify == nil || !certify(id) {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.valid(time.Now()) && o.current == id && o.generation == generation
}
