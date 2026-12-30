package winclipboard

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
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
	manager                      *DelayedFileOfferManager
	id                           clipboardwire.Ref
	allowed                      func() bool
	descriptor, contents, effect uint16
	hooks                        VirtualHooks
	async                        asyncOperation
	closed                       atomic.Bool
}

// OleIsCurrentClipboard is an observation, never a license to clear the
// clipboard. Between two OLE calls another application can become owner.
func reconcile(obj *oleObject, id clipboardwire.Ref) uint32 {
	var hr uintptr
	for _, d := range []time.Duration{0, 10, 20} {
		if d != 0 {
			time.Sleep(d * time.Millisecond)
		}
		hr, _, _ = oleIsCurrentClipboard.Call(uintptr(unsafe.Pointer(obj)))
		diag.Record(diag.Event{Stage: diag.PublicationReconciled, Operation: id.UpdateID, GrantRev: id.Generation, HRESULT: uint32(hr)})
		if int32(hr) >= 0 {
			break
		}
	}
	return uint32(hr)
}

// Only failure to open proves that this operation made no changes.
// OleSetClipboard may already have emptied the clipboard when it fails
// to set a format or close it. Never infer ownership from the HWND alone.
func failedPublication(hr uint32, check func() uint32) InstallOutcome {
	if hr == uint32(windows.CLIPBRD_E_CANT_OPEN) {
		return InstallUnchanged
	}
	if check() == 0 {
		return InstallPartial
	}
	return InstallUnknown
}

func setOLEFiles(manager *DelayedFileOfferManager, id clipboardwire.Ref, allowed func() bool) (func(), uintptr, error) {
	return publishOLE(manager, id, allowed, 0, nil)
}
func publishOLE(manager *DelayedFileOfferManager, id clipboardwire.Ref, allowed func() bool, epoch uint64, result *InstallResult) (func(), uintptr, error) {
	v, err := NewVirtualObject(manager, id, VirtualHooks{Authorize: func(VirtualAccess) bool { return allowed() }})
	if err != nil {
		return nil, 0, err
	}
	if !allowed() {
		v.Close()
		return nil, 0, ErrPaused
	}
	event := diag.Event{Stage: diag.PublicationNativeStarted, PublishRev: epoch, Operation: id.UpdateID, GrantRev: id.Generation}
	event.ParentSequence = diag.Record(event)
	hr, _, _ := oleSetClipboard.Call(v.Pointer())
	event.HRESULT, event.Stage = uint32(hr), diag.PublicationNativeReturned
	diag.Record(event)
	if result != nil {
		result.HRESULT = uint32(hr)
	}
	if int32(hr) < 0 {
		v.files.closed.Store(true)
		outcome := failedPublication(uint32(hr), func() uint32 { return reconcile(v.obj, id) })
		if result != nil {
			result.Outcome = outcome
		}
		v.Close()
		return nil, 0, ErrUnsupported
	}
	cleanup := sync.OnceFunc(func() {
		v.files.closed.Store(true)
		manager.RevokeRemote(id)
		reconcile(v.obj, id)
		v.Close()
		diag.Record(diag.Event{Stage: diag.PublicationRetired, PublishRev: epoch, Operation: id.UpdateID, GrantRev: id.Generation})
	})
	hwnd, _, _ := owner.Call()
	check := reconcile(v.obj, id)
	if result != nil {
		result.OwnerCurrent = check == 0 && hwnd != 0
		result.Outcome = InstallPartial
		if check == 1 {
			result.Outcome = InstallReplaced
		} else if int32(check) < 0 {
			result.Outcome = InstallUnknown
			result.HRESULT = check
		}
	}
	if hwnd == 0 || check != 0 {
		cleanup()
		return nil, 0, ErrNoUpdate
	}
	if !v.files.current() {
		cleanup()
		return nil, 0, ErrPaused
	}
	return cleanup, hwnd, nil
}

func (f *oleFiles) current() bool { return f.access(VirtualProbe) }

func (f *oleFiles) access(access VirtualAccess) bool {
	if f.closed.Load() || f.allowed != nil && !f.allowed() || f.hooks.Authorize != nil && !f.hooks.Authorize(access) {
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
	table      uintptr
	asyncTable uintptr
	refs       atomic.Uint32
}

type oleState struct {
	*oleFiles
	stream    *RemoteFileStream
	pin       runtime.Pinner
	apartment *streamApartment
	issued    atomic.Bool
}

var oleObjects sync.Map // *oleObject -> *oleState

func (f *oleFiles) object(stream *RemoteFileStream) *oleObject {
	obj := &oleObject{table: uintptr(unsafe.Pointer(&oleDataTable[0]))}
	if stream != nil {
		obj.table = uintptr(unsafe.Pointer(&oleStreamTable[0]))
	}
	obj.asyncTable = uintptr(unsafe.Pointer(&oleAsyncTable[0]))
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
			if s.issued.Load() && s.hooks.Release != nil {
				s.hooks.Release(s.stream.index)
			}
			if s.apartment != nil {
				s.apartment.release()
			}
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
	if out != nil {
		*out = nil
	}
	if iid == nil || out == nil {
		return windows.E_POINTER
	}
	stream := o.state().stream != nil
	switch {
	case *iid == iidUnknown:
	case stream && (*iid == iidStream || *iid == iidSequential):
	case !stream && *iid == iidAsync && o.state().hooks.AsyncStart != nil:
		o.addRef()
		// QueryInterface writes a void**. The secondary interface is a
		// single vtable pointer, not a second complete oleObject.
		*(*unsafe.Pointer)(unsafe.Pointer(out)) = unsafe.Pointer(&o.asyncTable)
		return windows.S_OK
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
	formats := []oleFormat{
		{id: f.descriptor, aspect: aspectContent, index: -1, medium: tymedGlobal},
		{id: f.contents, aspect: aspectContent, index: -1, medium: tymedStream},
	}
	if f.effect != 0 {
		formats = append(formats, oleFormat{id: f.effect, aspect: aspectContent, index: -1, medium: tymedGlobal})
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
	case f.descriptor, f.effect:
		if q.id == 0 {
			return windows.DV_E_FORMATETC
		}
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
	o.addRef()
	defer o.release()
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
		if !f.access(VirtualContent) {
			return windows.E_ACCESSDENIED
		}
		s, err := f.manager.Open(context.Background(), f.id, uint32(q.index))
		if err != nil {
			return windows.STG_E_ACCESSDENIED
		}
		if f.hooks.MTA {
			return f.marshalStream(s, out)
		}
		if !f.access(VirtualRead) {
			s.Close()
			return windows.STG_E_REVERTED
		}
		*out = oleMedium{kind: tymedStream, value: uintptr(unsafe.Pointer(f.newStream(s, nil)))}
		return windows.S_OK
	}
	b := []byte{1, 0, 0, 0} // DROPEFFECT_COPY
	access := VirtualProbe
	if q.id == f.descriptor {
		access = VirtualDescriptor
		if !f.access(access) {
			return windows.E_ACCESSDENIED
		}
		var err error
		b, err = f.manager.Descriptor(f.id)
		if err != nil {
			return windows.E_ACCESSDENIED
		}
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
	if !f.access(access) {
		free.Call(h)
		return windows.E_ACCESSDENIED
	}
	if q.id == f.descriptor && f.hooks.Descriptor != nil {
		f.hooks.Descriptor()
	}
	*out = oleMedium{kind: tymedGlobal, value: h}
	return windows.S_OK
}
