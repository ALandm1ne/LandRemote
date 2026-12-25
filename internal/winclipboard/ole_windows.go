package winclipboard

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

var (
	oleSetClipboard       = windows.NewLazySystemDLL("ole32.dll").NewProc("OleSetClipboard")
	oleIsCurrentClipboard = windows.NewLazySystemDLL("ole32.dll").NewProc("OleIsCurrentClipboard")
	enumFormats           = windows.NewLazySystemDLL("shell32.dll").NewProc("SHCreateStdEnumFmtEtc")
)

// FORMATETC and STGMEDIUM from objidl.h. The union is either a movable
// HGLOBAL or an owned IStream reference, released by ReleaseStgMedium.
type oleFormat struct {
	id     uint16
	device uintptr
	aspect uint32
	index  int32
	medium uint32
}

type oleMedium struct {
	kind           uint32
	value, release uintptr
}

const (
	tymedGlobal   = 1
	tymedStream   = 4
	aspectContent = 1
)

type oleFiles struct {
	manager              *DelayedFileOfferManager
	id                   clipboardwire.Ref
	allowed              func() bool
	descriptor, contents uint16
	closed               atomic.Bool
}

// Run both installation and cleanup on the listener's OLE apartment.
// Never OleFlushClipboard: that would synchronously materialize the files.
func setOLEFiles(manager *DelayedFileOfferManager, id clipboardwire.Ref, allowed func() bool) (func(), uintptr, error) {
	register := func(name string) uint16 {
		s, _ := windows.UTF16PtrFromString(name)
		n, _, _ := registerFormat.Call(uintptr(unsafe.Pointer(s)))
		return uint16(n)
	}
	f := &oleFiles{manager: manager, id: id, allowed: allowed,
		descriptor: register("FileGroupDescriptorW"), contents: register("FileContents")}
	if f.descriptor == 0 || f.contents == 0 {
		return nil, 0, ErrUnsupported
	}
	if !f.current() {
		return nil, 0, ErrPaused
	}
	obj := f.object(nil)
	if hr, _, _ := oleSetClipboard.Call(uintptr(unsafe.Pointer(obj))); int32(hr) < 0 {
		obj.release()
		return nil, 0, ErrUnsupported
	}
	cleanup := sync.OnceFunc(func() {
		f.closed.Store(true)
		if hr, _, _ := oleIsCurrentClipboard.Call(uintptr(unsafe.Pointer(obj))); int32(hr) == 0 {
			oleSetClipboard.Call(0)
		}
		obj.release()
	})
	// Sample before the COM identity check. A later copy may already
	// have installed a different owner's window when this call returns.
	hwnd, _, _ := owner.Call()
	if hr, _, _ := oleIsCurrentClipboard.Call(uintptr(unsafe.Pointer(obj))); hwnd == 0 || int32(hr) != 0 {
		cleanup()
		return nil, 0, ErrNoUpdate
	}
	if !f.current() {
		cleanup()
		return nil, 0, ErrPaused
	}
	return cleanup, hwnd, nil
}

func (f *oleFiles) current() bool {
	if f.closed.Load() || !f.allowed() {
		return false
	}
	f.manager.mu.Lock()
	defer f.manager.mu.Unlock()
	_, err := f.manager.currentLocked(f.id)
	return err == nil
}

// Only the pinned, pointer-free header is exposed to OLE. Its initial
// reference belongs to the publisher (IDataObject) or caller (IStream).
// Keep the Go state alive until COM releases the last marshaled reference.
type oleObject struct {
	table uintptr
	refs  atomic.Uint32
}

type oleState struct {
	*oleFiles
	stream *RemoteFileStream
	pin    runtime.Pinner
}

var oleObjects sync.Map // *oleObject -> *oleState

func (f *oleFiles) object(stream *RemoteFileStream) *oleObject {
	obj := &oleObject{table: uintptr(unsafe.Pointer(&oleDataTable[0]))}
	if stream != nil {
		obj.table = uintptr(unsafe.Pointer(&oleStreamTable[0]))
	}
	obj.refs.Store(1)
	state := &oleState{oleFiles: f, stream: stream}
	state.pin.Pin(obj)
	oleObjects.Store(obj, state)
	return obj
}

func (o *oleObject) state() *oleState {
	v, _ := oleObjects.Load(o)
	return v.(*oleState)
}

func (o *oleObject) addRef() uintptr { return uintptr(o.refs.Add(1)) }

func (o *oleObject) release() uintptr {
	n := o.refs.Add(^uint32(0))
	if n == 0 {
		v, _ := oleObjects.LoadAndDelete(o)
		s := v.(*oleState)
		if s.stream != nil {
			_ = s.stream.Close()
		}
		s.pin.Unpin()
	}
	return uintptr(n)
}

var (
	iidUnknown    = windows.GUID{Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidDataObject = windows.GUID{Data1: 0x10e, Data4: iidUnknown.Data4}
	iidStream     = windows.GUID{Data1: 0xc, Data4: iidUnknown.Data4}
	iidSequential = windows.GUID{Data1: 0x0c733a30, Data2: 0x2a1c, Data3: 0x11ce, Data4: [8]byte{0xad, 0xe5, 0, 0xaa, 0, 0x44, 0x77, 0x3d}}
)

func (o *oleObject) query(iid *windows.GUID, out **oleObject) windows.Handle {
	if iid == nil || out == nil {
		return windows.E_POINTER
	}
	*out = nil
	stream := o.state().stream != nil
	switch {
	case *iid == iidUnknown:
	case stream && (*iid == iidStream || *iid == iidSequential):
	case !stream && *iid == iidDataObject:
	default:
		return windows.E_NOINTERFACE
	}
	o.addRef()
	*out = o
	return windows.S_OK
}

// Allocate callback trampolines once, never once per copy or stream.
var oleDataTable [12]uintptr

func init() {
	cb := windows.NewCallback
	oleDataTable = [12]uintptr{
		cb((*oleObject).query), cb((*oleObject).addRef), cb((*oleObject).release),
		cb((*oleObject).getData),
		cb(func(_, _, _ uintptr) windows.Handle { return windows.E_NOTIMPL }), // GetDataHere
		cb((*oleObject).queryData),
		cb(func(_, _ uintptr, out *oleFormat) windows.Handle {
			if out == nil {
				return windows.E_POINTER
			}
			*out = oleFormat{}
			return windows.DATA_S_SAMEFORMATETC
		}),
		cb(func(_, _, _, _ uintptr) windows.Handle { return windows.E_NOTIMPL }), // SetData
		cb((*oleObject).enumData),
		cb(func(_, _, _, _, _ uintptr) windows.Handle { return windows.OLE_E_ADVISENOTSUPPORTED }),
		cb(func(_, _ uintptr) windows.Handle { return windows.OLE_E_ADVISENOTSUPPORTED }),
		cb(func(_, _ uintptr) windows.Handle { return windows.OLE_E_ADVISENOTSUPPORTED }),
	}
}

func (o *oleObject) enumData(direction uint32, out *uintptr) windows.Handle {
	if out == nil {
		return windows.E_POINTER
	}
	*out = 0
	if direction != 1 { // DATADIR_GET
		return windows.E_NOTIMPL
	}
	f := o.state()
	if !f.current() {
		return windows.E_ACCESSDENIED
	}
	formats := [...]oleFormat{
		{id: f.descriptor, aspect: aspectContent, index: -1, medium: tymedGlobal},
		{id: f.contents, aspect: aspectContent, index: -1, medium: tymedStream},
	}
	hr, _, _ := enumFormats.Call(uintptr(len(formats)), uintptr(unsafe.Pointer(&formats[0])), uintptr(unsafe.Pointer(out)))
	return windows.Handle(uint32(hr))
}

func (o *oleObject) queryData(q *oleFormat) windows.Handle {
	if q == nil {
		return windows.E_POINTER
	}
	f := o.state()
	if !f.current() {
		return windows.E_ACCESSDENIED
	}
	if q.aspect != aspectContent {
		return windows.DV_E_DVASPECT
	}
	switch q.id {
	case f.descriptor:
		if q.index != -1 {
			return windows.DV_E_LINDEX
		}
		if q.medium&tymedGlobal == 0 {
			return windows.DV_E_TYMED
		}
	case f.contents:
		if q.medium&tymedStream == 0 {
			return windows.DV_E_TYMED
		}
		// -1 is the general format probe. GetData requires a real index.
		if q.index != -1 {
			f.manager.mu.Lock()
			defer f.manager.mu.Unlock()
			r, err := f.manager.currentLocked(f.id)
			if err != nil || uint32(q.index) >= uint32(len(r.offer.Entries)) ||
				r.offer.Entries[q.index].Attributes&clipboardwire.FileAttributeDirectory != 0 {
				return windows.DV_E_LINDEX
			}
		}
	default:
		return windows.DV_E_FORMATETC
	}
	return windows.S_OK
}

func (o *oleObject) getData(q *oleFormat, out *oleMedium) windows.Handle {
	if out == nil {
		return windows.E_POINTER
	}
	*out = oleMedium{}
	if hr := o.queryData(q); hr != windows.S_OK {
		return hr
	}
	f := o.state()
	if q.id == f.contents {
		if q.index < 0 {
			return windows.DV_E_LINDEX
		}
		s, err := f.manager.Open(context.Background(), f.id, uint32(q.index))
		if err != nil {
			return windows.STG_E_ACCESSDENIED
		}
		*out = oleMedium{kind: tymedStream, value: uintptr(unsafe.Pointer(f.object(s)))}
		return windows.S_OK
	}
	b, err := f.manager.Descriptor(f.id)
	if err != nil {
		return windows.E_ACCESSDENIED
	}
	h, _, _ := alloc.Call(0x42, uintptr(len(b))) // GMEM_MOVEABLE | GMEM_ZEROINIT
	if h == 0 {
		return windows.E_OUTOFMEMORY
	}
	p, _, _ := lock.Call(h)
	if p == 0 {
		free.Call(h)
		return windows.E_OUTOFMEMORY
	}
	move.Call(p, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	unlock.Call(h)
	if !f.current() {
		free.Call(h)
		return windows.E_ACCESSDENIED
	}
	*out = oleMedium{kind: tymedGlobal, value: h}
	return windows.S_OK
}
