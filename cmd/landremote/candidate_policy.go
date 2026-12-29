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
	return len(p.ICEServers) > 0 || directMode(p) || len(p.AllowedInterfaces)+len(p.AllowedCIDRs) > 0 || p.AllowProxyTUN || externalHint(p) != ""
}

func externalHint(p rendezvous.SignalProfile) string {
	for _, ep := range p.Endpoints {
		if ep.ExternalHint != "" {
			return ep.ExternalHint
		}
	}
	return ""
}

func profileFilter(p rendezvous.SignalProfile) (*rendezvous.CandidateFilter, error) {
	return rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{AllowedInterfaces: p.AllowedInterfaces,
		AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN, ExternalHint: externalHint(p)})
}

type adapterCandidate struct {
	rendezvous.Candidate
	index, prefix int
}

type candidateSet struct {
	filter         *rendezvous.CandidateFilter
	v1Media        *rendezvous.EgressPolicyV2
	privateOnly    bool
	local          []adapterCandidate
	external       netip.AddrPort
	mapped         netip.Addr
	remote         map[netip.AddrPort]string
	fingerprint    string
	servers        []rendezvous.ICEServerSpec
	profileID, dir string
	loopback       bool
	attempt        *AttemptLease
	egress         *EgressBinding
	relayOnly      bool
	legacyLAN      bool
}

func (ep endpoint) attemptLease() *AttemptLease {
	if ep.candidates == nil {
		return nil
	}
	return ep.candidates.attempt
}

func (ep endpoint) authGate() *EpochAuthGate {
	if a := ep.attemptLease(); a != nil {
		return a.AuthGate
	}
	return nil
}

func (s *candidateSet) context() context.Context {
	if s.attempt != nil {
		return s.attempt.ctx
	}
	return context.Background()
}

// A media lease fixes the interface and address before either SDP is built.
// Only the host may publish an equal-port mapping for this exact binding.
func endpointForAttempt(ctx context.Context, a *AttemptLease, host ...bool) (endpoint, error) {
	if a == nil || a.ctx == nil || a.AuthGate == nil || a.AuthGate.Revoked() ||
		a.ctx.Err() != nil || ctx.Err() != nil {
		return endpoint{}, ErrEgressUnverified
	}
	b := a.ApprovedEgress
	if !b.Current() || b.NetworkGen != a.NetworkGen || b.IfIndex == 0 || b.GUID == "" ||
		!rendezvous.ValidExternalAddress(b.Source) {
		return endpoint{}, ErrEgressUnverified
	}
	row := adapterCandidate{Candidate: rendezvous.Candidate{Interface: b.Interface, Physical: b.Physical, IP: b.Source},
		index: int(b.IfIndex), prefix: b.PrefixLen}
	set := &candidateSet{attempt: a, egress: &b, local: []adapterCandidate{row},
		servers: a.Plan.ICEServers, profileID: a.ProfileID, relayOnly: a.Plan.ICETransportPolicy == rendezvous.ICEPolicyRelayOnly}
	if set.relayOnly && !slices.ContainsFunc(set.servers, rendezvous.ICEServerSpec.TURN) {
		return endpoint{}, errNoTURN
	}
	if len(host) > 0 && host[0] && !set.relayOnly {
		for _, mapping := range a.Plan.MediaPublish {
			if !sameAdapterID(mapping.AdapterGUID, b.GUID) || mapping.LocalIP != b.Source.String() {
				continue
			}
			if mapping.ExternalPort != mapping.LocalPort || set.external.IsValid() {
				return endpoint{}, ErrEgressDenied
			}
			if err := set.publish(ctx, mapping.ExternalHost, mapping.ExternalPort); err != nil {
				return endpoint{}, err
			}
		}
	}
	return endpoint{Interface: b.Interface, Index: row.index, IP: b.Source, PrefixLen: b.PrefixLen, candidates: set}, nil
}

func (s *candidateSet) publish(ctx context.Context, host string, port uint16) error {
	if s.egress == nil || port == 0 {
		return ErrEgressDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.context(), cancel)
	defer stop()
	ips, err := s.egress.ResolveInfrastructure(ctx, host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if rendezvous.ValidExternalAddress(ip) && ip.BitLen() == s.egress.Source.BitLen() && s.egress.VerifyInfrastructure(ip) == nil {
			s.mapped, s.external = s.egress.Source, netip.AddrPortFrom(ip, port)
			*s.egress = s.egress.ExcludeLocalIPs(ips...)
			return nil
		}
	}
	return ErrEgressDenied
}

func approvedEndpoint(p rendezvous.SignalProfile, rows []adapterCandidate, want netip.Addr) (endpoint, error) {
	f, err := profileFilter(p)
	if err != nil {
		return endpoint{}, err
	}
	set := &candidateSet{filter: f, servers: p.ICEServers, profileID: p.ID}
	extended := extendedCandidates(p)
	for _, row := range rows {
		if row.index <= 0 || row.IP.Is4In6() || row.prefix < 0 || row.prefix > row.IP.BitLen() || want.IsValid() && row.IP != want {
			continue
		}
		if !extended && !privateIPv4(row.IP) {
			continue
		}
		if rendezvous.ValidExternalAddress(row.IP) && f.Evaluate(row.Candidate).Allow {
			set.local = append(set.local, row)
		}
	}
	if len(set.local) == 0 {
		return endpoint{}, errors.New("candidate: no approved local unicast address")
	}
	slices.SortFunc(set.local, func(a, b adapterCandidate) int { return a.IP.Compare(b.IP) })
	first := set.local[0]
	set.local = []adapterCandidate{first}
	set.privateOnly = len(p.AllowedCIDRs) == 0 && !directMode(p) && len(p.ICEServers) == 0 && f.ExternalHint() == ""
	if extended {
		set.v1Media = profileMediaPolicy(p, first, set.privateOnly)
	}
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
	set, err = ep.mediaSet()
	if err != nil {
		return endpoint{}, err
	}
	if err = set.publish(ctx, host, uint16(n)); err != nil {
		return endpoint{}, err
	}
	ep.candidates = set
	return ep, nil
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
		if err := checkCandidates(sdp, ep.IP); err != nil {
			return err
		}
		set := legacyLANSet(ep)
		ep.candidates = &set
	}
	if ep.attemptLease() != nil && !ep.candidates.current() {
		return ErrEgressUnverified
	}
	_, err := ep.candidates.validateSDP(sdp, true)
	if err != nil && ep.candidates.relayOnly {
		return errors.Join(errNoTURN, err)
	}
	return err
}

func (ep *endpoint) verifiedPeer(sdp string, loopback bool) (netip.Addr, error) {
	var set candidateSet
	if ep.candidates != nil {
		set = *ep.candidates
	} else {
		set = legacyLANSet(*ep)
	}
	if set.legacyLAN {
		if _, err := extractVerifiedLANPeer(sdp, ep.IP, loopback); err != nil {
			return netip.Addr{}, err
		}
	}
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

func legacyLANSet(ep endpoint) candidateSet {
	row := adapterCandidate{Candidate: rendezvous.Candidate{Interface: ep.Interface, IP: ep.IP, Physical: true},
		index: ep.Index, prefix: ep.PrefixLen}
	return candidateSet{filter: &rendezvous.CandidateFilter{}, local: []adapterCandidate{row}, legacyLAN: true, loopback: ep.IP.IsLoopback()}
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
	return !ip.Is4In6() && ip.Zone() == "" && (rendezvous.ValidExternalAddress(ip) || loopback && ip.IsLoopback())
}

// A peer-reflexive address can first appear during authenticated ICE checks.
// Never let it replace the type of an endpoint already signed in SDP.
func (s *candidateSet) signedOrReflexive(addr netip.AddrPort, kind string) bool {
	signed := s.remote[addr]
	return signed == kind || signed == "" && kind == "prflx"
}

func (s *candidateSet) peerIP(ip netip.Addr) bool {
	if s.loopback {
		return ip.IsLoopback()
	}
	if ip == s.external.Addr() || !validICEIP(ip, false) || s.legacyLAN && !privateIPv4(ip) {
		return false
	}
	if s.egress != nil && !s.egress.AllowsPeer(ip) {
		return false
	}
	if s.attempt != nil {
		return s.egress != nil
	}
	_, ours := s.binding(ip)
	// Signed SDP can arrive before mediaSet acquires the binding.
	if ours || s.filter == nil || s.privateOnly && !ip.IsPrivate() {
		return false
	}
	if s.v1Media != nil && s.v1Media.Class == rendezvous.EgressMesh {
		return s.filter.AllowsMeshPeerAddress(ip)
	}
	return s.filter.AllowsPeerAddress(ip)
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
		if err != nil || !s.permits(c.Type().String()) || local && s.relayOnly && c.Type() != ice.CandidateTypeRelay ||
			c.NetworkType() != ice.NetworkTypeUDP4 && c.NetworkType() != ice.NetworkTypeUDP6 || c.Port() <= 0 || c.Port() > 65535 {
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

// V1 selectors only choose a prospective local address. Re-prove the
// adapter binding before opening a socket, including on a watcher rebuild.
func (ep endpoint) mediaSet() (*candidateSet, error) {
	return ep.mediaSetWithInventory(networkInventory)
}

func (ep endpoint) mediaSetWithInventory(inventory func() (AdapterSnapshot, error)) (*candidateSet, error) {
	set := legacyLANSet(ep)
	if ep.candidates != nil {
		set = *ep.candidates
	}
	if len(set.local) == 0 || set.local[0].IP != ep.IP || set.local[0].index != ep.Index {
		return nil, ErrEgressDenied
	}
	if set.testInterface() {
		set.loopback = true
		return &set, nil
	}
	if len(set.local) != 1 {
		return nil, ErrEgressDenied
	}
	if set.egress == nil && set.attempt == nil {
		snapshot, err := inventory()
		if err != nil {
			return nil, err
		}
		var b EgressBinding
		if set.v1Media != nil {
			b, err = snapshot.profileMediaEgress(ep, &set)
		} else {
			b, err = snapshot.legacyEgress(ep)
		}
		if err != nil {
			return nil, err
		}
		b.proof.v1Media = true
		set.egress = &b
	}
	if !set.current() || set.egress.Source != ep.IP || int(set.egress.IfIndex) != ep.Index {
		return nil, ErrEgressUnverified
	}
	return &set, nil
}

// The loopback harness exercises both address families of one interface.
// No production lease or external server can enable that harness.
func (s *candidateSet) testInterface() bool {
	if s.attempt != nil || s.egress != nil || len(s.local) == 0 || len(s.local) > 2 {
		return false
	}
	for _, row := range s.local {
		if !testLoopback(row.IP) || row.index != s.local[0].index || row.Interface != s.local[0].Interface {
			return false
		}
	}
	return true
}

func (s *candidateSet) current() bool {
	if s.attempt != nil && (s.attempt.ctx == nil || s.attempt.ctx.Err() != nil || s.attempt.AuthGate.Revoked()) {
		return false
	}
	return s.egress != nil && len(s.local) == 1 && s.egress.Current() || s.loopback && s.testInterface()
}

func (s *candidateSet) mux() (ice.UDPMux, error) {
	if s.relayOnly {
		// Never open a host candidate socket for a relay-only attempt.
		return ice.NewMultiUDPMuxDefault(), nil
	}
	if !s.current() {
		return nil, ErrEgressUnverified
	}
	var muxes []ice.UDPMux
	for _, row := range s.local {
		fixed := *s
		fixed.local = []adapterCandidate{row}
		conn, err := fixed.listenUDP(s.external.Port(), nil, true)
		if err != nil {
			for _, m := range muxes {
				m.Close()
			}
			return nil, err
		}
		muxes = append(muxes, ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn}))
	}
	return ice.NewMultiUDPMuxDefault(muxes...), nil
}

func (s *candidateSet) configure(se *webrtc.SettingEngine) error {
	if !s.current() {
		return ErrEgressDenied
	}
	var networks []webrtc.NetworkType
	for _, row := range s.local {
		network := webrtc.NetworkTypeUDP4
		if row.IP.Is6() {
			network = webrtc.NetworkTypeUDP6
		}
		networks = append(networks, network)
	}
	se.SetNetworkTypes(networks)
	se.SetIPFilter(func(ip net.IP) bool { addr, _ := netip.AddrFromSlice(ip); _, ok := s.binding(addr.Unmap()); return ok })
	se.SetInterfaceFilter(func(name string) bool { return name == s.local[0].Interface })
	se.SetRemoteIPFilter(func(ip net.IP) bool {
		addr, ok := netip.AddrFromSlice(ip)
		return ok && s.peerIP(addr.Unmap())
	})
	if s.external.IsValid() {
		return se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{Local: s.mapped.String(), External: []string{s.external.Addr().String()}, AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace})
	}
	return nil
}
