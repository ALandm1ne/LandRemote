package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"landremote/internal/rendezvous"
)

type profileSource interface {
	signalProfile(string) rendezvous.SignalProfile
}

func activeProfile(c signalTransport, peer string) rendezvous.SignalProfile {
	if src, ok := c.(profileSource); ok {
		return src.signalProfile(peer)
	}
	return rendezvous.SignalProfile{}
}
func (r *signalRoute) signalProfile(peer string) rendezvous.SignalProfile {
	return activeProfile(r.signalTransport, peer)
}

func extendedCandidates(p rendezvous.SignalProfile) bool {
	return len(p.ICEServers) > 0 || directMode(p) || len(p.AllowedInterfaces)+len(p.AllowedCIDRs) > 0 || p.AllowProxyTUN
}

func profileFilter(p rendezvous.SignalProfile) (*rendezvous.CandidateFilter, error) {
	policy := rendezvous.CandidatePolicy{AllowedInterfaces: p.AllowedInterfaces, AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN}
	for _, ep := range p.Endpoints {
		if ep.ExternalHint != "" {
			policy.ExternalHint = ep.ExternalHint
			break
		}
	}
	return rendezvous.NewCandidateFilter(policy)
}

type adapterCandidate struct {
	rendezvous.Candidate
	index, prefix int
}

type candidateSet struct {
	filter         *rendezvous.CandidateFilter
	local          []adapterCandidate
	external       netip.AddrPort
	mapped         netip.Addr
	remote         map[netip.AddrPort]string
	fingerprint    string
	servers        []rendezvous.ICEServerSpec
	profileID, dir string
	loopback       bool
}

func approvedEndpoint(p rendezvous.SignalProfile, rows []adapterCandidate, want netip.Addr) (endpoint, error) {
	f, err := profileFilter(p)
	if err != nil {
		return endpoint{}, err
	}
	set := &candidateSet{filter: f, servers: p.ICEServers, profileID: p.ID}
	for _, row := range rows {
		if row.index <= 0 || row.IP.Is4In6() || row.prefix < 0 || row.prefix > row.IP.BitLen() || want.IsValid() && row.IP != want {
			continue
		}
		if !extendedCandidates(p) && !privateIPv4(row.IP) {
			continue
		}
		if f.Evaluate(row.Candidate).Allow {
			set.local = append(set.local, row)
		}
	}
	if len(set.local) == 0 {
		return endpoint{}, errors.New("candidate: no approved local unicast address")
	}
	slices.SortFunc(set.local, func(a, b adapterCandidate) int { return a.IP.Compare(b.IP) })
	first := set.local[0]
	return endpoint{Interface: first.Interface, Index: first.index, IP: first.IP, PrefixLen: first.prefix, candidates: set}, nil
}

type endpointSampler = func(context.Context) (endpoint, error)

func profileSampler(c signalTransport, peer string, legacy endpointSampler, want netip.Addr) endpointSampler {
	return samplerForProfile(activeProfile(c, peer), legacy, want)
}
func samplerForProfile(p rendezvous.SignalProfile, legacy endpointSampler, want netip.Addr) endpointSampler {
	if !extendedCandidates(p) {
		return legacy
	}
	return func(ctx context.Context) (endpoint, error) {
		rows, err := adapterCandidates()
		if err != nil {
			return endpoint{}, err
		}
		return approvedEndpoint(p, rows, want)
	}
}

// External hints describe a host-side UDP port forward. Never dial them as
// signaling targets, or let a DNS result authorize a local adapter.
func sampleHostEndpoint(ctx context.Context, c signalTransport, peer string, legacy endpointSampler, want netip.Addr, loopback bool) (endpoint, error) {
	if loopback {
		return legacy(ctx)
	}
	ep, err := profileSampler(c, peer, legacy, want)(ctx)
	if err != nil || ep.candidates == nil {
		return ep, err
	}
	set := ep.candidates
	hint := set.filter.ExternalHint()
	if hint == "" {
		return ep, nil
	}
	host, port, _ := net.SplitHostPort(hint)
	n, _ := strconv.Atoi(port)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	for _, ip := range ips {
		ip = ip.Unmap()
		if !set.filter.AllowsPeerAddress(ip) || !rendezvous.ValidExternalAddress(ip) {
			continue
		}
		for _, row := range set.local {
			if row.IP.BitLen() == ip.BitLen() {
				set.mapped = row.IP
				set.external = netip.AddrPortFrom(ip, uint16(n))
				return ep, nil
			}
		}
	}
	return endpoint{}, errors.New("candidate: no eligible external hint")
}

func (s *candidateSet) binding(ip netip.Addr) (adapterCandidate, bool) {
	for _, a := range s.local {
		if a.IP == ip {
			return a, true
		}
	}
	return adapterCandidate{}, false
}

func statusIP(ep endpoint) string {
	if ep.candidates != nil && ep.IP.IsGlobalUnicast() {
		return ep.IP.String()
	}
	return privateIP(ep.IP)
}

func sameEndpoint(a, b endpoint) bool {
	if a.IP != b.IP || a.Index != b.Index || a.Interface != b.Interface {
		return false
	}
	if a.candidates == nil || b.candidates == nil {
		return a.candidates == b.candidates
	}
	return slices.Equal(a.candidates.local, b.candidates.local)
}

func (ep endpoint) checkLocal(sdp string) error {
	if ep.candidates == nil {
		return checkCandidates(sdp, ep.IP)
	}
	_, err := ep.candidates.validateSDP(sdp, true)
	return err
}

func (ep *endpoint) verifiedPeer(sdp string, loopback bool) (netip.Addr, error) {
	if ep.candidates == nil {
		return extractVerifiedLANPeer(sdp, ep.IP, loopback)
	}
	set := *ep.candidates
	set.loopback = loopback && ep.IP.IsLoopback()
	remote, err := set.validateSDP(sdp, false)
	if err != nil {
		return netip.Addr{}, err
	}
	set.remote = remote
	ep.candidates = &set
	// Existing single-address callers need a representative IP. Selection
	// itself is checked against every signed address and port in observeTransport.
	for addr := range remote {
		return addr.Addr(), nil
	}
	return netip.Addr{}, errors.New("candidate: missing peer address")
}

// Give each epoch its own candidate policy snapshot. The watcher never
// needs credentials, and neither a profile nor SDP can supply the state path.
func (ep *endpoint) bindICEStore(dir string) {
	if ep.candidates != nil {
		set := *ep.candidates
		set.dir = dir
		ep.candidates = &set
	}
}

func (s *candidateSet) permits(kind string) bool {
	switch kind {
	case "host":
		return true
	case "srflx", "prflx":
		return s != nil && (len(s.servers) > 0 || s.external.IsValid() || s.filter != nil && s.filter.ExternalHint() != "")
	case "relay":
		return s != nil && slices.ContainsFunc(s.servers, rendezvous.ICEServerSpec.TURN)
	}
	return false
}

func validICEIP(ip netip.Addr, loopback bool) bool {
	return !ip.Is4In6() && ip.Zone() == "" && (ip.IsGlobalUnicast() || loopback && ip.IsLoopback())
}

// A peer-reflexive address can first appear during authenticated ICE checks.
// Never let it replace the type of an endpoint already signed in SDP.
func (s *candidateSet) signedOrReflexive(addr netip.AddrPort, kind string) bool {
	signed := s.remote[addr]
	return signed == kind || signed == "" && kind == "prflx"
}

func (s *candidateSet) peerIP(ip netip.Addr) bool {
	if s.loopback && ip.IsLoopback() {
		return true
	}
	_, ours := s.binding(ip)
	return !ours && s.filter != nil && s.filter.AllowsPeerAddress(ip)
}

func (s *candidateSet) validateSDP(sdp string, local bool) (map[netip.AddrPort]string, error) {
	result := make(map[netip.AddrPort]string)
	fingerprint := ""
	for _, raw := range strings.Split(sdp, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "a=fingerprint:") {
			value, ok := strings.CutPrefix(line, "a=fingerprint:sha-256 ")
			octets := strings.Split(value, ":")
			if !ok || len(octets) != 32 || fingerprint != "" && fingerprint != value {
				return nil, errors.New("candidate: invalid DTLS fingerprint")
			}
			for _, v := range octets {
				if _, err := hex.DecodeString(v); len(v) != 2 || err != nil {
					return nil, errors.New("candidate: malformed SHA-256 digest")
				}
			}
			fingerprint = value
		}
		value, ok := strings.CutPrefix(line, "a=candidate:")
		if !ok {
			continue
		}
		c, err := ice.UnmarshalCandidate(value)
		if err != nil || !s.permits(c.Type().String()) || c.NetworkType() != ice.NetworkTypeUDP4 && c.NetworkType() != ice.NetworkTypeUDP6 || c.Port() <= 0 || c.Port() > 65535 {
			return nil, errors.New("candidate: unauthorized ICE candidate")
		}
		ip, err := netip.ParseAddr(c.Address())
		if err != nil || !validICEIP(ip, s.loopback || local && len(s.local) > 0 && s.local[0].IP.IsLoopback()) || ip.Is4() != (c.NetworkType() == ice.NetworkTypeUDP4) {
			return nil, errors.New("candidate: invalid unicast address")
		}
		addr := netip.AddrPortFrom(ip, uint16(c.Port()))
		if local {
			base := ip
			if c.Type() != ice.CandidateTypeHost {
				related := c.RelatedAddress()
				if related == nil || related.Port <= 0 || related.Port > 65535 {
					return nil, errors.New("candidate: missing local binding")
				}
				base, _ = netip.ParseAddr(related.Address)
			}
			if _, ok := s.binding(base); !ok && !(c.Type() == ice.CandidateTypeHost && addr == s.external) {
				return nil, errors.New("candidate: unapproved local address")
			}
		} else if !s.peerIP(ip) {
			return nil, errors.New("candidate: disallowed peer address")
		}
		if prior := result[addr]; prior != "" && prior != c.Type().String() {
			return nil, errors.New("candidate: conflicting types")
		}
		result[addr] = c.Type().String()
	}
	if fingerprint == "" || len(result) == 0 {
		return nil, errors.New("candidate: missing DTLS SHA-256 fingerprint or UDP candidate")
	}
	if !local {
		s.fingerprint = strings.ToLower(strings.ReplaceAll(fingerprint, ":", ""))
	}
	return result, nil
}

// Use one named, interface-bound socket per approved pair. Separate Pion
// filters alone would admit the cross product of all names and addresses.
func (s *candidateSet) mux() (ice.UDPMux, error) {
	var muxes []ice.UDPMux
	for _, a := range s.local {
		var port uint16
		if a.IP == s.mapped {
			port = s.external.Port()
		}
		conn, err := listenBoundUDP(endpoint{IP: a.IP, Index: a.index}, port)
		if err != nil {
			for _, m := range muxes {
				m.Close()
			}
			return nil, errors.New("candidate: unable to bind approved interface")
		}
		muxes = append(muxes, ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn}))
	}
	return ice.NewMultiUDPMuxDefault(muxes...), nil
}

func (s *candidateSet) configure(se *webrtc.SettingEngine) error {
	var types []webrtc.NetworkType
	for _, a := range s.local {
		network := webrtc.NetworkTypeUDP4
		if a.IP.Is6() {
			network = webrtc.NetworkTypeUDP6
		}
		if !slices.Contains(types, network) {
			types = append(types, network)
		}
	}
	se.SetNetworkTypes(types)
	se.SetIPFilter(func(ip net.IP) bool { addr, _ := netip.AddrFromSlice(ip); _, ok := s.binding(addr.Unmap()); return ok })
	se.SetInterfaceFilter(func(name string) bool {
		return slices.ContainsFunc(s.local, func(a adapterCandidate) bool { return a.Interface == name })
	})
	if s.external.IsValid() {
		return se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{Local: s.mapped.String(), External: []string{s.external.Addr().String()}, AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace})
	}
	return nil
}
