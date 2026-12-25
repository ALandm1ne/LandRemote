//go:build windows && cgo

package damagetest

import "testing"

func TestNativeDamage(t *testing.T) {
	if line := testDamage(); line != 0 {
		t.Fatalf("damage_test_windows.cpp failed at line %d", line)
	}
}
