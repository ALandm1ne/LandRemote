package main

import (
	"context"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

// Keep the profile, never a cached interface index. Reconnects and DNS
// queries must use a fresh inventory, including addresses of rejected NICs.
type profileDialPolicy struct {
	profile    rendezvous.SignalProfile
	direct     bool
	routedPair bool // explicit target or temporary pairing listener only
}

func serverConfig(id *rendezvous.Identity, p rendezvous.SignalProfile, token string) rendezvous.ClientConfig {
	return rendezvous.ClientConfig{Identity: id, URL: p.URL, CertPin: p.CertPinSHA256, Token: token,
		DialPolicy: profileDialPolicy{profile: p}}
}

// Only the exact class-only physical profile uses inventory defaults.
// Explicit V2 constraints must survive conversion to the client config.
func singleServerConfig(id *rendezvous.Identity, p rendezvous.SignalProfileV2, token string) rendezvous.ClientConfig {
	return rendezvous.ClientConfig{Identity: id, URL: p.URL, CertPin: p.CertPinSHA256, Token: token, DialPolicy: singleServerPolicy(p.SignalEgress)}
}

func singleServerPolicy(policy rendezvous.EgressPolicyV2) rendezvous.DialPolicy {
	if reflect.DeepEqual(policy, rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}) {
		return profileDialPolicy{}
	}
	return standaloneSignalPolicy{policy}
}

type standaloneSignalPolicy struct{ policy rendezvous.EgressPolicyV2 }

func (d standaloneSignalPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || network != "tcp" {
		return nil, ErrEgressDenied
	}
	b, err := resolveTargetEgress(d.policy, host)
	if err != nil {
		return nil, err
	}
	return b.DialContext(ctx, network, address)
}

// CandidateFilter selects local sources. WSS infrastructure can be routed
// off-link even when the profile selects only a private local subnet.
// Direct peers additionally obey the profile's remote CIDRs, defaulting
// to the selected LAN subnet for discovery and persistent listeners.
func (d profileDialPolicy) bindings(s AdapterSnapshot, want, remote netip.Addr) ([]EgressBinding, error) {
	if s.NetworkGen != networkGeneration() || len(s.AllLocalIPs) == 0 {
		return nil, ErrEgressUnverified
	}
	f, err := profileFilter(d.profile)
	if err != nil {
		return nil, ErrEgressDenied
	}
	var out []EgressBinding
	for _, a := range s.Sources {
		if want.IsValid() && a.IP != want || !rendezvous.ValidExternalAddress(a.IP) {
			continue
		}
		c := rendezvous.Candidate{Interface: a.Interface, Description: a.Description, IP: a.IP, Physical: a.Physical}
		if !f.Evaluate(c).Allow {
			continue
		}
		p := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical, InterfaceIDs: []string{a.GUID},
			LocalCIDRs: []string{netip.PrefixFrom(a.IP, a.IP.BitLen()).String()}, RemoteCIDRs: []string{"0.0.0.0/0", "::/0"}}
		if !a.Physical {
			p.Class = rendezvous.EgressCustomVirtual
			p.AllowProxyTUN = d.profile.AllowProxyTUN
		}
		if d.direct {
			if len(d.profile.AllowedCIDRs) > 0 {
				p.RemoteCIDRs = d.profile.AllowedCIDRs
			} else if !d.routedPair && !directMode(d.profile) {
				if a.PrefixLen <= 0 || a.PrefixLen > a.IP.BitLen() {
					continue
				}
				p.RemoteCIDRs = []string{netip.PrefixFrom(a.IP, a.PrefixLen).Masked().String()}
			}
		}
		b, err := s.selectEgress(p, a.GUID, a.IP, remote)
		if err == nil {
			out = append(out, b)
		}
	}
	// A proxy may not become a fallback for an unrelated NIC.
	if len(out) > 1 && slices.ContainsFunc(out, func(b EgressBinding) bool { return b.GUID != out[0].GUID }) {
		out = slices.DeleteFunc(out, func(b EgressBinding) bool { return b.ProxyTUN })
	}
	if len(out) == 0 {
		return nil, ErrEgressDenied
	}
	return out, nil
}

// A dual-stack NIC may advertise only an IPv4 resolver. An AAAA question
// can use that source only if the same profile also approved it (and vice
// versa). Never borrow DNS access from another adapter.
func selectSignalDNS(bindings []EgressBinding) {
	for _, b := range bindings {
		if slices.ContainsFunc(b.proof.dns, b.allowsIP) {
			continue
		}
		for _, other := range bindings {
			if other.GUID == b.GUID && other.LUID == b.LUID && other.Source.BitLen() != b.Source.BitLen() && slices.ContainsFunc(b.proof.dns, other.allowsIP) {
				b.proof.dnsVia = &other
				break
			}
		}
	}
}

func (d profileDialPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || network != "tcp" || !rendezvous.ValidDirectPairAddr(address) {
		return nil, ErrEgressDenied
	}
	ip, _ := netip.ParseAddr(host)
	if testing.Testing() && (host == "localhost" || ip.IsLoopback() && ip.Zone() == "") {
		if host == "localhost" {
			host = "127.0.0.1"
		}
		var loop net.Dialer
		return loop.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}
	s, err := networkInventory()
	if err != nil {
		return nil, err
	}
	bindings, err := d.bindings(s, netip.Addr{}, ip.Unmap())
	if err != nil {
		return nil, err
	}
	if !ip.IsValid() {
		selectSignalDNS(bindings)
	}
	// Share the connect deadline across approved NICs and address families.
	// No TLS or application bytes have been sent when a TCP attempt fails.
	for i, b := range bindings {
		var conn net.Conn
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(bindings) {
			attempt, cancel := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(bindings)-i))
			conn, err = b.DialContext(attempt, network, address)
			cancel()
		} else {
			conn, err = b.DialContext(ctx, network, address)
		}
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
