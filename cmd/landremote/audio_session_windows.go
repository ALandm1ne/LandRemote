//go:build windows

package main

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	audioWTS               = windows.NewLazySystemDLL("wtsapi32.dll")
	audioQuerySession      = audioWTS.NewProc("WTSQuerySessionInformationW")
	audioRegisterSession   = audioWTS.NewProc("WTSRegisterSessionNotification")
	audioUnregisterSession = audioWTS.NewProc("WTSUnRegisterSessionNotification")
)

// Only read the validated numeric prefix of WTSINFOEXW, Level 1. Older
// MinGW headers lack this declaration. The amd64 offsets are asserted on Zig.
type audioSessionInfo struct {
	Level, _         uint32
	ID, State, Flags uint32
}

func audioSessionActive(id uint32) bool {
	const sessionInfoEx = 25
	var info *audioSessionInfo
	var size uint32
	ok, _, _ := audioQuerySession.Call(0, uintptr(id), sessionInfoEx,
		uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)))
	if info == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info)))
	return ok != 0 && uintptr(size) >= unsafe.Sizeof(*info) && info.Level == 1 &&
		info.ID == id && info.State == windows.WTSActive && info.Flags == 1 // WTS_SESSIONSTATE_UNLOCK
}

type audioSessionWatch struct {
	control    *audioControl
	refresh    chan struct{}
	registered atomic.Bool
	mu         sync.Mutex
	version    uint64
	expires    time.Time
}

// A late query started before a lock/disconnect must not grant permission.
func (w *audioSessionWatch) invalidate() {
	w.mu.Lock()
	w.version++
	w.expires = time.Time{}
	w.control.setSession(false)
	w.mu.Unlock()
	select {
	case w.refresh <- struct{}{}:
	default:
	}
}

func watchAudioSession(ctx context.Context, c *audioControl) {
	var id uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &id) != nil || id == 0 || id == ^uint32(0) {
		return
	}
	w := &audioSessionWatch{control: c, refresh: make(chan struct{}, 1)}
	go w.notifications(ctx)
	go w.query(ctx, id)
	// Independent of the WTS call itself, which can be held in RPC.
	check := time.NewTicker(100 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			w.invalidate()
			return
		case now := <-check.C:
			w.mu.Lock()
			if !w.expires.IsZero() && !now.Before(w.expires) {
				w.version++
				w.expires = time.Time{}
				w.control.setSession(false)
			}
			w.mu.Unlock()
		}
	}
}

func (w *audioSessionWatch) query(ctx context.Context, id uint32) {
	for ctx.Err() == nil {
		w.mu.Lock()
		version := w.version
		w.mu.Unlock()
		expires := time.Now().Add(2 * time.Second)
		allowed := audioSessionActive(id)
		w.mu.Lock()
		if version == w.version && ctx.Err() == nil {
			w.expires = expires
			w.control.setSession(allowed && time.Now().Before(expires))
		}
		w.mu.Unlock()
		interval := 250 * time.Millisecond
		if w.registered.Load() {
			interval = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-w.refresh:
		case <-time.After(interval):
		}
	}
}

// One process-wide callback thunk. Each window is created, pumped and
// destroyed exclusively on its registering OS thread.
var audioWindows sync.Map

const audioWindowStop = 0x8000 + 33

func audioWindowProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	const sessionChange = 0x02b1
	if msg == sessionChange {
		if watcher, ok := audioWindows.Load(hwnd); ok {
			watcher.(*audioSessionWatch).invalidate()
		}
		return 0
	}
	result, _, _ := defProc.Call(hwnd, msg, wparam, lparam)
	return result
}

var audioWindowClass = sync.OnceValue(func() *trayClass {
	instance, _, _ := trayKernel.NewProc("GetModuleHandleW").Call(0)
	wc := &trayClass{Proc: windows.NewCallback(audioWindowProc), Instance: instance, Name: wide("LandRemotePlaybackSession")}
	wc.Size = uint32(unsafe.Sizeof(*wc))
	if atom, _, _ := trayUser.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(wc))); atom == 0 {
		return nil
	}
	return wc
})

func (w *audioSessionWatch) notifications(ctx context.Context) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class := audioWindowClass()
	if class == nil {
		return
	}
	const messageOnly = ^uintptr(2)
	hwnd, _, _ := trayUser.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class.Name)), 0, 0, 0, 0, 0, 0, messageOnly, 0, class.Instance, 0)
	if hwnd == 0 {
		return
	}
	defer destroyWindow.Call(hwnd)
	audioWindows.Store(hwnd, w)
	defer audioWindows.Delete(hwnd)
	if ok, _, _ := audioRegisterSession.Call(hwnd, 0); ok == 0 {
		return
	}
	defer audioUnregisterSession.Call(hwnd)
	w.registered.Store(true)
	defer w.registered.Store(false)
	stop := context.AfterFunc(ctx, func() { postMessage.Call(hwnd, audioWindowStop, 0, 0) })
	defer stop()
	get, dispatch := trayUser.NewProc("GetMessageW"), trayUser.NewProc("DispatchMessageW")
	var msg trayMsg
	for ctx.Err() == nil {
		result, _, _ := get.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(result) <= 0 || msg.Message == audioWindowStop {
			return
		}
		dispatch.Call(uintptr(unsafe.Pointer(&msg)))
	}
}
