package winclipboard

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	diag "landremote/internal/interactiondiag"
)

var (
	ole32              = windows.NewLazySystemDLL("ole32.dll")
	marshalInterface   = ole32.NewProc("CoMarshalInterThreadInterfaceInStream")
	unmarshalInterface = ole32.NewProc("CoGetInterfaceAndReleaseStream")
	releaseMarshalData = ole32.NewProc("CoReleaseMarshalData")
)

// One locked MTA worker per issued root, bounded by the manager's stream
// slots. A clone keeps the originating apartment alive past root Release.
var mtaWorkers = make(chan struct{}, 16)

type streamApartment struct {
	refs atomic.Int32
	done chan struct{}
}

func (a *streamApartment) release() {
	if a.refs.Add(-1) == 0 {
		close(a.done)
	}
}

type marshalPacket struct {
	table *[14]uintptr
}

func (p *marshalPacket) release() {
	syscall.SyscallN(p.table[2], uintptr(unsafe.Pointer(p)))
}
func (p *marshalPacket) abandon() uint32 {
	defer p.release()
	var hr uintptr
	if unsafe.Sizeof(hr) == 8 {
		hr, _, _ = syscall.SyscallN(p.table[5], uintptr(unsafe.Pointer(p)), 0, 0, 0)
	} else {
		hr, _, _ = syscall.SyscallN(p.table[5], uintptr(unsafe.Pointer(p)), 0, 0, 0, 0)
	}
	if int32(hr) >= 0 {
		hr, _, _ = releaseMarshalData.Call(uintptr(unsafe.Pointer(p)))
	}
	return uint32(hr)
}

type marshalResult struct {
	state  *oleState
	packet *marshalPacket
	hr     uint32
}

// An unbuffered handoff transfers the sole cleanup obligation. A timeout
// can never race a successful claim into a second CoReleaseMarshalData.
func (f *oleFiles) createPacket(s *RemoteFileStream, handoff chan<- marshalResult, abandon <-chan struct{}) {
	select {
	case mtaWorkers <- struct{}{}:
		defer func() { <-mtaWorkers }()
	default:
		s.Close()
		select {
		case handoff <- marshalResult{hr: uint32(windows.STG_E_INSUFFICIENTMEMORY)}:
		case <-abandon:
		}
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := ole32.NewProc("CoInitializeEx").Call(0, windows.COINIT_MULTITHREADED)
	if int32(hr) < 0 {
		s.Close()
		select {
		case handoff <- marshalResult{hr: uint32(hr)}:
		case <-abandon:
		}
		return
	}
	defer ole32.NewProc("CoUninitialize").Call()
	apt := &streamApartment{done: make(chan struct{})}
	obj := f.prepareStream(s, apt)
	state := obj.state()
	var packet *marshalPacket
	hr, _, _ = marshalInterface.Call(uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(&packet)))
	obj.release()
	e := diag.Event{Stage: diag.MarshalCreated, Operation: f.id.UpdateID, GrantRev: f.id.Generation, FileIndex: s.index, HRESULT: uint32(hr)}
	e.ParentSequence = diag.Record(e)
	select {
	case handoff <- marshalResult{state, packet, uint32(hr)}:
	case <-abandon:
		if packet != nil {
			e.Stage, e.HRESULT = diag.MarshalReleased, packet.abandon()
			diag.Record(e)
		}
	}
	<-apt.done
}

func (f *oleFiles) marshalStream(s *RemoteFileStream, out *oleMedium) windows.Handle {
	handoff := make(chan marshalResult)
	abandon := make(chan struct{})
	defer close(abandon)
	go f.createPacket(s, handoff, abandon)
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return windows.STG_E_READFAULT
	case <-s.ctx.Done():
		return windows.STG_E_REVERTED
	case r := <-handoff:
		if int32(r.hr) < 0 {
			return windows.Handle(r.hr)
		}
		e := diag.Event{Stage: diag.MarshalClaimed, Operation: f.id.UpdateID, GrantRev: f.id.Generation, FileIndex: s.index}
		e.ParentSequence = diag.Record(e)
		var proxy *marshalPacket
		hr, _, _ := unmarshalInterface.Call(uintptr(unsafe.Pointer(r.packet)), uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(&proxy)))
		e.Stage, e.HRESULT = diag.MarshalConsumed, uint32(hr)
		diag.Record(e)
		if int32(hr) < 0 {
			return windows.Handle(uint32(hr))
		}
		if !f.access(VirtualRead) {
			proxy.release()
			return windows.STG_E_REVERTED
		}
		r.state.issue()
		*out = oleMedium{kind: tymedStream, value: uintptr(unsafe.Pointer(proxy))}
		return windows.S_OK
	}
}
