//go:build windows

package winclipboard

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

var (
	register        = user.NewProc("RegisterClassExW")
	create          = user.NewProc("CreateWindowExW")
	destroy         = user.NewProc("DestroyWindow")
	addListener     = user.NewProc("AddClipboardFormatListener")
	removeListener  = user.NewProc("RemoveClipboardFormatListener")
	defProc         = user.NewProc("DefWindowProcW")
	getMessage      = user.NewProc("GetMessageW")
	dispatch        = user.NewProc("DispatchMessageW")
	post            = user.NewProc("PostMessageW")
	postThread      = user.NewProc("PostThreadMessageW")
	quit            = user.NewProc("PostQuitMessage")
	classOnce       sync.Once
	classErr        error
	instance        windows.Handle
	class, _        = windows.UTF16PtrFromString("LandRemoteClipboardListenerV1")
	windowsByHandle sync.Map
)

type windowClass struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	smallIcon                          uintptr
}

type message struct {
	hwnd           uintptr
	msg            uint32
	wparam, lparam uintptr
	time           uint32
	x, y           int32
	private        uint32
}

type listenerWindow struct {
	n      native
	events chan struct{}
}

func windowProc(hwnd uintptr, msg uint32, w, l uintptr) uintptr {
	if entry, ok := windowsByHandle.Load(hwnd); ok {
		win := entry.(listenerWindow)
		switch msg {
		case retireFilesMessage:
			if win.n.w.expireFiles != nil {
				win.n.w.expireFiles()
			}
			return 0
		case installFilesMessage:
			select {
			case install := <-win.n.w.fileInstalls:
				install()
			default:
			}
			return 0
		case 0x031d:
			select {
			case win.events <- struct{}{}:
			default:
			}
			return 0
		case 0x0305: // WM_RENDERFORMAT: the requester has the clipboard open.
			win.n.fulfill(w, false)
			return 0
		case 0x0306: // WM_RENDERALLFORMATS
			win.n.renderAll()
			return 0
		case 0x0307: // WM_DESTROYCLIPBOARD
			win.n.w.destroyOffer()
			return 0
		case 0x10:
			win.n.w.closing.Store(true)
			win.n.w.cancelRender()
			removeListener.Call(hwnd)
			win.n.renderAll()
			destroy.Call(hwnd)
			return 0
		case 2:
			windowsByHandle.Delete(hwnd)
			win.n.w.destroyOffer()
			quit.Call(0)
			return 0
		}
	}
	v, _, _ := defProc.Call(hwnd, uintptr(msg), w, l)
	return v
}

func initClass() {
	classErr = windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &instance)
	if classErr != nil {
		return
	}
	c := windowClass{proc: windows.NewCallback(windowProc), instance: uintptr(instance), name: class}
	c.size = uint32(unsafe.Sizeof(c))
	if ok, _, e := register.Call(uintptr(unsafe.Pointer(&c))); ok == 0 {
		classErr = e
	}
}

// OLE keeps the data object in its creating apartment. Queue work on the
// locked listener thread without ever posting Go pointers in window messages.
const installFilesMessage = 0x8000 + 1
const retireFilesMessage = 0x8000 + 2

// Dispatch to the listener HWND so a nested OLE message loop can run the
// job. The publication lock serializes callers. Invalidate even a dequeued
// callback if its caller stops waiting, and free a dropped message's slot.
func (w *Watcher) dispatchFileInstall(postInstall func() bool, stopped <-chan struct{}, timeout time.Duration, install func(func() bool)) error {
	var abandoned atomic.Bool
	done := make(chan struct{})
	w.fileInstalls <- func() {
		defer close(done)
		if !abandoned.Load() {
			install(abandoned.Load)
		}
	}
	err := ErrUnsupported
	if postInstall() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
			return nil
		case <-stopped:
		case <-timer.C:
		}
		err = ErrPaused
	}
	abandoned.Store(true)
	select {
	case <-w.fileInstalls:
	default:
	}
	return err
}

func (w *Watcher) initFileApartment(hwnd uintptr, stopped <-chan struct{}) func() {
	var fileOwner atomic.Uintptr
	var release func() // STA only
	var lease context.Context
	retire := func() {
		if release != nil {
			fileOwner.Store(0)
			old := release
			release = nil // OleIsCurrentClipboard can re-enter this STA.
			old()
		}
	}
	w.expireFiles = func() {
		if release != nil && lease.Err() != nil {
			retire()
		}
	}
	w.ownsFiles = func() bool {
		h, _, _ := owner.Call()
		return h != 0 && h == fileOwner.Load()
	}
	w.installFiles = func(m *DelayedFileOfferManager, id clipboardwire.Ref, expected uint32, epoch, generation uint64) (InstallResult, error) {
		result := InstallResult{PublishEpoch: epoch, Outcome: InstallUnchanged}
		ctx, err := m.lease(id)
		if err != nil {
			return result, err
		}
		var started atomic.Bool
		dispatchErr := w.runSTA(func(abandoned func() bool) {
			started.Store(true)
			if abandoned() {
				err = ErrPaused
				return
			}
			if w.ops.sequence() != expected {
				err = ErrNoUpdate
				return
			}
			var published atomic.Uintptr
			allowed := func() bool {
				if abandoned() || generation != w.transition.Load() || w.closing.Load() || w.paused.Load() || !w.opts.Allowed() ||
					!w.permit(clipboardwire.KindText) || !w.permit(clipboardwire.KindFileList) {
					return false
				}
				// OleSetClipboard changes the sequence and can later render
				// individual formats. Check its hidden owner window instead.
				if hwnd := published.Load(); hwnd != 0 {
					current, _, _ := owner.Call()
					return current == hwnd
				}
				return true
			}
			cleanup, h, e := publishOLE(m, id, allowed, epoch, &result)
			if e != nil {
				if result.Outcome != InstallUnchanged {
					retire()
				}
				err = e
				return
			}
			retire()
			lease = ctx
			stop := context.AfterFunc(ctx, func() { post.Call(hwnd, retireFilesMessage, 0, 0) })
			release = func() { stop(); cleanup() }
			seq := w.ops.sequence()
			result.Sequence = seq
			published.Store(h)
			fileOwner.Store(h)
			if h == 0 || seq == 0 || !allowed() {
				err = ErrNoUpdate
				retire()
				fileOwner.Store(0)
			} else {
				result.Outcome = InstallPublished
			}
		})
		if dispatchErr != nil {
			outcome := InstallUnchanged
			if started.Load() {
				outcome = InstallUnknown
			}
			return InstallResult{PublishEpoch: epoch, Outcome: outcome}, dispatchErr
		}
		return result, err
	}
	return retire
}

func NewWatcher(o Options) (*Watcher, error) {
	if !validOptions(o) {
		return nil, errors.New("clipboard watcher requires origin and desktop gate")
	}
	w := &Watcher{opts: o}
	events := make(chan struct{}, 1)
	ready := make(chan error, 1)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		// Exit with the thread locked so the runtime disposes of its Win32
		// message queue, including on initialization or GetMessage failure.
		runtime.LockOSThread()
		defer close(done)
		if o.LazyFiles {
			ole := windows.NewLazySystemDLL("ole32.dll")
			if hr, _, _ := ole.NewProc("OleInitialize").Call(0); int32(hr) < 0 {
				ready <- ErrUnsupported
				return
			}
			defer ole.NewProc("OleUninitialize").Call()
		}
		classOnce.Do(initClass)
		if classErr != nil {
			ready <- classErr
			return
		}
		pngName, _ := windows.UTF16PtrFromString("PNG")
		pngID, _, e := registerFormat.Call(uintptr(unsafe.Pointer(pngName)))
		if pngID == 0 {
			ready <- e
			return
		}
		h, _, e := create.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, ^uintptr(2), 0, uintptr(instance), 0)
		if h == 0 {
			ready <- e
			return
		}
		n := native{h, pngID, w}
		w.ops = n
		w.fileInstalls = make(chan func(), 1)
		windowsByHandle.Store(h, listenerWindow{n, events})
		defer windowsByHandle.Delete(h)
		w.ResetBaseline()
		if w.transitionErr != nil {
			destroy.Call(h)
			ready <- w.transitionErr
			return
		}
		thread := uintptr(windows.GetCurrentThreadId())
		stoppedSTA := make(chan struct{})
		var installing bool // STA only, including reentrant COM message loops
		w.runSTA = func(job func(func() bool)) error {
			var busy bool
			err := w.dispatchFileInstall(func() bool {
				ok, _, _ := post.Call(h, installFilesMessage, 0, 0)
				return ok != 0
			}, stoppedSTA, 2*time.Second, func(abandoned func() bool) {
				// A timed-out older installation may still be in OleSetClipboard.
				if installing {
					busy = true
					return
				}
				installing = true
				defer func() { installing = false }()
				job(abandoned)
			})
			if err == nil && busy {
				return clipboardwire.ErrFileBusy
			}
			return err
		}
		if o.LazyFiles {
			defer w.initFileApartment(h, stoppedSTA)()
		}
		w.stop = func() error {
			return stopListener(done, stopped, func() bool {
				ok, _, _ := post.Call(h, 0x10, 0, 0) // WM_CLOSE
				return ok != 0
			}, thread)
		}
		ready <- nil
		var m message
		for {
			v, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(v) <= 0 {
				break
			}
			dispatch.Call(uintptr(unsafe.Pointer(&m)))
		}
		close(stoppedSTA)
		// WM_QUIT and GetMessage errors bypass WM_CLOSE. Tear the window
		// down on its owner thread while cached formats can still be rendered.
		if _, live := windowsByHandle.Load(h); live {
			windowProc(h, 0x10, 0, 0)
		}
		w.mu.Lock()
		w.closed = true
		w.gate()
		w.mu.Unlock()
	}()
	if e := <-ready; e != nil {
		return nil, e
	}
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-events:
				w.notify()
			}
		}
	}()
	return w, nil
}

func stopListener(done, stopped <-chan struct{}, postClose func() bool, thread uintptr) error {
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case <-done:
		default:
			if !postClose() {
				if ok, _, _ := postThread.Call(thread, 0x12, 0, 0); ok == 0 { // WM_QUIT
					// A full thread queue can reject both messages transiently.
					select {
					case <-done:
					case <-time.After(10 * time.Millisecond):
						continue
					case <-timeout.C:
						return errors.New("cannot signal clipboard listener")
					}
				}
			}
		}
		// The notification worker exits only after the window thread is done.
		select {
		case <-stopped:
			return nil
		case <-timeout.C:
			return errors.New("clipboard listener shutdown timed out")
		}
	}
}
