//go:build !windows

package main

import (
	"context"
	"landremote/internal/input"
	"landremote/internal/wininput"
)

func defaultMobileTextCertifier() wininput.TargetCertification {
	return nil
}

func (m *mobileGeneration) nativeDevice(context.Context, string, wininput.TargetCertification, bool) input.Device {
	return nil
}
