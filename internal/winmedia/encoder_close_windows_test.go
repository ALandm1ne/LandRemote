//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"runtime"
	"testing"
	"time"
)

// Cancel at the point a source can be revoked: ProcessInput has accepted a
// synthetic frame, but nobody has polled for its output. No capture or HWND.
func TestEncoderCloseWithPendingInput(t *testing.T) {
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	pixels := make([]byte, rawSize)
	Pattern(pixels, 1)
	for range 4 {
		func() {
			e, err := codec(true)
			if err != nil {
				t.Fatal(err)
			}
			defer e.close()
			t.Log(e.Name)
			deadline := time.Now().Add(3 * time.Second)
			for {
				accepted, err := e.push(pixels, 0, true)
				if err != nil {
					t.Fatal(err)
				}
				if accepted {
					return // deliberately leave the output pending
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s never requested synthetic input", e.Name)
				}
				runtime.Gosched()
			}
		}()
	}
}
