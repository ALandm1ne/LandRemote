package main

import (
	"os"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Qt marks its own top-level window only while local management is reachable.
// Stdio, a window title, or another instance's notification icon is not proof.
var hostControlsProperty = wide("LandRemote.HostControls.v1")
var getHostControlsProperty = trayUser.NewProc("GetPropW")

func markedHostWindow(h windows.HWND, owner uint32) bool {
	var pid uint32
	if h == 0 || owner == 0 {
		return false
	}
	if tid, _ := windows.GetWindowThreadProcessId(h, &pid); tid == 0 || pid != owner {
		return false
	}
	value, _, _ := getHostControlsProperty.Call(uintptr(h), uintptr(unsafe.Pointer(hostControlsProperty)))
	return value == 1
}

// The inherited HWND is a lookup hint only. Check ownership and capability on
// every invocation, including after hide/show; never enumerate other apps.
func parentHostControlsAvailable() func() bool {
	h, err := strconv.ParseUint(os.Getenv("LANDREMOTE_HOST_WINDOW"), 10, strconv.IntSize)
	pid := os.Getppid()
	if err != nil || h == 0 || pid <= 0 {
		return nil
	}
	return func() bool { return markedHostWindow(windows.HWND(h), uint32(pid)) }
}
