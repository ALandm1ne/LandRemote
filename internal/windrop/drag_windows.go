//go:build windows && amd64 && cgo

package windrop

/*
#cgo CXXFLAGS: -std=c++17
#cgo LDFLAGS: -lole32 -loleaut32 -lshell32 -luuid -luser32 -ladvapi32
#include "drag_abi.h"
*/
import "C"

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/winclipboard"
	"landremote/internal/wintransfer"
)

// NativeAvailable only describes the build. Agent trust and authorization
// must still be verified by the host and the local policy callbacks.
const NativeAvailable = true

var (
	ole32           = windows.NewLazySystemDLL("ole32.dll")
	oleInitialize   = ole32.NewProc("OleInitialize")
	oleUninitialize = ole32.NewProc("OleUninitialize")
	threadDPI       = windows.NewLazySystemDLL("user32.dll").NewProc("SetThreadDpiAwarenessContext")
	nextCallback    atomic.Uint64
	callbacks       sync.Map
)

func register(o *operation) uint64 {
	for {
		id := nextCallback.Add(1)
		if id == 0 || id == o.req.Operation {
			continue
		}
		if _, exists := callbacks.LoadOrStore(id, o); !exists {
			return id
		}
	}
}

//export lr_drag_callback_v1
func lr_drag_callback_v1(id C.uint64_t, kind, keys C.uint32_t, window C.uintptr_t, effect C.uint32_t) C.int32_t {
	v, ok := callbacks.Load(uint64(id))
	if !ok {
		return cancelDrag
	}
	return C.int32_t(v.(*operation).callback(uint32(kind), uint32(keys), uintptr(window)))
}

//export lr_drag_current_v1
func lr_drag_current_v1(id C.uint64_t) C.int {
	if v, ok := callbacks.Load(uint64(id)); ok && v.(*operation).valid() {
		return 1
	}
	return 0
}

type windowsTarget struct {
	native   C.LRLocalTarget
	revision uint64
	session  uint32
}

func platformBind(r PrepareRequest) (target, error) {
	t := &windowsTarget{revision: r.Prepare.GeometryRevision}
	if C.lr_pin_target(C.int32_t(r.PhysicalX), C.int32_t(r.PhysicalY), &t.native) == 0 {
		return nil, ErrDenied
	}
	session, err := wintransfer.VerifyDropLogin(windows.Handle(t.native.process))
	if err != nil {
		t.close()
		return nil, ErrDenied
	}
	t.session = session
	return t, nil
}

func (t *windowsTarget) identity() LocalTarget {
	n := t.native
	return LocalTarget{Window: uintptr(n.window), Root: uintptr(n.root), Hit: uintptr(n.hit),
		ProcessID: uint32(n.pid), ProcessStart: uint64(n.creation), ProcessHandle: uintptr(n.process),
		SessionID: t.session, Integrity: 0x2000, GeometryRev: t.revision, // VerifyDropLogin requires Medium IL.
		PhysicalX: int32(n.x), PhysicalY: int32(n.y)}
}
func (t *windowsTarget) close() { _ = windows.CloseHandle(windows.Handle(t.native.process)) }
func (t *windowsTarget) valid() bool {
	session, err := wintransfer.VerifyDropLogin(windows.Handle(t.native.process))
	return err == nil && session == t.session && C.lr_check_target(&t.native) != 0
}

// The private manager is a range/stream lease only. Explicit drag permission
// comes from Current and the source grant, independent of clipboard settings.
func (o *operation) virtualObject() (*winclipboard.VirtualObject, error) {
	capabilities := clipboardwire.FileCapabilities{Version: clipboardwire.Version2, LazyFiles: true}
	m := winclipboard.NewDelayedFileOfferManager(capabilities, capabilities)
	m.SetPolicy(clipboardwire.FilePolicy{FilesEnabled: true, ClipboardEnabled: true, OrdinaryDesktop: true})
	if err := m.InstallRemote(o.ctx, o.req.Offer, time.Until(o.HardDeadline), o, nil); err != nil {
		return nil, err
	}
	return winclipboard.NewVirtualObject(m, o.req.Offer.OfferID, winclipboard.VirtualHooks{
		MTA:        true,
		Authorize:  func(a winclipboard.VirtualAccess) bool { return o.canAccess(a == winclipboard.VirtualProbe) },
		Descriptor: o.descriptor, Open: o.open, Release: o.release, Read: o.read, Failed: o.failedRead,
		AsyncStart: o.asyncStart, AsyncEnd: o.asyncEnd,
	})
}

func (t *windowsTarget) drag(o *operation) {
	previous, _, _ := threadDPI.Call(^uintptr(3)) // PER_MONITOR_AWARE_V2
	if previous == 0 {
		o.stop(dropwire.ReasonAgentUnavailable, ErrUnsupported)
		return
	}
	defer threadDPI.Call(previous)
	if hr, _, _ := oleInitialize.Call(0); int32(hr) < 0 {
		o.mu.Lock()
		if o.phase != retired {
			o.result.HRESULT = uint32(hr)
		}
		o.stopLocked(dropwire.ReasonAgentUnavailable, ErrUnsupported)
		o.mu.Unlock()
		return
	}
	defer oleUninitialize.Call()
	id := register(o)
	defer callbacks.Delete(id)
	if !o.valid() {
		return
	}
	switch C.lr_source_card(t.native.x, t.native.y, C.uint64_t(id)) {
	case 1:
	case 0:
		o.stop(dropwire.ReasonCancelledByUser, context.Canceled)
		return
	default:
		o.stop(dropwire.ReasonAgentUnavailable, ErrUnsupported)
		return
	}
	obj, err := o.virtualObject()
	if err != nil {
		o.stop(dropwire.ReasonAgentUnavailable, err)
		return
	}
	defer obj.Close()
	if !o.enter() {
		return
	}
	r, ok := nativeDrop(t.identity(), o.req.Operation, id, obj.Pointer())
	if !ok {
		o.stop(dropwire.ReasonResultUnknown, ErrOperation)
		return
	}
	o.returned(r.HRESULT, r.Effect)
	// Leave the apartment running after DROP + COPY. Recipients can hold
	// either IDataObject or IStream and fetch later, with or without async.
	for o.ctx.Err() == nil {
		if C.lr_pump_drag() == 0 {
			o.stop(dropwire.ReasonAgentExit, ErrClosed)
			return
		}
	}
}

func nativeDrop(t LocalTarget, operation, callback uint64, obj uintptr) (Result, bool) {
	req := C.LRDragRequestV1{
		size: C.sizeof_LRDragRequestV1, flags: 1, operation: C.uint64_t(operation),
		x: C.int32_t(t.PhysicalX), y: C.int32_t(t.PhysicalY), target_pid: C.uint32_t(t.ProcessID),
		target_hwnd: C.uintptr_t(t.Window), data_object: C.uintptr_t(obj), callback_id: C.uint64_t(callback),
	}
	out := C.LRDragResultV1{size: C.sizeof_LRDragResultV1}
	if C.lr_do_drag_drop_v1(&req, &out) != 0 || out.size != C.sizeof_LRDragResultV1 || out.operation != req.operation || out.reserved != 0 {
		return Result{}, false
	}
	return Result{HRESULT: uint32(out.hr), Effect: uint32(out.effect)}, true
}
