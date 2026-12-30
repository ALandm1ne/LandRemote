//go:build windows && amd64 && cgo

package windrop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
)

var testUser32 = windows.NewLazySystemDLL("user32.dll")

func testString(s string) *uint16 { v, _ := windows.UTF16PtrFromString(s); return v }

// DoDragDrop has no target parameter. Never let even the immediate-cancel
// smoke test run on the user's desktop. A sandbox without a private station
// can still run TestDragSTAConsumer with real OLE, marshaling, and a local
// IDropTarget. It must never route system pointer events to a foreign app.
func TestIsolatedDoDragDrop(t *testing.T) {
	const marker = "LANDREMOTE_TEST_DRAG_CHILD"
	if os.Getenv(marker) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIsolatedDoDragDrop$", "-test.v")
		cmd.Env = append(os.Environ(), marker+"=1")
		out, err := cmd.CombinedOutput()
		if err == nil && bytes.Contains(out, []byte("--- SKIP: TestIsolatedDoDragDrop")) {
			t.Skip(string(out))
		}
		if err != nil || !bytes.Contains(out, []byte("--- PASS: TestIsolatedDoDragDrop")) {
			t.Fatalf("private STA: %v\n%s", err, out)
		}
		return
	}
	runtime.LockOSThread()
	var nonce [16]byte
	rand.Read(nonce[:])
	name := "LandRemoteDrag" + hex.EncodeToString(nonce[:])
	station, _, err := testUser32.NewProc("CreateWindowStationW").Call(uintptr(unsafe.Pointer(testString(name))), 0, 0x2f, 0)
	if station == 0 && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatal(err)
	}
	if station != 0 {
		if ok, _, err := testUser32.NewProc("SetProcessWindowStation").Call(station); ok == 0 {
			t.Fatal(err)
		}
	}
	desk, _, err := testUser32.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(testString(name+"Desk"))), 0, 0, 0, 0x83, 0)
	if desk == 0 {
		if station == 0 && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Skip("private station and desktop creation denied, refusing to touch the user's desktop")
		}
		t.Fatal(err)
	}
	if ok, _, err := testUser32.NewProc("SetThreadDesktop").Call(desk); ok == 0 {
		t.Fatal(err)
	}
	info := testUser32.NewProc("GetUserObjectInformationW")
	var flags [3]uint32
	var n uint32
	current, _, _ := testUser32.NewProc("GetProcessWindowStation").Call()
	active, _, _ := testUser32.NewProc("GetThreadDesktop").Call(uintptr(windows.GetCurrentThreadId()))
	objectName := func(h uintptr) string {
		var buf [128]uint16
		if ok, _, _ := info.Call(h, 2, uintptr(unsafe.Pointer(&buf[0])), unsafe.Sizeof(buf), uintptr(unsafe.Pointer(&n))); ok == 0 {
			t.Fatal("unknown desktop")
		}
		return windows.UTF16ToString(buf[:])
	}
	if objectName(active) != name+"Desk" {
		t.Fatal("private desktop identity mismatch")
	}
	if station != 0 {
		if ok, _, _ := info.Call(current, 1, uintptr(unsafe.Pointer(&flags[0])), 12, uintptr(unsafe.Pointer(&n))); ok == 0 || n != 12 || flags[2]&1 != 0 || objectName(current) != name {
			t.Fatal("visible station")
		}
	} else {
		// A fresh private desktop also isolates pointer routing. Never access
		// a clipboard here as that resource belongs to the window station.
		input, _, err := testUser32.NewProc("OpenInputDesktop").Call(0, 0, 1)
		if input == 0 {
			t.Skip("cannot prove private desktop isolation", err)
		}
		defer testUser32.NewProc("CloseDesktop").Call(input)
		if objectName(input) == name+"Desk" {
			t.Fatal("private desktop is interactive")
		}
	}
	if hr, _, _ := oleInitialize.Call(0); int32(hr) < 0 {
		t.Fatalf("OleInitialize %#x", hr)
	}
	t.Log("isolated STA initialized")
	defer oleUninitialize.Call()
	if _, err := platformBind(request(t)); err != ErrDenied {
		t.Fatal("agent trusted a private desktop")
	}
	if station != 0 {
		seq := testUser32.NewProc("GetClipboardSequenceNumber")
		before, _, _ := seq.Call()
		defer func() {
			if after, _, _ := seq.Call(); after != before {
				t.Fatal("drag modified clipboard")
			}
		}()
	}
	o := dragging(t)
	object, err := o.virtualObject()
	if err != nil {
		t.Fatal(err)
	}
	defer object.Close()
	callback := register(o)
	callbacks.Delete(callback)
	t.Log("entering OLE cancellation on private desktop")
	// Only wake the private STA. No SendInput, pointer movement or window
	// messages to any other thread. A disconnected desktop has no input.
	post := testUser32.NewProc("PostThreadMessageW")
	tid := uintptr(windows.GetCurrentThreadId())
	if ok, _, err := post.Call(tid, 0x0200, 0, 0); ok == 0 {
		t.Fatal(err)
	}
	r, ok := nativeDrop(o.target.identity(), o.req.Operation, callback, object.Pointer())
	t.Log("returned", r)
	if !ok || r.HRESULT != dragCancel || r.Effect != 0 {
		t.Fatalf("OLE cancellation %+v %v", r, ok)
	}
}

type probeFormat struct {
	id     uint16
	device uintptr
	aspect uint32
	index  int32
	medium uint32
}
type probeMedium struct {
	kind    uint32
	stream  *probeInterface
	release uintptr
}
type probeInterface struct{ table *[14]uintptr }

//go:uintptrescapes
func method(p *probeInterface, slot int, args ...uintptr) uint32 {
	hr, _, _ := syscall.SyscallN(p.table[slot], append([]uintptr{uintptr(unsafe.Pointer(p))}, args...)...)
	runtime.KeepAlive(p)
	return uint32(hr)
}

func TestDragSTAConsumer(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := oleInitialize.Call(0); int32(hr) < 0 {
		t.Fatalf("OleInitialize %#x", hr)
	}
	defer oleUninitialize.Call()
	o := dragging(t)
	var pulls atomic.Int32
	o.req.Source = testSource(func(_ context.Context, req clipboardwire.FileContentPullReq) ([]byte, error) {
		pulls.Add(1)
		if req.OfferID != o.req.Offer.OfferID || req.Offset != 0 || req.FileIndex != 0 || req.Length != 6 {
			return nil, ErrOperation
		}
		return []byte("sample"), nil
	})
	object, err := o.virtualObject()
	if err != nil {
		t.Fatal(err)
	}
	defer object.Close()
	callback := register(o)
	if callback == o.req.Operation || lr_drag_callback_v1(0, 1, 1, 0, 0) != cancelDrag {
		t.Fatal("invalid callback accepted")
	}
	callbacks.Delete(callback)
	if _, ok := nativeDrop(LocalTarget{}, 1, callback, object.Pointer()); ok {
		t.Fatal("bad ABI request accepted")
	}

	format := func(name string, index int32, kind uint32) probeFormat {
		f, _, e := testUser32.NewProc("RegisterClipboardFormatW").Call(uintptr(unsafe.Pointer(testString(name))))
		if f == 0 {
			t.Fatal(e)
		}
		return probeFormat{id: uint16(f), aspect: 1, index: index, medium: kind}
	}
	desc, content := format("FileGroupDescriptorW", -1, 1), format("FileContents", 0, 4)
	var target probeInterface
	// This test target is local to this test only. Exercise the COM calling
	// convention for DragEnter/Drop against the actual shared IDataObject.
	var entered, dropped bool
	var getErr uint32
	var refs atomic.Uint32
	refs.Store(1)
	unknown := windows.GUID{Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	dropTarget := windows.GUID{Data1: 0x122, Data4: unknown.Data4}
	table := [14]uintptr{
		0: windows.NewCallback(func(p *probeInterface, iid *windows.GUID, out **probeInterface) uintptr {
			*out = nil
			if *iid != unknown && *iid != dropTarget {
				return uintptr(windows.E_NOINTERFACE)
			}
			refs.Add(1)
			*out = p
			return 0
		}),
		1: windows.NewCallback(func(_ uintptr) uintptr { return uintptr(refs.Add(1)) }),
		2: windows.NewCallback(func(_ uintptr) uintptr { return uintptr(refs.Add(^uint32(0))) }),
		3: windows.NewCallback(func(_ uintptr, p *probeInterface, _ uint32, _ uintptr, effect *uint32) uintptr {
			var medium probeMedium
			for _, q := range []*probeFormat{&desc, &content} {
				if method(p, 5, uintptr(unsafe.Pointer(q))) != 0 ||
					method(p, 3, uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&medium))) != uint32(windows.E_ACCESSDENIED) || medium.stream != nil {
					return uintptr(windows.E_FAIL)
				}
			}
			entered = true
			*effect = 1
			return 0
		}),
		4: windows.NewCallback(func(_ uintptr, _ uint32, _ uintptr, effect *uint32) uintptr { *effect = 1; return 0 }),
		5: windows.NewCallback(func(_ uintptr) uintptr { return 0 }),
		6: windows.NewCallback(func(_ uintptr, p *probeInterface, _ uint32, _ uintptr, effect *uint32) uintptr {
			getErr = consume(p, &desc, &content)
			if getErr == 0 {
				dropped = true
				*effect = 1
			}
			return uintptr(getErr)
		}),
	}
	target.table = &table
	var pin runtime.Pinner
	pin.Pin(&target)
	pin.Pin(&table)
	defer pin.Unpin()
	window, _, err := testUser32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(testString("STATIC"))), 0, 0x80000000, 0, 0, 32, 32, 0, 0, 0, 0)
	if window == 0 {
		t.Fatal(err)
	}
	defer testUser32.NewProc("DestroyWindow").Call(window)
	if hr, _, _ := ole32.NewProc("RegisterDragDrop").Call(window, uintptr(unsafe.Pointer(&target))); int32(hr) < 0 {
		t.Fatalf("register private IDropTarget %#x", hr)
	}
	defer func() {
		if hr, _, _ := ole32.NewProc("RevokeDragDrop").Call(window); int32(hr) < 0 {
			t.Errorf("revoke IDropTarget %#x", hr)
		}
	}()
	var effect uint32
	if hr := method(&target, 3, object.Pointer(), 1, 0, uintptr(unsafe.Pointer(&effect))); hr != 0 || !entered || pulls.Load() != 0 {
		t.Fatalf("early access %#x", hr)
	}
	authorize(t, o)
	if hr := method(&target, 6, object.Pointer(), 0, 0, uintptr(unsafe.Pointer(&effect))); hr != 0 || !dropped || effect != 1 {
		t.Fatalf("drop %#x (%#x)", hr, getErr)
	}
	o.returned(dragDrop, effect)
	if o.result.State != dropwire.StateCompleted || o.result.DeliveredFiles != 1 ||
		o.result.BytesProvided != 6 || !o.AsyncEnded || !o.DescriptorIssued || pulls.Load() != 1 {
		t.Fatalf("consumer did not complete %+v", o.result)
	}
}

func consume(data *probeInterface, desc, content *probeFormat) uint32 {
	iid := windows.GUID{Data1: 0x3d8b0590, Data2: 0xf691, Data3: 0x11d2, Data4: [8]byte{0x8e, 0xa9, 0, 0x60, 0x97, 0xdf, 0x5b, 0xd4}}
	var async *probeInterface
	if hr := method(data, 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&async))); hr != 0 {
		return hr
	}
	defer method(async, 2)
	if hr := method(async, 5, 0); hr != 0 {
		return hr
	}
	if method(async, 5, 0) == 0 {
		return uint32(windows.E_UNEXPECTED)
	}
	release := ole32.NewProc("ReleaseStgMedium")
	for _, q := range []*probeFormat{desc, content} {
		var medium probeMedium
		if hr := method(data, 3, uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&medium))); hr != 0 {
			return hr
		}
		defer release.Call(uintptr(unsafe.Pointer(&medium)))
		if medium.kind != q.medium || medium.stream == nil {
			return uint32(windows.E_UNEXPECTED)
		}
		if q == content {
			var b [6]byte
			var n uint32
			if hr := method(medium.stream, 3, uintptr(unsafe.Pointer(&b[0])), 6, uintptr(unsafe.Pointer(&n))); hr != 0 {
				return hr
			}
			if n != 6 || string(b[:]) != "sample" {
				return uint32(windows.E_FAIL)
			}
		}
	}
	return method(async, 7, 0, 0, 1)
}
