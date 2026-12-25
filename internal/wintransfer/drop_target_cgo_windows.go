//go:build windows && cgo

package wintransfer

/*
#cgo windows LDFLAGS: -lole32 -loleaut32 -lshell32 -luuid -luser32
#include <stdint.h>
int landremote_explorer_folder(uintptr_t root, uintptr_t hit, uint16_t *path);
int landremote_ole_drop_hint(uintptr_t hwnd);
*/
import "C"
import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func explorerFolder(root, hit uintptr) string {
	var path [260]uint16
	if C.landremote_explorer_folder(C.uintptr_t(root), C.uintptr_t(hit), (*C.uint16_t)(unsafe.Pointer(&path[0]))) == 0 {
		return ""
	}
	return windows.UTF16ToString(path[:])
}

func oleDropHint(hwnd uintptr) bool {
	return C.landremote_ole_drop_hint(C.uintptr_t(hwnd)) != 0
}
