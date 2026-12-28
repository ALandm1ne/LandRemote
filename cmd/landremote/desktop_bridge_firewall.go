package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

type firewallHealth struct {
	Status         string   `json:"status"`
	OK             bool     `json:"ok"`
	Repairable     bool     `json:"repairable"`
	Summary        string   `json:"summary"`
	ActiveProfiles []string `json:"activeProfiles"`
}

func unknownFirewall() firewallHealth {
	return firewallHealth{Status: "unknown", OK: true, Summary: "暂时无法检测 Windows 防火墙权限", ActiveProfiles: []string{}}
}

func (h firewallHealth) inboundOK() *bool {
	if h.Status == "unknown" {
		return nil
	}
	return &h.OK
}

// Snapshots and resident status never wait on COM. Serialize explicit
// refreshes with background reads so pre-repair results cannot win a race.
type firewallMonitor struct {
	mu         sync.Mutex
	checking   sync.Mutex
	last       *firewallHealth
	checked    time.Time
	refreshing bool
	inspect    func() firewallHealth
	elevate    func(context.Context) error
}

var localFirewall = firewallMonitor{inspect: inspectFirewall, elevate: elevateFirewall}

func (m *firewallMonitor) refresh() *firewallHealth {
	m.checking.Lock()
	defer m.checking.Unlock()
	return m.publish(m.inspect())
}

// The caller holds checking so a pre-repair inspection cannot replace h.
func (m *firewallMonitor) publish(h firewallHealth) *firewallHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last, m.checked = &h, time.Now()
	return m.last
}

func (m *firewallMonitor) cached() *firewallHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.refreshing && time.Since(m.checked) >= time.Minute {
		m.refreshing = true
		go func() {
			m.refresh()
			m.mu.Lock()
			m.refreshing = false
			m.mu.Unlock()
		}()
	}
	if m.last == nil {
		h := unknownFirewall()
		return &h
	}
	return m.last
}

func (b *desktopBridge) handleFirewall(ctx context.Context, repair bool) desktopReply {
	if !repair || b.worker == nil {
		return localFirewall.action(ctx, repair)
	}
	result := b.worker.operate(ctx, "repair-firewall")
	if result.Firewall == nil {
		reply := idleDesktopReply("service-unavailable", "无法连接后台服务，请稍后重试。")
		reply.Firewall = localFirewall.cached()
		return reply
	}
	localFirewall.checking.Lock()
	result.Firewall = localFirewall.publish(*result.Firewall)
	localFirewall.checking.Unlock()
	msg := result.Firewall.Summary
	if result.Code == "ok" {
		msg = "网络权限已修复"
	}
	if result.Code == "firewall-repair-failed" {
		msg = "未能完成网络权限修复，请检查防火墙策略。"
	}
	reply := idleDesktopReply(result.Code, msg)
	reply.Firewall = result.Firewall
	return reply
}

func (m *firewallMonitor) action(ctx context.Context, repair bool) desktopReply {
	return m.actionWith(ctx, repair, m.elevate)
}

func (m *firewallMonitor) actionWith(ctx context.Context, repair bool, apply func(context.Context) error) desktopReply {
	h := m.refresh()
	reply := func(code, msg string) desktopReply {
		r := idleDesktopReply(code, msg)
		r.Firewall = h
		return r
	}
	if !repair || h.Status == "ok" {
		return reply("ok", h.Summary)
	}
	if h.Status == "blocked_custom" {
		return reply("firewall-custom-blocked", h.Summary)
	}
	if !h.Repairable {
		return reply("firewall-unknown", h.Summary)
	}
	err := apply(ctx)
	if errors.Is(err, errServiceCancelled) {
		return reply("cancelled", "用户取消了管理员授权")
	}
	h = m.refresh()
	if err != nil {
		return reply("firewall-repair-failed", "未能完成网络权限修复，请检查防火墙策略。")
	}
	if h.Status != "ok" {
		return reply("firewall-unresolved", h.Summary)
	}
	return reply("ok", "网络权限已修复")
}
