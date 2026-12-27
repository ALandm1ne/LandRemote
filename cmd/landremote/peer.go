package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
)

const payloadSize = 4096
const label = "landremote-p0-v1"

type observation struct {
	Path           *rendezvous.PathPayload `json:"path,omitempty"`
	selected       videoPath
	Interface      string
	Local, Remote  netip.AddrPort
	Protocol       string
	PrefixLen      int
	Sent, Received int
	Verified       bool
}
type result struct{ Host, Controller observation }

func (r result) redacted() string {
	scope := "on-link/overlapping prefixes"
	if outsidePrefix(r.Host) && outsidePrefix(r.Controller) {
		scope = "cross-subnet"
	}
	route := "host/host"
	for _, o := range []observation{r.Host, r.Controller} {
		if o.Path != nil && (o.Path.Transport == "STUN" || o.Path.Transport == "TURN") {
			route = o.Path.Transport
		}
	}
	return fmt.Sprintf("PASS %s %s | %s | host tx/rx=%d/%d B | controller tx/rx=%d/%d B | both SHA-256 checks passed", strings.ToUpper(r.Host.Protocol), route, scope, r.Host.Sent, r.Host.Received, r.Controller.Sent, r.Controller.Received)
}
func outsidePrefix(o observation) bool {
	return !netip.PrefixFrom(o.Local.Addr(), o.PrefixLen).Contains(o.Remote.Addr())
}
func matches(a, b observation) bool {
	return a.Local == b.Remote && a.Remote == b.Local && matchesReceipt(a, b)
}

func matchesReceipt(a, b observation) bool {
	return b.PrefixLen >= 0 && b.PrefixLen <= a.Local.Addr().BitLen() && a.Protocol == udpProtocol(a.Local.Addr()) && b.Protocol == a.Protocol && a.Verified && b.Verified && a.Sent == payloadSize && a.Received == payloadSize && b.Sent == a.Received && b.Received == a.Sent && b.Interface != ""
}
func udpProtocol(ip netip.Addr) string {
	if ip.Is6() {
		return "udp6"
	}
	return "udp4"
}
func observe(p *webrtc.PeerConnection, ep endpoint, peer netip.Addr) (observation, error) {
	return observeTransport(p.SCTP().Transport(), ep, peer)
}

// Legacy wire negotiation hands its SDP directly to Pion. Keep access to
// that exact SDP for the lifetime of the transport. Paired sessions instead
// take the digest from the signed envelope via endpoint.verifiedPeer.
var lanDescriptions sync.Map // *webrtc.DTLSTransport -> *webrtc.PeerConnection

func observeTransport(t *webrtc.DTLSTransport, ep endpoint, peer netip.Addr) (observation, error) {
	if t == nil || t.ICETransport() == nil {
		return observation{}, errors.New("direct: media transport unavailable")
	}
	pair, e := t.ICETransport().GetSelectedCandidatePair()
	if e != nil || pair == nil {
		return observation{}, errors.New("direct: selected ICE pair unavailable")
	}
	if pair.Local == nil || pair.Remote == nil || pair.Local.Protocol != webrtc.ICEProtocolUDP || pair.Remote.Protocol != webrtc.ICEProtocolUDP || pair.Local.Port == 0 || pair.Remote.Port == 0 {
		return observation{}, errors.New("direct: invalid selected UDP pair")
	}
	cert := t.GetRemoteCertificate()
	if len(cert) == 0 {
		return observation{}, errors.New("direct: missing DTLS certificate")
	}
	local, _ := netip.ParseAddr(pair.Local.Address)
	remote, _ := netip.ParseAddr(pair.Remote.Address)
	path := videoPath{Local: netip.AddrPortFrom(local, pair.Local.Port), Remote: netip.AddrPortFrom(remote, pair.Remote.Port),
		LocalType: pair.Local.Typ.String(), RemoteType: pair.Remote.Typ.String(), certificate: sha256.Sum256(cert)}
	if ep.candidates == nil {
		value, ok := lanDescriptions.Load(t)
		if !ok {
			return observation{}, errors.New("direct: missing LAN negotiation")
		}
		desc := value.(*webrtc.PeerConnection).RemoteDescription()
		if desc == nil {
			return observation{}, errors.New("direct: missing LAN SDP")
		}
		if _, err := ep.verifiedPeer(desc.SDP, ep.IP.IsLoopback()); err != nil {
			return observation{}, err
		}
	}
	set := ep.candidates
	base := local
	if path.LocalType != "host" {
		base, _ = netip.ParseAddr(pair.Local.RelatedAddress)
	} else if path.Local == set.external {
		base = set.mapped
	}
	binding, ok := set.binding(base)
	if !ok || !set.permits(path.LocalType) || !set.permits(path.RemoteType) ||
		set.relayOnly && path.LocalType != "relay" || set.legacyLAN && peer != remote ||
		!validICEIP(local, set.loopback) || !set.peerIP(remote) || local.BitLen() != remote.BitLen() ||
		!set.signedOrReflexive(path.Remote, path.RemoteType) ||
		hex.EncodeToString(path.certificate[:]) != set.fingerprint {
		ep.authGate().Revoke("invalid_media_identity")
		return observation{}, &rendezvous.TransportError{Class: rendezvous.FailureSecurity, Stage: rendezvous.CommitReady,
			Err: errors.New("direct: selected pair or certificate outside signed policy")}
	}
	ep.Interface, ep.PrefixLen = binding.Interface, binding.prefix
	mesh := binding.Candidate.Mesh()
	path.wan = set.permits("srflx") || mesh
	path.Transport = classifyPath(path, mesh)
	o := observation{Interface: ep.Interface, PrefixLen: ep.PrefixLen, Local: path.Local, Remote: path.Remote, Protocol: udpProtocol(local), selected: path}
	if path.wan {
		pp := makePathPayload(path)
		o.Path = &pp
	}
	return o, nil
}

func (o observation) video() videoPath { return o.selected }

type event struct {
	dc     *webrtc.DataChannel
	data   []byte
	opened bool
}

// The expected peer record can arrive before the last SCTP receipt. Deliver it
// in order, followed by any premature EOF or extra record. Only the session
// owner knows when both receipts have been verified.
func watchP0Close(ctx context.Context, s Signaling, kind string) <-chan error {
	finish := make(chan error, 2) // one peer record and at most one subsequent error
	go func() {
		m, err := expect(ctx, s, kind)
		if err == nil && (m.Path != nil || m.Endpoints != nil || m.SDP != "") {
			err = fmt.Errorf("signaling: unexpected payload on %s", kind)
		}
		finish <- err
		if err != nil {
			return
		}
		if _, err := s.Receive(ctx); err != nil {
			finish <- fmt.Errorf("signaling after %s: %w", kind, err)
		} else {
			finish <- fmt.Errorf("signaling: unexpected record after %s", kind)
		}
	}()
	return finish
}

func runPeer(parent context.Context, s Signaling, controller bool, ep endpoint, peer netip.Addr) (result, error) {
	pc, closePeer, e := lanPeer(ep)
	if e != nil {
		return result{}, e
	}
	defer closePeer()
	ctx, cancel := context.WithCancel(parent)
	defer cancel() // Unblock signaling and data callbacks before closing the peer.
	var pathVerified atomic.Bool
	linkEnd := make(chan error, 1)
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if !pathVerified.Load() {
			return
		}
		if err := connectionFailure(st, pc.ICEConnectionState(), true); err != nil {
			select {
			case linkEnd <- err:
			default:
			}
		}
	})
	events := make(chan event, 8)
	post := func(m event) {
		select {
		case events <- m:
		case <-ctx.Done():
		}
	}
	attach := func(d *webrtc.DataChannel) {
		open := make(chan struct{})
		d.OnOpen(func() { post(event{dc: d, opened: true}); close(open) })
		d.OnMessage(func(m webrtc.DataChannelMessage) {
			select {
			case <-open:
				post(event{dc: d, data: m.Data})
			case <-ctx.Done():
			}
		})
	}
	if controller {
		dc, e := pc.CreateDataChannel(label, nil)
		if e != nil {
			return result{}, e
		}
		attach(dc)
	} else {
		pc.OnDataChannel(attach)
	}
	if e = negotiate(ctx, s, pc, controller, ep.IP, peer); e != nil {
		return result{}, fmt.Errorf("negotiation: %w", e)
	}
	// Watch signaling while data is in flight. A dead helper must not masquerade
	// as a retryable ICE loss. A valid close may race the last data receipt on a
	// different transport: buffer it, but never acknowledge until data is verified.
	finalKind := "closed"
	if controller {
		finalKind = "close"
	}
	peerFinish := watchP0Close(ctx, s, finalKind)
	var gotHostClose bool
	payload := make([]byte, payloadSize)
	if _, e = rand.Read(payload); e != nil {
		return result{}, e
	}
	hash := sha256.Sum256(payload)
	var own, other observation
	var dc *webrtc.DataChannel
	var checked, reported bool
	for !reported || !other.Verified {
		select {
		case err := <-linkEnd:
			if cause := context.Cause(ctx); cause != nil {
				return result{}, cause
			}
			// A known signaling failure is not a data-only interruption.
			select {
			case finishErr := <-peerFinish:
				if finishErr != nil {
					return result{}, finishErr
				}
				return result{}, errors.New("data path lost during peer close")
			default:
			}
			return result{}, err
		case finishErr := <-peerFinish:
			if ctx.Err() != nil {
				continue // Report the canceled attempt at its current phase below.
			}
			if finishErr != nil {
				return result{}, finishErr
			}
			if !controller {
				return result{}, errors.New("signaling: unexpected closed before host close")
			}
			gotHostClose = true // Keep checking for receipts and signaling loss.
		case <-ctx.Done():
			if dc == nil {
				return result{}, fmt.Errorf("direct connection: %w", context.Cause(ctx))
			}
			return result{}, fmt.Errorf("data verification: %w", context.Cause(ctx))
		case m := <-events:
			if m.dc.Label() != label || (dc != nil && m.dc != dc) {
				return result{}, errors.New("data verification: unexpected channel")
			}
			if m.opened {
				if dc != nil {
					return result{}, errors.New("data verification: duplicate open")
				}
				dc = m.dc
				own, e = observe(pc, ep, peer)
				if e != nil {
					return result{}, e
				}
				pathVerified.Store(true)
				if e = dc.Send(append([]byte{1}, payload...)); e != nil {
					return result{}, e
				}
				own.Sent = len(payload)
			} else {
				if len(m.data) < 1 || dc == nil {
					return result{}, errors.New("data verification: unexpected frame")
				}
				b := m.data[1:]
				switch m.data[0] {
				case 1:
					if len(b) != payloadSize || own.Received != 0 {
						return result{}, errors.New("data verification: invalid probe")
					}
					h := sha256.Sum256(b)
					if e = dc.Send(append([]byte{2}, h[:]...)); e != nil {
						return result{}, e
					}
					own.Received = len(b)
				case 2:
					if checked || subtle.ConstantTimeCompare(hash[:], b) != 1 {
						return result{}, errors.New("data verification: digest mismatch")
					}
					checked = true
				case 3:
					if other.Verified || json.Unmarshal(b, &other) != nil || !other.Verified {
						return result{}, errors.New("data verification: invalid peer receipt")
					}
				default:
					return result{}, errors.New("data verification: unknown frame")
				}
			}
			if !reported && checked && own.Received == payloadSize {
				own.Verified = true
				b, e := json.Marshal(own)
				if e != nil {
					return result{}, e
				}
				if e = dc.Send(append([]byte{3}, b...)); e != nil {
					return result{}, e
				}
				reported = true
			}
		}
	}
	// Neither a close record nor a working transport substitutes for matching
	// application receipts. Only now may the host close or the controller ack.
	if !matches(own, other) {
		return result{}, errors.New("data verification: peer path or counters disagree")
	}
	if controller {
		if !gotHostClose {
			if e := <-peerFinish; e != nil {
				return result{}, e
			}
		}
		if e := s.Send(signal{Kind: "closed"}); e != nil {
			return result{}, e
		}
		return result{other, own}, nil
	}
	if e := s.Send(signal{Kind: "close"}); e != nil {
		return result{}, e
	}
	if e := <-peerFinish; e != nil {
		return result{}, e
	}
	return result{own, other}, nil
}

func lanPeer(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
	set, err := ep.mediaSet()
	if err != nil {
		return nil, nil, err
	}
	ep.candidates = set
	mux, err := set.mux()
	if err != nil {
		return nil, nil, err
	}
	return peerOnMux(ep, mux, opts...)
}

// Either direction can have a different kernel limit. Never fail an otherwise
// usable LAN socket if the OS declines all three sizes.
func configureUDPBuffers(c *net.UDPConn) {
	for _, set := range []func(int) error{c.SetReadBuffer, c.SetWriteBuffer} {
		for _, size := range [...]int{4 << 20, 2 << 20, 1 << 20} {
			if set(size) == nil {
				break
			}
		}
	}
}

// Loopback fixtures can supply a loss simulator. Production sockets must
// always be opened by the fixed candidate set.
func peerOnBoundSocket(ep endpoint, conn net.PacketConn, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
	if !testLoopback(ep.IP) || ep.attemptLease() != nil {
		conn.Close()
		return nil, nil, ErrEgressDenied
	}
	mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn})

	return peerOnMux(ep, mux, opts...)
}
func peerOnMux(ep endpoint, mux ice.UDPMux, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
	var se webrtc.SettingEngine
	// A repaired packet from early in a large AU can arrive thousands of
	// sequence numbers late. Still reject duplicates throughout that window.
	se.SetSRTPReplayProtectionWindow(videoRepairPackets)
	se.SetICEUDPMux(mux)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(ep.IP.IsLoopback())
	s, err := ep.mediaSet()
	if err != nil {
		mux.Close()
		return nil, nil, err
	}
	if err := s.configure(&se); err != nil {
		mux.Close()
		return nil, nil, err
	}
	n, err := newICENet(s)
	if err != nil {
		mux.Close()
		return nil, nil, err
	}
	se.SetNet(n)
	config := webrtc.Configuration{ICEServers: n.servers}
	if s.relayOnly {
		config.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	opts = append(opts, webrtc.WithSettingEngine(se))
	pc, e := webrtc.NewAPI(opts...).NewPeerConnection(config)
	if e != nil {
		mux.Close()
		return nil, nil, e
	}
	if s.legacyLAN {
		dtls := pc.SCTP().Transport()
		lanDescriptions.Store(dtls, pc)
		return pc, func() { lanDescriptions.Delete(dtls); pc.Close(); mux.Close() }, nil
	}
	return pc, func() { pc.Close(); mux.Close() }, nil
}
