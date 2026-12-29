package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

type peerFactory struct{ live *livePorts }

type videoPeer struct {
	control      bool
	display      bool
	fileTransfer bool
	audio        bool
	pc           *webrtc.PeerConnection
	dtls         *webrtc.DTLSTransport
	policy       clientcore.NetworkPolicySnapshot
	level        int
	local        map[netip.AddrPort]bool
	connected    chan struct{}
	stopped      chan struct{}
	stop         func()
	track        atomic.Pointer[webrtc.TrackRemote]
	audioTrack   atomic.Pointer[webrtc.TrackRemote]
	audioActive  atomic.Bool
	units        chan media.AccessUnit
	telemetry    *peerTelemetry
}

func (factory peerFactory) Open(ctx context.Context, c clientcore.ApprovedConnectionContext) (clientcore.Peer, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, policy, local := c.SelectedFormat, c.Policy, c.LocalEndpoint
	if (c.Display || c.FileTransfer) && !c.Control || rendezvous.ValidateVideoFormat(f) != nil || f.Codec != rendezvous.VideoCodecH264 || f.Chroma != rendezvous.Chroma420 ||
		f.Level < 10 || f.MaxAU == 0 || policy.Interface == "" || local != policy.LocalEndpoint ||
		policy.CandidateFilter == nil || !policy.CandidateFilter(netip.AddrPortFrom(local, 1)) {
		return nil, nil, clientcore.ErrNegotiation
	}
	var settings webrtc.SettingEngine
	var display *displayControl
	var files *transferControl
	if factory.live != nil {
		link := factory.live.current.Load()
		if link == nil || link.authority.ctx.Err() != nil {
			return nil, nil, rendezvous.ErrEgressUnverified
		}
		if nw := link.authority.native; nw != nil {
			settings.SetNet(nw)
		}
		if c.Display {
			display = link.display
		}
		if c.FileTransfer {
			files = link.transfer
		}
	}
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
	if c.Audio {
		opus := webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1",
		}
		if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, nil, err
		}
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
	var audioRx *webrtc.RTPReceiver
	if c.Audio {
		at, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			_ = pc.GracefulClose()
			return nil, nil, err
		}
		audioRx = at.Receiver()
	}
	p := &videoPeer{
		control: c.Control, display: c.Display, fileTransfer: c.FileTransfer, audio: c.Audio, pc: pc, dtls: tr.Receiver().Transport(), policy: policy, level: f.Level,
		connected: make(chan struct{}), stopped: make(chan struct{}), units: make(chan media.AccessUnit),
		telemetry: newPeerTelemetry(),
	}
	p.telemetry.setTransport(local)
	p.stop = sync.OnceFunc(func() {
		close(p.stopped)
		if files != nil {
			files.stop()
		}
	})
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
	audioReady := make(chan struct{})
	pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		if audioRx != nil && r == audioRx {
			if t.Kind() != webrtc.RTPCodecTypeAudio || t.PayloadType() != 111 ||
				!strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeOpus) ||
				t.Codec().ClockRate != 48000 || t.Codec().Channels != 2 ||
				!p.audioTrack.CompareAndSwap(nil, t) {
				return
			}
			p.audioActive.Store(true)
			close(audioReady)
			return
		}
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
	var result clientcore.Peer = p
	var onLease func(*rtcp.ApplicationDefined) bool
	if c.Control {
		ip, err := openInput(p)
		if err != nil {
			_ = pc.GracefulClose()
			return nil, nil, err
		}
		result = ip
		onLease = ip.handleLease
		ip.displayControl = display
		ip.transferControl = files
	}
	var prefs *mediaPrefs
	if factory.live != nil {
		factory.live.activePeer.Store(p)
		prefs = factory.live.prefs
	}
	workers.Go(func() {
		select {
		case <-ready:
			p.readRTCP(tr.Receiver(), onLease)
		case <-p.stopped:
		}
	})
	if prefs != nil {
		workers.Go(func() {
			select {
			case <-ready:
				p.runMediaFeedback(prefs)
			case <-p.stopped:
			}
		})
	}
	if audioRx != nil {
		workers.Go(func() {
			select {
			case <-audioReady:
				p.readAudioRTP(p.audioTrack.Load(), factory.live)
			case <-p.stopped:
			}
		})
	}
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
	return result, func() {
		if factory.live != nil {
			factory.live.activePeer.CompareAndSwap(p, nil)
		}
		p.stop()
		workers.Wait()
	}, nil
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
	if err != nil {
		return nil, "", bad
	}
	if clientcore.ValidateSessionSDP(desc.SDP, p.control, p.audio) != nil {
		return nil, "", bad
	}
	var videoIdx, audioIdx, appIdx = -1, -1, -1
	for i, md := range sdp.MediaDescriptions {
		switch md.MediaName.Media {
		case "video":
			if videoIdx >= 0 {
				return nil, "", bad
			}
			videoIdx = i
		case "audio":
			if !p.audio || audioIdx >= 0 {
				return nil, "", bad
			}
			audioIdx = i
		case "application":
			if !p.control || appIdx >= 0 {
				return nil, "", bad
			}
			appIdx = i
		default:
			return nil, "", bad
		}
	}
	// Input, display and transfer are DCEP labels on the same authenticated
	// SCTP association. A second application section is never allowed.
	if videoIdx != 0 || p.control && appIdx < 0 || (p.display || p.fileTransfer) && !p.control {
		return nil, "", bad
	}
	video := sdp.MediaDescriptions[videoIdx]
	mid, _ := video.Attribute("mid")
	var bundledMids []string
	if mid != "" {
		bundledMids = append(bundledMids, mid)
	}
	if audioIdx >= 0 {
		aud := sdp.MediaDescriptions[audioIdx]
		if aud.MediaName.Port.Value != 0 {
			amid, _ := aud.Attribute("mid")
			if amid == "" || amid == mid {
				return nil, "", bad
			}
			bundledMids = append(bundledMids, amid)
			for _, key := range []string{"ice-ufrag", "ice-pwd", "setup"} {
				a, _ := video.Attribute(key)
				b, _ := aud.Attribute(key)
				if a == "" || a != b {
					return nil, "", bad
				}
			}
		}
	}
	if appIdx >= 0 {
		app := sdp.MediaDescriptions[appIdx]
		data, _ := app.Attribute("mid")
		if mid == "" || data == "" || data == mid {
			return nil, "", bad
		}
		bundledMids = append(bundledMids, data)
		for _, key := range []string{"ice-ufrag", "ice-pwd", "setup"} {
			a, _ := video.Attribute(key)
			b, _ := app.Attribute(key)
			if a == "" || a != b {
				return nil, "", bad
			}
		}
		seen := map[string]bool{}
		for _, a := range app.Attributes {
			switch a.Key {
			case "mid", "ice-ufrag", "ice-pwd", "setup", "sendrecv", "sctp-port", "max-message-size":
				if seen[a.Key] {
					return nil, "", bad
				}
				seen[a.Key] = true
			default:
				return nil, "", bad
			}
		}
		if !seen["sendrecv"] {
			return nil, "", bad
		}
	}
	if len(bundledMids) > 1 {
		group, _ := sdp.Attribute("group")
		if group != "BUNDLE "+strings.Join(bundledMids, " ") {
			return nil, "", bad
		}
	}
	m := video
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

func (p *videoPeer) readAudioRTP(t *webrtc.TrackRemote, live *livePorts) {
	defer p.audioActive.Store(false)
	if live != nil {
		if ae := live.getAudioEvents(); ae != nil {
			ae.OnAudioConfig(`{"codec":"opus","sample_rate":48000,"channels":2,"frame_ms":20}`)
		}
	}
	for {
		packet, _, err := t.ReadRTP()
		if err != nil || packet.PayloadType != 111 || packet.SSRC != uint32(t.SSRC()) {
			return
		}
		if live == nil || live.audioMuted.Load() || len(packet.Payload) == 0 || len(packet.Payload) > 4096 {
			continue
		}
		ae := live.getAudioEvents()
		if ae == nil {
			continue
		}
		frame := make([]byte, 6+len(packet.Payload))
		binary.BigEndian.PutUint16(frame[0:2], packet.SequenceNumber)
		binary.BigEndian.PutUint32(frame[2:6], packet.Timestamp)
		copy(frame[6:], packet.Payload)
		ae.OnAudioPacket(frame)
	}
}

func (p *videoPeer) readRTP(t *webrtc.TrackRemote, limit int) {
	assembler := h264Assembler{limit: limit}
	for {
		packet, _, err := t.ReadRTP()
		if err != nil || packet.PayloadType != 96 || packet.SSRC != uint32(t.SSRC()) {
			return
		}
		if p.telemetry != nil {
			p.telemetry.recordPacket(packet.SequenceNumber, len(packet.Payload))
		}
		if au, ok := assembler.push(packet); ok {
			if p.telemetry != nil && len(au.Data) > 0 {
				p.telemetry.recordFrame()
			}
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
	profile  rendezvous.SignalProfile
	server   rendezvous.ClientConfig
	direct   rendezvous.DirectEndpointSpec
	tlsName  string
	policies map[string]rendezvous.PeerConnectPolicy
}

// A shared status connection must obey the same per-peer binding and
// first-path restrictions as an individual session.
func (r signalRoute) allowsPeer(peer string) bool {
	policy := r.policies[peer]
	if policy.BoundProfileID != "" && policy.BoundProfileID != r.profile.ID {
		return false
	}
	if len(policy.Paths) == 0 {
		return true
	}
	path := policy.Paths[0]
	return path == rendezvous.PathSignalServer && r.profile.Mode == rendezvous.ModeSignalServer ||
		path == rendezvous.PathVirtualMesh && r.profile.Mode == rendezvous.ModeVirtualMesh ||
		(path == rendezvous.PathDirectLAN || path == rendezvous.PathTunnelEndpoint) && r.profile.Mode == rendezvous.ModeDirectEndpoint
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
	var pub signalSettings
	var token string
	oneTime := rendezvous.ValidDirectPairAddr(peer)
	if oneTime {
		// Never fetch a permanent relay credential for a one-time TCP slot.
		pub, _, err = s.activeSignal()
	} else {
		pub, token, err = s.signalConfig()
	}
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
			r.server.CertPin, r.tlsName = pub.CertPin, pub.TLSName
		}
		return r, nil
	}

	r.policies = cfg.PeerPolicies
	if id == "" {
		id = r.policies[peer].BoundProfileID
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
	if p.ID == "" || p.TokenRef != "" || len(p.ICEServers) != 0 || !r.allowsPeer(peer) {
		return r, rendezvous.ErrNoSignalProfile
	}
	switch p.Mode {
	case rendezvous.ModeSignalServer:
		r.server.URL, r.server.CertPin = p.URL, p.CertPinSHA256
		if pub.URL == p.URL && pub.CertPin == p.CertPinSHA256 {
			r.server.Token = token
		}
		if !oneTime && p.TokenRequired && r.server.Token == "" {
			// Keep the store contract for non-pair callers, but distinguish
			// an absent credential from a failed Keychain/Keystore read.
			return r, &rendezvous.TransportError{Class: rendezvous.FailureCredential, Err: errStoreLocked}
		}
	case rendezvous.ModeDirectEndpoint, rendezvous.ModeVirtualMesh:
		r.direct = p.Endpoints[0]
		if pub.URL == r.direct.Transport+"://"+r.address() {
			r.server.CertPin, r.tlsName = pub.CertPin, pub.TLSName
		}
	default:
		return r, rendezvous.ErrNoSignalProfile
	}
	return r, nil
}

func (r signalRoute) address() string {
	return net.JoinHostPort(r.direct.Host, strconv.Itoa(r.direct.Port))
}

func (r signalRoute) serverName() string {
	if r.tlsName != "" {
		return r.tlsName
	}
	return r.direct.Host
}

// Each route builds the same egress policy for pairing and session traffic.
func (r signalRoute) wssConfig(a *networkAuthority) rendezvous.ClientConfig {
	cfg := r.server
	cfg.DialPolicy = mobileDialPolicy{networkPolicy: networkPolicy{r.profile, a}, allowPublic: true}
	return cfg
}

func (r signalRoute) directPairConfig(a *networkAuthority, addr, code string) (rendezvous.DirectPairControllerConfig, error) {
	cfg := rendezvous.DirectPairControllerConfig{Identity: r.server.Identity, Code: code, Addr: addr,
		DialPolicy: mobileDialPolicy{networkPolicy: networkPolicy{r.profile, a}, directPair: true}}
	var err error
	if r.direct.Transport == rendezvous.TransportTCPTLS && r.address() == addr {
		cfg.TLSConfig, err = rendezvous.ClientTLSConfig(r.server.CertPin, r.serverName())
	}
	return cfg, err
}

var errPairRejected = errors.New("pair rejected")

// A one-time slot never inherits an unrelated route's credentials or TLS.
func (s *mobileStore) pair(ctx context.Context, a *networkAuthority, profile, code, hint string) (rendezvous.PairResult, error) {
	var result rendezvous.PairResult
	direct := rendezvous.ValidDirectPairAddr(hint)
	r, err := s.route(profile, hint)
	if err != nil {
		if !direct {
			return result, err
		}
		r = signalRoute{server: rendezvous.ClientConfig{Identity: s.identity}}
	}
	switch {
	case direct || r.direct.Host != "":
		addr := r.address()
		if direct {
			addr = hint
		}
		cfg, configErr := r.directPairConfig(a, addr, code)
		if configErr != nil {
			return result, configErr
		}
		result, err = rendezvous.RunDirectPairController(ctx, cfg)
		// A direct host closes the stream without sending its proof on a wrong code.
		// Never attribute a TLS handshake EOF to the pairing code.
		var transport *rendezvous.TransportError
		if err != nil && !errors.As(err, &transport) && (errors.Is(err, io.EOF) ||
			rendezvous.ClassifyTransportError(err) == rendezvous.FailureCredential) {
			return result, errPairRejected
		}
	case r.server.URL != "":
		result, err = rendezvous.RunPairController(ctx, r.wssConfig(a), code, "")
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
	current     atomic.Pointer[liveConnection]
	activePeer  atomic.Pointer[videoPeer]
	prefs       *mediaPrefs
	audioMuted  atomic.Bool
	audioMu     sync.RWMutex
	audioEvents AudioEvents
}

func (p *livePorts) setAudioEvents(ae AudioEvents) {
	p.audioMu.Lock()
	p.audioEvents = ae
	p.audioMu.Unlock()
}

func (p *livePorts) getAudioEvents() AudioEvents {
	p.audioMu.RLock()
	ae := p.audioEvents
	p.audioMu.RUnlock()
	return ae
}

type liveConnection struct {
	authority *networkAuthority
	display   *displayControl
	transfer  *transferControl
	policy    clientcore.NetworkPolicySnapshot
	server    *rendezvous.Client
	direct    *directSignal
}

func (p *livePorts) open(ctx context.Context, a *networkAuthority, s *mobileStore, req *clientcore.Request, sink *videoSink) error {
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
	policy, err := (networkPolicy{profile: route.profile, authority: a}).Resolve(ctx, req.ProfileID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return rendezvous.ErrNoSignalProfile
	}
	display := sink.display
	if display != nil && (display.record.DeviceID != rec.DeviceID || display.record.RevokedEpoch != rec.RevokedEpoch || display.record.PairedAt != rec.PairedAt) {
		return rendezvous.ErrPeerRevoked
	}
	link := &liveConnection{policy: policy, authority: a, display: display, transfer: sink.transfer}
	switch {
	case route.server.URL != "":
		// Keep the authenticated socket alive through the terminal signed BYE.
		link.server, err = rendezvous.StartClient(a.ctx, route.wssConfig(a))
	case route.direct.Host != "":
		link.direct, err = newDirectSignal(s, rec, route, a)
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
	if link == nil || link.authority.ctx.Err() != nil || id != link.policy.ProfileID {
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

func (r signalRoute) directConfig(s *mobileStore, rec rendezvous.PeerRecord, a *networkAuthority) rendezvous.DirectConfig {
	return rendezvous.DirectConfig{
		DialPolicy: mobileDialPolicy{networkPolicy: networkPolicy{r.profile, a}},
		Identity:   s.identity, ReadTimeout: 24 * time.Hour, IOTimeout: 2 * time.Second,
		AuthorizePeer: func(id string) bool {
			current, _, err := s.CheckAllowed(id)
			return err == nil && rec.DeviceID == id && rec.PubKey == current.PubKey &&
				rec.PairedAt == current.PairedAt && rec.RevokedEpoch == current.RevokedEpoch
		},
	}
}

func newDirectSignal(s *mobileStore, rec rendezvous.PeerRecord, r signalRoute, a *networkAuthority) (*directSignal, error) {
	dialer, err := rendezvous.NewDirectDialer(r.directConfig(s, rec, a))
	if err != nil {
		return nil, err
	}
	if r.direct.Transport == rendezvous.TransportTCPTLS {
		dialer.TLSConfig, err = rendezvous.ClientTLSConfig(r.server.CertPin, r.serverName())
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
