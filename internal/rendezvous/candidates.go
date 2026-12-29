package rendezvous

import (
	"errors"
	"net"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CandidatePolicy selects local ICE host addresses. Each nonempty list must
// match, with alternatives within a list. A proxy also needs AllowProxyTUN.
type CandidatePolicy struct {
	AllowedInterfaces []string `json:"allowed_interfaces,omitempty"` // case-insensitive path.Match globs
	AllowedCIDRs      []string `json:"allowed_cidrs,omitempty"`
	AllowProxyTUN     bool     `json:"allow_proxy_tun,omitempty"`
	ExternalHint      string   `json:"external_hint,omitempty"`
}

// Candidate describes an address on a local, operational interface. Set
// Physical only from trusted platform enumeration. A name or MAC alone is
// insufficient. Leave Physical false for unknown and virtual adapters.
type Candidate struct {
	Interface   string
	Description string
	IP          netip.Addr
	Physical    bool
	Loopback    bool
}

// CandidateDecision contains a diagnostic code safe to log without addresses.
type CandidateDecision struct {
	Allow  bool   `json:"allow"`
	Reason string `json:"reason"`
}

// CandidateFilter is immutable. Its zero value applies the physical-only policy.
type CandidateFilter struct {
	patterns []string
	prefixes []netip.Prefix
	proxy    bool
	hint     string
}

var (
	proxyTUNRange = netip.MustParsePrefix("198.18.0.0/15")
	meshCGNAT     = netip.MustParsePrefix("100.64.0.0/10")
)

func NewCandidateFilter(p CandidatePolicy) (*CandidateFilter, error) {
	f := &CandidateFilter{proxy: p.AllowProxyTUN, hint: p.ExternalHint}
	for _, pattern := range p.AllowedInterfaces {
		if !validInterfaceText(pattern) {
			return nil, errors.New("candidate: invalid interface pattern")
		}
		pattern = strings.ToLower(pattern)
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, errors.New("candidate: invalid interface glob")
		}
		f.patterns = append(f.patterns, pattern)
	}
	for _, cidr := range p.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
			return nil, errors.New("candidate: expected a network CIDR without host bits")
		}
		f.prefixes = append(f.prefixes, prefix)
	}
	if f.hint != "" && !validExternalHint(f.hint) {
		return nil, errors.New("candidate: invalid external host:port hint")
	}
	return f, nil
}

func validInterfaceText(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && utf8.ValidString(s) &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

// Evaluate matches V1 interface selectors, including their historical proxy
// opt-in semantics for migration and display. A match confers no socket
// privileges. Runtime callers must additionally check the address and egress.
func (f CandidateFilter) Evaluate(c Candidate) CandidateDecision {
	ip := c.IP.Unmap()
	name := strings.ToLower(c.Interface)
	adapter := name + " " + strings.ToLower(c.Description)
	switch {
	case !validInterfaceText(c.Interface):
		return CandidateDecision{Reason: "invalid_interface"}
	case c.Loopback || ip.IsLoopback() || name == "lo" || name == "lo0" || strings.Contains(adapter, "loopback"):
		return CandidateDecision{Reason: "loopback"}
	case ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast():
		return CandidateDecision{Reason: "link_local"}
	case c.IP.Zone() != "" || !ip.IsGlobalUnicast():
		return CandidateDecision{Reason: "invalid_address"}
	}

	proxy := proxyTUNRange.Contains(ip) || strings.Contains(adapter, "mihomo") ||
		strings.Contains(adapter, "clash") || strings.Contains(adapter, "proxy") || strings.Contains(adapter, "sing-box") ||
		strings.Contains(adapter, "v2ray") || strings.Contains(adapter, "singbox") || strings.Contains(adapter, "xray")
	if proxy && !f.proxy {
		return CandidateDecision{Reason: "proxy_tun"}
	}
	if len(f.patterns) > 0 && !slices.ContainsFunc(f.patterns, func(pattern string) bool {
		ok, _ := path.Match(pattern, name)
		return ok
	}) {
		return CandidateDecision{Reason: "interface_not_allowed"}
	}
	if len(f.prefixes) > 0 && !slices.ContainsFunc(f.prefixes, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return CandidateDecision{Reason: "cidr_not_allowed"}
	}
	switch {
	case len(f.patterns) > 0 && len(f.prefixes) > 0:
		return CandidateDecision{Allow: true, Reason: "allowed_interface_and_cidr"}
	case len(f.patterns) > 0:
		return CandidateDecision{Allow: true, Reason: "allowed_interface"}
	case len(f.prefixes) > 0:
		return CandidateDecision{Allow: true, Reason: "allowed_cidr"}
	case meshCGNAT.Contains(ip) || meshULA.Contains(ip):
		return CandidateDecision{Reason: "mesh_range"}
	case proxy || !c.Physical || virtualAdapter(name, adapter):
		return CandidateDecision{Reason: "non_physical"}
	default:
		return CandidateDecision{Allow: true, Reason: "physical"}
	}
}

// Mesh reports the selected adapter's class after Evaluate has authorized it.
func (c Candidate) Mesh() bool {
	name := strings.ToLower(c.Interface)
	return !c.Physical || virtualAdapter(name, name+" "+strings.ToLower(c.Description)) || meshCGNAT.Contains(c.IP) || meshULA.Contains(c.IP)
}

var meshULA = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

// Additional exclusions for platforms that report a virtual NIC as Ethernet.
func virtualAdapter(name, adapter string) bool {
	for _, token := range []string{
		"tun", "easytier", "wireguard", "tap-windows", "tailscale", "zerotier", "hyper-v",
		"vmware", "vbox", "veth", "npcap", "teredo", "isatap", "bluetooth",
		"virtual", "vpn", "docker", "vmnet", "virbr",
	} {
		if strings.Contains(adapter, token) {
			return true
		}
	}
	return strings.HasPrefix(name, "wg") || strings.HasPrefix(name, "tap") || strings.HasPrefix(name, "br-")
}

// ExternalHint returns the optional frp advertisement. It grants no permission
// to bind a local adapter or trust a peer. DNS resolution belongs to the caller.
func (f CandidateFilter) ExternalHint() string { return f.hint }

// ValidExternalAddress rechecks a resolved hint before advertising it.
func ValidExternalAddress(ip netip.Addr) bool {
	return ip.Zone() == "" && ip.IsGlobalUnicast() && !proxyTUNRange.Contains(ip.Unmap())
}

func validExternalHint(hint string) bool {
	host, port, err := net.SplitHostPort(hint)
	if err != nil || !validEndpointHost(host) || !validEndpointPort(port) || net.JoinHostPort(host, port) != hint {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return ValidExternalAddress(ip)
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	return name != "localhost" && !strings.HasSuffix(name, ".localhost")
}

func validEndpointPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0 && port[0] != '0'
}

// Accept unbracketed IP literals or ASCII DNS names, including single-label
// MagicDNS names. A malformed dotted address must not fall through as DNS.
func validEndpointHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	// Reject legacy integer, octal and hexadecimal IPv4 spellings that
	// platform resolvers can interpret as addresses (including loopback).
	numeric := true
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
		if strings.HasPrefix(label, "0x") || strings.HasPrefix(label, "0X") {
			numeric = numeric && strings.Trim(label[2:], "0123456789abcdefABCDEF") == ""
		} else {
			numeric = numeric && strings.Trim(label, "0123456789") == ""
		}
	}
	return !numeric
}

// AllowsPeerAddress applies the address portion of the policy to signed SDP
// and status. A V1 interface name cannot authorize a Mesh destination.
// Authorized V2 Mesh traffic uses the attempt's GUID and CIDR binding.
func (f CandidateFilter) AllowsPeerAddress(ip netip.Addr) bool {
	return !meshCGNAT.Contains(ip) && !meshULA.Contains(ip) && f.AllowsMeshPeerAddress(ip)
}

// AllowsMeshPeerAddress retains CIDR and safety checks for media on an
// explicitly selected virtual mesh adapter. It cannot authorize a socket.
func (f CandidateFilter) AllowsMeshPeerAddress(ip netip.Addr) bool {
	if ip.Is4In6() || !ValidExternalAddress(ip) {
		return false
	}
	if len(f.prefixes) > 0 {
		return slices.ContainsFunc(f.prefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
	}
	return true
}
