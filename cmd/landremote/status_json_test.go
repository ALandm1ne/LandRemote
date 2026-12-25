package main

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestStatusJSONProjection(t *testing.T) {
	// Snapshot(), not the renderer, owns expiry and ordering. Include private
	// payload values so exact output also guards against accidentally embedding it.
	now := time.Now()
	ready := PeerStatus{ID: "a", Label: "工作站 A", PresenceKnown: true, Online: true, expires: now.Add(time.Minute), HostStatusPayload: rendezvous.HostStatusPayload{Ready: true, UpdatedAt: now.Unix(), SessionState: hostOrdinaryDesktop, Hostname: "private.local", LANIP: "192.0.2.1", ActivePeer: "another-identity", ControlMode: "desktop"}}
	for _, tc := range []struct {
		name, phase string
		complete    bool
		change      func(*PeerStatus)
	}{
		{"ready", "ready", true, func(*PeerStatus) {}},
		{"login ready", "ready", true, func(p *PeerStatus) { p.SessionState = hostLoginScreen }},
		{"login without readiness", "waiting", true, func(p *PeerStatus) {
			p.SessionState, p.Ready = hostLoginScreen, false
		}},
		{"busy is not our viewer", "waiting", true, func(p *PeerStatus) { p.Busy = true }},
		{"legacy desktop", "waiting", true, func(p *PeerStatus) { p.SessionState = "desktop" }},
		{"expired", "waiting", false, func(p *PeerStatus) { p.expires = now }},
		{"no signed sample", "waiting", false, func(p *PeerStatus) { p.UpdatedAt = 0 }},
		{"signal down", "unknown", false, func(p *PeerStatus) { p.PresenceKnown = false }},
		{"confirmed offline", "offline", true, func(p *PeerStatus) { p.Online = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := ready
			tc.change(&row)
			tracker := PeerStatusTracker{initialized: true, rows: map[string]PeerStatus{"a": row}}
			snap := makeStatusSnapshot(tracker.snapshotAt(now))
			if snap.Complete != tc.complete || snap.Devices[0].Phase != tc.phase {
				t.Fatal(snap)
			}
			if tc.name == "ready" {
				var b bytes.Buffer
				if err := snap.writeResult(&b); err != nil || b.String() != `{"busy":false,"activeSessions":0,"version":1,"complete":true,"devices":[{"deviceId":"a","name":"工作站 A","phase":"ready"}]}`+"\n" {
					t.Fatal("unexpected public schema", err, b.String())
				}
			}
		})
	}
	for _, label := range []string{"", "192.0.2.10", "https://example.invalid/token", "设备\n名称"} {
		if got := statusDeviceName(PeerStatus{ID: "0123456789abcdef", Label: label}); got != "0123456789ab" {
			t.Errorf("unsafe/missing label: %q", got)
		}
	}
}

func TestStatusJSONEmpty(t *testing.T) {
	for _, tc := range []struct {
		complete bool
		want     string
		err      error
	}{
		{true, `{"busy":false,"activeSessions":0,"version":1,"complete":true,"devices":[]}`, nil},
		{false, `{"busy":false,"activeSessions":0,"version":1,"complete":false,"devices":[]}`, errStatusIncomplete},
	} {
		var b bytes.Buffer
		err := makeStatusSnapshot(nil, tc.complete).writeResult(&b)
		if !errors.Is(err, tc.err) || b.String() != tc.want+"\n" {
			t.Fatal(err, b.String())
		}
	}
}
