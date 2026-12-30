//go:build !windows

package wininput

import "landremote/internal/input"

type RawMouse struct{}

func RegisterRawMouse(hwnd, device uintptr, inputSink bool, current func() bool) (*RawMouse, error) {
	return nil, input.ErrDevice
}

func (*RawMouse) Read(wParam, lParam uintptr) (RawMouseEvents, error) {
	return RawMouseEvents{}, input.ErrDevice
}

func (*RawMouse) Close() error { return nil }
