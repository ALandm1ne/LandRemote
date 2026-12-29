package wininput

import (
	"landremote/internal/input"
	"strings"
	"testing"
)

func TestUnicodeNativeCounts(t *testing.T) {
	raw := []byte(strings.Repeat("🙂", 32))
	for _, n := range []uintptr{0, 1, 127, 128} {
		calls := 0
		err := submitUnicode(raw, func() bool { return true }, func(in []nativeInput) uintptr {
			calls++
			if len(in) != 128 {
				t.Fatal("record count")
			}
			return n
		})
		if calls != 1 || (err == nil) != (n == 128) || n != 128 && err != ErrUncertain {
			t.Fatal(n, calls, err)
		}
	}
	match := false
	if err := submitUnicode(raw, func() bool { return match }, func([]nativeInput) uintptr { t.Fatal("denied"); return 0 }); err != input.ErrPaused {
		t.Fatal(err)
	}
	match = true
	if err := submitUnicode(raw, func() bool { return match }, func([]nativeInput) uintptr { match = false; return 128 }); err != ErrUncertain {
		t.Fatal(err)
	}
}
