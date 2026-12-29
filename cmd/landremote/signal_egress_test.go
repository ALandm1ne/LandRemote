package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestProfileEgressSourcesAndDestinations(t *testing.T) {
	s, _ := egressFixture()
	v6 := s.Sources[0]
	v6.IP = netip.MustParseAddr("2001:db8:1::2")
	v6.PrefixLen = 64
	v6.IfIndex = 7
	v6.DNS = []netip.Addr{netip.MustParseAddr("2001:db8:1::53")}
	s.Sources = append(s.Sources, v6)
	s.AllLocalIPs[v6.IP] = true
	p := rendezvous.SignalProfile{AllowedInterfaces: []string{"Fixt*"}, AllowedCIDRs: []string{"192.0.2.0/24", "2001:db8:1::/64"}}
	wss := profileDialPolicy{profile: p}
	direct := profileDialPolicy{profile: p, direct: true}
	empty := netip.Addr{}
	bindings, err := wss.bindings(s, empty, empty)
	if err != nil || len(bindings) != 2 || bindings[1].IfIndex != 7 || !slices.Equal(bindings[1].proof.dns, v6.DNS) {
		t.Fatal("DNS lost a source family or adapter", err)
	}
	// IPv6 data, IPv4 DNS. Both sources must belong to the same approved NIC.
	dns := netip.MustParseAddr("192.0.2.53")
	for _, b := range bindings {
		b.proof.dns = []netip.Addr{dns}
	}
	selectSignalDNS(bindings[1:])
	if bindings[1].proof.dnsVia != nil {
		t.Fatal("unapproved DNS family")
	}
	selectSignalDNS(bindings)
	if via := bindings[1].proof.dnsVia; via == nil || via.Source != bindings[0].Source || !via.Current() {
		t.Fatal("no approved dual-stack DNS route")
	}
	for _, target := range []string{"203.0.113.42", "2001:db8:2::42"} {
		ip := netip.MustParseAddr(target)
		bs, err := wss.bindings(s, empty, ip)
		if err != nil || len(bs) != 1 || !bs[0].AllowsPeer(ip) {
			t.Fatalf("routed WSS %s: %v", target, err)
		}
		if _, err = direct.bindings(s, empty, ip); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("direct inherited server permissions", err)
		}
	}
	for _, target := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.0.1", "fe80::1", "224.0.0.1", "ff02::1", "198.18.1.1", "100.64.0.1", "192.0.2.10", "192.0.2.11", "2001:db8:1::2"} {
		if _, err := wss.bindings(s, empty, netip.MustParseAddr(target)); !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("unsafe destination %s: %v", target, err)
		}
	}
	for _, bad := range []rendezvous.SignalProfile{{AllowedInterfaces: []string{"other"}}, {AllowedCIDRs: []string{"10.0.0.0/8"}}, {AllowedInterfaces: []string{"["}}} {
		if _, err := (profileDialPolicy{profile: bad}).bindings(s, empty, empty); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("invalid or unapproved selector", err)
		}
	}
	s.Sources = s.Sources[:1]
	a := &s.Sources[0]
	a.Description = "Mihomo Proxy"
	classifySource(a)
	if _, err := wss.bindings(s, empty, empty); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("proxy without consent")
	}
	p.AllowProxyTUN = true
	if bs, err := (profileDialPolicy{profile: p}).bindings(s, empty, empty); err != nil || !bs[0].ProxyTUN {
		t.Fatal("explicit adapter rejected", err)
	}
	if _, err := (profileDialPolicy{profile: rendezvous.SignalProfile{AllowProxyTUN: true}}).bindings(s, empty, empty); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("proxy without a selector")
	}
	s.Sources = nil
	if _, err := wss.bindings(s, empty, empty); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("empty inventory allowed")
	}
	s.NetworkGen--
	if _, err := wss.bindings(s, empty, empty); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale inventory allowed")
	}
}

func TestPairListenerPolicyAndAdvertisements(t *testing.T) {
	s, _ := egressFixture()
	a := s.Sources[0]
	a.IP = netip.MustParseAddr("10.1.2.3")
	a.Interface = "wifi"
	a.GUID = "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"
	a.IfIndex++
	a.LUID++
	s.Sources = append(s.Sources, a)
	s.AllLocalIPs[a.IP] = true
	p := rendezvous.SignalProfile{}
	addr, policy, err := approvedListen(s, p, ":0")
	if err != nil || policy == nil || len(policy.bindings) != 2 || addr != "192.0.2.10:0" {
		t.Fatal("auto listen", addr, err)
	}
	b := policy.bindings[0]
	if !b.AllowsPeer(netip.MustParseAddr("192.0.2.15")) || b.AllowsPeer(a.IP.Next()) || b.AllowsPeer(b.Source) {
		t.Fatal("listener peer scope")
	}
	for _, bad := range []string{":0", "0.0.0.0:0", "127.0.0.1:0", "192.0.2.10:1", "10.1.2.3:0"} {
		if _, err := policy.Listen(t.Context(), "tcp", bad); !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("listener substitution %q: %v", bad, err)
		}
	}
	addr, policy, err = approvedListen(s, p, "10.1.2.3:1212")
	if err != nil || addr != "10.1.2.3:1212" || len(policy.bindings) != 1 || policy.bindings[0].IfIndex != a.IfIndex {
		t.Fatal("explicit listener", err)
	}
	p.AllowedInterfaces = []string{"fixture"}
	for _, bad := range []string{"10.1.2.3:1212", "0.0.0.0:1", "[::]:0", "127.0.0.1:1", "host:123", "192.0.2.12:123", ":65536"} {
		if _, _, err = approvedListen(s, p, bad); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("unapproved bind", bad, err)
		}
	}
	actual := boundAddresses{b.address(31234), netip.AddrPortFrom(a.IP, 31234)}
	if !slices.Equal(pairEndpoints(actual), []string{"192.0.2.10:31234", "10.1.2.3:31234"}) || !slices.Equal(lanSources(actual), []netip.Addr{b.Source, a.IP}) {
		t.Fatal("multi-NIC discovery mismatch")
	}
	single := net.TCPAddrFromAddrPort(actual[1])
	if !slices.Equal(pairEndpoints(single), []string{"10.1.2.3:31234"}) {
		t.Fatal("advertised an unbound interface")
	}
}

func TestProductionSignalConstructors(t *testing.T) {
	id, _ := rendezvous.NewEphemeralIdentity()
	dir := t.TempDir()
	p := rendezvous.SignalProfile{ID: "server", Name: "Server", Mode: rendezvous.ModeSignalServer, TLSPolicy: rendezvous.TLSSystemCA, URL: "wss://signal.example.test:8443/v1/ws", AllowedInterfaces: []string{"fixture"}, AllowedCIDRs: []string{"192.0.2.0/24"}}
	if err := rendezvous.NewProfileStore(dir).Save(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}); err != nil {
		t.Fatal(err)
	}
	for _, override := range []string{"", p.URL, "wss://override.example.test"} {
		opts := residentOptions{dir: dir, signal: override}
		r, err := opts.resolveRuntime(id)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := pairServerConfig(dir, override, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, cfg := range []rendezvous.ClientConfig{r.ClientConfig, pair, serverConfig(id, p, "")} {
			d, ok := cfg.DialPolicy.(profileDialPolicy)
			if !ok || d.direct || !slices.Equal(d.profile.AllowedInterfaces, p.AllowedInterfaces) || !slices.Equal(d.profile.AllowedCIDRs, p.AllowedCIDRs) {
				t.Fatal("missing profile egress", override)
			}
		}
	}
	profile, err := directPairProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := pairControllerConfig(profile, id, "192.0.2.15:1234", "", "")
	if d, ok := c.DialPolicy.(profileDialPolicy); !ok || !d.direct || d.profile.ID != p.ID {
		t.Fatal("missing direct pair policy")
	}
	_, explicit := egressFixture()
	v2 := rendezvous.SignalProfileV2{ID: p.ID, URL: p.URL, Mode: p.Mode, SignalEgress: explicit}
	if d, ok := singleServerConfig(id, v2, "").DialPolicy.(standaloneSignalPolicy); !ok || !reflect.DeepEqual(d.policy, explicit) {
		t.Fatal("lost V2 signal egress")
	}
	v2.SignalEgress = rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
	if _, ok := singleServerConfig(id, v2, "").DialPolicy.(profileDialPolicy); !ok {
		t.Fatal("no physical-only V2 policy")
	}
}

func TestProductionV2RuntimePolicies(t *testing.T) {
	dir := signalTestDir(t)
	_, req := signalFixture(t, dir, "RT-T09", false)
	mustSaveSignal(t, standaloneSignalStore(dir), req)
	id, _ := rendezvous.NewEphemeralIdentity()
	plan, err := (residentOptions{dir: dir}).resolveRuntime(id)
	if err != nil || !plan.v2 || plan.DialPolicy == nil {
		t.Fatal("missing V2 preflight policy", err)
	}
	cfg, err := pairServerConfig(dir, "", "", "")
	if err != nil || cfg.DialPolicy == nil {
		t.Fatal("missing V2 pairing policy", err)
	}
}

func TestProductionWSSConnectionAndProbes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	url, pin, _, stop := startLocalRendezvous(t, "")
	defer stop()
	id, _ := rendezvous.NewEphemeralIdentity()
	opts := residentOptions{dir: t.TempDir(), signal: url, pin: pin}
	plan, err := opts.resolveRuntime(id)
	if err != nil || plan.DialPolicy == nil {
		t.Fatal("missing runtime policy", err)
	}
	c, err := plan.startRoutes(ctx, openPeerStore(opts.dir), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	p := rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, TLSPolicy: rendezvous.TLSPinnedCert, URL: url, CertPinSHA256: pin}
	if r := rendezvous.ProbeSignalProfileWithPolicy(ctx, p, "", nil, plan.DialPolicy); !r.OK {
		t.Fatal(r)
	}
	ln := localListener(t)
	ep := directProfile(ln.Addr()).Endpoints[0]
	if r := rendezvous.ProbeDirectEndpointWithPolicy(ctx, ep, nil, profileDialPolicy{direct: true}); !r.OK {
		t.Fatal(r)
	}
}

func TestNonLoopbackRequiresPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	id, _ := rendezvous.NewEphemeralIdentity()
	code, _ := rendezvous.GeneratePairCode()
	const addr = "192.0.2.15:8443"
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrEgressUnverified) {
			t.Fatal("missing policy did not fail closed", err)
		}
	}
	_, err := rendezvous.RunDirectPairHost(ctx, rendezvous.DirectPairHostConfig{Identity: id, ListenAddr: addr})
	check(err)
	_, err = rendezvous.RunDirectPairController(ctx, rendezvous.DirectPairControllerConfig{Identity: id, Addr: addr, Code: code})
	check(err)
	cfg := rendezvous.ClientConfig{Identity: id, URL: "wss://" + addr + "/v1/ws"}
	_, err = rendezvous.RunPairHost(ctx, cfg, code, "", time.Minute)
	check(err)
	_, err = rendezvous.RunPairController(ctx, cfg, code, "")
	check(err)
	c, err := rendezvous.StartClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check(c.WaitConnected(ctx))
	p := rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, TLSPolicy: rendezvous.TLSSystemCA, URL: cfg.URL}
	ep := rendezvous.DirectEndpointSpec{Transport: rendezvous.TransportTCP, Host: "192.0.2.15", Port: 8443}
	for _, r := range []rendezvous.ProbeReport{rendezvous.ProbeSignalProfile(ctx, p, ""), rendezvous.ProbeDirectEndpoint(ctx, ep, nil)} {
		if r.OK || r.Code != ErrEgressUnverified.Error() {
			t.Fatal("probe bypassed dialStream", r)
		}
	}
}

func TestRoutedDirectPairScope(t *testing.T) {
	for _, tc := range []struct {
		source, peer, public string
		bits                 int
	}{
		{"10.170.1.8", "10.195.1.9", "203.0.113.14", 16},
		{"2001:db8:1::8", "2001:db8:2::9", "2001:db8:3::14", 64},
	} {
		s, _ := egressFixture()
		a := &s.Sources[0]
		a.IP = netip.MustParseAddr(tc.source)
		a.PrefixLen = tc.bits
		s.AllLocalIPs[a.IP] = true
		peer := netip.MustParseAddr(tc.peer)
		public := netip.MustParseAddr(tc.public)
		empty := netip.Addr{}
		p := rendezvous.SignalProfile{}
		cfg, err := desktopPairController(t.Context(), p, nil, desktopPairRequest{DirectAddr: netip.AddrPortFrom(peer, 1234).String()})
		if err != nil {
			t.Fatal(err)
		}
		d := cfg.DialPolicy.(profileDialPolicy)
		if _, err := d.bindings(s, empty, peer); err != nil {
			t.Fatal("manual target", err)
		}
		_, host, err := approvedListenWithPolicy(s, directPairPolicy(p), ":0")
		if err != nil {
			t.Fatal(err)
		}
		b := host.bindings[0]
		if !b.AllowsPeer(peer) || !b.AllowsPeer(public) || b.AllowsPeer(a.IP) {
			t.Fatal("temporary host scope")
		}
		for _, bad := range []string{"127.0.0.1", "169.254.1.2", "198.18.0.1", "100.64.0.1", "224.0.0.1", "::1", "fe80::1", "fd7a:115c:a1e0::1", "ff02::1"} {
			if b.AllowsPeer(netip.MustParseAddr(bad)) {
				t.Fatal("unsafe peer", bad)
			}
		}
		_, persistent, err := approvedListen(s, p, ":0")
		if err != nil || persistent.bindings[0].AllowsPeer(peer) {
			t.Fatal("persistent listener widened", err)
		}
		local := netip.PrefixFrom(a.IP, tc.bits).Masked().String()
		remote := netip.PrefixFrom(peer, tc.bits).Masked().String()
		for _, limits := range [][]string{{local}, {remote}} {
			p.AllowedCIDRs = limits
			if _, err := directPairPolicy(p).bindings(s, empty, peer); !errors.Is(err, ErrEgressDenied) {
				t.Fatal("CIDR bypass", limits, err)
			}
		}
		p.AllowedCIDRs = []string{local, remote}
		bs, err := directPairPolicy(p).bindings(s, empty, peer)
		if err != nil || bs[0].AllowsPeer(public) {
			t.Fatal("explicit CIDRs", err)
		}
		p = rendezvous.SignalProfile{AllowedInterfaces: []string{"other"}}
		if _, err := directPairPolicy(p).bindings(s, empty, peer); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("interface bypass")
		}
		a.Description = "Mihomo Proxy"
		classifySource(a)
		if _, err := d.bindings(s, empty, peer); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("proxy fallback")
		}
	}
}

func TestDiscoveredPairRetainsOnLinkScope(t *testing.T) {
	enableTestLAN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	code, _ := rendezvous.GeneratePairCode()
	p := rendezvous.SignalProfile{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		advertisePair(ctx, p, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}, code)
	}()
	cfg, err := desktopPairController(ctx, p, nil, desktopPairRequest{Code: code})
	cancel()
	<-done
	if err != nil || cfg.Addr != "127.0.0.1:1234" {
		t.Fatal("discovery", cfg.Addr, err)
	}
	d := cfg.DialPolicy.(profileDialPolicy)
	s, _ := egressFixture()
	if _, err := d.bindings(s, netip.Addr{}, netip.MustParseAddr("10.195.1.9")); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("discovery accepted routed peer")
	}
}
