//go:build windows && cgo

// Package damagetest links the synthetic duplication fixture only in tests.
package damagetest

/*
#cgo CXXFLAGS: -std=c++17 -O2 -fno-exceptions -fno-rtti
int lr_test_damage(void);
*/
import "C"

func testDamage() int { return int(C.lr_test_damage()) }
