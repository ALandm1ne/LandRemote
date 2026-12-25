package wininput

import "testing"

func TestScanCoverage(t *testing.T) {
	for u := uint16(0); u < 256; u++ {
		scan, ext, pause, ok := HIDUsageToScan(u)
		want := u >= 4 && u <= 0x65 || u == 0x85 || u >= 0x87 && u <= 0x8b || u >= 0xe0 && u <= 0xf6 || u >= 0x68 && u <= 0x73 || u >= 0x7f && u <= 0x81
		if ok != want {
			t.Fatalf("coverage %x", u)
		}
		if !ok {
			continue
		}
		got, ok := ScanToHIDUsage(uint8(scan), ext, 0)
		canonical := u
		if u == 0x32 {
			canonical = 0x31
		}
		if !ok || got != canonical || pause != (u == 0x48) {
			t.Fatalf("scan round-trip %x", u)
		}
	}
	for _, k := range []struct {
		s     uint8
		ext   bool
		vk, u uint16
	}{{0x1e, false, 0, 4}, {0x1d, true, 0, 0xe4}, {0x37, true, 0, 0x46}, {0x35, true, 0, 0x54}, {0x45, false, vkNumLock, 0x53}, {0x45, true, vkNumLock, 0x53}, {0x45, true, vkPause, 0x48}, {0x56, false, 0, 0x64}} {
		if got, ok := ScanToHIDUsage(k.s, k.ext, k.vk); !ok || got != k.u {
			t.Fatal("physical key")
		}
	}
	if _, ok := ScanToHIDUsage(0xff, true, 0); ok {
		t.Fatal("unknown scan")
	}
	if _, _, _, ok := HIDUsageToScan(0x100); ok {
		t.Fatal("unknown usage")
	}
}
