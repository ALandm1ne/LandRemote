package main

import (
	"encoding/json"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
)

func classifyPath(p videoPath, mesh bool) string {
	switch {
	case p.LocalType == "relay" || p.RemoteType == "relay":
		return "TURN"
	case p.LocalType == "srflx" || p.RemoteType == "srflx" || p.LocalType == "prflx" || p.RemoteType == "prflx":
		return "STUN"
	case mesh:
		return "Mesh"
	case p.Local.Addr().Is6():
		return "IPv6"
	default:
		return "LAN"
	}
}

func makePathPayload(p videoPath) rendezvous.PathPayload {
	pp := rendezvous.PathPayload{Local: p.Local.String(), Remote: p.Remote.String()}
	if p.wan || p.Transport == "STUN" || p.Transport == "TURN" {
		pp.Version, pp.LocalType, pp.RemoteType, pp.Transport = 2, p.LocalType, p.RemoteType, p.Transport
	}
	return pp
}

// A mapped source can appear as a new peer-reflexive candidate on the
// receiving ICE agent. Only that direction may differ. In particular a
// relay address and an advertised public srflx pair must match exactly.
func matchesICEEnd(src, seen netip.AddrPort, srcType, seenType string) bool {
	if src == seen {
		return srcType == seenType
	}
	if seenType != "prflx" || seen.Addr().IsPrivate() || seen.Addr().IsLoopback() {
		return false
	}
	return srcType == "host" && src.Addr().IsPrivate() || srcType == "srflx" && src.Addr() == seen.Addr()
}

// Call only after verifying the envelope signature, peer, session, epoch
// and nonce (or the DTLS-authenticated P0 receipt).
func verifyPathPayload(ep endpoint, own videoPath, pp rendezvous.PathPayload) bool {
	set := ep.candidates
	other := videoPath{LocalType: pp.LocalType, RemoteType: pp.RemoteType, Transport: pp.Transport}
	other.Local, _ = netip.ParseAddrPort(pp.Local)
	other.Remote, _ = netip.ParseAddrPort(pp.Remote)
	for _, addr := range []netip.AddrPort{own.Local, own.Remote, other.Local, other.Remote} {
		if addr.Port() == 0 || !validICEIP(addr.Addr(), ep.IP.IsLoopback()) || addr.Addr().BitLen() != own.Local.Addr().BitLen() {
			return false
		}
	}
	if !set.permits(own.LocalType) || !set.permits(own.RemoteType) {
		return false
	}
	if pp.Version == 0 {
		return pp.LocalType == "" && pp.RemoteType == "" && pp.Transport == "" && own.LocalType == "host" && own.RemoteType == "host" && own.Local == other.Remote && own.Remote == other.Local
	}
	if pp.Version != 2 || !set.permits(other.LocalType) || !set.permits(other.RemoteType) ||
		other.Transport != classifyPath(other, other.Transport == "Mesh") {
		return false
	}
	if set != nil && set.remote != nil && !set.signedOrReflexive(other.Local, other.LocalType) {
		return false
	}
	return matchesICEEnd(own.Local, other.Remote, own.LocalType, other.RemoteType) &&
		matchesICEEnd(other.Local, own.Remote, other.LocalType, own.RemoteType)
}

func (p videoPath) verified(peer rendezvous.PathPayload) videoPath {
	// A peer-reflexive mapping can be visible only at the far end.
	if peer.Transport == "STUN" && p.Transport != "TURN" {
		p.Transport = "STUN"
	}
	return p
}

func matchesPaired(ep endpoint, a, b observation) bool {
	if b.Path == nil {
		return a.selected.LocalType == "host" && a.selected.RemoteType == "host" && matches(a, b)
	}
	return matchesReceipt(a, b) && b.Path.Local == b.Local.String() && b.Path.Remote == b.Remote.String() && verifyPathPayload(ep, a.selected, *b.Path)
}

func sendP0Proof(client signalTransport, id *rendezvous.Identity, peer, sid string, epoch uint64, now func() time.Time) func(rendezvous.PathPayload) error {
	return func(pp rendezvous.PathPayload) error {
		env, err := rendezvous.SignEnvelope(id, peer, rendezvous.KindInputPath, sid, epoch, 0, pp, now())
		if err != nil {
			return err
		}
		return client.SendRelay(peer, env)
	}
}

// The session loop has already checked signature, peer, session, epoch and nonce.
func (l *p0Link) acceptProof(env rendezvous.Envelope) {
	var pp rendezvous.PathPayload
	if l.proof != nil && json.Unmarshal(env.Payload, &pp) == nil {
		select {
		case l.proof <- pp:
		default:
		}
	}
}

// Keep the epoch's proof bound to the selected pair. A different nomination
// requires a new signed exchange before control or sharing can resume.
func (p videoPath) pinPair(dtls *webrtc.DTLSTransport, fail func(error), gate *EpochAuthGate) bool {
	if dtls == nil || dtls.ICETransport() == nil || gate != nil && gate.Revoked() {
		gate.Revoke("pair_missing")
		return false
	}
	matches := func(pair *webrtc.ICECandidatePair) bool {
		return pair != nil && pair.Local != nil && pair.Remote != nil &&
			pair.Local.Protocol == webrtc.ICEProtocolUDP && pair.Remote.Protocol == webrtc.ICEProtocolUDP &&
			pair.Local.Address == p.Local.Addr().String() && pair.Local.Port == p.Local.Port() && pair.Local.Typ.String() == p.LocalType &&
			pair.Remote.Address == p.Remote.Addr().String() && pair.Remote.Port == p.Remote.Port() && pair.Remote.Typ.String() == p.RemoteType
	}
	transport := dtls.ICETransport()
	var rejected atomic.Bool
	transport.OnSelectedCandidatePairChange(func(pair *webrtc.ICECandidatePair) {
		if !matches(pair) && rejected.CompareAndSwap(false, true) {
			// This callback runs inside Pion. Withdraw access synchronously;
			// data-channel or PC teardown may block and belongs off this stack.
			gate.Revoke("pair_changed")
			if fail != nil {
				go fail(errLinkLost)
			}
		}
	})
	pair, err := transport.GetSelectedCandidatePair()
	if err != nil || !matches(pair) || rejected.Load() {
		gate.Revoke("pair_changed")
		return false
	}
	return gate == nil || !gate.Revoked()
}
