package windisplay

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type dxgiDesc1 struct {
	Description                                                     [128]uint16
	Vendor, Device, Subsystem, Revision                             uint32
	DedicatedVideoMemory, DedicatedSystemMemory, SharedSystemMemory uintptr
	LUID                                                            luid
	Flags                                                           uint32
}

type dxgiObject struct{ methods *[14]uintptr }

func (o *dxgiObject) release() {
	syscall.SyscallN(o.methods[2], uintptr(unsafe.Pointer(o)))
}

func enumerateRenderGPUs() ([]renderGPU, error) {
	iid := windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	var factory *dxgiObject
	hr, _, _ := create.Call(uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1: HRESULT %#x", uint32(hr))
	}
	defer factory.release()
	var gpus []renderGPU
	for i := uintptr(0); ; i++ {
		var adapter *dxgiObject
		// IDXGIFactory1::EnumAdapters1 follows the twelve inherited methods.
		hr, _, _ := syscall.SyscallN(factory.methods[12], uintptr(unsafe.Pointer(factory)), i, uintptr(unsafe.Pointer(&adapter)))
		if uint32(hr) == 0x887a0002 { // DXGI_ERROR_NOT_FOUND
			return gpus, nil
		}
		if int32(hr) < 0 {
			return nil, fmt.Errorf("EnumAdapters1: HRESULT %#x", uint32(hr))
		}
		var desc dxgiDesc1
		hr, _, _ = syscall.SyscallN(adapter.methods[10], uintptr(unsafe.Pointer(adapter)), uintptr(unsafe.Pointer(&desc))) // IDXGIAdapter1::GetDesc1
		adapter.release()
		if int32(hr) < 0 {
			continue
		}
		path, err := adapterPath(desc.LUID)
		if err != nil {
			// Unidentified adapters cannot be ruled out as root-enumerated displays.
			continue
		}
		gpus = append(gpus, renderGPU{id: adapterID(desc.LUID), vendor: desc.Vendor, flags: desc.Flags, memory: uint64(desc.DedicatedVideoMemory), path: path, name: windows.UTF16ToString(desc.Description[:])})
	}
}
