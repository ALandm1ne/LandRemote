package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
	"landremote/internal/rendezvous"
)

func egressFixture() (AdapterSnapshot, rendezvous.EgressPolicyV2) {
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	ip := netip.MustParseAddr("192.0.2.10")
	s := AdapterSnapshot{
		NetworkGen:  networkGeneration(),
		AllLocalIPs: map[netip.Addr]bool{ip: true, netip.MustParseAddr("192.0.2.11"): true},
		Sources: []adapterSource{{
			GUID: "{" + id + "}", LUID: 101, IfIndex: 3, Interface: "fixture",
			IP: ip, Physical: true, PrefixLen: 24,
		}},
	}
	p := rendezvous.EgressPolicyV2{
		Class: rendezvous.EgressPhysical, InterfaceIDs: []string{id},
		LocalCIDRs: []string{"192.0.2.0/24"}, RemoteCIDRs: []string{"192.0.2.0/24"},
		DenyCIDRs: []string{"192.0.2.128/25"},
	}
	return s, p
}

func fixtureBinding(t *testing.T, s AdapterSnapshot, p rendezvous.EgressPolicyV2) EgressBinding {
	t.Helper()
	b, err := s.selectEgress(p, "", netip.Addr{}, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mediaFixture(name, local string, physical bool) (AdapterSnapshot, adapterCandidate) {
	s, _ := egressFixture()
	a := &s.Sources[0]
	prefix := netip.MustParsePrefix(local)
	a.Interface, a.IP, a.PrefixLen, a.Physical = name, prefix.Addr(), prefix.Bits(), physical
	classifySource(a)
	s.AllLocalIPs[a.IP] = true
	return s, adapterCandidate{rendezvous.Candidate{Interface: name, IP: a.IP, Physical: a.Physical}, int(a.IfIndex), a.PrefixLen}
}

func fixtureMediaSet(t *testing.T, ep endpoint, s AdapterSnapshot) *candidateSet {
	t.Helper()
	set, err := ep.mediaSetWithInventory(func() (AdapterSnapshot, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !set.current() || set.egress.Source != ep.IP || set.egress.IfIndex != uint32(ep.Index) ||
		set.egress.GUID != s.Sources[0].GUID || set.egress.LUID != s.Sources[0].LUID {
		t.Fatal("media binding lost its selected source")
	}
	return set
}

func TestLegacyEgressRoutedLAN(t *testing.T) {
	for _, tc := range []struct{ local, peer string }{
		{"10.170.119.248/16", "10.195.128.67"},
		{"10.195.128.67/16", "10.170.119.248"},
	} {
		s, row := mediaFixture("Ethernet 2", tc.local, true)
		ep := endpoint{Interface: row.Interface, IP: row.IP, Index: row.index, PrefixLen: row.prefix}
		verifyMediaPeer(t, &ep, tc.peer)
		set := fixtureMediaSet(t, ep, s)
		for _, raw := range []string{tc.peer, "172.16.0.1", "192.168.1.1"} {
			if !set.peerIP(netip.MustParseAddr(raw)) {
				t.Errorf("%s rejected routed LAN peer %s", row.IP, raw)
			}
		}
		for _, raw := range []string{row.IP.String(), "203.0.113.42", "127.0.0.1", "169.254.0.1", "224.0.0.1", "198.18.0.1", "100.64.0.1"} {
			ip := netip.MustParseAddr(raw)
			if set.peerIP(ip) || !errors.Is(set.egress.VerifyPeer(ip), ErrEgressDenied) {
				t.Errorf("legacy binding admitted %s", raw)
			}
		}
		s.Sources[0].Physical = false
		if _, err := s.legacyEgress(ep); !errors.Is(err, ErrEgressUnverified) {
			t.Fatal("legacy binding followed a virtual adapter")
		}
	}
}

func TestEgressImmutableApproval(t *testing.T) {
	s, p := egressFixture()
	b := fixtureBinding(t, s, p)
	remote := netip.MustParseAddr("192.0.2.12")
	s.AllLocalIPs[remote] = true
	p.RemoteCIDRs[0] = "0.0.0.0/0"
	if !b.AllowsPeer(remote) || b.ExcludeLocalIPs(remote).AllowsPeer(remote) || !b.AllowsPeer(remote) {
		t.Fatal("external mapping or snapshot alias escaped binding")
	}
	for _, ip := range []string{
		"192.0.2.10", "192.0.2.11", "192.0.2.200", "203.0.113.1", "198.18.0.1",
		"0.0.0.0", "224.0.0.1", "127.0.0.1", "169.254.1.2", "::1", "::ffff:192.0.2.12",
	} {
		if b.AllowsPeer(netip.MustParseAddr(ip)) {
			t.Fatalf("accepted forbidden peer address %s", ip)
		}
	}
	if !b.localOK(net.TCPAddrFromAddrPort(b.address(1))) ||
		b.localOK(net.TCPAddrFromAddrPort(netip.AddrPortFrom(remote, 1))) {
		t.Fatal("post-connect source check failed")
	}
	local := net.TCPAddrFromAddrPort(b.address(1))
	dst := &net.TCPAddr{IP: net.ParseIP(remote.String()), Port: 443}
	if !b.connectedOK(local, dst, netip.AddrPortFrom(remote, 443)) ||
		b.connectedOK(local, dst, netip.AddrPortFrom(remote.Next(), 443)) ||
		b.connectedOK(local, dst, netip.AddrPortFrom(remote, 80)) {
		t.Fatal("post-connect numeric destination check failed")
	}
	// A reusable interface index does not carry an old generation forward.
	s.Sources[0].LUID++
	if fixtureBinding(t, s, p).LUID == b.LUID {
		t.Fatal("stale adapter LUID reused")
	}
	edited := b
	edited.IfIndex++
	if edited.Current() || edited.AllowsPeer(remote) {
		t.Fatal("copied proof authorized a different interface")
	}
	edited = b
	edited.Source = remote
	if edited.Current() {
		t.Fatal("copied proof authorized a different source")
	}
	b.NetworkGen--
	if b.Current() || b.localOK(net.UDPAddrFromAddrPort(b.address(1))) ||
		!errors.Is(b.VerifyPeer(remote), ErrEgressUnverified) {
		t.Fatal("stale generation authorized")
	}
}

func TestEgressRequiresExplicitAdapterAndBothCIDRs(t *testing.T) {
	for name, change := range map[string]func(*adapterSource, *rendezvous.EgressPolicyV2){
		"empty_guid": func(_ *adapterSource, p *rendezvous.EgressPolicyV2) {
			p.InterfaceIDs, p.InterfaceGlobs = nil, []string{"*"}
		},
		"wrong_guid":          func(a *adapterSource, _ *rendezvous.EgressPolicyV2) { a.GUID = "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee" },
		"wrong_glob":          func(_ *adapterSource, p *rendezvous.EgressPolicyV2) { p.InterfaceGlobs = []string{"different"} },
		"local_missing":       func(_ *adapterSource, p *rendezvous.EgressPolicyV2) { p.LocalCIDRs = nil },
		"remote_missing":      func(_ *adapterSource, p *rendezvous.EgressPolicyV2) { p.RemoteCIDRs = nil },
		"denied_source":       func(_ *adapterSource, p *rendezvous.EgressPolicyV2) { p.DenyCIDRs = p.LocalCIDRs },
		"bad_cidr":            func(_ *adapterSource, p *rendezvous.EgressPolicyV2) { p.DenyCIDRs = []string{"192.0.2.1/24"} },
		"index_missing":       func(a *adapterSource, _ *rendezvous.EgressPolicyV2) { a.IfIndex = 0 },
		"luid_missing":        func(a *adapterSource, _ *rendezvous.EgressPolicyV2) { a.LUID = 0 },
		"virtual_as_physical": func(a *adapterSource, _ *rendezvous.EgressPolicyV2) { a.Physical = false },
		"proxy_no_consent": func(a *adapterSource, p *rendezvous.EgressPolicyV2) {
			a.Description = "Proxy TUN"
			classifySource(a)
			p.Class = rendezvous.EgressCustomVirtual
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, p := egressFixture()
			change(&s.Sources[0], &p)
			if _, err := s.selectEgress(p, "", netip.Addr{}, netip.Addr{}); !errors.Is(err, ErrEgressDenied) {
				t.Fatalf("unexpected authorization result: %v", err)
			}
		})
	}
}

func TestEgressMeshProxyAndPermanentDenials(t *testing.T) {
	for _, tc := range []struct{ source, mesh, cidr string }{
		{"192.0.2.10", "100.64.0.1", "0.0.0.0/0"},
		{"2001:db8::10", "fd7a:115c:a1e0::1", "::/0"},
	} {
		s, p := egressFixture()
		a := &s.Sources[0]
		a.IP = netip.MustParseAddr(tc.source)
		s.AllLocalIPs[a.IP] = true
		p.LocalCIDRs, p.RemoteCIDRs = []string{tc.cidr}, []string{tc.cidr}
		mesh := netip.MustParseAddr(tc.mesh)
		if fixtureBinding(t, s, p).AllowsPeer(mesh) {
			t.Fatal("physical adapter accepted mesh range")
		}
		a.Physical = false
		p.Class = rendezvous.EgressCustomVirtual
		if fixtureBinding(t, s, p).AllowsPeer(mesh) {
			t.Fatal("custom virtual adapter accepted mesh range")
		}
		p.Class = rendezvous.EgressMesh
		if !fixtureBinding(t, s, p).AllowsPeer(mesh) {
			t.Fatal("explicit mesh approval ignored")
		}
		a.ProxyTUN, p.AllowProxyTUN = true, true
		b := fixtureBinding(t, s, p)
		p.InterfaceIDs = append([]string{"bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"}, p.InterfaceIDs...)
		if _, err := s.selectEgress(p, "", netip.Addr{}, netip.Addr{}); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("proxy became an automatic backup")
		}
		for _, ip := range []string{"198.18.0.0", "198.19.255.255", "169.254.0.1", "127.0.0.1", "0.0.0.0", "239.0.0.1", "::", "::1", "fe80::1", "ff02::1"} {
			if b.allowsIP(netip.MustParseAddr(ip)) {
				t.Fatalf("proxy authorization bypassed address denial for %s", ip)
			}
		}
	}
}

func TestEgressBoundDNSAndInfrastructureSeparation(t *testing.T) {
	s, p := egressFixture()
	b := fixtureBinding(t, s, p)
	if _, err := b.ResolveInfrastructure(t.Context(), "resolver.invalid"); !errors.Is(err, ErrEgressUnverified) {
		t.Fatalf("no adapter DNS, got %v", err)
	}
	s.Sources[0].DNS = []netip.Addr{netip.IPv6Loopback(), b.Source, netip.MustParseAddr("198.18.0.2")}
	b = fixtureBinding(t, s, p)
	if _, err := b.DialContext(t.Context(), "tcp", "resolver.invalid:443"); !errors.Is(err, ErrEgressUnverified) {
		t.Fatalf("denied adapter DNS, got %v", err)
	}
	ips, err := b.ResolveInfrastructure(t.Context(), "203.0.113.8")
	if err != nil || len(ips) != 1 || b.AllowsPeer(ips[0]) {
		t.Fatal("infrastructure authorization mixed with peer CIDR")
	}
	if _, err := b.DialContext(t.Context(), "tcp", "203.0.113.8:443"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("peer dial borrowed infrastructure permission")
	}
	for _, host := range []string{"localhost", "x.localhost.", "0x7f000001", "::ffff:198.19.0.1", "fe80::1%2", "192.0.2.10"} {
		if _, err := b.ResolveInfrastructure(t.Context(), host); !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("unsafe infrastructure host %s accepted: %v", host, err)
		}
	}
	ips, err = b.resolve(t.Context(), "::ffff:192.0.2.12", false)
	if err != nil || len(ips) != 1 || !ips[0].Is4() {
		t.Fatalf("did not canonicalize mapped address: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.DialContext(ctx, "tcp", "resolver.invalid:443"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled DNS allowed: %v", err)
	}
}

func TestEgressDNSQuestionAndAliasBinding(t *testing.T) {
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("lookup.invalid."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: 12}, Questions: []dnsmessage.Question{q}}
	alias := dnsmessage.MustNewName("alias.invalid.")
	reply := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true}, Questions: query.Questions, Answers: []dnsmessage.Resource{
		{Header: dnsmessage.ResourceHeader{Class: q.Class, Name: dnsmessage.MustNewName("other.invalid.")}, Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 12}}},
		{Header: dnsmessage.ResourceHeader{Class: q.Class, Name: q.Name}, Body: &dnsmessage.CNAMEResource{CNAME: alias}},
		{Header: dnsmessage.ResourceHeader{Class: q.Class, Name: alias}, Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 23}}},
	}}
	ips, err := dnsAnswers(query, reply)
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.23") {
		t.Fatalf("DNS question binding failed: %v", err)
	}
	reply.ID++
	if _, err := dnsAnswers(query, reply); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("accepted unrelated DNS response")
	}
}

func TestEgressPairListenRequiresSelectedSource(t *testing.T) {
	s, p := egressFixture()
	b := fixtureBinding(t, s, p)
	var ln rendezvous.ListenPolicy = b
	for _, addr := range []string{":0", "0.0.0.0:0", "[::]:0", "localhost:0", "192.0.2.11:0"} {
		if _, err := ln.Listen(t.Context(), "tcp", addr); !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("pair bind accepted %s: %v", addr, err)
		}
	}
	for _, network := range []string{"tcp6", "udp", "udp4"} {
		if _, err := ln.Listen(t.Context(), network, b.address(0).String()); !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("pair bind accepted %s: %v", network, err)
		}
	}
	b.NetworkGen--
	if _, err := b.Listen(t.Context(), "tcp", b.address(0).String()); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale pair listener allowed")
	}
}

func TestEgressWithdrawsOpenStream(t *testing.T) {
	s, p := egressFixture()
	b := fixtureBinding(t, s, p)
	b.NetworkGen--
	// A nil underlying stream catches any I/O attempted after withdrawal.
	stream := &egressConn{binding: b}
	if _, err := stream.Write([]byte{1}); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale stream allowed a write")
	}
	if _, err := stream.Read(make([]byte, 1)); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale stream allowed a read")
	}
}
