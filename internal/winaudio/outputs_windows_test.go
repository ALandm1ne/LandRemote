//go:build windows && cgo

package winaudio

import (
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestRenderProgressABI(t *testing.T) {
	var p nativeProgress
	var w nativeWatchSample
	var h nativeHeartbeat
	var e nativeError
	progress := [...]uintptr{unsafe.Sizeof(p), unsafe.Alignof(p),
		unsafe.Offsetof(p.submitted_frames), unsafe.Offsetof(p.position), unsafe.Offsetof(p.frequency), unsafe.Offsetof(p.qpc_100ns),
		unsafe.Offsetof(p.padding_frames), unsafe.Offsetof(p.capacity_frames), unsafe.Offsetof(p.flags), unsafe.Offsetof(p.clock_hr)}
	watch := [...]uintptr{unsafe.Sizeof(w), unsafe.Alignof(w),
		unsafe.Offsetof(w.sequence), unsafe.Offsetof(w.dirty_mask), unsafe.Offsetof(w.flags), unsafe.Offsetof(w.counts)}
	t.Logf("lr_audio_progress_v1 size=%d align=%d offsets=%v", progress[0], progress[1], progress[2:])
	t.Logf("lr_audio_watch_sample_v1 size=%d align=%d offsets=%v counts=%d", watch[0], watch[1], watch[2:], len(w.counts))
	if progress != [...]uintptr{48, 8, 0, 8, 16, 24, 32, 36, 40, 44} ||
		watch != [...]uintptr{48, 8, 0, 8, 12, 16} || len(w.counts) != 8 {
		t.Fatal("cgo render ABI layout differs from v1")
	}
	heartbeat := [...]uintptr{unsafe.Sizeof(h), unsafe.Alignof(h), unsafe.Offsetof(h.call_seq), unsafe.Offsetof(h.stage), unsafe.Offsetof(h.flags)}
	detail := [...]uintptr{unsafe.Sizeof(e), unsafe.Alignof(e), unsafe.Offsetof(e.stage), unsafe.Offsetof(e.hr), unsafe.Offsetof(e.detail), unsafe.Offsetof(e.reserved)}
	if heartbeat != [...]uintptr{16, 8, 0, 8, 12} || detail != [...]uintptr{16, 4, 0, 4, 8, 12} {
		t.Fatalf("heartbeat=%v detail=%v", heartbeat, detail)
	}
}

func TestNativeCommitRevisionFence(t *testing.T) {
	control, err := newRenderControl()
	if err != nil {
		t.Fatal(err)
	}
	defer control.destroy()
	c := control.(*wasapiControl)
	if c.allows(0) || c.allows(1) {
		t.Fatal("uninitialized control authorized real audio")
	}
	const original = uint64(1)<<40 + 7
	c.publish(original, false)
	if !c.allows(original) || c.allows(7) {
		t.Fatal("revision is not a 64-bit fence")
	}
	revoked := make(chan struct{})
	go func() {
		c.publish(original+1, false)
		close(revoked)
	}()
	<-revoked
	if c.allows(original) || !c.allows(original+1) {
		t.Fatal("native revocation failed")
	}
	c.publish(original+2, true)
	c.publish(original+3, false)
	if c.allows(original+2) || c.allows(original+3) {
		t.Fatal("closing fence reopened")
	}
}

func TestRenderCaptureNotificationIsolation(t *testing.T) {
	for _, tc := range []struct {
		flow, role uint32
		capture    bool
		renderBit  int
	}{
		{0, 0, true, 0}, {0, 1, false, 1}, {0, 2, false, 2}, {0, 3, false, 7},
		{1, 0, false, -1}, {1, 1, false, -1}, {1, 2, false, -1},
	} {
		capture, bit := defaultNotification(tc.flow, tc.role)
		if capture != tc.capture || bit != tc.renderBit {
			t.Errorf("flow %d role %d notified capture=%t, render bit=%d", tc.flow, tc.role, capture, bit)
		}
	}
	// A render watcher must survive several failed client creations. This
	// exercises COM registration and S_FALSE balance without opening hardware.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	control, err := newRenderControl()
	if err != nil {
		t.Fatal(err)
	}
	defer control.destroy()
	func() {
		if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil {
			t.Fatal(err)
		}
		defer windows.CoUninitialize()
		watch, err := control.openWatch()
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if err := watch.close(); err != nil {
					t.Error(err)
				}
			}()
			for range 3 {
				if device, err := watch.prepare("landremote-test-invalid-endpoint"); err == nil {
					_ = device.close()
					t.Fatal("invalid ID reached an active endpoint")
				}
				if _, _, err := watch.poll(); err != nil {
					t.Fatal(err)
				}
			}
		}()
		if seq, stage := control.heartbeat(); seq == 0 || stage != 0 {
			t.Fatalf("native heartbeat sequence=%d stage=%d", seq, stage)
		}
		err = windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
		if err == nil || err == syscall.Errno(1) {
			windows.CoUninitialize()
		}
		if err != syscall.Errno(1) {
			t.Fatalf("outer COM initialization was lost: %v", err)
		}
	}()
	// A leaked S_FALSE reference would keep this thread in the MTA.
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
		t.Fatalf("MTA leaked: %v", err)
	}
	defer windows.CoUninitialize()
	if watch, err := control.openWatch(); err == nil {
		_ = watch.close()
		t.Fatal("render watch accepted incompatible STA")
	} else if OutputDiagnostic(err) != "stage=com_initialize HRESULT=0x80010106" {
		t.Fatal(OutputDiagnostic(err))
	}
}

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
