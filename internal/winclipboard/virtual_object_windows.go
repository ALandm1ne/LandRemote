package winclipboard

import (
	"context"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
)

type VirtualAccess uint8

const (
	VirtualProbe VirtualAccess = iota + 1
	VirtualDescriptor
	VirtualContent
	VirtualRead
)

// Callbacks may run on the STA or on a COM worker. Authorize must check
// the current grant and the requested phase even on cached reads.
type VirtualHooks struct {
	Authorize     func(VirtualAccess) bool
	Descriptor    func()
	Open, Release func(index uint32)
	Read          func(index uint32, offset uint64, n uint32)
	Failed        func(hr uint32)
	AsyncStart    func() bool
	AsyncEnd      func(hr, effect uint32)
	MTA           bool
}

// VirtualObject owns a single publisher reference. Pointer is borrowed
// on the creating STA until Close. Neither operation changes the clipboard.
type VirtualObject struct {
	obj   *oleObject
	files *oleFiles
	once  sync.Once
	stop  func() bool
}

func NewVirtualObject(m *DelayedFileOfferManager, id clipboardwire.Ref, hooks VirtualHooks) (*VirtualObject, error) {
	if m == nil || hooks.Authorize == nil {
		return nil, ErrPaused
	}
	lease, err := m.lease(id)
	if err != nil {
		return nil, err
	}
	register := func(name string) uint16 {
		s, _ := windows.UTF16PtrFromString(name)
		n, _, _ := registerFormat.Call(uintptr(unsafe.Pointer(s)))
		return uint16(n)
	}
	f := &oleFiles{manager: m, id: id, hooks: hooks, descriptor: register("FileGroupDescriptorW"), contents: register("FileContents"), effect: register("Preferred DropEffect")}
	if f.descriptor == 0 || f.contents == 0 || f.effect == 0 {
		return nil, ErrUnsupported
	}
	f.async.enabled = true
	v := &VirtualObject{obj: f.object(nil), files: f}
	v.stop = context.AfterFunc(lease, func() { f.closed.Store(true); f.async.end(v.obj, nil) })
	return v, nil
}
func (v *VirtualObject) Pointer() uintptr { return uintptr(unsafe.Pointer(v.obj)) }
func (v *VirtualObject) Close() {
	v.once.Do(func() {
		v.stop()
		v.files.closed.Store(true)
		v.files.async.end(v.obj, nil)
		v.obj.release()
	})
}

func (f *oleFiles) prepareStream(s *RemoteFileStream, apt *streamApartment) *oleObject {
	o := f.object(s)
	if apt != nil {
		apt.refs.Add(1)
		o.state().apartment = apt
	}
	return o
}
func (s *oleState) issue() {
	s.issued.Store(true)
	if s.hooks.Open != nil {
		s.hooks.Open(s.stream.index)
	}
}
func (f *oleFiles) newStream(s *RemoteFileStream, apt *streamApartment) *oleObject {
	o := f.prepareStream(s, apt)
	o.state().issue()
	return o
}

// The secondary interface is embedded in the same pinned header. All three
// IUnknown methods delegate to the controlling IDataObject.
var iidAsync = windows.GUID{Data1: 0x3d8b0590, Data2: 0xf691, Data3: 0x11d2, Data4: [8]byte{0x8e, 0xa9, 0, 0x60, 0x97, 0xdf, 0x5b, 0xd4}}
var oleAsyncTable [8]uintptr

func asyncOwner(p *uintptr) *oleObject {
	return (*oleObject)(unsafe.Add(unsafe.Pointer(p), -int(unsafe.Offsetof(oleObject{}.asyncTable))))
}

type asyncOperation struct {
	mu                      sync.Mutex
	enabled, started, ended bool
}

// Exactly one of EndOperation and retirement consumes the self-reference.
func (a *asyncOperation) end(o *oleObject, notify func()) bool {
	a.mu.Lock()
	release := a.started && !a.ended
	if release || notify == nil {
		a.ended = true
	}
	a.mu.Unlock()
	if release {
		defer o.release()
		if notify != nil {
			notify()
		}
	}
	return release
}
func asyncStatus(p *uintptr, out *int32, active bool) windows.Handle {
	if out == nil {
		return windows.E_POINTER
	}
	a := &asyncOwner(p).state().async
	a.mu.Lock()
	defer a.mu.Unlock()
	*out = 0
	if active && a.started && !a.ended || !active && a.enabled {
		*out = 1
	}
	return windows.S_OK
}
func init() {
	cb := windows.NewCallback
	oleAsyncTable = [8]uintptr{
		cb(func(p *uintptr, iid *windows.GUID, out **oleObject) windows.Handle {
			return asyncOwner(p).query(iid, out)
		}),
		cb(func(p *uintptr) uintptr { return asyncOwner(p).addRef() }),
		cb(func(p *uintptr) uintptr { return asyncOwner(p).release() }),
		cb(func(p *uintptr, on int32) windows.Handle {
			a := &asyncOwner(p).state().async
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.started || a.ended {
				return windows.E_FAIL
			}
			a.enabled = on != 0
			return windows.S_OK
		}),
		cb(func(p *uintptr, out *int32) windows.Handle { return asyncStatus(p, out, false) }),
		cb(func(p *uintptr, _ uintptr) windows.Handle {
			o := asyncOwner(p)
			s := o.state()
			a := &s.async
			if !s.access(VirtualContent) {
				return windows.E_ACCESSDENIED
			}
			a.mu.Lock()
			if !a.enabled || a.started || a.ended {
				a.mu.Unlock()
				return windows.E_FAIL
			}
			a.started = true
			o.addRef()
			a.mu.Unlock()
			if !s.hooks.AsyncStart() || s.closed.Load() {
				a.end(o, nil)
				return windows.E_ACCESSDENIED
			}
			return windows.S_OK
		}),
		cb(func(p *uintptr, out *int32) windows.Handle { return asyncStatus(p, out, true) }),
		cb(func(p *uintptr, hr uint32, _ uintptr, effect uint32) windows.Handle {
			o := asyncOwner(p)
			s := o.state()
			if !s.async.end(o, func() {
				if s.hooks.AsyncEnd != nil {
					s.hooks.AsyncEnd(hr, effect)
				}
			}) {
				return windows.E_FAIL
			}
			return windows.S_OK
		}),
	}
}
