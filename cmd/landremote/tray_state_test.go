package main

import (
	"landremote/internal/rendezvous"
	"testing"
)

func TestResidentTrayLabel(t *testing.T) {
	// A nonempty host hint in this table is only a UI input, not a network address.
	for _, c := range []struct {
		name                     string
		online, lan, ready, busy bool
		desktop, mode, want      string
	}{
		{"offline", false, true, true, false, hostOrdinaryDesktop, "desktop", "离线重连中"},
		{"no endpoint", true, false, false, false, hostOrdinaryDesktop, "", "等待可用局域网"},
		{"network is not desktop", true, true, false, false, hostDesktopUnknown, "", "已联网，等待可用的普通桌面"},
		{"switch", true, true, false, false, hostDesktopSwitching, "", "正在切换桌面，暂不可连接"},
		{"read only", true, true, true, false, hostOrdinaryDesktop, "", "在线就绪（仅查看）"},
		{"ready", true, true, true, false, hostOrdinaryDesktop, "desktop", "在线就绪（可控制）"},
		{"reserved", true, true, false, true, hostOrdinaryDesktop, "", "会话已占用，未开放控制（peer）"},
		{"active", true, true, false, true, hostOrdinaryDesktop, "desktop", "正在被控（peer）"},
		{"login ready", true, true, true, false, hostLoginScreen, "desktop", "锁屏在线就绪（可解锁）"},
		{"login active", true, true, false, true, hostLoginScreen, "desktop", "正在锁屏控制（peer）"},
		{"login unavailable", true, true, false, false, hostLoginScreen, "", "已联网，等待可用的普通桌面"},
		{"lost desktop", true, true, false, true, hostDesktopUnknown, "", "会话暂不可控，等待普通桌面"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := rendezvous.HostStatusPayload{SessionState: c.desktop, ControlMode: c.mode, Ready: c.ready, Busy: c.busy, ActivePeer: "peer"}
			if c.lan {
				p.LANIP = "present"
			}
			if got := residentTrayLabel(p, c.online); got != c.want {
				t.Errorf("label = %q, want %q", got, c.want)
			}
		})
	}
}
