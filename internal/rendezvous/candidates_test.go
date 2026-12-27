package rendezvous

import (
	"net/netip"
	"strings"
	"testing"
)

func TestCandidateDefaultIsolation(t *testing.T) {
	var filter CandidateFilter
	for _, tc := range []struct {
		name, desc, address string
		physical, loopback  bool
		reason              string
	}{
		{"Wi-Fi", "", "192.0.2.5", true, false, "physical"},
		{"Ethernet", "", "2001:db8::1", true, false, "physical"},
		{"Ethernet", "", "192.0.2.5", false, false, "non_physical"},
		{"Ethernet", "Hyper-V Ethernet Adapter", "192.0.2.5", true, false, "non_physical"},
		{"vEthernet", "", "192.0.2.5", true, false, "non_physical"},
		{"wg0", "", "192.0.2.5", true, false, "non_physical"},
		{"Ethernet", "WireGuard Tunnel", "192.0.2.5", true, false, "non_physical"},
		{"Tailscale", "", "100.100.1.1", true, false, "mesh_range"},
		{"Ethernet", "", "::ffff:100.100.1.1", true, false, "mesh_range"},
		{"Mihomo", "", "198.18.0.1", false, false, "proxy_tun"},
		{"Ethernet", "", "::ffff:198.19.255.254", true, false, "proxy_tun"},
		{"Ethernet", "Clash", "192.0.2.5", true, false, "proxy_tun"},
		{"", "", "192.0.2.5", true, false, "invalid_interface"},
		{"Ethernet", "", "192.0.2.5", true, true, "loopback"},
		{"lo", "", "192.0.2.5", true, false, "loopback"},
	} {
		c := Candidate{Interface: tc.name, Description: tc.desc, IP: netip.MustParseAddr(tc.address), Physical: tc.physical, Loopback: tc.loopback}
		if got := filter.Evaluate(c); got.Reason != tc.reason || got.Allow != (tc.reason == "physical") {
			t.Errorf("%+v: got %+v, want %s", c, got, tc.reason)
		}
	}
}

func TestCandidateSymmetricMeshAndFakeIP(t *testing.T) {
	var defaults CandidateFilter
	preview, err := NewCandidateFilter(CandidatePolicy{
		AllowedInterfaces: []string{"*"}, AllowedCIDRs: []string{"0.0.0.0/0", "::/0"}, AllowProxyTUN: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"100.64.0.0", "100.127.255.255", "fd7a:115c:a1e0::1", "fd7a:115c:a1e0:ffff::1",
		"198.18.0.1", "198.19.255.255", "::ffff:198.18.0.1"} {
		ip := netip.MustParseAddr(raw)
		if defaults.Evaluate(Candidate{Interface: "Ethernet", Physical: true, IP: ip}).Allow ||
			defaults.AllowsPeerAddress(ip) || preview.AllowsPeerAddress(ip) {
			t.Fatalf("V1 selector authorized a restricted address %s", raw)
		}
	}
	for _, raw := range []string{"198.18.0.1", "::ffff:198.19.255.255"} {
		if ValidExternalAddress(netip.MustParseAddr(raw)) {
			t.Fatal("Fake-IP accepted as a published address")
		}
	}
}

func TestCandidateOptIn(t *testing.T) {
	byName := CandidatePolicy{AllowedInterfaces: []string{"Tailscale*", "wg*"}}
	byCIDR := CandidatePolicy{AllowedCIDRs: []string{"100.64.0.0/10", "192.0.2.0/24"}}
	both := CandidatePolicy{AllowedInterfaces: byName.AllowedInterfaces, AllowedCIDRs: byCIDR.AllowedCIDRs}
	proxy := CandidatePolicy{AllowedInterfaces: []string{"mihomo*"}, AllowProxyTUN: true}
	for _, tc := range []struct {
		policy        CandidatePolicy
		name, address string
		allow         bool
		reason        string
	}{
		{byName, "tailscale 2", "100.100.1.1", true, "allowed_interface"},
		{byName, "WG0", "2001:db8::42", true, "allowed_interface"},
		{byName, "other-wg0", "192.0.2.1", false, "interface_not_allowed"},
		{byCIDR, "Tailscale", "::ffff:100.100.1.1", true, "allowed_cidr"},
		{byCIDR, "wg0", "192.0.2.14", true, "allowed_cidr"},
		{byCIDR, "wg0", "198.51.100.1", false, "cidr_not_allowed"},
		{both, "wg0", "192.0.2.14", true, "allowed_interface_and_cidr"},
		{both, "other", "192.0.2.14", false, "interface_not_allowed"},
		{both, "wg0", "198.51.100.1", false, "cidr_not_allowed"},
		{byName, "wg0", "198.18.0.1", false, "proxy_tun"},
		{byCIDR, "Mihomo", "192.0.2.14", false, "proxy_tun"},
		{CandidatePolicy{AllowProxyTUN: true}, "mihomo", "198.18.0.1", false, "non_physical"},
		{proxy, "Mihomo", "198.18.0.1", true, "allowed_interface"},
		{proxy, "Clash", "198.18.0.1", false, "interface_not_allowed"},
	} {
		f, err := NewCandidateFilter(tc.policy)
		if err != nil {
			t.Fatal(err)
		}
		c := Candidate{Interface: tc.name, IP: netip.MustParseAddr(tc.address)}
		if got := f.Evaluate(c); got.Allow != tc.allow || got.Reason != tc.reason {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}

func TestCandidateUnsafeAddressesAlwaysRejected(t *testing.T) {
	f, err := NewCandidateFilter(CandidatePolicy{AllowedInterfaces: []string{"*"}, AllowProxyTUN: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{
		"", "127.0.0.1", "::1", "::ffff:127.0.0.1", "169.254.1.1", "fe80::1%eth0",
		"0.0.0.0", "::", "224.0.0.1", "ff02::1", "255.255.255.255", "2001:db8::3%other",
	} {
		ip, _ := netip.ParseAddr(address)
		if got := f.Evaluate(Candidate{Interface: "eth0", IP: ip, Physical: true}); got.Allow || got.Reason == "" {
			t.Errorf("address %q: %+v", address, got)
		}
	}
}

func TestCandidatePolicyValidation(t *testing.T) {
	for _, pattern := range []string{"", "[", "wg[0", "wg* ", "bad\npattern", "wg\x00"} {
		if _, err := NewCandidateFilter(CandidatePolicy{AllowedInterfaces: []string{pattern}}); err == nil {
			t.Errorf("accepted invalid pattern %q", pattern)
		}
	}
	for _, cidr := range []string{"", "bad", "192.0.2.1", "192.0.2.1/24", "192.0.2.0/33", "::ffff:192.0.2.0/120", "::/129"} {
		if _, err := NewCandidateFilter(CandidatePolicy{AllowedCIDRs: []string{cidr}}); err == nil {
			t.Errorf("accepted invalid CIDR %q", cidr)
		}
	}
	p := CandidatePolicy{AllowedInterfaces: []string{"wg*"}, AllowedCIDRs: []string{"2001:db8::/48"}}
	f, err := NewCandidateFilter(p)
	if err != nil {
		t.Fatal(err)
	}
	p.AllowedInterfaces[0], p.AllowedCIDRs[0] = "*", "::/0"
	c := Candidate{Interface: "wg0", IP: netip.MustParseAddr("2001:db8::3")}
	if !f.Evaluate(c).Allow {
		t.Error("valid IPv6 candidate rejected")
	}
	c.Interface = "another"
	if f.Evaluate(c).Allow {
		t.Error("mutating source policy changed existing filter")
	}
}

func TestCandidateExternalHint(t *testing.T) {
	for _, hint := range []string{"", "frp.example:443", "vpn-box:8000", "a.example.:1", "192.0.2.5:65535", "[2001:db8::1]:8080"} {
		f, err := NewCandidateFilter(CandidatePolicy{ExternalHint: hint})
		if err != nil || f.ExternalHint() != hint {
			t.Errorf("valid hint %q: %v", hint, err)
			continue
		}
		if f.Evaluate(Candidate{Interface: "wg0", IP: netip.MustParseAddr("192.0.2.5")}).Allow {
			t.Error("advertisement should not authorize an interface")
		}
	}
	for _, hint := range []string{
		":80", "host", "host:", "host:0", "host:01", "host:65536", "host:+1", "host:abc", "host:80/path",
		"tcp://host:80", "user:pass@host:80", "user@host:80", "bad name:80", "host:80\r\n", "-x:80",
		"host.:80:90", "[host]:80", "host..example:80", "host-:80", "example:80?x", "999.1.2.3:80",
		"0177.0.0.1:80", "0x7f.0.0.1:80", "0x7F000001:80", "2130706433:80",
		strings.Repeat("a", 64) + ".example:80", "::1:80", "[::1]:80", "127.0.0.1:80", "LOCALHOST.:80",
		"0.0.0.0:80", "[::]:80", "[fe80::1%eth0]:80", "169.254.1.2:80", "198.18.0.1:80", "224.0.0.1:80",
	} {
		if _, err := NewCandidateFilter(CandidatePolicy{ExternalHint: hint}); err == nil {
			t.Errorf("accepted invalid hint %q", hint)
		}
	}
}
