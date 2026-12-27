//go:build !windows

// Package winmanage is the Windows-only B2 management transport.
package winmanage

import "errors"

var ErrUnsupported = errors.New("Windows management pipes are unavailable on this platform")

func Supported() bool { return false }
