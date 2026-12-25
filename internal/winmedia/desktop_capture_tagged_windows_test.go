//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"testing"
	"time"
)

func TestDirectCaptureNativeHelpers(t *testing.T) {
	if stage := testDirectCaptureHelpers(); stage != 0 {
		t.Fatalf("synthetic cursor or GDI resource invariant failed at stage %d", stage)
	}
}

func TestWGCSelectedLifetime(t *testing.T) {
	if stage := testSelectedLifetime(); stage != 0 {
		t.Fatalf("selected capture item lifetime failed at stage %d", stage)
	}
}

func TestWinlogonWorkerFailureDoesNotHang(t *testing.T) {
	for _, tc := range []struct {
		name              string
		exitDuringCommand bool
	}{
		{"startup failure", false},
		{"exit during command", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan int, 1)
			go func() { done <- testWinlogonWorker(tc.exitDuringCommand) }()
			select {
			case stage := <-done:
				if stage != 0 {
					t.Fatalf("worker lifecycle check failed at stage %d", stage)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("native worker call or destruction did not return")
			}
		})
	}
}
