//go:build windows && cgo

package winmedia

import (
	"errors"
	"testing"
)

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
