package hid

import "testing"

func TestUsageCoverage(t *testing.T) {
	// Independent coverage vector from wininput.TestScanCoverage, including
	// the ISO hash/backslash alias, JIS keys and consumer extensions.
	for i := 0; i <= 0xffff; i++ {
		u := uint16(i)
		key := u >= 4 && u <= 0x65 || u >= 0x68 && u <= 0x73 || u >= 0x7f && u <= 0x81 ||
			u == 0x85 || u >= 0x87 && u <= 0x8b || u >= 0xe0 && u <= 0xe7
		if KeyboardUsage(u) != key || ValidUsage(u) != (key || u >= 0xe8 && u <= 0xf6) {
			t.Fatalf("unexpected classification for %#x", u)
		}
	}
	if KeyboardPage != 7 || KeyA != 4 || KeyZ != 29 || KeyEnter != 0x28 ||
		KeyBackslash != 0x31 || KeyNonUSHash != 0x32 || KeyNonUSBackslash != 0x64 ||
		KeyPrintScreen != 0x46 || KeyPause != 0x48 || KeyPadEnter != 0x58 || KeyF24 != 0x73 {
		t.Fatal("unexpected USB keyboard usage")
	}
}

func TestModifierAndLockBits(t *testing.T) {
	for i, bit := range []Modifiers{ModLeftCtrl, ModLeftShift, ModLeftAlt, ModLeftGUI, ModRightCtrl, ModRightShift, ModRightAlt, ModRightGUI} {
		if bit != 1<<i || Modifier(0xe0+uint16(i)) != bit {
			t.Fatalf("modifier %d", i)
		}
	}
	if Modifier(KeyA) != 0 || Modifier(BrowserBack) != 0 || Lock(KeyA) != 0 ||
		Lock(0x39) != 1 || Lock(0x53) != 2 || Lock(0x47) != 4 {
		t.Fatal("incorrect lock or modifier classification")
	}
	for i := 0; i <= 255; i++ {
		if LockMask(i).Valid() != (i <= 7) {
			t.Fatalf("lock mask %#x", i)
		}
	}
}
