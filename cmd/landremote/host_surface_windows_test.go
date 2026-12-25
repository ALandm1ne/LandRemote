package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Only our own never-shown test window is marked. No tray, capture, system
// input or existing device state; re-enter in a child to check its actual parent.
func TestHostControlsOwnedWindow(t *testing.T) {
	const child = "LANDREMOTE_TEST_PARENT_CONTROLS"
	if want := os.Getenv(child); want != "" {
		probe := parentHostControlsAvailable()
		if got := probe != nil && probe(); got != (want == "present") {
			t.Fatalf("observed parent's controls = %t, marker = %s", got, want)
		}
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w := &trayWindow{}
	h := w.create(wide("STATIC"), wide("LandRemote test (hidden)"), 0x80000000 /* WS_POPUP */, 0, 0, 1, 1, 0, 0)
	if h == 0 {
		t.Fatal("could not create hidden test window")
	}
	defer destroyWindow.Call(h)
	key := uintptr(unsafe.Pointer(hostControlsProperty)) // rooted for process lifetime
	probe := func() bool { return markedHostWindow(windows.HWND(h), uint32(os.Getpid())) }
	if probe() || windows.IsWindowVisible(windows.HWND(h)) {
		t.Fatal("unmarked or visible test surface")
	}
	if ok, _, err := trayUser.NewProc("SetPropW").Call(h, key, 1); ok == 0 {
		t.Fatal(err)
	}
	if !probe() || markedHostWindow(windows.HWND(h), ^uint32(0)) || markedHostWindow(windows.HWND(h), 0) {
		t.Fatal("marker must belong to the expected nonzero process")
	}
	checkChild := func(marker, hint string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostControlsOwnedWindow$")
		cmd.Env = append(os.Environ(), child+"="+marker, "LANDREMOTE_HOST_WINDOW="+hint)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child marker %s: %v: %s", marker, err, out)
		}
	}
	hint := strconv.FormatUint(uint64(h), 10)
	checkChild("present", hint)
	checkChild("absent", "") // old shell or standalone bridge
	checkChild("absent", "not-a-window")
	trayUser.NewProc("RemovePropW").Call(h, key)
	if probe() {
		t.Fatal("window still trusted after removal of its management marker")
	}
	checkChild("absent", hint)
}
