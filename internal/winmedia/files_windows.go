//go:build windows && cgo

package winmedia

/*
#cgo LDFLAGS: -lshell32
#include "media.h"
*/
import "C"
import (
	"runtime/cgo"
	"unicode/utf16"
	"unsafe"
)

func PrimaryPixels() (int32, int32) {
	var w, h C.int32_t
	C.lr_primary_pixels(&w, &h)
	return int32(w), int32(h)
}

type viewerFilesFunc func([]string, bool, int32, int32)

//export goViewerFiles
func goViewerFiles(handle C.uintptr_t, p *C.uint16_t, n C.int, inside C.int, x, y C.int32_t) {
	var paths []string
	data := unsafe.Slice((*uint16)(unsafe.Pointer(p)), int(n))
	for i := 0; i < len(data); {
		end := i
		for end < len(data) && data[end] != 0 {
			end++
		}
		paths = append(paths, string(utf16.Decode(data[i:end])))
		i = end + 1
	}
	cgo.Handle(handle).Value().(viewerFilesFunc)(paths, inside != 0, int32(x), int32(y))
}
func (w *window) fileActions(h cgo.Handle) { C.lr_file_actions(w.p, C.uintptr_t(h)) }
