//go:build windows && cgo

package winmedia

/*
#include "media.h"
*/
import "C"
import "landremote/internal/input"

type desktopCursor struct {
	handle  C.uintptr_t
	visible C.int
	last    *input.CursorShape
}

func NewCursorSource() input.CursorSource { return &desktopCursor{} }
func (d *desktopCursor) Sample() *input.CursorShape {
	var h C.uintptr_t
	var vis C.int
	if C.lr_cursor_info(&h, &vis) == 0 {
		return nil
	}
	if d.last != nil && h == d.handle && vis == d.visible {
		return d.last
	}
	s := &input.CursorShape{}
	if vis != 0 {
		if id := C.lr_cursor_system(h); id != 0 {
			s.Kind = input.CursorSystem
			s.System = byte(id)
		} else {
			var w, height, x, y C.int
			pixels := make([]byte, input.CursorLimit*input.CursorLimit*4)
			if C.lr_cursor_pixels(h, bytesPtr(pixels), C.size_t(len(pixels)), &w, &height, &x, &y) == 0 {
				return nil
			}
			s = &input.CursorShape{Kind: input.CursorRGBA, Width: uint16(w), Height: uint16(height), HotX: uint16(x), HotY: uint16(y), RGBA: pixels[:int(w*height)*4]}
		}
	}
	d.last, d.handle, d.visible = s, h, vis
	return s
}
func (w *window) setCursor(v input.CursorView) {
	s := v.Shape
	if s == nil {
		s = &input.CursorShape{Kind: input.CursorSystem, System: input.Arrow}
	}
	C.lr_window_cursor(w.p, C.int(v.Owner), C.int(s.Kind), C.int(s.System), C.int(s.Width), C.int(s.Height), C.int(s.HotX), C.int(s.HotY), bytesPtr(s.RGBA), C.size_t(len(s.RGBA)))
}
func (w *window) refreshCursor() { C.lr_refresh_cursor(w.p) }
