//go:build windows && cgo

package winmedia

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Go test files cannot import C. Compile the native checks with the same
// C++ toolchain as cgo, keeping the test entry points out of the media ABI.
func runCaptureProbe(t *testing.T, mode string) {
	t.Helper()
	cxx := os.Getenv("CXX")
	if cxx == "" {
		cxx = "g++"
	}
	parts, err := windows.DecomposeCommandLine(cxx)
	if err != nil || len(parts) == 0 {
		t.Fatalf("invalid CXX %q", cxx)
	}
	probe := filepath.Join(t.TempDir(), "capture-probe.exe")
	args := append(parts[1:], "-std=c++17", "-O2", "-fno-exceptions", "-fno-rtti",
		"-DLANDREMOTE_CAPTURE_PROBE", "desktop_capture_test_windows.cpp",
		"-ld3d11", "-ldxgi", "-luser32", "-luuid", "-o", probe)
	if output, err := exec.CommandContext(t.Context(), parts[0], args...).CombinedOutput(); err != nil {
		t.Fatalf("build capture probe: %v\n%s", err, output)
	}
	output, err := exec.CommandContext(t.Context(), probe, mode).CombinedOutput()
	if len(output) > 0 {
		t.Logf("%s", output)
	}
	var exit *exec.ExitError
	if mode == "gpu" && errors.As(err, &exit) && exit.ExitCode() == 77 {
		t.Skip("hardware D3D11 BGRA to NV12 video processing unavailable")
	}
	if err != nil {
		t.Fatalf("%s probe failed (native line or HRESULT): %v", mode, err)
	}
}

func TestDesktopCaptureGeometry(t *testing.T) { runCaptureProbe(t, "geometry") }
func TestDamageRefreshPlan(t *testing.T)      { runCaptureProbe(t, "damage") }
func TestDXGIPartialVPPixelExact(t *testing.T) {
	runCaptureProbe(t, "gpu")
}

func TestDirectCaptureBackendSelection(t *testing.T) {
	seen := make(map[int]bool)
	for _, name := range []string{"auto", "dxgi", "gdi", "wgc"} {
		backend, err := primaryBackend(name)
		if err != nil || seen[backend] {
			t.Fatalf("backend %s: id %d, error %v", name, backend, err)
		}
		seen[backend] = true
	}
	auto, _ := primaryBackend("auto")
	for _, value := range []string{"", " Auto "} {
		id, err := primaryBackend(value)
		if err != nil || id != auto {
			t.Fatalf("default backend %q: %d, %v", value, id, err)
		}
	}
	if _, err := primaryBackend("picker"); err == nil {
		t.Fatal("accepted invalid direct capture backend")
	}
	if err := captureStatus("grab", 0x8004a001-(1<<32)); !errors.Is(err, ErrCaptureLost) || errors.Is(err, ErrSelectionRequired) {
		t.Fatal(err)
	}
}
