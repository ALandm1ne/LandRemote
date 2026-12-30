package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net/netip"
	"os"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func TestConnectionRoute(t *testing.T) {
	for kind, want := range map[rendezvous.PathPriority]string{
		rendezvous.PathDirectLAN: "lan", rendezvous.PathVirtualMesh: "mesh",
		rendezvous.PathTunnelEndpoint: "direct", rendezvous.PathSignalServer: "signal",
	} {
		if got := connectionRoute(&AttemptLease{Kind: kind}, videoPath{Transport: "LAN"}); got != want {
			t.Errorf("route %q yielded %q", kind, got)
		}
	}
	for kind, want := range map[string]string{
		"LAN": "lan", "Mesh": "mesh", "STUN": "direct", "IPv6": "direct", "TURN": "signal", "unknown": "",
	} {
		if got := connectionRoute(nil, videoPath{Transport: kind}); got != want {
			t.Errorf("transport %q yielded %q", kind, got)
		}
	}
}

func TestDesktopConnectionSummary(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	tracker := &PeerStatusTracker{rows: map[string]PeerStatus{id: {ID: id}}, initialized: true}
	model := &trayModel{ctx: t.Context(), o: residentOptions{dir: dir}, id: &rendezvous.Identity{},
		r: &residentRun{client: &rendezvous.Client{}, host: newHostDaemon(nil, nil, nil), tracker: tracker}}
	bridge := desktopBridge{model: model}
	row := func() map[string]any {
		t.Helper()
		reply := bridge.modelReply(true, nil, "ok", "")
		if !reply.OK || len(reply.Devices) != 1 {
			t.Fatalf("unexpected reply %q", reply.Code)
		}
		wire, err := json.Marshal(reply.Devices[0])
		var fields map[string]any
		if err != nil || json.Unmarshal(wire, &fields) != nil || len(fields["mediaPrefs"].(map[string]any)) != 5 {
			t.Fatalf("invalid device projection, err=%v", err)
		}
		return fields
	}
	if got := row(); got["lastConnectedAt"] != nil || got["lastRoute"] != nil || got["lastRttMs"] != nil {
		t.Fatal("history must remain absent until connection")
	}
	v4, v6 := netip.IPv4Unspecified(), netip.IPv6Loopback()
	path := videoPath{Local: netip.AddrPortFrom(v4, 1), Remote: netip.AddrPortFrom(v6, 2), Transport: "Mesh"}
	s := outboundSummary{at: 1720000000, route: connectionRoute(nil, path)}
	s.connected(t.Context(), dir, id)
	if got := row(); got["lastConnectedAt"] != float64(s.at) || got["lastRoute"] != "mesh" || got["lastRttMs"] != nil {
		t.Fatal("missing initial connection summary")
	}
	before, err := os.Stat(s.saved.path)
	if err != nil {
		t.Fatal(err)
	}
	s.sample(0.2)
	if s.rttMs != 1 {
		t.Fatal("lost a positive sub-millisecond sample")
	}
	for _, sample := range []float64{8.5, 17.2, 0, -1, math.NaN(), math.Inf(1)} {
		s.sample(sample)
	}
	if after, err := os.Stat(s.saved.path); err != nil || !os.SameFile(before, after) {
		t.Fatal("sampling rewrote preferences")
	}
	if err := preferencesFor(dir, id).set(false, false); err != nil {
		t.Fatal(err)
	}
	s.finish()
	if got := row(); got["lastRttMs"] != float64(17) || got["clipboardSync"] != false {
		t.Fatal("teardown lost RTT or overwrote concurrent preferences")
	}
	raw, err := os.ReadFile(s.saved.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{v4.String(), v6.String()} {
		if bytes.Contains(raw, []byte(addr)) || connectionRoute(nil, videoPath{Transport: addr}) != "" {
			t.Fatal("address leaked through connection history")
		}
	}
}

func TestConnectionSummaryLateTeardown(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("cd", 32)
	old := outboundSummary{at: 100, route: "direct"}
	old.connected(t.Context(), dir, id)
	old.sample(20)
	next := outboundSummary{at: 101, route: "direct"}
	next.connected(t.Context(), dir, id)
	old.finish()
	if _, got, err := loadPeerMediaAndMetadata(dir, id); err != nil || got.LastConnectedAt != next.at || got.LastRTTMs != 0 {
		t.Fatalf("late RTT contaminated a newer session, err=%v", err)
	}
	if err := removeAllPeerPrefs(dir, id); err != nil {
		t.Fatal(err)
	}
	next.sample(11)
	next.finish()
	if _, got, err := loadPeerMediaAndMetadata(dir, id); err != nil || got.LastConnectedAt != 0 {
		t.Fatalf("teardown recreated forgotten peer, err=%v", err)
	}
}
