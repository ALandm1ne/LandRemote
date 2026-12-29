package clientcore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"net/netip"
	"sync"
	"time"

	"landremote/internal/media"
	"landremote/internal/rendezvous"
)

type State string

const (
	Authorizing  State = "authorizing"
	Negotiating  State = "negotiating"
	Connecting   State = "connecting"
	AwaitIDR     State = "await_idr"
	Configuring  State = "configuring"
	AwaitPresent State = "await_present"
	Streaming    State = "streaming"
	Closing      State = "closing"
	Closed       State = "closed"
)

// Signaling epochs are scoped to a random session ID. The host expects HELLO
// at 1. This runtime starts a new session for every reconnect.
const wireEpoch uint64 = 1

type Session struct {
	control          *control
	runtime          *Runtime
	req              Request
	id               string
	epoch            uint64 // local decoder/receipt generation, never sent to the host
	ctx              context.Context
	cancel           context.CancelFunc
	replay           *rendezvous.ReplayGuard
	presentation     Presentation
	workerDone, done chan struct{}

	mu        sync.Mutex
	state     State
	helloSent bool
	err       error
}

func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}
func (s *Session) transition(state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == Closing || s.state == Closed || s.ctx.Err() != nil {
		return ErrClosed
	}
	s.state = state
	return nil
}

func (s *Session) run() {
	defer close(s.workerDone)
	if s.control != nil {
		s.emit(ControlEvent{Event: "control_state", Phase: "disabled"})
	}
	err := s.connect()
	s.finish(err)
	if s.control != nil {
		s.control.publishTerminal(err)
	}
	if err := s.req.Sink.Close(); err != nil {
		s.fail(err)
	}
}

func (s *Session) checkPair(original *rendezvous.PeerRecord) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	rec, pub, err := s.runtime.ports.Repository.CheckAllowed(s.req.PeerID)
	if err != nil {
		return rec, nil, err
	}
	key, err := rec.PublicKey()
	if err != nil || rec.IsRevoked() || rec.Role != rendezvous.RoleHost || rec.DeviceID != s.req.PeerID || !bytes.Equal(key, pub) ||
		original != nil && (rec.RevokedEpoch != original.RevokedEpoch || rec.PairedAt != original.PairedAt || rec.PubKey != original.PubKey) {
		return rec, nil, rendezvous.ErrPeerRevoked
	}
	return rec, key, nil
}

func (s *Session) send(ctx context.Context, kind string, payload any) error {
	p := s.runtime.ports
	attempt := uint32(0)
	if kind == rendezvous.KindOffer {
		attempt = 1
	}
	env, err := rendezvous.SignEnvelope(p.Identity, s.req.PeerID, kind, s.id, wireEpoch, attempt, payload, p.Clock.Now())
	if err != nil {
		return err
	}
	if kind == rendezvous.KindHello {
		s.mu.Lock()
		if s.state != Negotiating {
			s.mu.Unlock()
			return ErrClosed
		}
		s.helloSent = true
		s.mu.Unlock()
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return p.Signal.SendRelayContext(ctx, s.req.PeerID, env)
}

func (s *Session) verify(msg rendezvous.RelayMessage, pub ed25519.PublicKey) error {
	p := s.runtime.ports
	env := msg.Envelope
	now := p.Clock.Now()
	if err := rendezvous.VerifyEnvelope(env, pub, s.req.PeerID, p.Identity.DeviceID, now); err != nil {
		return err
	}
	if err := s.replay.CheckNonce(msg.From, s.id, env.Nonce, now); err != nil {
		return err
	}
	if env.Kind == rendezvous.KindBye && env.Epoch >= wireEpoch {
		return ErrClosed
	}
	if env.Epoch != wireEpoch {
		return rendezvous.ErrStaleEpoch
	}
	return nil
}

func (s *Session) exchange(ctx context.Context, pub ed25519.PublicKey, kind string, send any, want string, dst any) error {
	if err := s.send(ctx, kind, send); err != nil {
		return err
	}
	incoming := s.runtime.ports.Signal.Incoming()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-incoming:
			if !ok {
				return ErrClosed
			}
			e := msg.Envelope
			if msg.From != s.req.PeerID || e.SessionID != s.id {
				continue
			}
			if err := s.verify(msg, pub); err != nil {
				return err
			}
			if e.Kind != want || s.control != nil && ((want == rendezvous.KindAnswer && e.Attempt != 1) || (want != rendezvous.KindAnswer && e.Attempt != 0)) {
				return ErrNegotiation
			}
			if s.control != nil && (want == rendezvous.KindReady || want == rendezvous.KindAnswer) {
				return rendezvous.DecodeVideoLeg(e.Payload, dst)
			}
			if json.Unmarshal(e.Payload, dst) != nil {
				return ErrNegotiation
			}
			return nil
		}
	}
}

func (s *Session) connect() error {
	p := s.runtime.ports
	ctx, cancel := context.WithTimeout(s.ctx, 8*time.Second)
	defer cancel()
	rec, pub, err := s.checkPair(nil)
	if err != nil {
		return err
	}
	policy, err := p.Policy.Resolve(ctx, s.req.ProfileID)
	if err != nil {
		return err
	}
	if !policy.LocalEndpoint.IsPrivate() && !localOnly(policy) || policy.Mode != LegacyLAN && policy.Mode != Configured ||
		policy.ProfileID != s.req.ProfileID || policy.Mode == Configured && (policy.ProfileID == "" || policy.CandidateFilter == nil) {
		return ErrNegotiation
	}
	caps, render, err := s.req.Sink.Capabilities(ctx)
	if err != nil {
		return err
	}
	if s.control != nil && render != s.req.PresentAttestationCaps {
		return ErrAttestation
	}
	if !caps.Codecs["h264"].NV12 || caps.MaxWidth == 0 || caps.MaxHeight == 0 || caps.MaxFPS == 0 || caps.MaxDPB == 0 {
		return ErrBudget
	}
	sinkLimits := DecodeLimits{MaxWidth: caps.MaxWidth, MaxHeight: caps.MaxHeight, MaxFPS: caps.MaxFPS, MaxDPB: caps.MaxDPB}
	b, err := IntersectBudget(s.req.Hardware, s.req.Policy, s.req.Approved, sinkLimits)
	if err != nil {
		return err
	}
	if !s.req.Display {
		b.MaxHeight = min(b.MaxHeight, media.ProductBudget().MaxHeight)
	}
	if err = s.transition(Negotiating); err != nil {
		return err
	}
	p.Signal.Watch(rec.DeviceID)
	if err = p.Signal.WaitConnected(ctx); err != nil {
		return err
	}
	hello := ReadOnlyHello()
	if s.control != nil {
		hello = controlHello()
		hello.Display = s.req.Display
		if s.req.FileTransfer {
			hello.FileTransfer, hello.FileTransferVersion = true, 2
		}
	}
	hello.Audio = s.req.Audio
	f := rendezvous.BaselineH264VideoFormat()
	f.MaxWidth, f.MaxHeight, f.MaxFPS, f.MaxAU, f.Level = b.MaxWidth, b.MaxHeight, b.MaxFPS, b.MaxAU, int(b.MaxLevel)
	hello.VideoV2 = &rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	var ready rendezvous.VideoReady
	if _, _, err = s.checkPair(&rec); err != nil {
		return err
	}
	if err = s.exchange(ctx, pub, rendezvous.KindHello, hello, rendezvous.KindReady, &ready); err != nil {
		return err
	}
	var scope rendezvous.MobileScope
	if s.control != nil {
		scope, err = controlReady(hello, ready)
		if err != nil {
			return err
		}
	} else if !readOnlyReadyFor(hello, ready) {
		return ErrReadOnly
	}
	if v := ready.VideoV2; v != nil {
		if rendezvous.VerifyVideoSDPAgreement(v, (*rendezvous.VideoSDPV2)(v)) != nil || !withinOffer(v.Format, f, scope.Display) {
			return ErrNegotiation
		}
		f = v.Format
		b.MaxWidth, b.MaxHeight, b.MaxFPS, b.MaxAU, b.MaxLevel = f.MaxWidth, f.MaxHeight, f.MaxFPS, f.MaxAU, uint32(f.Level)
	}
	pair := PairGeneration{rec.DeviceID, rec.PairedAt, rec.RevokedEpoch}
	if s.control == nil {
		if err = s.runtime.history.Observe(pair, Capabilities{VideoV2: ready.VideoV2 != nil, FrameProof: ready.VideoV2 != nil && f.FrameProof, OrdinaryOnly: ready.DesktopScope == DesktopScopeOrdinaryOnly}); err != nil {
			return err
		}
	}
	if err = s.transition(Connecting); err != nil {
		return err
	}
	audioOn := s.req.Audio && ready.Audio
	peer, release, err := p.Factory.Open(ctx, ApprovedConnectionContext{
		PeerID: rec.DeviceID, SessionID: s.id, Epoch: wireEpoch, Policy: policy, LocalEndpoint: policy.LocalEndpoint,
		SelectedFormat: f, Control: s.control != nil, Audio: audioOn, Display: scope.Display, FileTransfer: scope.FileTransfer,
	})
	if release != nil {
		defer release()
		if s.control != nil {
			defer s.control.fence()
		}
	}
	if err != nil {
		return err
	}
	if peer == nil || release == nil {
		return ErrPorts
	}
	offer, err := peer.Offer(ctx)
	if err != nil {
		return err
	}
	if err = ValidateSessionSDP(offer, s.control != nil, audioOn); err != nil {
		return err
	}
	if _, _, err = s.checkPair(&rec); err != nil {
		return err
	}
	var answer rendezvous.SDPPayload
	request := rendezvous.SDPPayload{SDP: offer, VideoV2: (*rendezvous.VideoSDPV2)(ready.VideoV2)}
	if s.control != nil {
		request.ControlMode = "desktop"
		request.Caps = scope.Caps()
	} else if audioOn {
		request.Caps = map[string]bool{rendezvous.CapAudio: true}
	}
	if err = s.exchange(ctx, pub, rendezvous.KindOffer, request, rendezvous.KindAnswer, &answer); err != nil {
		return err
	}
	if s.control != nil {
		if err = controlAgreement(hello, ready, request, answer, scope); err != nil {
			return err
		}
		if err = s.runtime.controlHistory.Observe(pair, controlCapabilities(scope)); err != nil {
			return err
		}
	} else {
		if answer.ControlMode != "" || ValidateSessionSDP(answer.SDP, false, audioOn) != nil || rendezvous.VerifyVideoSDPAgreement(ready.VideoV2, answer.VideoV2) != nil {
			return ErrNegotiation
		}
		for k, enabled := range answer.Caps {
			if enabled && !(audioOn && k == rendezvous.CapAudio) {
				return ErrReadOnly
			}
		}
	}
	path, err := peer.ApplyAnswer(ctx, answer.SDP)
	if err != nil {
		return err
	}
	if !allowedPath(policy, path) {
		return ErrNegotiation
	}
	var remote rendezvous.PathPayload
	if err = s.exchange(ctx, pub, rendezvous.KindVideoPath, path, rendezvous.KindVideoPath, &remote); err != nil {
		return err
	}
	if remote != (rendezvous.PathPayload{Local: path.Remote, Remote: path.Local}) {
		return ErrNegotiation
	}
	if _, _, err = s.checkPair(&rec); err != nil {
		return err
	}
	if s.control != nil {
		ip, ok := peer.(InputPeer)
		if !ok || ip.WaitInput(ctx) != nil || !ip.InputBound() {
			return ErrNegotiation
		}
		var proof rendezvous.PathPayload
		if err = s.exchange(ctx, pub, rendezvous.KindInputPath, path, rendezvous.KindInputPath, &proof); err != nil {
			return err
		}
		if !matchingInputPath(ip, remote, proof) {
			return ErrNegotiation
		}
		if _, _, err = s.checkPair(&rec); err != nil {
			return err
		}
		if err = s.control.bind(ip, scope.Text); err != nil {
			return err
		}
		if scope.Display && answer.Caps[rendezvous.CapDisplay] {
			if err = s.control.bindDisplay(peer); err != nil {
				return err
			}
		}
		if files, ok := peer.(FileTransferPeer); ok && scope.FileTransfer && answer.Caps[rendezvous.CapFileTransferV2] {
			// An unavailable file manager must not tear down video or input.
			_ = files.BindFileTransfer()
		}
	}
	cancel()
	return s.stream(peer, b, pub)
}

func withinOffer(chosen, offer rendezvous.VideoFormat, display bool) bool {
	dimensionsFit := chosen.MaxWidth <= offer.MaxWidth && chosen.MaxHeight <= offer.MaxHeight
	if display {
		dimensionsFit = media.FitsVideoDimensions(chosen.MaxWidth, chosen.MaxHeight, offer.MaxWidth, offer.MaxHeight)
	}
	if chosen.MaxWidth == 0 || chosen.MaxHeight == 0 || chosen.MaxFPS == 0 || chosen.MaxAU == 0 ||
		!dimensionsFit || chosen.MaxFPS > offer.MaxFPS || chosen.MaxAU > offer.MaxAU ||
		chosen.Level < 10 || chosen.Level > offer.Level {
		return false
	}
	offer.MaxWidth, offer.MaxHeight, offer.MaxFPS, offer.MaxAU, offer.Level = chosen.MaxWidth, chosen.MaxHeight, chosen.MaxFPS, chosen.MaxAU, chosen.Level
	offer.FrameProof = offer.FrameProof && chosen.FrameProof
	return chosen == offer
}

// Loopback is opt-in and confined to one local address. It must never
// provide a fallback for an unavailable LAN or a path onto another network.
func localOnly(p NetworkPolicySnapshot) bool {
	return p.Mode == Configured && p.ProfileID != "" && p.CandidateFilter != nil && p.LocalEndpoint.IsLoopback()
}

func allowedPath(p NetworkPolicySnapshot, path rendezvous.PathPayload) bool {
	a, err := netip.ParseAddrPort(path.Local)
	b, err2 := netip.ParseAddrPort(path.Remote)
	approved := a.Addr().IsPrivate() && b.Addr().IsPrivate() || localOnly(p) && b.Addr() == p.LocalEndpoint
	return err == nil && err2 == nil && a.Port() != 0 && b.Port() != 0 && a.Addr() == p.LocalEndpoint && approved &&
		a.Addr().BitLen() == b.Addr().BitLen() && path.Version == 0 && path.LocalType == "" && path.RemoteType == "" && path.Transport == "" &&
		(p.CandidateFilter == nil || p.CandidateFilter(a) && p.CandidateFilter(b))
}

func configFor(id media.AUIdentity, sps media.H264SPS, b DecodeBudget) VideoConfig {
	profile := map[uint32]string{66: "baseline", 77: "main", 100: "high"}[sps.Profile]
	videoRange := "limited"
	if sps.FullRange {
		videoRange = "full"
	}
	return VideoConfig{ConfigID: id.ConfigID, Epoch: id.Epoch, Codec: "h264", Profile: profile, Level: int(sps.Level), Framing: "annexb",
		CodedW: sps.CodedWidth, CodedH: sps.CodedHeight, VisibleX: sps.CropLeft, VisibleY: sps.CropTop, VisibleW: sps.Width, VisibleH: sps.Height,
		Chroma: "4:2:0", BitDepth: 8, Primaries: "bt709", Transfer: "bt709", Matrix: "bt709", Range: videoRange, MaxAU: b.MaxAU}
}
