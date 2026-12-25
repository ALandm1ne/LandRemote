//go:build windows && cgo && landremote_mediatest

package winmedia

import (
	"runtime"
	"slices"
	"testing"
)

func TestHiddenViewerFileActions(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	calls := 0
	result := testViewerFiles(func(paths []string, point bool, x, y int32) {
		calls++
		if calls == 1 {
			if paths != nil || point {
				t.Error("menu must request picker")
			}
			return
		}
		if !slices.Equal(paths, []string{`D:\fixture\文.txt`, `D:\fixture\b.txt`}) {
			t.Error(paths)
		}
		if point != (calls == 2) || point && (x != 799 || y != 399) {
			t.Error("incorrect drop mapping", point, x, y)
		}
	})
	if calls != 3 || result != 0 {
		t.Fatal(calls, result)
	}
}
