//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"landremote/internal/input"
	"os"
	"testing"
	"time"
)

// Never select the desktop. Color transitions in the center of our own opaque
// window prove capture/mapping, and WM_CLOSE exercises loss of that exact item.
func TestWGCOwnWindowLifecycle(t *testing.T) {
	if os.Getenv("LANDREMOTE_VISIBLE_SOAK") != "1" {
		t.Skip("visible synthetic window requires explicit opt-in")
	}
	if e := start(); e != nil {
		t.Fatal(e)
	}
	defer stop()
	w, e := openWindow(viewerWindow)
	if e != nil {
		t.Fatal(e)
	}
	defer w.close()
	input := make([]byte, rawSize)
	for i := Width * Height; i < len(input); i++ {
		input[i] = 128
	}
	cap, e := testOwnWindow(w)
	if e != nil {
		t.Fatal(e)
	}
	defer cap.close()
	if fresh, err := cap.grab(input, Width, Height); fresh || err == nil {
		t.Fatal("a selected-only target must not yield frames or implicitly start capture")
	}
	if _, err := cap.beginCapture(false); err != nil {
		t.Fatal(err)
	}
	cw, ch := cap.frameSize()
	out := make([]byte, FrameBytes(cw, ch))
	for _, y := range []byte{190, 46, 200} {
		for i := 0; i < Width*Height; i++ {
			input[i] = y
		}
		deadline := time.Now().Add(3 * time.Second)
		ok := false
		var presented, captured int
		for time.Now().Before(deadline) {
			if !w.alive() {
				t.Fatal("test window unexpectedly closed")
			}
			shown, err := w.present(input, Width, Height)
			if err != nil {
				t.Fatal(err)
			}
			if shown {
				presented++
			}
			var fresh bool
			fresh, e = cap.grab(out, cw, ch)
			if e != nil {
				t.Fatal(e)
			}
			if fresh {
				captured++
			}
			v := int(out[(ch/2)*cw+cw/2])
			if fresh && v >= int(y)-10 && v <= int(y)+10 {
				ok = true
				break
			}
			time.Sleep(16 * time.Millisecond)
		}
		if !ok {
			t.Fatalf("captured center did not follow synthetic luminance %d (last %d; presented=%d fresh=%d)", y, out[(ch/2)*cw+cw/2], presented, captured)
		}
	}
	testCloseWindow(w)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w.alive()
		if _, e = cap.grab(out, cw, ch); e != nil {
			t.Log("target closure stopped WGC:", e)
			return
		}
		time.Sleep(16 * time.Millisecond)
	}
	t.Fatal("capture did not stop when its selected window closed")
}

// Create an invisible, process-owned HWND on our STA. This must not call PickSingleItemAsync.
func TestWGCPickerOwnerBinding(t *testing.T) {
	if e := start(); e != nil {
		t.Fatal(e)
	}
	defer stop()
	w, err := testPickerOwner()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if !w.alive() || w.takeChooseClick() != 0 {
		t.Fatal("picker must wait for an explicit host click")
	}
	testHiddenClick(w)
	if w.takeChooseClick() != -1 || w.takeChooseClick() != 0 {
		t.Fatal("background click was not rejected and consumed")
	}
	if e := testBindPickerOnly(w); e != nil {
		t.Fatal(e)
	}
	if e := testPrimaryInteropNull(); e != nil {
		t.Fatal(e)
	}
}

func TestAudioViewerControls(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	if stage := testViewerAudio(); stage != 0 {
		t.Fatalf("hidden viewer audio control check %d failed", stage)
	}
}

// Exercise only hidden HWNDs in headless P2A verification.
func TestInputHiddenControlPrimitives(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	if stage := testHiddenControlPrimitives(); stage == -1 {
		t.Log("BT.709 CPU fallback readback passed; GPU conversion unavailable")
	} else if stage != 0 {
		t.Fatalf("hidden control primitive %d failed", stage)
	} else {
		t.Log("BT.709 GPU video processor: five color patches and black bars passed")
	}
	if !testPaddedNV12() {
		t.Fatal("padded NV12 aperture / chroma row mismatch")
	}
}

// Probe pre-Start IsCursorCaptureEnabled set/readback on our own synthetic
// window without selecting a monitor, opening a picker or sampling the desktop.
// Windows Graphics Capture CreateForWindow requires a visible window, so this
// test follows TestWGCOwnWindowLifecycle and requires explicit opt-in.
func TestWGCOwnWindowCursorPolicy(t *testing.T) {
	if os.Getenv("LANDREMOTE_VISIBLE_SOAK") != "1" {
		t.Skip("visible synthetic window requires explicit opt-in")
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	w, err := openWindow(viewerWindow)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	for _, exclude := range []bool{false, true} {
		func() {
			cap, err := testOwnWindow(w)
			if err == missingCaptureService && os.Getenv("LANDREMOTE_VISIBLE_SOAK") != "1" {
				t.Skip("WGC capture service not installed (0x80070424); real property readback not exercised")
			}
			if err != nil {
				t.Fatal(err)
			}
			defer cap.close()
			owner, err := cap.beginCapture(exclude)
			if err != nil {
				t.Fatal(err)
			}
			want := input.CursorInVideo
			if exclude {
				want = input.CursorSeparate
			}
			if enabled, err := cap.testCursorEnabled(); err != nil || enabled == exclude {
				t.Fatalf("exclude=%t independent readback=%t: %v", exclude, enabled, err)
			}
			if owner != want {
				t.Fatalf("exclude=%t: got owner %d, want %d", exclude, owner, want)
			}
			if err := cap.includeCursor(); err != nil {
				t.Fatal(err)
			}
			if enabled, err := cap.testCursorEnabled(); err != nil || !enabled {
				t.Fatalf("cursor not restored on revoke: %v", err)
			}
		}()
	}
}
func TestNativeCursorRoutingAndResources(t *testing.T) {
	if stage := testCursors(); stage != 0 {
		t.Fatalf("synthetic cursor assertion %d failed", stage)
	}
}
