package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

// Each connection samples the current interfaces against its selected profile.
// A saved LAN hint is never authority to bind or send ICE checks.
type networkPolicy struct{ profile rendezvous.SignalProfile }

func (n networkPolicy) Resolve(ctx context.Context, id string) (clientcore.NetworkPolicySnapshot, error) {
	var snapshot clientcore.NetworkPolicySnapshot
	p := n.profile
	if id != p.ID || len(p.ICEServers) != 0 {
		return snapshot, clientcore.ErrNegotiation
	}
	mode := clientcore.LegacyLAN
	if id != "" {
		mode = clientcore.Configured
	}
	// The OS-neutral interface API cannot attest that a NIC is physical.
	// Use an explicit LAN allowlist instead of marking unknown adapters trusted.
	if len(p.AllowedInterfaces)+len(p.AllowedCIDRs) == 0 {
		p.AllowedInterfaces = []string{"en[0-9]*", "eth[0-9]*", "enp[0-9]*", "ens[0-9]*", "wl[ao]*", "wi-fi", "ethernet"}
	}
	filter, err := rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{
		AllowedInterfaces: p.AllowedInterfaces, AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN,
	})
	if err != nil {
		return snapshot, err
	}
	// Only an explicitly local-only profile may bind the loopback interface.
	loopback := id != "" && !p.AllowProxyTUN && len(p.AllowedInterfaces) == 0 &&
		slices.Equal(p.AllowedCIDRs, []string{"127.0.0.0/8"})
	// Use the same interface discovery as Pion, including its Android
	// adapter. Re-enumerate on every connection, never cache mobile IPs.
	nw, err := stdnet.NewNet()
	if err != nil {
		return snapshot, err
	}
	interfaces, err := nw.Interfaces()
	if err != nil {
		return snapshot, err
	}
	for _, nic := range interfaces {
		if err := ctx.Err(); err != nil {
			return snapshot, err
		}
		if nic.Flags&net.FlagUp == 0 || (nic.Flags&net.FlagLoopback != 0) != loopback {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			ip := prefix.Addr()
			if err != nil || ip.Is4In6() {
				continue
			}
			if loopback {
				if !ip.Is4() || !ip.IsLoopback() {
					continue
				}
			} else if !ip.IsPrivate() || !filter.Evaluate(rendezvous.Candidate{Interface: nic.Name, IP: ip}).Allow {
				continue
			}
			allow := func(ap netip.AddrPort) bool {
				a := ap.Addr()
				if ap.Port() == 0 || a.BitLen() != ip.BitLen() {
					return false
				}
				if loopback {
					return a == ip
				}
				return a.IsPrivate() && filter.AllowsPeerAddress(a)
			}
			snapshot = clientcore.NetworkPolicySnapshot{Mode: mode, ProfileID: id, Interface: nic.Name, LocalEndpoint: ip, CandidateFilter: allow}
			if ip.Is4() {
				return snapshot, nil
			}
		}
	}
	if !snapshot.LocalEndpoint.IsValid() {
		return snapshot, clientcore.ErrNegotiation
	}
	return snapshot, nil
}

type peerFactory struct{}

type videoPeer struct {
	pc        *webrtc.PeerConnection
	dtls      *webrtc.DTLSTransport
	policy    clientcore.NetworkPolicySnapshot
	level     int
	local     map[netip.AddrPort]bool
	connected chan struct{}
	stopped   chan struct{}
	stop      func()
	track     atomic.Pointer[webrtc.TrackRemote]
	units     chan media.AccessUnit
}

func (peerFactory) Open(ctx context.Context, c clientcore.ApprovedConnectionContext) (clientcore.Peer, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, policy, local := c.SelectedFormat, c.Policy, c.LocalEndpoint
	if rendezvous.ValidateVideoFormat(f) != nil || f.Codec != rendezvous.VideoCodecH264 || f.Chroma != rendezvous.Chroma420 ||
		f.Level < 10 || f.MaxAU == 0 || policy.Interface == "" || local != policy.LocalEndpoint ||
		policy.CandidateFilter == nil || !policy.CandidateFilter(netip.AddrPortFrom(local, 1)) {
		return nil, nil, clientcore.ErrNegotiation
	}
	var settings webrtc.SettingEngine
	network := webrtc.NetworkTypeUDP4
	if local.Is6() {
		network = webrtc.NetworkTypeUDP6
	}
	settings.SetNetworkTypes([]webrtc.NetworkType{network})
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetIncludeLoopbackCandidate(local.IsLoopback())
	settings.SetInterfaceFilter(func(name string) bool { return name == policy.Interface })
	settings.SetIPFilter(func(ip net.IP) bool {
		a, ok := netip.AddrFromSlice(ip)
		return ok && a.Unmap() == local
	})
	settings.SetRemoteIPFilter(func(ip net.IP) bool {
		a, ok := netip.AddrFromSlice(ip)
		return ok && allowedRemote(policy, netip.AddrPortFrom(a.Unmap(), 1))
	})
	engine := &webrtc.MediaEngine{}
	h264 := webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine:  fmt.Sprintf("packetization-mode=1;profile-level-id=6400%02x;level-asymmetry-allowed=1", f.Level),
		RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}},
	}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: h264, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, nil, err
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(engine))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, nil, err
	}
	tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		_ = pc.GracefulClose()
		return nil, nil, err
	}
	p := &videoPeer{
		pc: pc, dtls: tr.Receiver().Transport(), policy: policy, level: f.Level,
		connected: make(chan struct{}), stopped: make(chan struct{}), units: make(chan media.AccessUnit),
	}
	p.stop = sync.OnceFunc(func() { close(p.stopped) })
	connected := sync.OnceFunc(func() { close(p.connected) })
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			connected()
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			p.stop()
		}
	})
	ready := make(chan struct{})
	pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		if r != tr.Receiver() || t.Kind() != webrtc.RTPCodecTypeVideo || t.PayloadType() != 96 ||
			!strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeH264) || !p.track.CompareAndSwap(nil, t) {
			p.stop()
			return
		}
		close(ready)
	})
	// Open's context expires when negotiation succeeds. Release owns the
	// longer-lived reader and closes Pion outside callbacks to unblock ReadRTP.
	var workers sync.WaitGroup
	workers.Go(func() {
		<-p.stopped
		_ = pc.GracefulClose()
	})
	workers.Go(func() {
		defer close(p.units)
		defer p.stop()
		select {
		case <-ready:
			p.readRTP(p.track.Load(), int(f.MaxAU))
		case <-p.stopped:
		}
	})
	return p, func() { p.stop(); workers.Wait() }, nil
}

func allowedRemote(p clientcore.NetworkPolicySnapshot, addr netip.AddrPort) bool {
	return (p.LocalEndpoint.IsLoopback() || addr.Addr() != p.LocalEndpoint) && p.CandidateFilter(addr)
}

func (p *videoPeer) Offer(ctx context.Context) (string, error) {
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(p.pc)
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-p.stopped:
		return "", clientcore.ErrClosed
	case <-gathered:
	}
	desc := p.pc.LocalDescription()
	if desc == nil {
		return "", clientcore.ErrNegotiation
	}
	p.local, _, err = p.checkSDP(*desc, "recvonly")
	if err != nil {
		return "", err
	}
	return desc.SDP, nil
}

func validH264Parameters(value string, level int) bool {
	params, ok := strings.CutPrefix(value, "96 ")
	if !ok {
		return false
	}
	want := map[string]string{
		"packetization-mode": "1", "profile-level-id": fmt.Sprintf("6400%02x", level), "level-asymmetry-allowed": "1",
	}
	for param := range strings.SplitSeq(params, ";") {
		key, v, ok := strings.Cut(strings.ToLower(strings.TrimSpace(param)), "=")
		if !ok || v == "" || want[key] != v {
			return false
		}
		delete(want, key)
	}
	return len(want) == 0
}

// Check the same SDP representation Pion consumes before allowing it to
// start ICE. Retain both signed endpoint sets for the selected pair check.
func (p *videoPeer) checkSDP(desc webrtc.SessionDescription, direction string) (map[netip.AddrPort]bool, string, error) {
	bad := clientcore.ErrNegotiation
	sdp, err := desc.Unmarshal()
	if err != nil || len(sdp.MediaDescriptions) != 1 || clientcore.ValidateVideoOnlySDP(desc.SDP) != nil {
		return nil, "", bad
	}
	m := sdp.MediaDescriptions[0]
	if m.MediaName.Media != "video" || strings.Join(m.MediaName.Protos, "/") != "UDP/TLS/RTP/SAVPF" ||
		!slices.Equal(m.MediaName.Formats, []string{"96"}) {
		return nil, "", bad
	}
	var directed, mapped, fmtp, pli, mux bool
	var fingerprint, ssrc string
	candidates := make(map[netip.AddrPort]bool)
	for i, a := range slices.Concat(sdp.Attributes, m.Attributes) {
		session := i < len(sdp.Attributes)
		switch a.Key {
		case "recvonly", "sendonly", "sendrecv", "inactive":
			if session || directed || a.Key != direction {
				return nil, "", bad
			}
			directed = true
		case "rtpmap":
			if session || mapped || !strings.EqualFold(a.Value, "96 H264/90000") {
				return nil, "", bad
			}
			mapped = true
		case "fmtp":
			if session || fmtp || !validH264Parameters(a.Value, p.level) {
				return nil, "", bad
			}
			fmtp = true
		case "rtcp-fb":
			pli = pli || !session && a.Value == "96 nack pli"
		case "rtcp-mux":
			mux = !session
		case "simulcast", "rid", "ssrc-group":
			return nil, "", bad
		case "ssrc":
			id, _, ok := strings.Cut(a.Value, " ")
			if _, err := strconv.ParseUint(id, 10, 32); err != nil || !ok || session || direction != "sendonly" || ssrc != "" && ssrc != id {
				return nil, "", bad
			}
			ssrc = id
		case "fingerprint":
			value, ok := strings.CutPrefix(strings.ToLower(a.Value), "sha-256 ")
			if !ok || fingerprint != "" || len(value) != sha256.Size*3-1 {
				return nil, "", bad
			}
			fingerprint = strings.ReplaceAll(value, ":", "")
			if _, err := hex.DecodeString(fingerprint); err != nil || len(fingerprint) != sha256.Size*2 {
				return nil, "", bad
			}
		case "candidate":
			c, err := ice.UnmarshalCandidate(a.Value)
			if err != nil || session || c.Type() != ice.CandidateTypeHost || c.Port() <= 0 || c.Port() > 65535 ||
				(c.NetworkType() != ice.NetworkTypeUDP4 && c.NetworkType() != ice.NetworkTypeUDP6) {
				return nil, "", bad
			}
			ip, err := netip.ParseAddr(c.Address())
			ap := netip.AddrPortFrom(ip, uint16(c.Port()))
			if err != nil || ip.Is4() != (c.NetworkType() == ice.NetworkTypeUDP4) ||
				direction == "recvonly" && (ip != p.policy.LocalEndpoint || !p.policy.CandidateFilter(ap)) ||
				direction == "sendonly" && !allowedRemote(p.policy, ap) {
				return nil, "", bad
			}
			candidates[ap] = true
		}
	}
	if !directed || !mapped || !fmtp || !pli || !mux || fingerprint == "" || len(candidates) == 0 {
		return nil, "", bad
	}
	return candidates, fingerprint, nil
}

func signedCandidate(c *webrtc.ICECandidate, signed map[netip.AddrPort]bool) (netip.AddrPort, bool) {
	if c == nil || c.Typ != webrtc.ICECandidateTypeHost || c.Protocol != webrtc.ICEProtocolUDP {
		return netip.AddrPort{}, false
	}
	ip, err := netip.ParseAddr(c.Address)
	ap := netip.AddrPortFrom(ip, c.Port)
	return ap, err == nil && signed[ap]
}

func (p *videoPeer) ApplyAnswer(ctx context.Context, sdp string) (rendezvous.PathPayload, error) {
	var empty rendezvous.PathPayload
	answer := webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}
	remote, fingerprint, err := p.checkSDP(answer, "sendonly")
	if err != nil {
		return empty, err
	}
	transport := p.dtls.ICETransport()
	var selected atomic.Pointer[rendezvous.PathPayload]
	checkPair := func(pair *webrtc.ICECandidatePair) bool {
		if pair == nil {
			return false
		}
		a, localOK := signedCandidate(pair.Local, p.local)
		b, remoteOK := signedCandidate(pair.Remote, remote)
		if !localOK || !remoteOK {
			return false
		}
		path := rendezvous.PathPayload{Local: a.String(), Remote: b.String()}
		return selected.CompareAndSwap(nil, &path) || path == *selected.Load()
	}
	transport.OnSelectedCandidatePairChange(func(pair *webrtc.ICECandidatePair) {
		if !checkPair(pair) {
			p.stop()
		}
	})
	if err := p.pc.SetRemoteDescription(answer); err != nil {
		return empty, err
	}
	select {
	case <-ctx.Done():
		return empty, ctx.Err()
	case <-p.stopped:
		return empty, clientcore.ErrClosed
	case <-p.connected:
	}
	cert := p.dtls.GetRemoteCertificate()
	hash := sha256.Sum256(cert)
	pair, err := transport.GetSelectedCandidatePair()
	if err != nil || !checkPair(pair) || len(cert) == 0 || hex.EncodeToString(hash[:]) != fingerprint {
		return empty, clientcore.ErrNegotiation
	}
	return *selected.Load(), nil
}

func (p *videoPeer) Units() <-chan media.AccessUnit { return p.units }

// The session coalesces loss, missing keyframe and decoder overload requests.
func (p *videoPeer) RequestPLI(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := p.track.Load()
	if t == nil {
		return clientcore.ErrClosed
	}
	return p.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(t.SSRC())}})
}

func (p *videoPeer) readRTP(t *webrtc.TrackRemote, limit int) {
	assembler := h264Assembler{limit: limit}
	for {
		packet, _, err := t.ReadRTP()
		if err != nil || packet.PayloadType != 96 || packet.SSRC != uint32(t.SSRC()) {
			return
		}
		if au, ok := assembler.push(packet); ok {
			// This unbuffered handoff feeds clientcore's sole bounded queue.
			// Its receiver unwraps the timestamp and strips the private SEI.
			select {
			case p.units <- au:
			case <-p.stopped:
				return
			}
		}
	}
}

// RFC 6184 packetization mode 1. Build directly into one bounded AU so a
// missing FU-A end or RTP marker cannot grow a second fragment buffer.
type h264Assembler struct {
	limit     int
	started   bool
	next      uint16
	timestamp uint32
	discard   bool
	fragment  byte
	data      []byte
}

// A nil Data result with ok=true tells clientcore to flush prediction state.
// Never reinterpret a later slice of a damaged picture as an independent AU.
func (a *h264Assembler) push(p *rtp.Packet) (media.AccessUnit, bool) {
	seq := p.SequenceNumber
	if a.started && int16(seq-a.next) < 0 {
		return media.AccessUnit{}, false
	}
	lost := a.started && seq != a.next
	if a.timestamp != p.Timestamp {
		lost = lost || len(a.data) > 0
		a.timestamp, a.discard = p.Timestamp, false
	}
	a.started, a.next = true, seq+1
	if a.discard {
		return media.AccessUnit{}, false
	}
	if lost || !a.appendPayload(p.Payload) || p.Marker && a.fragment != 0 {
		a.data, a.fragment, a.discard = nil, 0, true
		return media.AccessUnit{}, true
	}
	if !p.Marker {
		return media.AccessUnit{}, false
	}
	au := media.AccessUnit{Data: a.data, RawRTP90k: a.timestamp}
	a.data, a.discard = nil, true
	return au, true
}

func (a *h264Assembler) appendNAL(n []byte) bool {
	if len(n) < 2 || n[0]&0x80 != 0 || n[0]&31 == 0 || n[0]&31 > 23 || len(n)+4 > a.limit-len(a.data) {
		return false
	}
	a.data = media.AppendNAL(a.data, n)
	return true
}

func (a *h264Assembler) appendPayload(payload []byte) bool {
	if len(payload) < 2 || payload[0]&0x80 != 0 {
		return false
	}
	kind := payload[0] & 31
	if a.fragment != 0 && kind != 28 {
		return false
	}
	switch kind {
	case 24: // STAP-A
		for rest := payload[1:]; len(rest) > 0; {
			if len(rest) < 2 {
				return false
			}
			n := int(binary.BigEndian.Uint16(rest))
			rest = rest[2:]
			if n > len(rest) || !a.appendNAL(rest[:n]) {
				return false
			}
			rest = rest[n:]
		}
		return true
	case 28: // FU-A
		start, end := payload[1]&0x80 != 0, payload[1]&0x40 != 0
		header := payload[0]&0x60 | payload[1]&31
		if len(payload) < 3 || payload[1]&32 != 0 || header&31 == 0 || header&31 > 23 ||
			start && end || start != (a.fragment == 0) || !start && header != a.fragment {
			return false
		}
		if start {
			if a.limit-len(a.data) < 5 {
				return false
			}
			a.fragment = header
			a.data = append(a.data, 0, 0, 0, 1, header)
		}
		if len(payload)-2 > a.limit-len(a.data) {
			return false
		}
		a.data = append(a.data, payload[2:]...)
		if end {
			a.fragment = 0
		}
		return true
	default:
		return a.appendNAL(payload)
	}
}

// A profile is resolved once per session. Credentials from the mobile
// store are scoped to the exact WSS endpoint and certificate policy.
type signalRoute struct {
	profile rendezvous.SignalProfile
	server  rendezvous.ClientConfig
	direct  rendezvous.DirectEndpointSpec
}

func (s *mobileStore) route(id, peer string) (signalRoute, error) {
	var r signalRoute
	if err := s.checkFile(profileFile); err != nil && err != os.ErrNotExist {
		return r, err
	}
	cfg, err := rendezvous.NewProfileStore(s.stateDir).Load()
	if err != nil {
		return r, rendezvous.ErrNoSignalProfile
	}
	pub, token, err := s.signalConfig()
	if err != nil {
		return r, err
	}
	r.server.Identity = s.identity
	if len(cfg.Profiles) == 0 {
		if id != "" {
			return r, rendezvous.ErrNoSignalProfile
		}
		scheme, addr, _ := strings.Cut(pub.URL, "://")
		switch scheme {
		case "wss":
			r.server.URL, r.server.CertPin, r.server.Token = pub.URL, pub.CertPin, token
		case rendezvous.TransportTCP, rendezvous.TransportTCPTLS:
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return r, rendezvous.ErrNoSignalProfile
			}
			number, err := strconv.Atoi(port)
			if err != nil {
				return r, rendezvous.ErrNoSignalProfile
			}
			r.direct = rendezvous.DirectEndpointSpec{Host: host, Port: number, Transport: scheme}
			r.server.CertPin = pub.CertPin
		}
		return r, nil
	}

	policy := cfg.PeerPolicies[peer]
	if bound := policy.BoundProfileID; bound != "" {
		if id != "" && id != bound {
			return r, rendezvous.ErrNoSignalProfile
		}
		id = bound
	}
	if id == "" {
		id = cfg.DefaultProfileID
	}
	for _, p := range cfg.Profiles {
		if p.ID == id {
			r.profile = p
			break
		}
	}
	p := r.profile
	// A desktop file reference is never a mobile secret-store handle.
	if p.ID == "" || p.TokenRef != "" || len(p.ICEServers) != 0 {
		return r, rendezvous.ErrNoSignalProfile
	}
	if len(policy.Paths) != 0 {
		path := policy.Paths[0]
		if !(path == rendezvous.PathSignalServer && p.Mode == rendezvous.ModeSignalServer ||
			path == rendezvous.PathVirtualMesh && p.Mode == rendezvous.ModeVirtualMesh ||
			(path == rendezvous.PathDirectLAN || path == rendezvous.PathTunnelEndpoint) && p.Mode == rendezvous.ModeDirectEndpoint) {
			return r, rendezvous.ErrNoSignalProfile
		}
	}
	switch p.Mode {
	case rendezvous.ModeSignalServer:
		r.server.URL, r.server.CertPin = p.URL, p.CertPinSHA256
		if pub.URL == p.URL && pub.CertPin == p.CertPinSHA256 {
			r.server.Token = token
		}
		if p.TokenRequired && r.server.Token == "" {
			return r, errStoreLocked
		}
	case rendezvous.ModeDirectEndpoint, rendezvous.ModeVirtualMesh:
		r.direct = p.Endpoints[0]
		if pub.URL == r.direct.Transport+"://"+r.address() {
			r.server.CertPin = pub.CertPin
		}
	default:
		return r, rendezvous.ErrNoSignalProfile
	}
	return r, nil
}

func (r signalRoute) address() string {
	return net.JoinHostPort(r.direct.Host, strconv.Itoa(r.direct.Port))
}

// An explicit host:port selects the one-time direct pairing slot. A full
// device ID instead verifies the host returned by the configured service.
// A pairing port is never silently reused as a permanent signal address.
func (s *mobileStore) pair(ctx context.Context, profile, code, hint string) (rendezvous.PairResult, error) {
	var result rendezvous.PairResult
	r, err := s.route(profile, hint)
	if err != nil {
		return result, err
	}
	switch {
	case rendezvous.ValidDirectPairAddr(hint) || r.direct.Host != "":
		addr := r.address()
		if rendezvous.ValidDirectPairAddr(hint) {
			addr = hint
		}
		cfg := rendezvous.DirectPairControllerConfig{Identity: s.identity, Code: code, Addr: addr}
		if r.direct.Transport == rendezvous.TransportTCPTLS {
			host, _, _ := net.SplitHostPort(addr)
			cfg.TLSConfig, err = rendezvous.ClientTLSConfig(r.server.CertPin, host)
			if err != nil {
				return result, err
			}
		}
		result, err = rendezvous.RunDirectPairController(ctx, cfg)
	case r.server.URL != "":
		result, err = rendezvous.RunPairController(ctx, r.server, code, "")
	default:
		return result, rendezvous.ErrNoSignalProfile
	}
	if err == nil && deviceID(hint) && result.Peer.DeviceID != hint {
		return rendezvous.PairResult{}, rendezvous.ErrWrongRecipient
	}
	return result, err
}

// Keep the Runtime (and its epochs and downgrade history) for the life
// of the client, but bind a fresh policy and transport for each connect.
// The client reserves activePeer until the session and its BYE have drained.
type livePorts struct {
	current atomic.Pointer[liveConnection]
}

type liveConnection struct {
	policy clientcore.NetworkPolicySnapshot
	server *rendezvous.Client
	direct *directSignal
}

func (p *livePorts) open(ctx context.Context, s *mobileStore, req *clientcore.Request) error {
	if err := s.checkUnlocked(); err != nil {
		return err
	}
	rec, _, err := s.CheckAllowed(req.PeerID)
	if err != nil {
		return err
	}
	route, err := s.route(req.ProfileID, req.PeerID)
	if err != nil {
		return err
	}
	req.ProfileID = route.profile.ID
	policy, err := (networkPolicy{profile: route.profile}).Resolve(ctx, req.ProfileID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return rendezvous.ErrNoSignalProfile
	}
	link := &liveConnection{policy: policy}
	switch {
	case route.server.URL != "":
		// Keep the authenticated socket alive through the terminal signed BYE.
		link.server, err = rendezvous.StartClient(context.Background(), route.server)
	case route.direct.Host != "":
		link.direct, err = newDirectSignal(s, rec, route)
	default:
		return rendezvous.ErrNoSignalProfile
	}
	if err != nil {
		return err
	}
	p.current.Store(link)
	return nil
}

func (p *livePorts) close() {
	link := p.current.Swap(nil)
	if link == nil {
		return
	}
	if link.server != nil {
		link.server.Close()
	} else {
		link.direct.close()
	}
}

func (p *livePorts) Resolve(ctx context.Context, id string) (clientcore.NetworkPolicySnapshot, error) {
	link := p.current.Load()
	if link == nil || id != link.policy.ProfileID {
		return clientcore.NetworkPolicySnapshot{}, clientcore.ErrNegotiation
	}
	return link.policy, ctx.Err()
}

func (p *livePorts) Incoming() <-chan rendezvous.RelayMessage {
	link := p.current.Load()
	if link == nil {
		return nil
	}
	if link.server != nil {
		return link.server.Incoming()
	}
	return link.direct.incoming
}

func (p *livePorts) Events() <-chan rendezvous.ClientEvent {
	if link := p.current.Load(); link != nil && link.server != nil {
		return link.server.Events()
	}
	return nil
}

func (p *livePorts) Watch(id string) {
	if link := p.current.Load(); link != nil && link.server != nil {
		link.server.Watch(id)
	}
}

func (p *livePorts) WaitConnected(ctx context.Context) error {
	link := p.current.Load()
	if link == nil {
		return clientcore.ErrClosed
	}
	if link.server != nil {
		return link.server.WaitConnected(ctx)
	}
	// The direct handshake needs the session ID and epoch from HELLO.
	return ctx.Err()
}

func (p *livePorts) Connected() bool {
	link := p.current.Load()
	return link != nil && (link.server != nil && link.server.Connected() || link.direct != nil && link.direct.online.Load())
}

func (p *livePorts) PeerOnline(id string) bool {
	link := p.current.Load()
	if link == nil {
		return false
	}
	if link.server != nil {
		return link.server.PeerOnline(id)
	}
	return link.direct.peer == id && link.direct.online.Load()
}

func (p *livePorts) SendRelayContext(ctx context.Context, peer string, env rendezvous.Envelope) error {
	link := p.current.Load()
	if link == nil || ctx.Err() != nil {
		return clientcore.ErrClosed
	}
	if link.server != nil {
		return link.server.SendRelay(peer, env)
	}
	return link.direct.send(ctx, peer, env)
}

type directSignal struct {
	peer     string
	endpoint rendezvous.DirectEndpointSpec
	dialer   *rendezvous.DirectDialer
	mu       sync.Mutex
	conn     *rendezvous.DirectConn
	online   atomic.Bool
	incoming chan rendezvous.RelayMessage
	done     chan struct{}
}

func newDirectSignal(s *mobileStore, rec rendezvous.PeerRecord, r signalRoute) (*directSignal, error) {
	dialer, err := rendezvous.NewDirectDialer(rendezvous.DirectConfig{
		Identity: s.identity, ReadTimeout: 24 * time.Hour, IOTimeout: 2 * time.Second,
		AuthorizePeer: func(id string) bool {
			current, _, err := s.CheckAllowed(id)
			return err == nil && rec.DeviceID == id && rec.PubKey == current.PubKey &&
				rec.PairedAt == current.PairedAt && rec.RevokedEpoch == current.RevokedEpoch
		},
	})
	if err != nil {
		return nil, err
	}
	if r.direct.Transport == rendezvous.TransportTCPTLS {
		dialer.TLSConfig, err = rendezvous.ClientTLSConfig(r.server.CertPin, r.direct.Host)
		if err != nil {
			return nil, err
		}
	}
	return &directSignal{peer: rec.DeviceID, endpoint: r.direct, dialer: dialer,
		incoming: make(chan rendezvous.RelayMessage, 8), done: make(chan struct{})}, nil
}

func (d *directSignal) send(ctx context.Context, peer string, e rendezvous.Envelope) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.done:
		return clientcore.ErrClosed
	default:
	}
	if d.peer != peer {
		return rendezvous.ErrWrongRecipient
	}
	if d.conn == nil {
		if e.Kind != rendezvous.KindHello {
			return clientcore.ErrClosed
		}
		conn, err := d.dialer.Dial(ctx, d.endpoint, peer, e.SessionID, e.Epoch)
		if err != nil {
			return err
		}
		d.conn = conn
		d.online.Store(true)
		go d.read(conn)
	}
	stop := context.AfterFunc(ctx, func() { _ = d.conn.Close() })
	defer stop()
	return d.conn.WriteEnvelope(e)
}

func (d *directSignal) read(conn *rendezvous.DirectConn) {
	defer close(d.incoming)
	defer d.online.Store(false)
	for {
		env, err := conn.ReadEnvelope()
		if err != nil {
			return
		}
		select {
		case <-d.done:
			return
		case d.incoming <- rendezvous.RelayMessage{From: d.peer, Envelope: env}:
		}
	}
}

func (d *directSignal) close() {
	d.mu.Lock()
	close(d.done)
	conn := d.conn
	d.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
		for range d.incoming {
		}
	}
}
