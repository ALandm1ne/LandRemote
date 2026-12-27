package windisplay

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrVirtualDisplayUnavailable = errors.New("virtual display provider unavailable")
	ErrVirtualDisplayNotActive   = errors.New("virtual display is not active")
	ErrTopologyValidationFailed  = errors.New("display topology validation failed")
)

type AdapterLUID struct {
	LowPart  uint32
	HighPart int32
}
type VirtualDisplaySpec struct {
	Width, Height, RefreshHz uint32
	RenderAdapter            *AdapterLUID
	DeviceName, SerialNumber string
}
type VirtualTarget struct {
	AdapterLUID                      AdapterLUID
	TargetID                         uint32
	MonitorGUID                      [16]byte
	GdiDeviceName, MonitorDevicePath string
}
type VirtualDisplayProvider interface {
	Name() string
	Available() bool
	// A successful add transfers ownership to the caller. Even if discovery
	// times out or is cancelled, return the GUID, adapter and target ID with
	// a nil error. The caller must arrange removal before checking ctx.
	Create(context.Context, VirtualDisplaySpec) (VirtualTarget, error)
	Remove(context.Context, [16]byte) error
	WatchdogTimeout(context.Context) (time.Duration, error)
	Ping(context.Context) error
	Close() error
}

// Windows stores the first three GUID fields in little-endian order.
func swapGUID(g [16]byte) [16]byte {
	g[0], g[1], g[2], g[3] = g[3], g[2], g[1], g[0]
	g[4], g[5] = g[5], g[4]
	g[6], g[7] = g[7], g[6]
	return g
}
func FormatGUID(g [16]byte) string {
	g = swapGUID(g)
	return fmt.Sprintf("%x-%x-%x-%x-%x", g[:4], g[4:6], g[6:8], g[8:10], g[10:])
}
func ParseGUID(s string) ([16]byte, error) {
	var g [16]byte
	if len(s) == 38 && s[0] == '{' && s[37] == '}' {
		s = s[1:37]
	}
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return g, errors.New("invalid GUID format")
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(raw) != 16 {
		return g, errors.New("invalid GUID digits")
	}
	copy(g[:], raw)
	return swapGUID(g), nil
}
