package controller

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

const nativeNetwork = `{"command":"set_network","network":{"generation":1,"interface":"wifi-native-test","addresses":["fd12::2/64","10.0.0.2/22","10.0.0.3"]}}`
const revokeNetwork = `{"command":"set_network","network":null}`

func TestNativeNetworkAuthority(t *testing.T) {
	c := testClient(t, &callbacks{})
	original := c.network
	for _, bad := range []string{
		`{"command":"set_network"}`, `{"command":"set_network","network":null,"extra":true}`,
		strings.Replace(nativeNetwork, `"generation":1`, `"generation":0`, 1),
		strings.Replace(nativeNetwork, `"generation":1`, `"generation":1.5`, 1),
		strings.Replace(nativeNetwork, `"generation":1`, `"generation":1,"Generation":2`, 1),
		strings.Replace(nativeNetwork, `"generation":1`, `"generation":1,"generation":2`, 1),
		strings.Replace(nativeNetwork, "wifi-native-test", "", 1),
		strings.Replace(nativeNetwork, "wifi-native-test", `wlan\n0`, 1),
		strings.Replace(nativeNetwork, "wifi-native-test", strings.Repeat("x", 65), 1),
		strings.Replace(nativeNetwork, `"fd12::2/64","10.0.0.2/22","10.0.0.3"`, "", 1),
		strings.Replace(nativeNetwork, `"10.0.0.3"`, strings.Repeat(`"10.0.0.3",`, 15)+`"10.0.0.4"`, 1),
	} {
		if c.Request(bad) != invalid {
			t.Fatalf("accepted %s", bad)
		}
	}
	for _, bad := range []string{"x", "10.1.1.1/33", "::", "0.0.0.0", "127.0.0.1", "224.0.0.1", "fe80::1", "169.254.1.1", "::ffff:10.0.0.1", "fd12::1%zone"} {
		if c.Request(strings.Replace(nativeNetwork, "10.0.0.3", bad, 1)) != invalid {
			t.Fatalf("accepted address %s", bad)
		}
	}
	if c.network != original || c.Request(nativeNetwork) != success || original.ctx.Err() == nil {
		t.Fatal("approval did not fence fallback")
	}
	a := c.network
	nw := a.native
	// The embedded OS inventory is empty, as on a failed netlink query.
	base, err := nw.Net.Interfaces()
	if err != nil || len(base) != 0 {
		t.Fatal("unexpected OS inventory")
	}
	ifs, err := nw.Interfaces()
	if err != nil || len(ifs) != 1 {
		t.Fatal("missing native interface")
	}
	nic, err := nw.InterfaceByName("wifi-native-test")
	if err != nil || nic != ifs[0] {
		t.Fatal("lookup by name")
	}
	if got, err := nw.InterfaceByIndex(nic.Index); err != nil || got != nic {
		t.Fatal("lookup by index")
	}
	if _, err := nw.InterfaceByName("other"); err == nil {
		t.Fatal("unapproved interface")
	}
	if _, err := nw.InterfaceByIndex(nic.Index + 1); err == nil {
		t.Fatal("unapproved index")
	}
	addrs, err := nic.Addrs()
	if err != nil || fmt.Sprint(addrs) != "[fd12::2/64 10.0.0.2/22 10.0.0.3/32]" {
		t.Fatalf("link addresses: %v %v", addrs, err)
	}
	policy := networkPolicy{authority: a}
	ice, err := policy.Resolve(t.Context(), "")
	if err != nil || ice.Interface != nic.Name || ice.LocalEndpoint.String() != "10.0.0.2" {
		t.Fatalf("wrong ICE endpoint %v %v", ice.LocalEndpoint, err)
	}
	filter, err := policy.filter()
	loopbackCheck(t, err)
	for family, want := range map[int]string{32: "10.0.0.2", 128: "fd12::2"} {
		local, err := policy.source(t.Context(), filter, family, true)
		if err != nil || local.IP.String() != want || local.Interface != ice.Interface {
			t.Fatal("wrong TCP source", local, err)
		}
	}
	restricted := policy
	restricted.profile.AllowedInterfaces = []string{"other"}
	if _, err := restricted.Resolve(t.Context(), ""); err == nil {
		t.Fatal("native snapshot bypassed profile")
	}
	if c.Request(revokeNetwork) != success || a.ctx.Err() == nil || ice.CandidateFilter(netip.MustParseAddrPort("10.0.0.5:9")) {
		t.Fatal("revocation ignored")
	}
	if _, err := (networkPolicy{authority: c.network}).Resolve(t.Context(), ""); err == nil {
		t.Fatal("revocation fell back to OS")
	}
	if c.Request(nativeNetwork) != invalid || c.Request(strings.Replace(nativeNetwork, `"generation":1`, `"generation":2`, 1)) != success {
		t.Fatal("stale generation accepted or fresh one rejected")
	}
}

type changingNetworkSecrets struct {
	*memorySecrets
	onCheck func()
}

func (s *changingNetworkSecrets) Available() bool {
	if s.onCheck != nil {
		s.onCheck()
	}
	return s.memorySecrets.Available()
}

func TestNetworkChangesDuringTrustCheck(t *testing.T) {
	secrets := &changingNetworkSecrets{memorySecrets: newMemorySecrets()}
	c := openStoredClient(t, t.TempDir(), secrets)
	id, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	pairLoopback(t, t.Context(), c, rendezvous.ClientConfig{Identity: id}, nil)
	secrets.onCheck = func() {
		if c.Request(revokeNetwork) != success || c.Request(nativeNetwork) != success {
			t.Fatal("failed to change network during trust check")
		}
	}
	if c.Request(fmt.Sprintf(`{"command":"connect","peer":%q}`, id.DeviceID)) != `{"ok":false,"error":"signal_unavailable"}` || c.networkRevision != 2 {
		t.Fatal("connect carried over to the replacement network")
	}
}

func TestMobileDialPolicies(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	if c.Request(nativeNetwork) != success {
		t.Fatal("approval")
	}
	a := c.network
	r := signalRoute{server: rendezvous.ClientConfig{Identity: c.store.identity, URL: "wss://relay.example.test/ws"},
		profile: rendezvous.SignalProfile{ID: "lan", AllowedCIDRs: []string{"10.0.0.0/22"}}}
	wss := r.wssConfig(a)
	r.direct = rendezvous.DirectEndpointSpec{Host: "10.0.0.4", Port: 443, Transport: rendezvous.TransportTCPTLS}
	pair, err := r.directPairConfig(a, "10.0.0.4:443", "")
	if err != nil || pair.TLSConfig == nil {
		t.Fatal("matching TLS route ignored", err)
	}
	other, err := r.directPairConfig(a, "10.0.0.4:444", "")
	if err != nil || other.TLSConfig != nil {
		t.Fatal("one-time pairing inherited unrelated TLS")
	}
	for name, dial := range map[string]rendezvous.DialPolicy{
		"wss pair": wss.DialPolicy, "wss session": r.wssConfig(a).DialPolicy,
		"direct pair": pair.DialPolicy, "direct session": r.directConfig(c.store, rendezvous.PeerRecord{}, a).DialPolicy,
	} {
		p, ok := dial.(mobileDialPolicy)
		if !ok || p.authority != a || p.allowPublic != strings.HasPrefix(name, "wss") {
			t.Fatalf("incorrect %s policy", name)
		}
		filter, err := p.filter()
		loopbackCheck(t, err)
		for _, addr := range []string{"0.0.0.0:80", "169.254.1.1:9", "224.0.0.1:9", "[fe80::1]:42", "127.0.0.1:80", "[::]:80", "host:0", "host:99999", "host:08", "bad host:5", "host"} {
			if _, err := dial.DialContext(t.Context(), "tcp", addr); !errors.Is(err, rendezvous.ErrEgressDenied) {
				t.Fatalf("%s accepted %q: %v", name, addr, err)
			}
		}
		if _, err := dial.DialContext(t.Context(), "udp", "10.0.0.4:9"); !errors.Is(err, rendezvous.ErrEgressDenied) {
			t.Fatal("non-TCP allowed")
		}
		if !p.allows(netip.MustParseAddr("10.0.0.4"), filter, false) {
			t.Fatal("approved LAN denied")
		}
		for _, ip := range []string{"8.8.8.8", "10.1.0.4"} {
			if p.allows(netip.MustParseAddr(ip), filter, false) != p.allowPublic {
				t.Fatalf("%s: wrong destination policy", name)
			}
			if !p.allowPublic {
				if _, err := dial.DialContext(t.Context(), "tcp", ip+":443"); !errors.Is(err, rendezvous.ErrEgressDenied) {
					t.Fatal("direct address not denied", err)
				}
			}
		}
	}
	if c.Request(revokeNetwork) != success {
		t.Fatal("revoke")
	}
	if _, err := pair.DialPolicy.DialContext(t.Context(), "tcp", pair.Addr); !errors.Is(err, rendezvous.ErrEgressUnverified) {
		t.Fatal("revoked policy reused", err)
	}
}

type observedConn struct {
	net.Conn
	local, remote netip.AddrPort
	closed        bool
}

func (c *observedConn) LocalAddr() net.Addr  { return net.TCPAddrFromAddrPort(c.local) }
func (c *observedConn) RemoteAddr() net.Addr { return net.TCPAddrFromAddrPort(c.remote) }
func (c *observedConn) Close() error         { c.closed = true; return nil }

func TestMobilePostConnectChecks(t *testing.T) {
	a := newAuthority(1, nil)
	defer a.revoke()
	p := mobileDialPolicy{networkPolicy: networkPolicy{authority: a}}
	f, err := p.filter()
	loopbackCheck(t, err)
	local := netip.MustParseAddrPort("10.0.0.2:50000")
	target := netip.MustParseAddrPort("10.0.0.4:443")
	for _, test := range []struct {
		src, dst netip.AddrPort
		revoked  bool
		want     error
	}{
		{target, target, false, rendezvous.ErrEgressUnverified},
		{local, local, false, rendezvous.ErrEgressDenied},
		{local, netip.MustParseAddrPort("10.0.0.4:444"), false, rendezvous.ErrEgressDenied},
		{local, target, true, rendezvous.ErrEgressUnverified},
	} {
		conn := &observedConn{local: test.src, remote: test.dst}
		if test.revoked {
			a.revoke()
		}
		got, err := p.verify(conn, local.Addr(), target, f, true)
		if got != nil || !conn.closed || !errors.Is(err, test.want) {
			t.Fatal("failed to close unauthorized socket", err)
		}
	}
}
