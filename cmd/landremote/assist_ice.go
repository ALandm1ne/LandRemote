package main

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"landremote/internal/rendezvous"
)

func assistDirectCIDRs() []string {
	return append(privateLANs(), "fc00::/7", meshV4.String())
}

func (s assistSignal) endpoints(ctx context.Context) ([]endpoint, error) {
	inventory, err := networkInventory()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.directEndpoints(inventory)
}

// Keep each socket on a verified adapter. The WSS transport is independent
// of the media path, so a default server can also connect two mesh peers.
func (s assistSignal) directEndpoints(inventory AdapterSnapshot) ([]endpoint, error) {
	filter, err := profileFilter(s.v1)
	if err != nil {
		return nil, err
	}
	direct, err := rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{AllowedCIDRs: assistDirectCIDRs()})
	if err != nil {
		return nil, err
	}
	var eps []endpoint
	for _, a := range inventory.Sources {
		if a.ProxyTUN || !direct.AllowsMeshPeerAddress(a.IP) {
			continue
		}
		row := adapterCandidate{Candidate: rendezvous.Candidate{
			Interface: a.Interface, Description: a.Description, Physical: a.Physical, IP: a.IP,
		}, index: int(a.IfIndex), prefix: a.PrefixLen}
		policy := s.media
		if policy.Class == "" {
			name := strings.ToLower(a.Interface + " " + a.Description)
			mesh := !a.Physical && (strings.Contains(name, "easytier") || strings.Contains(name, "tailscale"))
			explicit := len(s.v1.AllowedInterfaces)+len(s.v1.AllowedCIDRs) != 0
			if (!mesh || explicit) && !filter.Evaluate(row.Candidate).Allow {
				continue
			}
			policy = *profileMediaPolicy(s.v1, row, true)
			policy.InterfaceIDs = []string{a.GUID}
			if mesh {
				policy.Class = rendezvous.EgressMesh
				if len(s.v1.AllowedCIDRs) == 0 {
					policy.RemoteCIDRs = assistDirectCIDRs()
				}
			}
		} else if len(policy.InterfaceIDs) == 0 && policy.Class == rendezvous.EgressPhysical {
			policy.InterfaceIDs = []string{a.GUID}
		}
		if len(policy.LocalCIDRs) == 0 {
			policy.LocalCIDRs = assistDirectCIDRs()
		}
		if len(policy.RemoteCIDRs) == 0 {
			policy.RemoteCIDRs = assistDirectCIDRs()
		}
		binding, err := inventory.selectEgress(policy, a.GUID, a.IP, netip.Addr{})
		if err != nil {
			continue
		}
		set := &candidateSet{local: []adapterCandidate{row}, filter: direct, v1Media: &policy, egress: &binding}
		eps = append(eps, endpoint{Interface: a.Interface, IP: a.IP, Index: row.index, PrefixLen: a.PrefixLen, candidates: set})
	}
	if len(eps) == 0 {
		return nil, ErrEgressDenied
	}
	return eps, nil
}

// Pion gathers host candidates directly from the mux. Every socket retains
// its own route proof and destination filter, including after nomination.
func assistPeer(eps []endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
	var sets []*candidateSet
	var muxes []ice.UDPMux
	for _, ep := range eps {
		set, err := ep.mediaSet()
		if err != nil || len(set.servers) > 0 || set.external.IsValid() || set.relayOnly {
			continue
		}
		mux, err := set.mux()
		if err == nil {
			sets = append(sets, set)
			muxes = append(muxes, mux)
		}
	}
	if len(sets) == 0 {
		return nil, nil, ErrEgressDenied
	}
	mux := ice.NewMultiUDPMuxDefault(muxes...)
	// No ambient socket creation or DNS. Local addresses come exclusively
	// from the mux, so one restricted net suffices for non-gathering calls.
	n, err := newICENet(sets[0])
	if err != nil {
		mux.Close()
		return nil, nil, err
	}
	var se webrtc.SettingEngine
	se.SetNet(n)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICEUDPMux(mux)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(sets[0].loopback)
	se.SetSRTPReplayProtectionWindow(videoRepairPackets)
	se.SetRemoteIPFilter(func(ip net.IP) bool {
		addr, ok := netip.AddrFromSlice(ip)
		return ok && slices.ContainsFunc(sets, func(set *candidateSet) bool { return set.peerIP(addr.Unmap()) })
	})
	opts = append(opts, webrtc.WithSettingEngine(se))
	pc, err := webrtc.NewAPI(opts...).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		mux.Close()
		return nil, nil, err
	}
	return pc, func() { pc.Close(); mux.Close() }, nil
}

// The other side may advertise both LAN and mesh even if only one is
// reachable here. Validate the entire description and retain its exact
// fingerprint and address/port set before handing it to Pion.
func checkAssistSDP(eps []endpoint, sdp string, local bool) error {
	if len(eps) == 0 {
		return ErrEgressDenied
	}
	filter, err := rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{AllowedCIDRs: assistDirectCIDRs()})
	if err != nil {
		return err
	}
	desc := candidateSet{filter: filter, v1Media: &rendezvous.EgressPolicyV2{Class: rendezvous.EgressMesh}, loopback: testLoopback(eps[0].IP)}
	if local {
		for _, ep := range eps {
			desc.local = append(desc.local, adapterCandidate{Candidate: rendezvous.Candidate{IP: ep.IP}})
		}
	}
	remote, err := desc.validateSDP(sdp, local)
	if local || err != nil {
		return err
	}
	for i, ep := range eps {
		set, err := ep.mediaSet()
		if err != nil {
			return err
		}
		set.remote, set.fingerprint = remote, desc.fingerprint
		eps[i].candidates = set
	}
	return nil
}

func verifyAssistPath(pc *webrtc.PeerConnection, eps []endpoint) error {
	dtls := pc.SCTP().Transport()
	pair, err := dtls.ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		return ErrEgressUnverified
	}
	for _, ep := range eps {
		if ep.IP.String() != pair.Local.Address || ep.candidates == nil || !ep.candidates.current() {
			continue
		}
		remote, _ := netip.ParseAddr(pair.Remote.Address)
		path, err := observe(pc, ep, remote)
		if err != nil {
			return err
		}
		if path.video().pinPair(dtls, func(error) { pc.Close() }, nil) {
			return nil
		}
	}
	return ErrEgressUnverified
}
