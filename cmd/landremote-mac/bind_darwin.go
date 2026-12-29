package main

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Require an Ethernet-style interface listed by macOS as a hardware port.
func hardwarePorts(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/networksetup", "-listallhardwareports").Output()
	if err != nil {
		return nil, err
	}
	ports := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "Device: "); ok && strings.HasPrefix(name, "en") {
			ports[name] = true
		}
	}
	return ports, nil
}

func (l link) bind(network, address string, raw syscall.RawConn) error {
	level, opt := syscall.IPPROTO_IP, syscall.IP_BOUND_IF
	if l.local.Addr().Is6() {
		level, opt = syscall.IPPROTO_IPV6, syscall.IPV6_BOUND_IF
	}
	var inner error
	if err := raw.Control(func(fd uintptr) { inner = syscall.SetsockoptInt(int(fd), level, opt, l.index) }); err != nil {
		return err
	}
	return inner
}
