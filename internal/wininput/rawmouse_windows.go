package wininput

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/input"
)

const (
	ridevRemove    = 0x0001
	ridevInputSink = 0x0100
	ridevDevNotify = 0x2000
	ridInput       = 0x10000003
)

type rawRegistration struct {
	page, usage uint16
	flags       uint32
	hwnd        uintptr
}

type rawMouseOps struct {
	foreground func(uintptr) bool
	registered func() (rawRegistration, bool)
	register   func(rawRegistration) bool
	read       func(uintptr, *rawMousePacket) uint32
}

// Windows allows just one mouse registration per process. Serialize changes
// and inspect the existing registrations before both installing and removing.
var rawMouseRegistration sync.Mutex

// RawMouse belongs to one Viewer window and one selected physical device.
// The window thread serializes Read and Close. Close on WM_INPUT_DEVICE_CHANGE,
// loss of focus, device removal, escape, generation changes and teardown.
type RawMouse struct {
	ops     rawMouseOps
	reg     rawRegistration
	device  uintptr
	current func() bool
	packet  rawMousePacket
}

// RegisterRawMouse is called explicitly by the application's sole input owner.
// current must attest the original window, lock generation and local focus.
// inputSink requests RIDEV_INPUTSINK notifications but never authorizes
// background input. No cursor clipping or process-wide legacy suppression.
func RegisterRawMouse(hwnd, device uintptr, inputSink bool, current func() bool) (*RawMouse, error) {
	list := user32.NewProc("GetRegisteredRawInputDevices")
	register := user32.NewProc("RegisterRawInputDevices")
	read := user32.NewProc("GetRawInputData")
	return registerRawMouse(hwnd, device, inputSink, current, rawMouseOps{
		foreground: func(hwnd uintptr) bool {
			var pid uint32
			tid, _, _ := windowProcess.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			fg, _, _ := foregroundWindow.Call()
			return fg == hwnd && pid == windows.GetCurrentProcessId() && tid == uintptr(windows.GetCurrentThreadId())
		},
		registered: func() (rawRegistration, bool) {
			var regs [64]rawRegistration
			count := uint32(len(regs))
			n, _, _ := list.Call(uintptr(unsafe.Pointer(&regs[0])), uintptr(unsafe.Pointer(&count)), unsafe.Sizeof(regs[0]))
			if n > uintptr(len(regs)) {
				return rawRegistration{}, false
			}
			for _, r := range regs[:n] {
				if r.page == 1 && (r.usage == 2 || r.usage == 0) {
					return r, true
				}
			}
			return rawRegistration{}, true
		},
		register: func(r rawRegistration) bool {
			ok, _, _ := register.Call(uintptr(unsafe.Pointer(&r)), 1, unsafe.Sizeof(r))
			return ok != 0
		},
		read: func(handle uintptr, p *rawMousePacket) uint32 {
			size := uint32(unsafe.Sizeof(*p))
			n, _, _ := read.Call(handle, ridInput, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&size)), unsafe.Sizeof(p.header))
			return uint32(n)
		},
	})
}

func registerRawMouse(hwnd, device uintptr, sink bool, current func() bool, ops rawMouseOps) (*RawMouse, error) {
	if hwnd == 0 || device == 0 || current == nil {
		return nil, input.ErrEvent
	}
	reg := rawRegistration{page: 1, usage: 2, flags: ridevDevNotify, hwnd: hwnd}
	if sink {
		reg.flags |= ridevInputSink
	}
	rawMouseRegistration.Lock()
	defer rawMouseRegistration.Unlock()
	if other, ok := ops.registered(); !ok || other != (rawRegistration{}) || !ops.foreground(hwnd) || !current() || !ops.register(reg) {
		return nil, input.ErrDevice
	}
	return &RawMouse{ops: ops, reg: reg, device: device, current: current}, nil
}

func (m *RawMouse) active() bool {
	return m != nil && m.current != nil && m.current() && m.ops.foreground(m.reg.hwnd)
}

// Read handles one WM_INPUT without reading ahead across keyboard events.
// The caller must still pass foreground messages to DefWindowProc and suppress
// duplicate legacy mouse forwarding. On error, end the lease and Close.
func (m *RawMouse) Read(wParam, lParam uintptr) (RawMouseEvents, error) {
	if !m.active() || wParam != 0 || lParam == 0 { // RIM_INPUT only
		if m != nil {
			m.current = nil
		}
		return RawMouseEvents{}, input.ErrPaused
	}
	size := uint32(unsafe.Sizeof(m.packet))
	n := m.ops.read(lParam, &m.packet)
	h := m.packet.header
	if n != size || h.size != size || h.kind != 0 || h.device != m.device || h.wParam != wParam {
		m.current = nil
		return RawMouseEvents{}, input.ErrDevice
	}
	out, err := m.packet.events()
	if err != nil || !m.active() {
		m.current = nil
		if err == nil {
			err = input.ErrPaused
		}
		return RawMouseEvents{}, err
	}
	return out, nil
}

func (m *RawMouse) Close() error {
	if m == nil || m.reg.hwnd == 0 {
		return nil
	}
	m.current = nil
	rawMouseRegistration.Lock()
	defer rawMouseRegistration.Unlock()
	reg, ok := m.ops.registered()
	if !ok {
		return input.ErrDevice
	}
	if reg != m.reg {
		m.reg = rawRegistration{}
		return input.ErrDevice
	}
	if !m.ops.register(rawRegistration{page: 1, usage: 2, flags: ridevRemove}) {
		return input.ErrDevice
	}
	m.reg = rawRegistration{}
	return nil
}
