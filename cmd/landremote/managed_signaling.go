package main

import (
	"context"
	"crypto/ed25519"
	wirejson "encoding/json"
	"encoding/json/v2"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/clipboardwire"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

// A controller has a public pairing projection, never a mutable peer store.
type ControllerPeerSource interface {
	CheckAllowed(deviceID string) (rendezvous.PeerRecord, ed25519.PublicKey, error)
}

// Neither sender, recipient, route, signing bytes nor the session epoch are
// client inputs. The worker derives these from its live route and consent.
type HelloIntent = rendezvous.VideoHello
type OfferIntent struct {
	SDP   string
	Video *rendezvous.VideoSDPV2
}
type PathIntent = rendezvous.PathPayload
type ByeIntent = rendezvous.ByePayload

type ControllerSignaling interface {
	SendHello(context.Context, HelloIntent) error
	SendOffer(context.Context, OfferIntent) error
	SendVideoPath(context.Context, PathIntent) error
	SendInputPath(context.Context, PathIntent) error
	SendBye(context.Context, ByeIntent) error
}

type managedViewConnection interface {
	Invoke(context.Context, manageipc.Request) (manageipc.Reply, error)
	Close() error
}

type managedSignalRoute struct {
	ctx                  context.Context
	cancel               context.CancelFunc
	conn                 managedViewConnection
	source               ControllerPeerSource
	peer                 rendezvous.PeerRecord
	self, route, service string
	readOnly             bool
	in                   chan rendezvous.RelayMessage
}

var _ ControllerSignaling = (*managedSignalRoute)(nil)

func (v *managedSignalRoute) SendHello(ctx context.Context, h HelloIntent) error {
	// A one-shot View ticket cannot receive an asynchronous update BYE
	// or authorize another SID. Do not negotiate update control on it.
	if h.HostUpdate != 0 || h.ResumeUpdateID != "" || h.HasMobileFields() || !h.Video || !validLazyHello(h) || v.readOnly && !h.ReadOnly ||
		h.ReadOnly && (h.Display || h.Clipboard || h.FileTransfer) {
		return manageipc.ErrAccessDenied
	}
	return v.exchange(ctx, rendezvous.KindHello, manageipc.HelloIntent{RouteID: v.route, Hello: h})
}

func (v *managedSignalRoute) SendOffer(ctx context.Context, o OfferIntent) error {
	if len(o.SDP) == 0 || len(o.SDP) > 48<<10 {
		return manageipc.ErrAccessDenied
	}
	return v.exchange(ctx, rendezvous.KindOffer, manageipc.SDPIntent{RouteID: v.route, SDP: o.SDP, Video: o.Video})
}

func (v *managedSignalRoute) SendVideoPath(ctx context.Context, p PathIntent) error {
	return v.sendPath(ctx, rendezvous.KindVideoPath, p)
}

func (v *managedSignalRoute) SendInputPath(ctx context.Context, p PathIntent) error {
	if v.readOnly {
		return manageipc.ErrAccessDenied
	}
	return v.sendPath(ctx, rendezvous.KindInputPath, p)
}

func (v *managedSignalRoute) sendPath(ctx context.Context, op string, p PathIntent) error {
	for _, addr := range []string{p.Local, p.Remote} {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			return manageipc.ErrAccessDenied
		}
	}
	return v.exchange(ctx, op, manageipc.PathIntent{RouteID: v.route, Path: p})
}

func (v *managedSignalRoute) SendBye(ctx context.Context, b ByeIntent) error {
	if b.UpdateID != "" || b.TargetVersion != "" || b.RetryAfterMS != 0 {
		return manageipc.ErrAccessDenied
	}
	switch b.Reason {
	case rendezvous.ByeLocalClose, rendezvous.ByeReconnectTimeout, rendezvous.ByeRevoked, rendezvous.ByeFailedAuth, rendezvous.ByeModeMismatch:
	default:
		return manageipc.ErrAccessDenied
	}
	return v.exchange(ctx, rendezvous.KindBye, manageipc.ByeIntent{RouteID: v.route, Reason: b.Reason})
}

// A View exchange has one authenticated direction at a time. Only signed
// peer responses for this route may enter the controller's replay guard.
// The controller also verifies the signature and negotiation scope itself.
func (v *managedSignalRoute) exchange(ctx context.Context, op string, body any) error {
	if ctx.Err() != nil || v.ctx.Err() != nil {
		return context.Canceled
	}
	peer, key, err := v.source.CheckAllowed(v.peer.DeviceID)
	if err != nil || !samePair(v.peer, peer) || peer.PubKey != v.peer.PubKey || peer.IsRevoked() {
		v.cancel()
		return manageipc.ErrAccessDenied
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	r, err := v.conn.Invoke(ctx, manageipc.Request{Operation: op, Body: raw})
	if err != nil || r.ServiceEpoch != v.service || r.Code != "ok" || v.ctx.Err() != nil {
		v.cancel()
		return errManagedUnavailable
	}
	for _, row := range r.Body.Page {
		var e rendezvous.Envelope
		if row.ID != v.route || json.Unmarshal([]byte(row.Status), &e, json.RejectUnknownMembers(true)) != nil ||
			e.SessionID != v.route || e.Epoch != row.Revision || rendezvous.VerifyEnvelope(e, key, peer.DeviceID, v.self, time.Now()) != nil ||
			!allowedViewResponse(op, e.Kind) {
			v.cancel()
			return manageipc.ErrAccessDenied
		}
		select {
		case v.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}:
		default:
			v.cancel()
			return manageipc.ErrBusy
		}
	}
	return nil
}

func allowedViewResponse(op, kind string) bool {
	switch kind {
	case rendezvous.KindBye:
		return true
	case rendezvous.KindReady:
		return op == rendezvous.KindHello
	case rendezvous.KindAnswer, rendezvous.KindStale:
		return op == rendezvous.KindOffer
	case rendezvous.KindVideoPath, rendezvous.KindInputPath:
		return op == kind
	}
	return false
}

func (v *managedSignalRoute) Incoming() <-chan rendezvous.RelayMessage { return v.in }
func (v *managedSignalRoute) Events() <-chan rendezvous.ClientEvent    { return nil }
func (v *managedSignalRoute) Watch(string)                             {}
func (v *managedSignalRoute) Connected() bool                          { return v.ctx.Err() == nil }
func (v *managedSignalRoute) PeerOnline(id string) bool {
	return id == v.peer.DeviceID && v.Connected()
}
func (v *managedSignalRoute) WaitConnected(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return v.ctx.Err()
}

// The common receiver also serves legacy transports. Never forward a raw
// envelope over View, even if the peer and signature happen to match.
func (*managedSignalRoute) SendRelay(string, rendezvous.Envelope) error {
	return manageipc.ErrAccessDenied
}

// trustedViewSignaling is private to the authenticated Worker. The caller
// selects a typed intent. The Worker owns the recipient, epoch, transport,
// negotiated permissions and exact payload that may be signed.
type trustedViewSignaling struct {
	id                        *rendezvous.Identity
	key                       ed25519.PublicKey
	route, host               string
	readOnly, blockSharing    bool
	profile                   rendezvous.SignalProfile
	releaseSignal             func()
	guard                     *rendezvous.ReplayGuard
	check, reconnect          func() error
	wss                       *rendezvous.Client
	direct                    *rendezvous.DirectConn
	stop                      context.CancelFunc
	done                      chan struct{}
	waiting                   atomic.Pointer[viewExchange]
	hello                     rendezvous.VideoHello
	ready                     rendezvous.VideoReady
	epoch                     uint64
	answered, ended, baseline bool
	ep                        endpoint
	local                     map[netip.AddrPort]string
	path, proof               rendezvous.PathPayload
}

// One View operation can be in flight. A response cannot spill into a
// later operation, even when a terminal BYE immediately follows it.
type viewExchange struct {
	response chan rendezvous.Envelope
	done     chan struct{}
}

func (s *trustedViewSignaling) open(ctx context.Context) (result error) {
	if s.check() != nil {
		return manageipc.ErrAccessDenied
	}
	active, err := managedWorkerSignal(ctx)
	if err != nil {
		return manageipc.ErrAccessDenied
	}
	var token string
	var v2 *rendezvous.SignalProfileV2
	if active != nil {
		defer func() {
			if result != nil {
				active.release()
			} else {
				s.releaseSignal = active.release
			}
		}()
		if active.V1.Version == 1 {
			p := peerProfile(active.V1, s.host)
			if builtin, ok := builtinTokenFor(p); ok {
				token = builtin
			} else {
				token, err = active.readToken(ctx, p.TokenRef, p.TokenRequired, signalBinding(p))
			}
			if err != nil {
				return manageipc.ErrAccessDenied
			}
			// Only the verified machine store can satisfy a V1 reference.
			p.TokenRef, p.TokenRequired = "", false
			s.profile = p
		} else {
			p, ok := singleSignalRoute(effectiveSignalV2(active.V2.ProfileConfigV2), s.host)
			if !ok {
				return manageipc.ErrAccessDenied
			}
			token, err = active.token(ctx, p)
			if err != nil {
				return manageipc.ErrAccessDenied
			}
			v2 = &p
			s.profile = signalDestinationV1(p)
			s.profile.TokenRef, s.profile.TokenRequired = "", false
		}
	}
	p := s.profile
	if active == nil {
		token, _ = builtinTokenFor(p)
	}
	if p.ID == "" || p.TokenRequired && token == "" || p.TokenRef != "" || s.check() != nil {
		return manageipc.ErrAccessDenied
	}
	switch {
	case p.Mode == rendezvous.ModeSignalServer && strings.HasPrefix(p.URL, "wss://"):
		var err error
		cfg := serverConfig(s.id, p, token)
		if v2 != nil {
			cfg = singleServerConfig(s.id, *v2, token)
		}
		s.wss, err = rendezvous.StartClient(ctx, cfg)
		return err
	case directMode(p):
		dial, err := rendezvous.NewDirectDialer(rendezvous.DirectConfig{Identity: s.id, DialPolicy: profileDialPolicy{profile: p, direct: true}, IOTimeout: 2 * time.Second, ReadTimeout: 24 * time.Hour,
			AuthorizePeer: func(peer string) bool { return peer == s.host && s.check() == nil }})
		if err != nil {
			return err
		}
		open, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		for _, addr := range p.Endpoints {
			if s.direct, err = dial.Dial(open, addr, s.host, s.route, 1); err == nil {
				return nil
			}
		}
	}
	return manageipc.ErrAccessDenied
}

// Keep a reader even between exchanges. A signed remote BYE must retire
// an idle route, including while media still flows directly to the viewer.
func (s *trustedViewSignaling) listen(parent context.Context, retire context.CancelFunc) {
	ctx, stop := context.WithCancel(parent)
	s.stop = stop
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		defer retire()
		for ctx.Err() == nil {
			var e rendezvous.Envelope
			if s.direct != nil {
				var err error
				e, err = s.direct.ReadEnvelope()
				if err != nil {
					return
				}
			} else {
				select {
				case <-ctx.Done():
					return
				case msg, ok := <-s.wss.Incoming():
					if !ok {
						return
					}
					if msg.From != s.host {
						continue
					}
					e = msg.Envelope
				}
			}
			if e.SessionID != s.route || rendezvous.VerifyEnvelope(e, s.key, s.host, s.id.DeviceID, time.Now()) != nil {
				continue
			}
			if active := s.waiting.Load(); active != nil {
				select {
				case active.response <- e:
					continue
				case <-ctx.Done():
					return
				case <-active.done:
				}
			}
			if e.Kind == rendezvous.KindBye {
				return
			}
		}
	}()
}

func (s *trustedViewSignaling) close() {
	if s.stop != nil {
		s.stop()
	}
	if s.direct != nil {
		s.direct.Close()
	}
	if s.wss != nil {
		s.wss.Close()
	}
	if s.done != nil {
		<-s.done
	}
	if s.releaseSignal != nil {
		s.releaseSignal()
	}
}

// Only a validated profile, verified local candidates and negotiated
// channels may affect the signed SDP. Never accept client-selected caps.
func (s *trustedViewSignaling) offer(v manageipc.SDPIntent) (rendezvous.SDPPayload, error) {
	p := rendezvous.SDPPayload{SDP: v.SDP, VideoV2: v.Video, ControlMode: s.ready.ControlMode, Caps: map[string]bool{}}
	if !s.hello.Video || len(v.SDP) > 48<<10 || verifyVideoSDP(s.ready.VideoV2, p, "recvonly") != nil {
		return p, manageipc.ErrAccessDenied
	}
	h := agreedVideoCapabilities(s.hello, s.ready)
	desc, err := (&webrtc.SessionDescription{SDP: v.SDP}).Unmarshal()
	if err != nil {
		return p, err
	}
	data := false
	for _, m := range desc.MediaDescriptions {
		switch m.MediaName.Media {
		case "video":
		case "application":
			if data || h.ReadOnly || p.ControlMode == "" {
				return p, manageipc.ErrAccessDenied
			}
			data = true
		case "audio":
			if !h.Audio || p.Caps["audio"] {
				return p, manageipc.ErrAccessDenied
			}
			if _, ok := m.Attribute("recvonly"); !ok {
				return p, manageipc.ErrAccessDenied
			}
			p.Caps["audio"] = true
		default:
			return p, manageipc.ErrAccessDenied
		}
	}
	if data != (p.ControlMode != "") {
		return p, manageipc.ErrAccessDenied
	}
	if h.Display {
		p.Caps["display"] = true
	}
	if h.Clipboard {
		p.Caps["clipboard"] = true
		if h.ClipboardVersion == clipboardwire.Version2 {
			p.Caps["clipboard_v2"] = true
		}
	}
	if h.FileTransfer {
		p.Caps["file_transfer"] = true
		if h.FileTransferVersion == fileTransferVersionV2 {
			p.Caps["file_transfer_v2"] = true
		}
	}
	rows, err := adapterCandidates()
	if err != nil {
		return p, err
	}
	ep, err := approvedEndpoint(s.profile, rows, netip.Addr{})
	if err != nil {
		return p, err
	}
	local, err := ep.candidates.validateSDP(p.SDP, true)
	if err != nil {
		return p, err
	}
	s.ep, s.local = ep, local
	return p, nil
}

func (s *trustedViewSignaling) approvedPath(p rendezvous.PathPayload) (videoPath, bool) {
	local, e1 := netip.ParseAddrPort(p.Local)
	remote, e2 := netip.ParseAddrPort(p.Remote)
	v := videoPath{Local: local, Remote: remote, LocalType: p.LocalType, RemoteType: p.RemoteType, Transport: p.Transport}
	if !s.answered || s.ep.candidates == nil || e1 != nil || e2 != nil || local.String() != p.Local || remote.String() != p.Remote ||
		local.Port() == 0 || remote.Port() == 0 || !validICEIP(local.Addr(), false) || !validICEIP(remote.Addr(), false) {
		return v, false
	}
	if p.Version == 0 && p.LocalType == "" && p.RemoteType == "" && p.Transport == "" {
		v.LocalType, v.RemoteType = "host", "host"
	} else if p.Version != 2 || classifyPath(v, p.Transport == "Mesh") != p.Transport {
		return v, false
	}
	set := s.ep.candidates
	return v, set.permits(v.LocalType) && set.permits(v.RemoteType) && s.local[local] == v.LocalType && set.signedOrReflexive(remote, v.RemoteType)
}

func (s *trustedViewSignaling) intent(cmd manageipc.Command) (rendezvous.Envelope, error) {
	denied := manageipc.ErrAccessDenied
	var none rendezvous.Envelope
	if s.ended || s.check() != nil || s.epoch == ^uint64(0) {
		return none, denied
	}
	op := cmd.Request.Operation
	epoch := s.epoch
	var attempt uint32
	var payload any
	switch v := cmd.Body.(type) {
	case manageipc.HelloIntent:
		h := v.Hello
		if s.blockSharing {
			h.Clipboard, h.FileTransfer, h.ClipboardLazyFiles = false, false, false
			h.ClipboardVersion, h.FileTransferVersion = 0, 0
		}
		if h.HostUpdate != 0 || h.ResumeUpdateID != "" || h.HasMobileFields() || op != rendezvous.KindHello || v.RouteID != s.route || s.readOnly != h.ReadOnly || !h.Video || !validLazyHello(h) ||
			h.ReadOnly && (h.Display || h.Clipboard || h.FileTransfer) || h.VideoV2 == nil || len(h.VideoV2.Formats) == 0 ||
			len(h.VideoV2.Formats) > 16 || s.baseline || s.reconnect() != nil {
			return none, denied
		}
		if codec, ok := rendezvous.NormalizeVideoCodec(h.VideoV2.PreferredCodec); !ok || codec != h.VideoV2.PreferredCodec {
			return none, denied
		}
		for _, f := range h.VideoV2.Formats {
			if rendezvous.ValidateVideoFormat(f) != nil {
				return none, denied
			}
		}
		h.AppVersion = localAppVersion()
		if s.hello.Video {
			if !reflect.DeepEqual(s.hello, h) || s.epoch == 0 {
				return none, denied
			}
			attempt = videoBaselineAttempt
			s.baseline = true
		}
		s.hello = h
		epoch++
		payload = h
	case manageipc.SDPIntent:
		if op != rendezvous.KindOffer || v.RouteID != s.route || s.reconnect() != nil {
			return none, denied
		}
		p, err := s.offer(v)
		if err != nil {
			return none, err
		}
		s.epoch++
		epoch, attempt, payload = s.epoch, 1, p
		s.answered = false
		s.path, s.proof = rendezvous.PathPayload{}, rendezvous.PathPayload{}
	case manageipc.PathIntent:
		if v.RouteID != s.route {
			return none, denied
		}
		if _, ok := s.approvedPath(v.Path); !ok {
			return none, denied
		}
		switch op {
		case rendezvous.KindVideoPath:
			if s.path.Local != "" {
				return none, denied
			}
			s.path = v.Path
		case rendezvous.KindInputPath:
			if s.readOnly || s.ready.ControlMode == "" || s.path != v.Path || s.proof.Local == "" {
				return none, denied
			}
		default:
			return none, denied
		}
		payload = v.Path
	case manageipc.ByeIntent:
		if op != rendezvous.KindBye || v.RouteID != s.route || !s.hello.Video {
			return none, denied
		}
		switch v.Reason {
		case rendezvous.ByeLocalClose, rendezvous.ByeReconnectTimeout, rendezvous.ByeRevoked, rendezvous.ByeFailedAuth, rendezvous.ByeModeMismatch:
		default:
			return none, denied
		}
		epoch++
		s.ended = true
		payload = rendezvous.ByePayload{Reason: v.Reason}
	default:
		return none, denied
	}
	if s.check() != nil {
		return none, denied
	}
	return rendezvous.SignEnvelope(s.id, s.host, op, s.route, epoch, attempt, payload, time.Now())
}

func (s *trustedViewSignaling) accept(sent, e rendezvous.Envelope) bool {
	now := time.Now()
	if e.SessionID != s.route || !allowedViewResponse(sent.Kind, e.Kind) || rendezvous.VerifyEnvelope(e, s.key, s.host, s.id.DeviceID, now) != nil ||
		s.guard.CheckNonce(s.host, s.route, e.Nonce, now) != nil {
		return false
	}
	if e.Kind == rendezvous.KindBye {
		s.ended = true
		return true
	}
	if e.Kind == rendezvous.KindStale {
		var sp rendezvous.StalePayload
		if json.Unmarshal(e.Payload, &sp) != nil || sp.CurrentEpoch != e.Epoch || e.Epoch < s.epoch {
			return false
		}
		s.epoch = e.Epoch
		return true
	}
	if e.Epoch != sent.Epoch {
		return false
	}
	switch e.Kind {
	case rendezvous.KindReady:
		var ready rendezvous.VideoReady
		if e.Attempt != sent.Attempt || rendezvous.DecodeVideoLeg(e.Payload, &ready) != nil || ready.HasMobileFields() || !validControlMode(ready.ControlMode) ||
			s.hello.ReadOnly && ready.ControlMode != "" || validateVideoReady(s.hello.VideoV2, ready.VideoV2, ready.ControlMode != "") != nil ||
			s.baseline && (!ready.SameBaselineSessionScope(s.ready) || ready.VideoV2 == nil ||
				ready.VideoV2.Format.Codec != "h264" || ready.VideoV2.Format.Chroma != rendezvous.Chroma420) {
			return false
		}
		s.ready = ready
	case rendezvous.KindAnswer:
		var answer rendezvous.SDPPayload
		if rendezvous.DecodeVideoLeg(e.Payload, &answer) != nil || rendezvous.HasMobileCaps(answer.Caps) || answer.ControlMode != s.ready.ControlMode || verifyVideoSDP(s.ready.VideoV2, answer, "sendonly") != nil {
			return false
		}
		if _, err := s.ep.verifiedPeer(answer.SDP, false); err != nil {
			return false
		}
		s.answered = true
	case rendezvous.KindVideoPath, rendezvous.KindInputPath:
		var proof rendezvous.PathPayload
		own, ok := s.approvedPath(s.path)
		if !ok || json.Unmarshal(e.Payload, &proof) != nil || !verifyPathPayload(s.ep, own, proof) || e.Kind == rendezvous.KindInputPath && proof != s.proof {
			return false
		}
		s.proof = proof
	default:
		return false
	}
	return s.check() == nil
}

func (s *trustedViewSignaling) execute(ctx context.Context, cmd manageipc.Command) (manageipc.Reply, error) {
	var r manageipc.Reply
	if s.wss != nil {
		if err := s.wss.WaitConnected(ctx); err != nil {
			return r, err
		}
	}
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	out, err := s.intent(cmd)
	if err != nil {
		return r, err
	}
	active := &viewExchange{response: make(chan rendezvous.Envelope), done: make(chan struct{})}
	s.waiting.Store(active)
	defer func() {
		s.waiting.Store(nil)
		close(active.done)
	}()
	if s.direct != nil {
		cancel := context.AfterFunc(ctx, func() { s.direct.Close() })
		defer cancel()
		err = s.direct.WriteEnvelope(out)
	} else if s.wss != nil {
		err = s.wss.SendRelay(s.host, out)
	} else {
		return r, manageipc.ErrAccessDenied
	}
	if err != nil {
		return r, err
	}
	r.Code = "ok"
	if s.ended {
		return r, nil
	}
	for ctx.Err() == nil {
		var e rendezvous.Envelope
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-s.done:
			return r, errManagedUnavailable
		case e = <-active.response:
		}
		if !s.accept(out, e) {
			continue
		}
		// Match rendezvous' wire encoding. The signature covers the exact
		// payload, including {} on a legacy read-only READY.
		raw, err := wirejson.Marshal(e)
		if err != nil {
			return r, err
		}
		r.Body.Page = []manageipc.Projection{{ID: s.route, Status: string(raw), Revision: e.Epoch}}
		return r, nil
	}
	return r, ctx.Err()
}
