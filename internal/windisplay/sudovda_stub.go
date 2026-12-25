//go:build !windows

package windisplay

import (
	"context"
	"time"
)

type SudoVDAProvider struct{ log func(string) }

func NewSudoVDAProvider() *SudoVDAProvider { return &SudoVDAProvider{} }
func (*SudoVDAProvider) Name() string      { return "SudoVDA" }
func (*SudoVDAProvider) Available() bool   { return false }
func (*SudoVDAProvider) Create(context.Context, VirtualDisplaySpec) (VirtualTarget, error) {
	return VirtualTarget{}, ErrUnsupportedPlatform
}
func (*SudoVDAProvider) Remove(context.Context, [16]byte) error { return ErrUnsupportedPlatform }
func (*SudoVDAProvider) WatchdogTimeout(context.Context) (time.Duration, error) {
	return 0, ErrUnsupportedPlatform
}
func (*SudoVDAProvider) Ping(context.Context) error { return ErrUnsupportedPlatform }
func (*SudoVDAProvider) Close() error               { return ErrUnsupportedPlatform }
