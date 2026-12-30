package wininput

import (
	"encoding/binary"
	"sync/atomic"

	"golang.org/x/sys/windows"

	"landremote/internal/input"
)

// ViGEmClient include/ViGEm/km/BusShared.h, common ABI 1. Fixed buffered
// IOCTLs on FILE_DEVICE_BUS_EXTENDER. No client DLL or runtime SDK lookup.
const (
	vigemWrite   = 0x2a<<16 | 2<<14
	vigemPlug    = vigemWrite | 0x801<<2
	vigemUnplug  = vigemWrite | 0x802<<2
	vigemVersion = vigemWrite | 0x803<<2
	vigemReady   = vigemWrite | 0x804<<2
	vigemNotify  = vigemWrite | 1<<14 | 0xa01<<2
	vigemSubmit  = vigemWrite | 0xa02<<2
	vigemIndex   = vigemWrite | 1<<14 | 0xa07<<2
)

// One non-inheritable file handle per target. The kernel assigns the owner
// from the file object. Never adopt an existing device or unplug serial zero.
type vigemBus interface {
	command(code uint32, data []byte) error
	listen(serial uint32, output *atomic.Uint64) error
	cancel() error
	close() error
}

type vigemTarget struct {
	bus      vigemBus
	serial   uint32
	report   [20]byte
	feedback atomic.Uint64
}

var _ input.GamepadFeedback = (*vigemTarget)(nil)

// ProbeGamepad verifies the active interface and common ABI without ever
// attaching a controller. The result is advisory and is not cached.
func ProbeGamepad() GamepadStatus {
	bus, status := connectViGEm()
	if bus != nil {
		bus.close()
	}
	return status
}

func connectViGEm() (vigemBus, GamepadStatus) {
	if vigemQuarantined.Load() {
		return nil, GamepadStatus{Reason: "vigembus_quarantined"}
	}
	id := windows.GUID{Data1: 0x96e42b22, Data2: 0xf5e9, Data3: 0x42f8,
		Data4: [8]byte{0xb0, 0x43, 0xed, 0x0f, 0x93, 0x2f, 0x01, 0x4f}}
	paths, err := windows.CM_Get_Device_Interface_List("", &id, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	return selectViGEm(paths, err, openViGEm)
}

func selectViGEm(paths []string, err error, open func(string) (vigemBus, error)) (vigemBus, GamepadStatus) {
	if err == windows.ERROR_NO_SUCH_DEVICE_INTERFACE || (err == nil && len(paths) == 0) {
		return nil, GamepadStatus{Reason: ViGEmBusNotInstalled}
	}
	if err != nil || len(paths) != 1 {
		return nil, GamepadStatus{Reason: "vigembus_enumeration_failed"}
	}
	bus, err := open(paths[0])
	if err != nil {
		return nil, GamepadStatus{Reason: "vigembus_open_failed"}
	}
	if bus.command(vigemVersion, []byte{8, 0, 0, 0, 1, 0, 0, 0}) != nil {
		bus.close()
		return nil, GamepadStatus{Reason: "vigembus_incompatible"}
	}
	return bus, GamepadStatus{Available: true}
}

// OpenGamepad is the local device owner's factory for GamepadManager.Attach.
// The owner must independently admit the installed driver and approve the
// lease before calling. The resulting target has a single serialized writer.
func OpenGamepad() (input.GamepadDevice, error) {
	bus, status := connectViGEm()
	if !status.Available {
		return nil, input.ErrDevice
	}
	return createX360(bus)
}

func createX360(bus vigemBus) (input.GamepadDevice, error) {
	d := &vigemTarget{bus: bus}
	ready := false
	defer func() {
		if !ready {
			d.Close()
		}
	}()
	// Xbox360Wired = 0, Microsoft's standard wired VID/PID. The driver
	// chooses the XInput index independently of this bus serial number.
	plug := [16]byte{0: 16, 12: 0x5e, 13: 0x04, 14: 0x8e, 15: 0x02}
	for serial := uint32(1); serial <= 16; serial++ {
		binary.LittleEndian.PutUint32(plug[4:], serial)
		err := bus.command(vigemPlug, plug[:])
		if err == nil {
			d.serial = serial
			break
		}
		// A completed collision is safe to skip. Never retry an uncertain
		// creation or send compensation to an unowned target.
		if err != windows.ERROR_INVALID_PARAMETER && err != windows.ERROR_ALREADY_EXISTS && err != windows.ERROR_FILE_EXISTS {
			return nil, input.ErrDevice
		}
	}
	// A ready PDO may still lack an XInput slot when all four are occupied.
	// The GET_USER_INDEX handler fails in this case. No player index is forced.
	index := [12]byte{12}
	binary.LittleEndian.PutUint32(index[4:], d.serial)
	if d.serial == 0 || d.control(vigemReady) != nil ||
		bus.command(vigemIndex, index[:]) != nil ||
		binary.LittleEndian.Uint32(index[:]) != 12 || binary.LittleEndian.Uint32(index[4:]) != d.serial ||
		binary.LittleEndian.Uint32(index[8:]) >= 4 ||
		d.Neutralize() != nil ||
		bus.listen(d.serial, &d.feedback) != nil {
		return nil, input.ErrDevice
	}
	ready = true
	return d, nil
}

func (d *vigemTarget) control(code uint32) error {
	b := [8]byte{8}
	binary.LittleEndian.PutUint32(b[4:], d.serial)
	return d.bus.command(code, b[:])
}

func (d *vigemTarget) Report(s input.GamepadState) error {
	return d.ReportIf(s, nil)
}

func (d *vigemTarget) ReportIf(s input.GamepadState, allowed func() bool) error {
	if d.bus == nil || d.serial == 0 {
		return input.ErrDevice
	}
	if !s.Valid() {
		return input.ErrEvent
	}
	b := &d.report
	b[0] = 20
	le := binary.LittleEndian
	le.PutUint32(b[4:], d.serial)
	le.PutUint16(b[8:], s.Buttons)
	b[10], b[11] = s.LT, s.RT
	le.PutUint16(b[12:], uint16(s.LX))
	le.PutUint16(b[14:], uint16(s.LY))
	le.PutUint16(b[16:], uint16(s.RX))
	le.PutUint16(b[18:], uint16(s.RY))
	if allowed != nil && !allowed() {
		return input.ErrPaused
	}
	return d.bus.command(vigemSubmit, b[:])
}

func (d *vigemTarget) Neutralize() error { return d.Report(input.GamepadState{}) }

const vigemFeedbackFailed = ^uint64(0)

func (d *vigemTarget) Rumble() (uint64, uint8, uint8, error) {
	v := d.feedback.Load()
	if d.bus == nil || v == vigemFeedbackFailed {
		return 0, 0, 0, input.ErrDevice
	}
	return v >> 16, uint8(v >> 8), uint8(v), nil
}

// Cleanup stages run even on error or panic. Attempt another neutral on
// Close so the native target is also safe when used outside the manager.
func (d *vigemTarget) Close() (err error) {
	if d.bus == nil {
		return nil
	}
	run := func(f func() error) {
		if f() != nil {
			err = input.ErrDevice
		}
	}
	defer func() { d.bus = nil }()
	defer run(d.bus.close)
	if d.serial != 0 {
		defer run(func() error { return d.control(vigemUnplug) })
		defer run(d.bus.cancel)
		run(d.Neutralize)
	}
	return
}
