//go:build !windows || !cgo

package winmedia

import (
	"context"
	"errors"
	"landremote/internal/input"
	"sync/atomic"
)

const Available = false

func PrimaryPixels() (int32, int32) { return 0, 0 }

var errNoMedia = errors.New("P1 requires the native Windows build: use tools/media-go.ps1 (P0 selftest does not require cgo)")

func Source(context.Context, string, *atomic.Bool, func(Sample) error, LogFunc) error {
	return errNoMedia
}
func Sink(context.Context, bool, <-chan Sample, FrameFunc, LogFunc) error { return errNoMedia }

func CheckPicker(context.Context, LogFunc) error { return errNoMedia }

func SourceWithControl(context.Context, string, *atomic.Bool, func(Sample) error, LogFunc, SourceControl) error {
	return errNoMedia
}
func SinkWithControl(context.Context, bool, <-chan Sample, SinkControl, LogFunc) error {
	return errNoMedia
}

// P0 has no live desktop capture or cursor sampler.
func NewCursorSource() input.CursorSource { return nil }
