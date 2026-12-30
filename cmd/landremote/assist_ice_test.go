package main

import (
	"net/netip"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func TestAssistICEBoundDirectOnly(t *testing.T) {
	inventory, _ := mediaFixture("Ethernet", "192.168.1.20/24", true)
	add := func(name, ip string, physical bool) {
		a := inventory.Sources[0]
		a.GUID, a.IfIndex, a.LUID = name, a.IfIndex+uint32(len(inventory.Sources)), a.LUID+uint64(len(inventory.Sources))
		a.Interface, a.IP, a.Physical = name, netip.MustParseAddr(ip), physical
		classifySource(&a)
		inventory.Sources = append(inventory.Sources, a)
		inventory.AllLocalIPs[a.IP] = true
	}
	add("Tailscale", "100.64.1.2", false)
	add("EasyTier", "10.147.0.5", false)
	add("proxy TUN", "10.2.3.4", false)
	add("vEthernet", "172.16.0.4", false)
	add("Public", "203.0.113.5", true)
	eps, err := (assistSignal{}).directEndpoints(inventory)
	if err != nil || len(eps) != 3 {
		t.Fatalf("expected LAN, Tailscale and EasyTier: %v %v", eps, err)
	}
	for i, ep := range eps {
		set := ep.candidates
		if !set.current() || set.permits("relay") || set.permits("srflx") || set.permits("prflx") ||
			set.peerIP(netip.MustParseAddr("203.0.113.42")) || set.peerIP(ep.IP) || !set.peerIP(ep.IP.Next()) ||
			set.peerIP(netip.MustParseAddr("100.64.2.2")) != (i != 0) {
			t.Fatalf("invalid ICE policy for %s", ep.Interface)
		}
	}
	lan := assistSignal{v1: rendezvous.SignalProfile{AllowedInterfaces: []string{"Ethernet"}}}
	if eps, err := lan.directEndpoints(inventory); err != nil || len(eps) != 1 || eps[0].Interface != "Ethernet" {
		t.Fatalf("ignored V1 filter: %v %v", eps, err)
	}
	mesh := assistSignal{media: rendezvous.EgressPolicyV2{
		Class: rendezvous.EgressMesh, InterfaceIDs: []string{"Tailscale"}, LocalCIDRs: []string{"100.64.0.0/10"},
		RemoteCIDRs: []string{"100.64.0.0/10"}, DenyCIDRs: []string{"100.65.0.0/16"},
	}}
	eps, err = mesh.directEndpoints(inventory)
	if err != nil || len(eps) != 1 || eps[0].Interface != "Tailscale" ||
		eps[0].candidates.peerIP(netip.MustParseAddr("100.65.0.1")) ||
		!eps[0].candidates.peerIP(netip.MustParseAddr("100.64.0.1")) {
		t.Fatalf("ignored V2 filter: %v %v", eps, err)
	}
}

func TestAssistICESDP(t *testing.T) {
	inventory, _ := mediaFixture("Ethernet", "192.168.1.20/24", true)
	eps, err := (assistSignal{}).directEndpoints(inventory)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := "a=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "AB\r\n"
	sdp := fingerprint + "a=candidate:1 1 udp 1 192.168.1.21 1000 typ host\r\n" +
		"a=candidate:2 1 udp 1 100.64.1.2 2000 typ host\r\n"
	if checkAssistSDP(eps, sdp, true) == nil {
		t.Fatal("accepted unbound local addresses")
	}
	if err := checkAssistSDP(eps, sdp, false); err != nil ||
		len(eps[0].candidates.remote) != 2 || eps[0].candidates.fingerprint != strings.Repeat("ab", 32) {
		t.Fatal("missing authenticated address or fingerprint", err)
	}
	for _, bad := range []string{
		strings.TrimPrefix(sdp, fingerprint),
		strings.Replace(sdp, "host", "relay", 1),
		strings.Replace(sdp, "host", "srflx", 1),
		strings.Replace(sdp, "udp", "tcp", 1),
		strings.Replace(sdp, "192.168.1.21", "203.0.113.4", 1),
		strings.Replace(sdp, "100.64.1.2", "127.0.0.1", 1),
	} {
		if checkAssistSDP(eps, bad, false) == nil {
			t.Fatalf("invalid direct SDP accepted: %s", bad)
		}
	}
}
