package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestDesktopBridgeMaintenanceRequests(t *testing.T) {
	for _, op := range []string{"get-cache-info", "clear-cache", "get-firewall-status", "repair-firewall"} {
		line := `{"v":1,"op":"` + op + `"`
		if q, ok := parseDesktopRequest([]byte(line + "}")); !ok || q.Op != op {
			t.Fatal(op)
		}
		if _, ok := parseDesktopRequest([]byte(line + `,"path":"extra"}`)); ok {
			t.Fatal("accepted arbitrary path", op)
		}
	}
}

func TestDesktopBridgeFirewallRepair(t *testing.T) {
	h := unknownFirewall()
	calls, launches := 0, 0
	var launchErr error
	m := firewallMonitor{inspect: func() firewallHealth { calls++; return h }, elevate: func(context.Context) error {
		launches++
		if launchErr == nil {
			h = firewallHealth{Status: "ok", OK: true}
		}
		return launchErr
	}}
	if r := m.action(t.Context(), true); r.OK || r.Firewall.inboundOK() != nil {
		t.Fatal(r.Code)
	}
	for range 20 {
		m.cached()
	}
	if calls != 1 {
		t.Fatal("polled COM", calls)
	}
	h = firewallHealth{Status: "blocked_custom"}
	if r := m.action(t.Context(), true); r.Code != "firewall-custom-blocked" || launches != 0 {
		t.Fatal(r.Code)
	}
	h = firewallHealth{Status: "missing_allow", Repairable: true}
	launchErr = errServiceCancelled
	if r := m.action(t.Context(), true); r.OK || r.Message != "用户取消了管理员授权" || *r.Firewall.inboundOK() {
		t.Fatal(r.Code)
	}
	launchErr = nil
	if r := m.action(t.Context(), true); !r.OK || !r.Firewall.OK || m.cached().Status != "ok" || launches != 2 {
		t.Fatal(r.Code)
	}
}

func TestDesktopBridgeFirewallPeerLease(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{}, initialized: true}
	model := &trayModel{ctx: t.Context(), o: residentOptions{dir: t.TempDir()}, id: &rendezvous.Identity{}, r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	b := desktopBridge{model: model}
	ok := false
	p := PeerStatus{ID: id, Online: true, PresenceKnown: true, expires: time.Now().Add(time.Minute)}
	p.InboundFirewallOK = &ok
	check := func(want bool) {
		t.Helper()
		tracker.rows[id] = p
		r := b.modelReply(true, nil, "ok", "")
		if len(r.Devices) != 1 || r.Devices[0].FirewallBlocked != want {
			t.Fatal(r.Devices)
		}
	}
	check(false)
	p.UpdatedAt = time.Now().Unix()
	check(true)
	ok = true
	check(false)
	ok = false
	p.Online = false
	check(false)
	p.Online = true
	p.expires = time.Now().Add(-time.Second)
	check(false)
}

func TestDesktopBridgeWorkerFirewallRepair(t *testing.T) {
	b := desktopBridge{worker: &workbenchBackend{dial: testWorkerDial(func(op string) workbenchReply {
		if op != "repair-firewall" {
			t.Errorf("unexpected op %s", op)
		}
		return workbenchReply{Code: "ok", Firewall: &firewallHealth{OK: true, Status: "ok", Summary: "fresh worker health"}}
	})}}
	r := b.handleFirewall(t.Context(), true)
	if !r.OK || r.Firewall == nil || r.Firewall != localFirewall.cached() || r.Firewall.Summary != "fresh worker health" {
		t.Fatal(r.Code)
	}
	b.worker.dial = nil
	if got := b.handleFirewall(t.Context(), true); got.Code != "service-unavailable" {
		t.Fatal("unexpected fallback", got.Code)
	}
}
