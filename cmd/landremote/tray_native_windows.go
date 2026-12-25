//go:build windows

package main

import (
	"errors"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Native messages used by the tray window and its standard controls.
const (
	wmDestroy         = 0x2
	wmClose           = 0x10
	wmQueryEndSession = 0x11
	wmEndSession      = 0x16
	wmSetRedraw       = 0xb
	wmSetFont         = 0x30
	wmCommand         = 0x111
	wmTimer           = 0x113
	wmDPIChanged      = 0x2e0
	wmLeftButtonUp    = 0x202
	wmLeftDoubleClick = 0x203
	wmRightButtonUp   = 0x205
	bmSetCheck        = 0xf1
	lbAddString       = 0x180
	lbResetContent    = 0x184
	lbSetCurSel       = 0x186
	lbGetCurSel       = 0x188
	cbAddString       = 0x143
	cbGetCurSel       = 0x147
	cbSetCurSel       = 0x14e
	emSetLimitText    = 0xc5
)

var trayUser = windows.NewLazySystemDLL("user32.dll")
var trayGDI = windows.NewLazySystemDLL("gdi32.dll")
var trayShell = windows.NewLazySystemDLL("shell32.dll")
var trayKernel = windows.NewLazySystemDLL("kernel32.dll")
var postMessage = trayUser.NewProc("PostMessageW")
var sendMessage = trayUser.NewProc("SendMessageW")
var showWindow = trayUser.NewProc("ShowWindow")
var enableWindow = trayUser.NewProc("EnableWindow")
var destroyWindow = trayUser.NewProc("DestroyWindow")
var defProc = trayUser.NewProc("DefWindowProcW")
var foreground = trayUser.NewProc("SetForegroundWindow")
var deleteObject = trayGDI.NewProc("DeleteObject")
var notifyIcon = trayShell.NewProc("Shell_NotifyIconW")
var findTaskbar = trayUser.NewProc("FindWindowW")
var taskbarClass = wide("Shell_TrayWnd")

func wide(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
	return p
}

func registerMsg(s string) uintptr {
	r, _, _ := trayUser.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide(s))))
	return r
}

//go:uintptrescapes
func send(h, m, w, l uintptr) uintptr { v, _, _ := sendMessage.Call(h, m, w, l); return v }
func setText(h uintptr, s string) {
	trayUser.NewProc("SetWindowTextW").Call(h, uintptr(unsafe.Pointer(wide(s))))
}

func checked(h uintptr, v bool) { send(h, bmSetCheck, boolWord(v), 0) }
func boolWord(v bool) uintptr {
	if v {
		return 1
	}
	return 0
}

type trayPoint struct{ X, Y int32 }
type trayMsg struct {
	Window  uintptr
	Message uint32
	W, L    uintptr
	Time    uint32
	Point   trayPoint
	Private uint32
}

type trayClass struct {
	Size, Style                   uint32
	Proc                          uintptr
	ClassExtra, WindowExtra       int32
	Instance, Icon, Cursor, Brush uintptr
	Menu, Name                    *uint16
	SmallIcon                     uintptr
}

type notifyData struct {
	Size                uint32
	Window              uintptr
	ID, Flags, Callback uint32
	Icon                uintptr
	Tip                 [128]uint16
	State, StateMask    uint32
	Info                [256]uint16
	Version             uint32
	Title               [64]uint16
	InfoFlags           uint32
	GUID                [16]byte
	Balloon             uintptr
}

func (n *notifyData) text(s string) {
	n.Tip = [128]uint16{}
	v, _ := windows.UTF16FromString(s)
	copy(n.Tip[:127], v)
}

type bitmapHeader struct {
	Size                   uint32
	Width, Height          int32
	Planes, Bits           uint16
	Compression, ImageSize uint32
	XPels, YPels           int32
	Used, Important        uint32
}

type iconInfo struct {
	Icon        int32
	X, Y        uint32
	Mask, Color uintptr
}

func makeTrayIcon(size int, color uint32) (uintptr, error) {
	b := bitmapHeader{Size: 40, Width: int32(size), Height: -int32(size), Planes: 1, Bits: 32}
	var bits unsafe.Pointer
	dib, _, e := trayGDI.NewProc("CreateDIBSection").Call(0, uintptr(unsafe.Pointer(&b)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if dib == 0 {
		return 0, e
	}
	defer deleteObject.Call(dib)
	pixels := unsafe.Slice((*uint32)(bits), size*size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := 2*x-size+1, 2*y-size+1
			if dx*dx+dy*dy <= (size-3)*(size-3) {
				pixels[y*size+x] = 0xff000000 | color
			} else {
				pixels[y*size+x] = 0
			}
		}
	}
	mask, _, e := trayGDI.NewProc("CreateBitmap").Call(uintptr(size), uintptr(size), 1, 1, 0)
	if mask == 0 {
		return 0, e
	}
	defer deleteObject.Call(mask)
	info := iconInfo{Icon: 1, Mask: mask, Color: dib}
	h, _, e := trayUser.NewProc("CreateIconIndirect").Call(uintptr(unsafe.Pointer(&info)))
	if h == 0 {
		return 0, e
	}
	return h, nil
}

func copyDeviceID(hwnd uintptr, s string) error {
	v, e := windows.UTF16FromString(s)
	if e != nil {
		return e
	}
	ok, _, _ := trayUser.NewProc("OpenClipboard").Call(hwnd)
	if ok == 0 {
		return errors.New("clipboard busy")
	}
	defer trayUser.NewProc("CloseClipboard").Call()
	size := uintptr(2 * len(v))
	h, _, e := trayKernel.NewProc("GlobalAlloc").Call(2, size)
	if h == 0 {
		return e
	}
	dst, _, e := trayKernel.NewProc("GlobalLock").Call(h)
	if dst == 0 {
		trayKernel.NewProc("GlobalFree").Call(h)
		return e
	}
	trayKernel.NewProc("RtlMoveMemory").Call(dst, uintptr(unsafe.Pointer(&v[0])), size)
	trayKernel.NewProc("GlobalUnlock").Call(h)
	trayUser.NewProc("EmptyClipboard").Call()
	ok, _, e = trayUser.NewProc("SetClipboardData").Call(13, h)
	if ok == 0 {
		trayKernel.NewProc("GlobalFree").Call(h)
		return e
	}
	return nil
}
