//go:build !windows || !cgo

package winaudio

import "context"

func newRenderControl() (renderControl, error) { return nil, ErrUnavailable }

func ListOutputDevices() ([]OutputDevice, error) { return nil, ErrUnavailable }

func RunLoopbackCapture(context.Context, LogFunc, func([]float32, bool) error) error {
	return ErrUnavailable
}
func OpenRenderSink(context.Context, LogFunc, func([]float32) bool) (*RenderSink, error) {
	return nil, ErrUnavailable
}
