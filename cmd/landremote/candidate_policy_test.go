package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestEgressICEFixedLease(t *testing.T) {
	snapshot, policy := egressFixture()
	b := fixtureBinding(t, snapshot, policy)
	a := &AttemptLease{ctx: t.Context(), NetworkGen: b.NetworkGen, ApprovedEgress: b, AuthGate: &EpochAuthGate{}}
	ep, err := endpointForAttempt(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if ep.IP != b.Source || ep.Index != int(b.IfIndex) || len(ep.candidates.local) != 1 || ep.authGate() != a.AuthGate {
		t.Fatal("media source differs from attempt")
	}
	set := ep.candidates
	if set.peerIP(b.Source) || set.peerIP(b.Source.Next()) || !set.peerIP(b.Source.Next().Next()) {
		t.Fatal("local address or approved peer mismatch")
	}
	if _, err := newICENet(set); err != nil {
		t.Fatal(err)
	}
	extra := *set
	extra.local = append(extra.local, set.local[0])
	if _, err := newICENet(&extra); err == nil {
		t.Fatal("second interface exposed to ICE")
	}
	a.AuthGate.Revoke("network_change")
	if set.current() {
		t.Fatal("revoked attempt still usable")
	}
	if _, err := endpointForAttempt(t.Context(), a); !errors.Is(err, ErrEgressUnverified) {
		t.Fatalf("revoked binding: %v", err)
	}
}

func TestEgressICEInfrastructureDoesNotAuthorizePeers(t *testing.T) {
	snapshot, policy := egressFixture()
	b := fixtureBinding(t, snapshot, policy)
	a := &AttemptLease{ctx: t.Context(), NetworkGen: b.NetworkGen, ApprovedEgress: b, AuthGate: &EpochAuthGate{}}
	ep, err := endpointForAttempt(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	infra := netip.MustParseAddrPort("203.0.113.7:3478")
	n := &iceNet{set: ep.candidates, deadline: time.Now().Add(time.Minute), prepare: func() error { return nil },
		targets: map[iceTarget]netip.AddrPort{
			{"udp", "relay.invalid:3478"}: infra,
			{"tcp", "relay.invalid:3478"}: infra,
		}}
	if got, err := n.ResolveUDPAddr("udp4", "relay.invalid:3478"); err != nil || got.AddrPort() != infra {
		t.Fatalf("pinned UDP endpoint %v", err)
	}
	if got, err := n.ResolveTCPAddr("tcp4", "relay.invalid:3478"); err != nil || got.AddrPort() != infra {
		t.Fatalf("pinned TCP endpoint %v", err)
	}
	for _, target := range []string{"other.invalid:3478", "relay.invalid:3479", "localhost:3478", "198.18.0.1:3478"} {
		if _, err := n.ResolveUDPAddr("udp4", target); !errors.Is(err, ErrEgressDenied) {
			t.Errorf("UDP resolved %s", target)
		}
		if _, err := n.ResolveTCPAddr("tcp4", target); !errors.Is(err, ErrEgressDenied) {
			t.Errorf("TCP resolved %s", target)
		}
	}
	if _, err := n.ResolveIPAddr("ip", "other.invalid"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("default resolver inherited")
	}
	if _, err := n.CreateDialer(&net.Dialer{}).Dial("udp", "other.invalid:3478"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("default dialer inherited")
	}
	if _, err := n.ListenPacket("udp", "other.invalid:0"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("listener used DNS")
	}
	if _, err := n.ResolveUDPAddr("udp6", "relay.invalid:3478"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("wrong family accepted")
	}
	if ep.candidates.peerIP(infra.Addr()) {
		t.Fatal("STUN/TURN address authorized as a peer")
	}
	turn := &iceUDP{set: n.set, infra: map[netip.AddrPort]bool{infra: true}}
	if err := turn.authorize(net.UDPAddrFromAddrPort(infra)); err != nil {
		t.Fatal(err)
	}
	wrong := net.UDPAddrFromAddrPort(netip.AddrPortFrom(infra.Addr(), infra.Port()+1))
	// There is intentionally no backing socket. Denial must happen before Write.
	if _, err := turn.WriteTo(nil, wrong); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("unauthorized TURN WriteTo")
	}
	if _, err := turn.WriteToUDP(nil, wrong); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("unauthorized TURN WriteToUDP")
	}
	if _, _, err := turn.WriteMsgUDP(nil, nil, wrong); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("unauthorized ancillary data")
	}
	a.AuthGate.Revoke("network_change")
	if err := turn.authorize(net.UDPAddrFromAddrPort(infra)); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale TURN permission")
	}
	if _, err := n.ResolveTCPAddr("tcp", "relay.invalid:3478"); !errors.Is(err, ErrEgressUnverified) {
		t.Fatal("stale DNS permission")
	}
}

func TestEgressICERelayOnly(t *testing.T) {
	s := candidateSet{relayOnly: true}
	for _, servers := range [][]rendezvous.ICEServerSpec{
		nil,
		{{URLs: []string{"stun:fixture.invalid"}}},
		{{URLs: []string{"turn:fixture.invalid"}}},
	} {
		s.servers = servers
		if _, err := s.iceServers(); !errors.Is(err, errNoTURN) {
			t.Fatalf("relay_only without TURN: %v", err)
		}
	}
	s.servers = []rendezvous.ICEServerSpec{{URLs: []string{"turns:fixture.invalid"}, Username: "fixture", CredentialRequired: true}}
	if _, err := s.iceServers(); rendezvous.ClassifyTransportError(err) != rendezvous.FailureCredential {
		t.Fatalf("bad credential classification: %v", err)
	}
	fp := "a=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "CC\r\n"
	if _, err := s.validateSDP(fp+"a=candidate:1 1 udp 100 192.0.2.2 4000 typ host\r\n", true); err == nil {
		t.Fatal("host candidate bypassed relay_only")
	}
}

func TestWANProofLANRequiresExactDigest(t *testing.T) {
	ep := loopEndpoint(t)
	candidate := "a=candidate:1 1 udp 100 " + ep.IP.String() + " 4000 typ host\r\n"
	fp := "a=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "CC\r\n"
	for _, bad := range []string{strings.Replace(fp, "AB", "GG", 1), strings.Replace(fp, "AB:", "", 1), fp + strings.Replace(fp, "CC", "BB", 1)} {
		if _, err := ep.verifiedPeer(bad+candidate, true); err == nil {
			t.Fatal("bad signed LAN digest accepted")
		}
	}
	if _, err := ep.verifiedPeer(fp+candidate, true); err != nil {
		t.Fatal(err)
	}
	if ep.candidates.fingerprint != strings.Repeat("ab", 31)+"cc" {
		t.Fatal("LAN digest not retained")
	}
	if ep.candidates.signedOrReflexive(netip.AddrPortFrom(ep.IP, 4001), "host") {
		t.Fatal("unsigned LAN host port accepted")
	}
}

func TestCandidateFakeIPCannotOpenMedia(t *testing.T) {
	profile := rendezvous.SignalProfile{Mode: rendezvous.ModeVirtualMesh, AllowedInterfaces: []string{"*"}, AllowProxyTUN: true}
	rows := []adapterCandidate{{rendezvous.Candidate{Interface: "proxy", IP: netip.MustParseAddr("198.18.0.1")}, 1, 24}}
	if _, err := approvedEndpoint(profile, rows, netip.Addr{}); err == nil {
		t.Fatal("proxy opt-in authorized a Fake-IP")
	}
}

func TestEgressICERefusesUnverifiedInfrastructure(t *testing.T) {
	snapshot, policy := egressFixture()
	b := fixtureBinding(t, snapshot, policy)
	a := &AttemptLease{ctx: t.Context(), NetworkGen: b.NetworkGen, ApprovedEgress: b, AuthGate: &EpochAuthGate{}}
	a.Plan.ICEServers = []rendezvous.ICEServerSpec{{URLs: []string{"stun:198.18.0.1"}}}
	ep, err := endpointForAttempt(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	n, err := newICENet(ep.candidates)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.ResolveUDPAddr("udp4", "198.18.0.1:3478"); !errors.Is(err, ErrEgressDenied) || !a.AuthGate.Revoked() {
		t.Fatalf("Fake-IP ICE server was not a hard stop: %v", err)
	}
}

func TestWANProofLANCertificateAndMeshPin(t *testing.T) {
	ep := loopEndpoint(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	host, closeHost, err := lanPeer(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHost()
	viewer, closeViewer, err := lanPeer(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer closeViewer()
	dc, err := viewer.CreateDataChannel(label, nil)
	if err != nil {
		t.Fatal(err)
	}
	open := make(chan struct{})
	dc.OnOpen(func() { close(open) })
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() { done <- negotiate(ctx, newWire(ctx, a, a), host, false, ep.IP, ep.IP) }()
	if err = negotiate(ctx, newWire(ctx, b, b), viewer, true, ep.IP, ep.IP); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-open:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err = ep.verifiedPeer(viewer.RemoteDescription().SDP, true); err != nil {
		t.Fatal(err)
	}
	got, err := observe(viewer, ep, ep.IP)
	if err != nil {
		t.Fatal(err)
	}
	ep.candidates.fingerprint = strings.Repeat("0", 64)
	if _, err = observe(viewer, ep, ep.IP); rendezvous.ClassifyTransportError(err) != rendezvous.FailureSecurity {
		t.Fatalf("selected LAN certificate did not match the signed digest: %v", err)
	}
	// A host/host Mesh pair has no STUN or TURN dependency. A different
	// nomination must revoke it even when the old WAN flag is false.
	path := got.selected
	path.Transport, path.wan = "Mesh", false
	path.Remote = netip.AddrPortFrom(ep.IP, 0)
	gate := &EpochAuthGate{}
	if path.pinPair(viewer.SCTP().Transport(), nil, gate) || !gate.Revoked() {
		t.Fatal("Mesh path escaped pair pinning")
	}
}
