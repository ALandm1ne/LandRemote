package windisplay

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"time"
	"unsafe"
)

var (
	setupAPI        = windows.NewLazySystemDLL("setupapi.dll")
	getClassDevs    = setupAPI.NewProc("SetupDiGetClassDevsW")
	enumInterfaces  = setupAPI.NewProc("SetupDiEnumDeviceInterfaces")
	interfaceDetail = setupAPI.NewProc("SetupDiGetDeviceInterfaceDetailW")
	destroyInfo     = setupAPI.NewProc("SetupDiDestroyDeviceInfoList")
	sudoInterface   = windows.GUID{Data1: 0xe5bcc234, Data2: 0x1e0c, Data3: 0x418a, Data4: [8]byte{0xa0, 0xd4, 0xef, 0x8b, 0x75, 0x01, 0x41, 0x4d}}
)

type SudoVDAProvider struct{ sudoVDADevice[windows.Handle] }

func NewSudoVDAProvider() *SudoVDAProvider {
	return &SudoVDAProvider{sudoVDADevice[windows.Handle]{open: openSudoInterface, closeHandle: windows.CloseHandle, control: ioctl}}
}
func (*SudoVDAProvider) Name() string { return "SudoVDA" }

func sudoDevicePath() (string, error) {
	const presentInterfaces = 2 | 16
	set, _, err := getClassDevs.Call(uintptr(unsafe.Pointer(&sudoInterface)), 0, 0, presentInterfaces)
	if set == uintptr(windows.InvalidHandle) {
		return "", err
	}
	defer destroyInfo.Call(set)
	var info struct {
		Size     uint32
		Class    windows.GUID
		Flags    uint32
		Reserved uintptr
	}
	info.Size = uint32(unsafe.Sizeof(info))
	ok, _, err := enumInterfaces.Call(set, 0, uintptr(unsafe.Pointer(&sudoInterface)), 0, uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return "", err
	}
	var size uint32
	_, _, err = interfaceDetail.Call(set, uintptr(unsafe.Pointer(&info)), 0, 0, uintptr(unsafe.Pointer(&size)), 0)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return "", err
	}
	if size < 6 || size > 1<<20 {
		return "", errors.New("invalid device interface detail size")
	}
	buf := make([]uint16, (size+1)/2)
	// cbSize is 6 for the packed Win32 structure and 8 on Win64.
	// DevicePath begins immediately after the DWORD on both architectures.
	buf[0] = 6
	if unsafe.Sizeof(uintptr(0)) == 8 {
		buf[0] = 8
	}
	ok, _, err = interfaceDetail.Call(set, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&buf[0])), uintptr(size), 0, 0)
	if ok == 0 {
		return "", err
	}
	return windows.UTF16ToString(buf[2:]), nil
}

func ioctl(h windows.Handle, code uint32, in *byte, ins uintptr, out *byte, outs uintptr) error {
	var n uint32
	if err := windows.DeviceIoControl(h, code, in, uint32(ins), out, uint32(outs), &n, nil); err != nil {
		return fmt.Errorf("SudoVDA IOCTL %#x: %w", code, err)
	}
	if uintptr(n) != outs {
		return fmt.Errorf("SudoVDA IOCTL %#x returned %d bytes, expected %d", code, n, outs)
	}
	return nil
}
func openSudoInterface() (windows.Handle, error) {
	path, err := sudoDevicePath()
	if err != nil {
		return 0, errors.Join(ErrVirtualDisplayUnavailable, err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, errors.Join(ErrVirtualDisplayUnavailable, err)
	}
	return h, nil
}
func (p *SudoVDAProvider) Create(ctx context.Context, s VirtualDisplaySpec) (VirtualTarget, error) {
	params, err := addParams(s)
	if err != nil {
		return VirtualTarget{}, err
	}
	out, err := p.add(ctx, s, &params)
	if err != nil {
		return VirtualTarget{}, err
	}
	v := VirtualTarget{AdapterLUID: out.AdapterLUID, TargetID: out.TargetID, MonitorGUID: params.MonitorGUID}
	deadline := time.Now().Add(1500 * time.Millisecond)
	for delay := 25 * time.Millisecond; ; delay = min(2*delay, 200*time.Millisecond) {
		if mon, err := locateVirtual(allPaths, v); err == nil {
			v.GdiDeviceName, v.MonitorDevicePath = mon.id.GdiDeviceName, mon.id.MonitorDevicePath
			if v.MonitorDevicePath != "" && v.GdiDeviceName != "" {
				return v, nil
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			return v, nil
		}
		select {
		case <-ctx.Done():
			return VirtualTarget{}, errors.Join(ctx.Err(), p.Remove(context.WithoutCancel(ctx), v.MonitorGUID))
		case <-time.After(min(delay, left)):
		}
	}
}
func (p *SudoVDAProvider) Remove(ctx context.Context, g [16]byte) error {
	in := sudoVDARemoveParams{g}
	return p.call(ctx, ioctlRemoveVirtualDisplay, bytePtr(&in), unsafe.Sizeof(in), nil, 0)
}
func (p *SudoVDAProvider) WatchdogTimeout(ctx context.Context) (time.Duration, error) {
	var out sudoVDAWatchdogOut
	err := p.call(ctx, ioctlGetWatchdog, nil, 0, bytePtr(&out), unsafe.Sizeof(out))
	return time.Duration(out.Timeout) * time.Second, err
}
func (p *SudoVDAProvider) Ping(ctx context.Context) error {
	return p.call(ctx, ioctlDriverPing, nil, 0, nil, 0)
}
