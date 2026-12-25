//go:build windows

package main

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// OPENFILENAMEW, including the reserved fields used by Explorer dialogs.
type openFileName struct {
	size               uint32
	owner, instance    uintptr
	filter, custom     *uint16
	maxCustom, index   uint32
	file               *uint16
	maxFile            uint32
	titleFile          *uint16
	maxTitle           uint32
	initial, title     *uint16
	flags              uint32
	offset, extension  uint16
	defExt             *uint16
	data, hook         uintptr
	template           *uint16
	reserved           uintptr
	reserved2, flagsEx uint32
}

const (
	ofnNoChangeDir      = 0x08
	ofnEnableHook       = 0x20
	ofnAllowMultiSelect = 0x200
	ofnPathMustExist    = 0x800
	ofnFileMustExist    = 0x1000
	ofnExplorer         = 0x80000
)

var chooseFiles = windows.NewLazySystemDLL("comdlg32.dll").NewProc("GetOpenFileNameW")

var pickerThreads sync.Map
var dialogParent = stationUser32.NewProc("GetParent")
var closeDialog = stationUser32.NewProc("PostMessageW")

type filePicker struct {
	mu   sync.Mutex
	hwnd uintptr
	ctx  context.Context
}

func (p *filePicker) cancel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hwnd != 0 {
		closeDialog.Call(p.hwnd, 0x10, 0, 0)
	}
}

var filePickerHook = windows.NewCallback(func(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	v, ok := pickerThreads.Load(windows.GetCurrentThreadId())
	if !ok {
		return 0
	}
	p := v.(*filePicker)
	switch msg {
	case 0x110: // WM_INITDIALOG on the Explorer-style hook child
		p.mu.Lock()
		p.hwnd, _, _ = dialogParent.Call(hwnd)
		p.mu.Unlock()
		if p.ctx.Err() != nil {
			p.cancel()
		}
	case 2: // WM_DESTROY
		p.mu.Lock()
		p.hwnd = 0
		p.mu.Unlock()
	}
	return 0
})

func pickLocalFiles(ctx context.Context) []string {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	p := &filePicker{ctx: ctx}
	id := windows.GetCurrentThreadId()
	pickerThreads.Store(id, p)
	defer pickerThreads.Delete(id)
	stop := context.AfterFunc(ctx, p.cancel)
	defer stop()
	if ctx.Err() != nil {
		return nil
	}
	buf := make([]uint16, 65536)
	title, _ := windows.UTF16PtrFromString("发送文件…")
	dlg := openFileName{file: &buf[0], maxFile: uint32(len(buf)), title: title, hook: filePickerHook, flags: ofnExplorer | ofnAllowMultiSelect | ofnFileMustExist | ofnPathMustExist | ofnNoChangeDir | ofnEnableHook}
	dlg.size = uint32(unsafe.Sizeof(dlg))
	ok, _, _ := chooseFiles.Call(uintptr(unsafe.Pointer(&dlg)))
	if ok == 0 {
		return nil
	}
	var parts []string
	for len(buf) > 0 && buf[0] != 0 {
		n := 0
		for n < len(buf) && buf[n] != 0 {
			n++
		}
		if n == len(buf) {
			return nil
		}
		parts = append(parts, windows.UTF16ToString(buf[:n]))
		buf = buf[n+1:]
	}
	if len(parts) <= 1 {
		return parts
	}
	dir := parts[0]
	paths := parts[1:]
	for i := range paths {
		paths[i] = filepath.Join(dir, paths[i])
	}
	return paths
}
