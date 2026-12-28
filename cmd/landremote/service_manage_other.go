//go:build !windows

package main

import (
	"context"
	"errors"
)

func elevateServiceAction(context.Context, string, string) error {
	return errors.New("service management requires Windows")
}

func repairWorkerFirewall(context.Context) desktopReply {
	return idleDesktopReply("firewall-unknown", "当前平台不支持 Windows 防火墙。")
}
