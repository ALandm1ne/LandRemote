//go:build !windows

package wininput

import "landremote/internal/input"

func ProbeGamepad() GamepadStatus               { return GamepadStatus{Reason: "unsupported_platform"} }
func OpenGamepad() (input.GamepadDevice, error) { return nil, input.ErrDevice }
