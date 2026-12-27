package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"landremote/internal/rendezvous"
)

const (
	defaultDebounceWindow    = 600 * time.Millisecond
	defaultFallbackPoll      = 2 * time.Second
	defaultHeartbeatInterval = 2 * time.Second
	defaultHeartbeatTimeout  = 6 * time.Second
	defaultOfferTimeout      = 15 * time.Second
)

// endpointWatcher monitors approved local address changes via OS notifications
// plus fallback polling, requiring two consistent samples separated by
// debounceWindow before reporting an endpoint change (DSH P0-2).
type endpointWatcher struct {
	sample         func(context.Context) (endpoint, error)
	debounceWindow time.Duration
	pollInterval   time.Duration
	changes        chan endpoint
	onAvailable    func(previous, current netip.Addr) // also runs during WaitConnected
	onWithdraw     func()
}

func newEndpointWatcher(sample func(context.Context) (endpoint, error), debounceWindow, pollInterval time.Duration) *endpointWatcher {
	if debounceWindow <= 0 {
		debounceWindow = defaultDebounceWindow
	}
	if pollInterval <= 0 {
		pollInterval = defaultFallbackPoll
	}
	return &endpointWatcher{
		sample:         sample,
		debounceWindow: debounceWindow,
		pollInterval:   pollInterval,
		changes:        make(chan endpoint, 4),
	}
}

func (w *endpointWatcher) Changes() <-chan endpoint { return w.changes }

// Legacy consumers opt into a withdrawal event so a previously published
// endpoint cannot stay live while a replacement is being sampled.
func (w *endpointWatcher) withdraw() {
	for {
		select {
		case <-w.changes:
		default:
			w.changes <- endpoint{}
			return
		}
	}
}

func (w *endpointWatcher) Run(ctx context.Context, initial endpoint, osNotify <-chan struct{}) {
	stable := initial
	lastIP := initial.IP
	var hasPending bool
	var pending endpoint
	var pendingTimer *time.Timer
	var pendingC <-chan time.Time

	stopPending := func() {
		hasPending = false
		if pendingTimer != nil {
			if !pendingTimer.Stop() {
				select {
				case <-pendingTimer.C:
				default:
				}
			}
			pendingTimer = nil
			pendingC = nil
		}
	}
	defer stopPending()

	check := func(fromDebounce bool) {
		cur, err := w.sample(ctx)
		if err != nil || !cur.IP.IsValid() {
			// Withdraw authorization now. Only publication of a replacement
			// endpoint is debounced, including recovery on the same address.
			if w.onWithdraw != nil && stable.IP.IsValid() {
				stable = endpoint{}
				w.onWithdraw()
			}
			cur = endpoint{}
		}
		if sameEndpoint(cur, stable) {
			stopPending()
			return
		}
		samePending := hasPending && sameEndpoint(cur, pending)
		if fromDebounce && samePending {
			stable = cur
			stopPending()
			if !cur.IP.IsValid() {
				return
			}
			if !cur.IP.IsUnspecified() {
				if w.onAvailable != nil {
					w.onAvailable(lastIP, cur.IP)
				}
				lastIP = cur.IP
			}
			select {
			case w.changes <- cur:
			default:
				// Replace stale queued update with latest confirmed endpoint.
				select {
				case <-w.changes:
				default:
				}
				select {
				case w.changes <- cur:
				default:
				}
			}
			return
		}
		if !samePending {
			stopPending()
			hasPending = true
			pending = cur
			pendingTimer = time.NewTimer(w.debounceWindow)
			pendingC = pendingTimer.C
		}
	}

	poll := time.NewTicker(w.pollInterval)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-osNotify:
			check(false)
		case <-poll.C:
			check(false)
		case <-pendingC:
			pendingTimer = nil
			pendingC = nil
			check(true)
		}
	}
}

// extractVerifiedLANPeer validates an E2E-signed SDP payload: it must contain a
// DTLS SHA-256 fingerprint and at least one UDP4 host candidate, all pointing to
// a single eligible LAN IPv4 address (DSH P0-7).
func extractVerifiedLANPeer(sdp string, localIP netip.Addr, allowLoopback bool) (netip.Addr, error) {
	var peerIP netip.Addr
	candCount := 0
	hasDTLS := false
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "a=fingerprint:sha-256 ") && len(line) > len("a=fingerprint:sha-256 ")+20 {
			hasDTLS = true
			continue
		}
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		c, err := ice.UnmarshalCandidate(strings.TrimPrefix(line, "a=candidate:"))
		if err != nil {
			return netip.Addr{}, errors.New("candidate: malformed SDP candidate")
		}
		if c.Type() != ice.CandidateTypeHost || c.NetworkType() != ice.NetworkTypeUDP4 || c.Port() <= 0 || c.Port() > 65535 {
			return netip.Addr{}, errors.New("candidate: non-UDP4 or non-host candidate rejected")
		}
		ip, err := netip.ParseAddr(c.Address())
		if err != nil || !ip.Is4() {
			return netip.Addr{}, errors.New("candidate: invalid IPv4 address")
		}
		if allowLoopback {
			if !ip.IsPrivate() && !ip.IsLoopback() {
				return netip.Addr{}, errors.New("candidate: non-private address rejected")
			}
		} else {
			if !ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				return netip.Addr{}, errors.New("candidate: outside private IPv4 LAN policy")
			}
			if ip == localIP {
				return netip.Addr{}, errors.New("candidate: peer address equals local address")
			}
		}
		if !peerIP.IsValid() {
			peerIP = ip
		} else if peerIP != ip {
			return netip.Addr{}, errors.New("candidate: multiple peer IPv4 addresses in SDP")
		}
		candCount++
	}
	if !hasDTLS {
		return netip.Addr{}, errors.New("candidate: missing DTLS SHA-256 fingerprint in signed SDP")
	}
	if candCount == 0 || !peerIP.IsValid() {
		return netip.Addr{}, errors.New("candidate: no eligible UDP4 host candidate")
	}
	return peerIP, nil
}

func localAppVersion() rendezvous.AppVersion {
	return rendezvous.AppVersion(strings.TrimPrefix(currentAppVersion(), "v"))
}

// p0Link runs a verified UDP P0 data channel (bidirectional 4 KiB
// SHA-256 verification followed by periodic keepalive heartbeats).
type p0Link struct {
	peerVersion rendezvous.AppVersion
	proof       chan rendezvous.PathPayload
	pc          *webrtc.PeerConnection
	closePeer   func()
	cancel      context.CancelFunc
	done        chan error
	verifiedCh  chan result
	tearDownOne sync.Once
	onTearDown  func(reason string)
}

func (l *p0Link) TearDown(reason string) {
	l.tearDownOne.Do(func() {
		l.peerVersion = ""
		if l.onTearDown != nil {
			l.onTearDown(reason)
		}
		l.cancel()
		l.closePeer()
	})
}

func (l *p0Link) Wait() error {
	return <-l.done
}

type p0LinkConfig struct {
	peerVersion       rendezvous.AppVersion
	sendProof         func(rendezvous.PathPayload) error
	proof             <-chan rendezvous.PathPayload
	Controller        bool
	LocalEP           endpoint
	PeerIP            netip.Addr
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	NewPeer           func(endpoint) (*webrtc.PeerConnection, func(), error)
	OnTearDown        func(reason string)
}

// startP0Link prepares a fresh PeerConnection, returning the gathered local SDP
// (for controller OFFER) or accepting remoteOffer and returning local ANSWER SDP.
func prepareP0Offer(ctx context.Context, cfg p0LinkConfig) (*webrtc.PeerConnection, func(), *webrtc.DataChannel, string, error) {
	newPeer := cfg.NewPeer
	if newPeer == nil {
		newPeer = func(ep endpoint) (*webrtc.PeerConnection, func(), error) { return lanPeer(ep) }
	}
	pc, closePeer, err := newPeer(cfg.LocalEP)
	if err != nil {
		return nil, nil, nil, "", err
	}
	dc, err := pc.CreateDataChannel(label, nil)
	if err != nil {
		closePeer()
		return nil, nil, nil, "", err
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		closePeer()
		return nil, nil, nil, "", err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		closePeer()
		return nil, nil, nil, "", err
	}
	select {
	case <-cfg.LocalEP.attemptLease().done():
		closePeer()
		return nil, nil, nil, "", ErrEgressUnverified
	case <-ctx.Done():
		closePeer()
		return nil, nil, nil, "", ctx.Err()
	case <-done:
	}
	full := pc.LocalDescription()
	if full == nil {
		closePeer()
		return nil, nil, nil, "", errors.New("signaling: missing local offer")
	}
	if err := cfg.LocalEP.checkLocal(full.SDP); err != nil {
		closePeer()
		return nil, nil, nil, "", err
	}
	return pc, closePeer, dc, full.SDP, nil
}

func startP0Link(parent context.Context, pc *webrtc.PeerConnection, closePeer func(), dcInit *webrtc.DataChannel, cfg p0LinkConfig) *p0Link {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = defaultHeartbeatTimeout
	}
	ctx, cancel := bindMediaContext(parent, cfg.LocalEP)
	link := &p0Link{
		peerVersion: cfg.peerVersion,
		pc:          pc,
		closePeer:   closePeer,
		cancel:      cancel,
		done:        make(chan error, 1),
		verifiedCh:  make(chan result, 1),
		onTearDown:  cfg.OnTearDown,
	}

	link.proof = make(chan rendezvous.PathPayload, 1)
	cfg.proof = link.proof
	var pathVerified atomic.Bool
	linkEnd := make(chan error, 1)
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if !pathVerified.Load() {
			if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed {
				select {
				case linkEnd <- fmt.Errorf("media connection %s", st):
				default:
				}
			}
			return
		}
		if err := connectionFailure(st, pc.ICEConnectionState(), true); err != nil {
			select {
			case linkEnd <- err:
			default:
			}
		}
	})

	events := make(chan event, 16)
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
		d.OnClose(func() {
			if pathVerified.Load() {
				select {
				case linkEnd <- errLinkLost:
				default:
				}
			}
		})
	}
	if dcInit != nil {
		attach(dcInit)
	} else {
		pc.OnDataChannel(attach)
	}

	go func() {
		err := runP0LinkLoop(ctx, pc, cfg, events, linkEnd, &pathVerified, link.verifiedCh)
		link.TearDown("link_exit")
		link.done <- err
		close(link.done)
	}()
	return link
}

func runP0LinkLoop(
	ctx context.Context,
	pc *webrtc.PeerConnection,
	cfg p0LinkConfig,
	events <-chan event,
	linkEnd <-chan error,
	pathVerified *atomic.Bool,
	verifiedCh chan<- result,
) error {
	payload := make([]byte, payloadSize)
	if _, err := rand.Read(payload); err != nil {
		return err
	}
	hash := sha256.Sum256(payload)
	var own, other observation
	var dc *webrtc.DataChannel
	var checked, reported, handshaked bool
	var lastRx time.Time

	hbTick := time.NewTicker(cfg.HeartbeatInterval)
	defer hbTick.Stop()

	for {
		select {
		case err := <-linkEnd:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-hbTick.C:
			if !handshaked || dc == nil {
				continue
			}
			if time.Since(lastRx) > cfg.HeartbeatTimeout {
				return fmt.Errorf("%w (heartbeat timeout)", errLinkLost)
			}
			if err := dc.Send([]byte{4}); err != nil { // ping
				return fmt.Errorf("%w (heartbeat send)", errLinkLost)
			}
		case m := <-events:
			if m.dc.Label() != label || (dc != nil && m.dc != dc) {
				return errors.New("data verification: unexpected channel")
			}
			if m.opened {
				if dc != nil {
					return errors.New("data verification: duplicate open")
				}
				dc = m.dc
				var err error
				own, err = observe(pc, cfg.LocalEP, cfg.PeerIP)
				if err != nil {
					return err
				}
				if !own.selected.pinPair(pc.SCTP().Transport(), func(error) { _ = dc.Close() }, cfg.LocalEP.authGate()) {
					return errLinkLost
				}
				if own.Path != nil {
					if cfg.sendProof == nil {
						return errors.New("data verification: cannot send signed path")
					}
					if err := cfg.sendProof(*own.Path); err != nil {
						return err
					}
				}
				pathVerified.Store(true)
				lastRx = time.Now()
				if err := dc.Send(append([]byte{1}, payload...)); err != nil {
					return err
				}
				own.Sent = len(payload)
			} else {
				if len(m.data) < 1 || dc == nil {
					return errors.New("data verification: unexpected frame")
				}
				lastRx = time.Now()
				b := m.data[1:]
				switch m.data[0] {
				case 1:
					if len(b) != payloadSize || own.Received != 0 {
						return errors.New("data verification: invalid probe")
					}
					h := sha256.Sum256(b)
					if err := dc.Send(append([]byte{2}, h[:]...)); err != nil {
						return err
					}
					own.Received = len(b)
				case 2:
					if checked || subtle.ConstantTimeCompare(hash[:], b) != 1 {
						return errors.New("data verification: digest mismatch")
					}
					checked = true
				case 3:
					if other.Verified || json.Unmarshal(b, &other) != nil || !other.Verified {
						return errors.New("data verification: invalid peer receipt")
					}
				case 4: // heartbeat ping
					_ = dc.Send([]byte{5})
				case 5: // heartbeat pong
				default:
					return errors.New("data verification: unknown frame")
				}
			}
			if !reported && checked && own.Received == payloadSize {
				own.Verified = true
				b, err := json.Marshal(own)
				if err != nil {
					return err
				}
				if err := dc.Send(append([]byte{3}, b...)); err != nil {
					return err
				}
				reported = true
			}
			if !handshaked && reported && other.Verified {
				if !matchesPaired(cfg.LocalEP, own, other) {
					return errors.New("data verification: peer path or counters disagree")
				}
				// The signed observation must agree field-for-field with the
				// DTLS-protected receipt. Legacy host-only receipts remain reciprocal.
				if other.Path != nil {
					if cfg.proof == nil {
						return errors.New("data verification: unexpected WAN proof")
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(defaultOfferTimeout):
						return errors.New("data verification: signed path timeout")
					case signed := <-cfg.proof:
						if signed != *other.Path {
							return errors.New("data verification: conflicting signed path")
						}
					}
				}
				if !activateMedia(cfg.LocalEP) {
					return rendezvous.ErrPeerRevoked
				}
				handshaked = true
				lastRx = time.Now()
				var res result
				if cfg.Controller {
					res = result{Host: other, Controller: own}
				} else {
					res = result{Host: own, Controller: other}
				}
				select {
				case verifiedCh <- res:
				default:
				}
			}
		}
	}
}

// --- Paired Host State Machine ---

type PairedHostConfig struct {
	Identity          *rendezvous.Identity
	Store             *localPeerStore
	Client            signalTransport
	LocalIP           netip.Addr
	SampleEndpoint    func(context.Context) (endpoint, error)
	NewPeer           func(endpoint) (*webrtc.PeerConnection, func(), error)
	AllowLoopback     bool
	Redact            bool
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	PolicyPoll        time.Duration
	Out               io.Writer
	OnVerified        func(epoch uint64, peerID string, res result)
	OnTearDown        func(reason string)
	OnRejected        func(reason string)
	Now               func() time.Time
}

type activeHostSession struct {
	pair      PairGen
	peerID    string
	sessionID string
	epoch     uint64
	link      *p0Link
}

func RunPairedHost(ctx context.Context, cfg PairedHostConfig) error {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.PolicyPoll <= 0 {
		cfg.PolicyPoll = 1 * time.Second
	}
	if cfg.NewPeer == nil {
		cfg.NewPeer = func(ep endpoint) (*webrtc.PeerConnection, func(), error) { return lanPeer(ep) }
	}
	logf := func(format string, args ...any) {
		if cfg.Out != nil {
			fmt.Fprintf(cfg.Out, format+"\n", args...)
		}
	}
	reject := func(reason string) {
		if cfg.OnRejected != nil {
			cfg.OnRejected(reason)
		}
	}

	guard := mediaReplayGuard(cfg.Client)
	var active *activeHostSession
	var activeMu sync.Mutex

	clearActive := func(reason string) {
		activeMu.Lock()
		cur := active
		active = nil
		activeMu.Unlock()
		if cur != nil {
			cur.link.TearDown(reason)
		}
	}
	defer clearActive("host_exit")

	policyTick := time.NewTicker(cfg.PolicyPoll)
	defer policyTick.Stop()

	for {
		select {
		case <-ctx.Done():
			activeMu.Lock()
			cur := active
			activeMu.Unlock()
			if cur != nil {
				if bye, err := rendezvous.SignEnvelope(cfg.Identity, cur.peerID, rendezvous.KindBye, cur.sessionID, cur.epoch+1, 0, rendezvous.ByePayload{Reason: rendezvous.ByeLocalClose}, cfg.Now()); err == nil {
					_ = cfg.Client.SendRelay(cur.peerID, bye)
				}
			}
			return nil

		case <-policyTick.C:
			activeMu.Lock()
			cur := active
			activeMu.Unlock()
			if cur == nil {
				continue
			}
			if rec, _, err := cfg.Store.CheckAllowed(cur.peerID); err != nil || generationOf(rec) != cur.pair {
				guard.MarkTerminal(cur.peerID, cur.sessionID, cur.epoch+1)
				clearActive("local_revoked")
				if bye, sErr := rendezvous.SignEnvelope(cfg.Identity, cur.peerID, rendezvous.KindBye, cur.sessionID, cur.epoch+1, 0, rendezvous.ByePayload{Reason: rendezvous.ByeRevoked}, cfg.Now()); sErr == nil {
					_ = cfg.Client.SendRelay(cur.peerID, bye)
				}
				logf("host revoked peer=%s; session terminated fail-closed", rendezvous.ShortID(cur.peerID))
			}

		case msg := <-cfg.Client.Incoming():
			env := msg.Envelope
			rec, peerPub, err := cfg.Store.CheckAllowed(msg.From)
			if err != nil {
				reject("peer_not_allowed")
				continue // Silent drop: no oracle for unknown/revoked devices (DSH P0-5/P0-7).
			}
			if rec.Role != rendezvous.RoleController {
				reject("wrong_role")
				continue
			}
			if err := rendezvous.VerifyEnvelope(env, peerPub, msg.From, cfg.Identity.DeviceID, cfg.Now()); err != nil {
				reject("bad_envelope:" + err.Error())
				continue
			}

			switch env.Kind {
			case rendezvous.KindInputPath:
				activeMu.Lock()
				cur := active
				activeMu.Unlock()
				if cur != nil && cur.peerID == msg.From && cur.sessionID == env.SessionID && cur.epoch == env.Epoch &&
					consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
					cur.link.acceptProof(env)
				}
			case rendezvous.KindBye:
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					reject("bye_replay")
					continue
				}
				var bp rendezvous.ByePayload
				_ = json.Unmarshal(env.Payload, &bp)
				guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
				activeMu.Lock()
				match := active != nil && active.peerID == msg.From && active.sessionID == env.SessionID
				activeMu.Unlock()
				if match {
					clearActive("peer_bye_" + bp.Reason)
					logf("host session closed by peer=%s reason=%s", rendezvous.ShortID(msg.From), bp.Reason)
				}

			case rendezvous.KindOffer:
				curEpoch, err := guard.AcceptOffer(msg.From, env.SessionID, env.Epoch, env.Nonce, cfg.Now())
				if err != nil {
					if errors.Is(err, rendezvous.ErrStaleEpoch) {
						if stale, sErr := rendezvous.SignEnvelope(cfg.Identity, msg.From, rendezvous.KindStale, env.SessionID, curEpoch, 0, rendezvous.StalePayload{CurrentEpoch: curEpoch}, cfg.Now()); sErr == nil {
							_ = cfg.Client.SendRelay(msg.From, stale)
						}
					}
					reject("offer_" + err.Error())
					continue
				}
				var payload rendezvous.SDPPayload
				if json.Unmarshal(env.Payload, &payload) != nil || payload.SDP == "" {
					reject("empty_sdp")
					continue
				}
				localEP, err := mediaEndpoint(ctx, cfg.Client, rec, env.SessionID, env.Epoch, msg.RouteGen, true, cfg.SampleEndpoint, cfg.LocalIP, cfg.AllowLoopback)
				if err != nil {
					reject("local_adapter:" + err.Error())
					continue
				}
				peerIP, err := localEP.verifiedPeer(payload.SDP, cfg.AllowLoopback)
				if err != nil {
					reject("bad_candidate:" + err.Error())
					continue
				}
				// DSH P0-3 / P0-6: fail-closed teardown of previous link before creating new epoch link.
				clearActive("epoch_preempt")

				localEP.bindICEStore(filepath.Dir(cfg.Store.path))
				pc, closePeer, err := cfg.NewPeer(localEP)
				if err != nil {
					reject("peer_init:" + err.Error())
					continue
				}
				link := startP0Link(ctx, pc, closePeer, nil, p0LinkConfig{
					peerVersion:       payload.AppVersion,
					sendProof:         sendP0Proof(cfg.Client, cfg.Identity, msg.From, env.SessionID, env.Epoch, cfg.Now),
					Controller:        false,
					LocalEP:           localEP,
					PeerIP:            peerIP,
					HeartbeatInterval: cfg.HeartbeatInterval,
					HeartbeatTimeout:  cfg.HeartbeatTimeout,
					OnTearDown:        cfg.OnTearDown,
				})
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: payload.SDP}); err != nil {
					link.TearDown("bad_offer")
					reject("set_remote:" + err.Error())
					continue
				}
				ans, err := pc.CreateAnswer(nil)
				if err != nil {
					link.TearDown("create_answer")
					continue
				}
				gatherDone := webrtc.GatheringCompletePromise(pc)
				if err := pc.SetLocalDescription(ans); err != nil {
					link.TearDown("set_local")
					continue
				}
				sess := &activeHostSession{pair: generationOf(rec), peerID: msg.From, sessionID: env.SessionID, epoch: env.Epoch, link: link}
				activeMu.Lock()
				active = sess
				activeMu.Unlock()

				go func(s *activeHostSession) {
					defer func() {
						activeMu.Lock()
						if active == s {
							active = nil
						}
						activeMu.Unlock()
					}()
					select {
					case <-ctx.Done():
						s.link.TearDown("ctx_done")
						return
					case <-s.link.done:
						return
					case <-time.After(defaultOfferTimeout):
						s.link.TearDown("gather_timeout")
						return
					case <-gatherDone:
					}
					full := pc.LocalDescription()
					current, _, check := cfg.Store.CheckAllowed(s.peerID)
					activeMu.Lock()
					owned := active == s
					activeMu.Unlock()
					if !owned || check != nil || generationOf(current) != s.pair || full == nil || localEP.checkLocal(full.SDP) != nil {
						s.link.TearDown("gather_invalid")
						return
					}
					ans, err := rendezvous.SignEnvelope(cfg.Identity, s.peerID, rendezvous.KindAnswer, s.sessionID, s.epoch, env.Attempt, rendezvous.SDPPayload{AppVersion: localAppVersion(), SDP: full.SDP}, cfg.Now())
					if err != nil || cfg.Client.SendRelay(s.peerID, ans) != nil {
						s.link.TearDown("send_answer")
						return
					}
					select {
					case res := <-s.link.verifiedCh:
						if localEP.attemptLease() == nil {
							_ = cfg.Store.updateHint(rec, res.Host.Remote.Addr().String())
						}
						if cfg.Redact {
							logf("host verified peer=%s epoch=%d | %s", rendezvous.ShortID(s.peerID), s.epoch, res.redacted())
						} else {
							logf("host verified peer=%s epoch=%d | %s -> %s | %s", rendezvous.ShortID(s.peerID), s.epoch, res.Host.Local, res.Host.Remote, res.redacted())
						}
						if cfg.OnVerified != nil {
							cfg.OnVerified(s.epoch, s.peerID, res)
						}
					case <-s.link.done:
						return
					}
					err = s.link.Wait()
					if err != nil && ctx.Err() == nil {
						logf("host link ended peer=%s epoch=%d: %v (waiting for controller reconnect)", rendezvous.ShortID(s.peerID), s.epoch, err)
					}
				}(sess)

			default:
				reject("unexpected_kind")
			}
		}
	}
}

// --- Paired Controller State Machine ---

type PairedControllerConfig struct {
	Identity          *rendezvous.Identity
	Store             *localPeerStore
	PeerID            string
	Client            signalTransport
	LocalIP           netip.Addr
	SampleEndpoint    func(context.Context) (endpoint, error)
	OSNotify          <-chan struct{}
	NewPeer           func(endpoint) (*webrtc.PeerConnection, func(), error)
	AllowLoopback     bool
	Redact            bool
	DebounceWindow    time.Duration
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	OfferTimeout      time.Duration
	RetryBackoff      time.Duration
	Out               io.Writer
	OnConnected       func(epoch uint64, res result)
	OnTearDown        func(reason string)
	Now               func() time.Time
}

func RunPairedController(ctx context.Context, cfg PairedControllerConfig) error {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OfferTimeout <= 0 {
		cfg.OfferTimeout = defaultOfferTimeout
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 1 * time.Second
	}
	if cfg.NewPeer == nil {
		cfg.NewPeer = func(ep endpoint) (*webrtc.PeerConnection, func(), error) { return lanPeer(ep) }
	}
	logf := func(format string, args ...any) {
		if cfg.Out != nil {
			fmt.Fprintf(cfg.Out, format+"\n", args...)
		}
	}

	rec, peerPub, err := cfg.Store.CheckAllowed(cfg.PeerID)
	if err != nil {
		return err
	}
	if rec.Role != rendezvous.RoleHost {
		return fmt.Errorf("paired peer %s has role %q, expected host", rendezvous.ShortID(rec.DeviceID), rec.Role)
	}
	if !cfg.AllowLoopback {
		cfg.SampleEndpoint = profileSampler(cfg.Client, rec.DeviceID, cfg.SampleEndpoint, cfg.LocalIP)
	}
	cfg.Client.Watch(rec.DeviceID)

	sessionID, err := rendezvous.RandomHex(16)
	if err != nil {
		return err
	}
	var localEP endpoint
	watcher := newEndpointWatcher(cfg.SampleEndpoint, cfg.DebounceWindow, cfg.PollInterval)
	watcher.onWithdraw = watcher.withdraw
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	if coordinatorFor(cfg.Client) == nil {
		localEP, err = cfg.SampleEndpoint(ctx)
		if err != nil {
			return err
		}
		go watcher.Run(watchCtx, localEP, cfg.OSNotify)
	}

	guard := mediaReplayGuard(cfg.Client)
	var epoch uint64
	sendBye := func(reason string) {
		if bye, err := rendezvous.SignEnvelope(cfg.Identity, rec.DeviceID, rendezvous.KindBye, sessionID, epoch+1, 0, rendezvous.ByePayload{Reason: reason}, cfg.Now()); err == nil {
			_ = cfg.Client.SendRelay(rec.DeviceID, bye)
		}
	}

	backoff := cfg.RetryBackoff
	for {
		if ctx.Err() != nil {
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		var current rendezvous.PeerRecord
		if current, peerPub, err = cfg.Store.CheckAllowed(rec.DeviceID); err != nil || !samePair(rec, current) {
			sendBye(rendezvous.ByeRevoked)
			if err == nil {
				return rendezvous.ErrPeerRevoked
			}
			return err
		}
		if err := cfg.Client.WaitConnected(ctx); err != nil {
			if fatalSignalError(err) {
				return err
			}
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		epoch++
		localEP, err = mediaEndpoint(ctx, cfg.Client, rec, sessionID, epoch, 0, false, cfg.SampleEndpoint, cfg.LocalIP, cfg.AllowLoopback)
		if err != nil || !localEP.IP.IsValid() || localEP.IP.IsUnspecified() {
			localEP = endpoint{}
			if fatalSignalError(err) || errors.Is(err, errNoTURN) {
				return err
			}
			sleepContext(ctx, backoff)
			continue
		}
		localEP.bindICEStore(filepath.Dir(cfg.Store.path))
		pc, closePeer, dc, offerSDP, err := prepareP0Offer(ctx, p0LinkConfig{
			Controller: true,
			LocalEP:    localEP,
			NewPeer:    cfg.NewPeer,
		})
		if err != nil {
			if fatalSignalError(err) || errors.Is(err, errNoTURN) {
				return err
			}
			if ctx.Err() != nil {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			logf("controller epoch=%d local prepare failed: %v (retrying)", epoch, err)
			if !sleepContext(ctx, backoff) {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		offerEnv, err := rendezvous.SignEnvelope(cfg.Identity, rec.DeviceID, rendezvous.KindOffer, sessionID, epoch, 1, rendezvous.SDPPayload{AppVersion: localAppVersion(), SDP: offerSDP}, cfg.Now())
		if err != nil {
			closePeer()
			return err
		}
		if err := cfg.Client.SendRelay(rec.DeviceID, offerEnv); err != nil {
			closePeer()
			if fatalSignalError(err) {
				return err
			}
			if !sleepContext(ctx, backoff) {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// Wait for matching ANSWER, STALE, or terminal BYE.
		ansTimer := time.NewTimer(cfg.OfferTimeout)
		var answerSDP string
		var peerVersion rendezvous.AppVersion
		var terminalErr error
		var retryReason string
		for answerSDP == "" && terminalErr == nil && retryReason == "" {
			select {
			case <-ctx.Done():
				ansTimer.Stop()
				closePeer()
				sendBye(rendezvous.ByeLocalClose)
				return nil
			case newEP := <-watcher.Changes():
				localEP = newEP
				retryReason = "local_ip_changed"
			case <-localEP.attemptLease().done():
				retryReason = "lease_revoked"
			case <-ansTimer.C:
				retryReason = "answer_timeout"
			case msg := <-cfg.Client.Incoming():
				if msg.From != rec.DeviceID {
					continue
				}
				env := msg.Envelope
				if err := rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()); err != nil {
					continue
				}
				if env.SessionID != sessionID {
					continue
				}
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					continue
				}
				switch env.Kind {
				case rendezvous.KindBye:
					var bp rendezvous.ByePayload
					_ = json.Unmarshal(env.Payload, &bp)
					guard.MarkTerminal(rec.DeviceID, sessionID, env.Epoch)
					terminalErr = fmt.Errorf("session terminated by host (%s); auto-reconnect disabled", bp.Reason)
				case rendezvous.KindStale:
					var sp rendezvous.StalePayload
					if json.Unmarshal(env.Payload, &sp) == nil && sp.CurrentEpoch > epoch {
						epoch = sp.CurrentEpoch
					}
					retryReason = "stale_epoch"
				case rendezvous.KindAnswer:
					if env.Epoch != epoch {
						continue
					}
					var sp rendezvous.SDPPayload
					if json.Unmarshal(env.Payload, &sp) != nil || sp.SDP == "" {
						continue
					}
					answerSDP, peerVersion = sp.SDP, sp.AppVersion
				}
			}
		}
		ansTimer.Stop()

		if terminalErr != nil {
			closePeer()
			return terminalErr
		}
		if retryReason != "" {
			closePeer()
			if retryReason != "local_ip_changed" && retryReason != "stale_epoch" {
				if !sleepContext(ctx, backoff) {
					sendBye(rendezvous.ByeLocalClose)
					return nil
				}
			}
			continue
		}

		peerIP, err := localEP.verifiedPeer(answerSDP, cfg.AllowLoopback)
		if err != nil {
			closePeer()
			logf("controller epoch=%d rejected answer candidate: %v", epoch, err)
			if !sleepContext(ctx, backoff) {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}
		link := startP0Link(ctx, pc, closePeer, dc, p0LinkConfig{
			peerVersion:       peerVersion,
			sendProof:         sendP0Proof(cfg.Client, cfg.Identity, rec.DeviceID, sessionID, epoch, cfg.Now),
			Controller:        true,
			LocalEP:           localEP,
			PeerIP:            peerIP,
			HeartbeatInterval: cfg.HeartbeatInterval,
			HeartbeatTimeout:  cfg.HeartbeatTimeout,
			OnTearDown:        cfg.OnTearDown,
		})
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
			link.TearDown("bad_answer")
			if !sleepContext(ctx, backoff) {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// Wait for P0 path verification first (bounded by OfferTimeout).
		verifyTimer := time.NewTimer(cfg.OfferTimeout)
		var verified bool
		var verifyRetry bool
		for !verified && !verifyRetry && terminalErr == nil {
			select {
			case <-ctx.Done():
				verifyTimer.Stop()
				link.TearDown("local_close")
				sendBye(rendezvous.ByeLocalClose)
				return nil
			case res := <-link.verifiedCh:
				verified = true
				backoff = cfg.RetryBackoff
				if localEP.attemptLease() == nil {
					_ = cfg.Store.updateHint(rec, res.Controller.Remote.Addr().String())
				}
				prefix := "CONNECTED"
				if epoch > 1 {
					prefix = "RECONNECTED"
				}
				if cfg.Redact {
					logf("%s epoch=%d | %s", prefix, epoch, res.redacted())
				} else {
					logf("%s epoch=%d | %s -> %s | %s", prefix, epoch, res.Controller.Local, res.Controller.Remote, res.redacted())
				}
				if cfg.OnConnected != nil {
					cfg.OnConnected(epoch, res)
				}
			case err := <-link.done:
				if fatalSignalError(err) {
					return err
				}
				logf("controller epoch=%d direct path failed before verify: %v (retrying)", epoch, err)
				verifyRetry = true
			case newEP := <-watcher.Changes():
				localEP = newEP
				link.TearDown("ip_changed")
				verifyRetry = true
			case <-verifyTimer.C:
				link.TearDown("verify_timeout")
				verifyRetry = true
			case msg := <-cfg.Client.Incoming():
				env := msg.Envelope
				if msg.From != rec.DeviceID || env.SessionID != sessionID ||
					rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil ||
					consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				switch env.Kind {
				case rendezvous.KindInputPath:
					if env.Epoch == epoch {
						link.acceptProof(env)
					}
				case rendezvous.KindBye:
					var bp rendezvous.ByePayload
					_ = json.Unmarshal(env.Payload, &bp)
					guard.MarkTerminal(rec.DeviceID, sessionID, env.Epoch)
					link.TearDown("peer_bye_" + bp.Reason)
					terminalErr = fmt.Errorf("session terminated by host (%s); auto-reconnect disabled", bp.Reason)
				}
			}
		}
		verifyTimer.Stop()
		if terminalErr != nil {
			return terminalErr
		}
		if verifyRetry {
			if !sleepContext(ctx, backoff) {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// Connected steady state: signaling drops/reconnects do NOT tear down UDP media (DSH P0-4).
		for {
			select {
			case <-ctx.Done():
				link.TearDown("local_close")
				sendBye(rendezvous.ByeLocalClose)
				return nil
			case newEP := <-watcher.Changes():
				logf("controller detected physical IP change; reconnecting with epoch=%d", epoch+1)
				localEP = newEP
				link.TearDown("ip_changed")
				goto nextEpoch
			case err := <-link.done:
				if fatalSignalError(err) {
					return err
				}
				if ctx.Err() != nil {
					sendBye(rendezvous.ByeLocalClose)
					return nil
				}
				logf("controller epoch=%d link lost: %v; reconnecting", epoch, err)
				if !sleepContext(ctx, backoff) {
					sendBye(rendezvous.ByeLocalClose)
					return nil
				}
				goto nextEpoch
			case msg := <-cfg.Client.Incoming():
				if msg.From != rec.DeviceID {
					continue
				}
				env := msg.Envelope
				if rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil {
					continue
				}
				if env.SessionID != sessionID || consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				if env.Kind == rendezvous.KindBye {
					var bp rendezvous.ByePayload
					_ = json.Unmarshal(env.Payload, &bp)
					guard.MarkTerminal(rec.DeviceID, sessionID, env.Epoch)
					link.TearDown("peer_bye_" + bp.Reason)
					return fmt.Errorf("session terminated by host (%s); auto-reconnect disabled", bp.Reason)
				}
			}
		}
	nextEpoch:
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
