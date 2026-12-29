package main

import (
	"context"
	"landremote/internal/input"
	"landremote/internal/wininput"
)

func defaultMobileTextCertifier() wininput.TargetCertification {
	return wininput.DefaultTextTargetCertification()
}

func (m *mobileGeneration) nativeDevice(ctx context.Context, logon string, certify wininput.TargetCertification, text bool) input.Device {
	if text && certify != nil {
		go m.focus.Watch(ctx, logon, certify)
		m.matches = func(g uint64) bool { return m.focus.Matches(logon, g, certify) }
		m.unicode = wininput.SendUnicode
	}
	return wininput.NewMobileSendInput(logon)
}
