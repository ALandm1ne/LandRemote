//go:build windows && cgo

package winaudio

import (
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Enumeration must never activate a render or capture client. Keep the same
// thread throughout so an unbalanced CoInitializeEx is observable afterwards.
func TestListOutputDevicesReadOnly(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	getCount := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")
	handles := func() uint32 {
		var n uint32
		ok, _, err := getCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n)))
		if ok == 0 {
			t.Fatal(err)
		}
		return n
	}
	enumerate := func() int {
		devices, err := ListOutputDevices()
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]bool)
		defaults := 0
		for i, d := range devices {
			if d.ID == "" || d.Name == "" || !d.Active || seen[d.ID] {
				t.Fatalf("invalid or duplicate active endpoint at index %d", i)
			}
			seen[d.ID] = true
			if d.IsDefault {
				defaults++
			}
		}
		if defaults > 1 {
			t.Fatalf("%d console defaults", defaults)
		}
		return len(devices)
	}
	// COM/RPC and Go workers may start lazily. Compare complete batches
	// after warm-up and require a plateau instead of testing a single delta.
	var counts [4]uint32
	var active int
	for i := range counts {
		for range 32 {
			active = enumerate()
		}
		counts[i] = handles()
	}
	t.Logf("active outputs %d, process handles after each batch of 32: %v", active, counts)
	if min(counts[2], counts[3]) > max(counts[0], counts[1])+4 {
		t.Fatalf("sustained handle growth: %v", counts)
	}
	// Cover RPC_E_CHANGED_MODE and S_FALSE. The caller must still own
	// exactly one initialization after enumeration in either apartment.
	for _, mode := range []uint32{windows.COINIT_APARTMENTTHREADED, windows.COINIT_MULTITHREADED, windows.COINIT_APARTMENTTHREADED} {
		func() {
			if err := windows.CoInitializeEx(0, mode); err != nil {
				t.Fatalf("apartment %d not clean: %v", mode, err)
			}
			defer windows.CoUninitialize()
			enumerate()
			err := windows.CoInitializeEx(0, mode)
			if err == nil || err == syscall.Errno(1) {
				windows.CoUninitialize()
			}
			if err != syscall.Errno(1) { // S_FALSE
				t.Fatalf("caller apartment %d was lost: %v", mode, err)
			}
		}()
	}
}
