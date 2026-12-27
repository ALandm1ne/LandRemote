//go:build !windows || !cgo

package winaudio

import "context"

func newRenderControl() (renderControl, error) { return nil, ErrUnavailable }

func ListOutputDevices() ([]OutputDevice, error) { return nil, ErrUnavailable }

func runCapture(_ context.Context, cfg CaptureConfig) (CaptureStats, error) {
	if cfg.Backend == CaptureBackendProcessLoopback {
		return CaptureStats{}, ErrProcessLoopbackUnavailable
	}
	return CaptureStats{}, ErrCaptureUnavailable
}
func OpenRenderSink(context.Context, LogFunc, func([]float32) bool) (*RenderSink, error) {
	return nil, ErrUnavailable
}
