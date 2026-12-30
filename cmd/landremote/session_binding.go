package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/rendezvous"
)

type PairGen struct {
	DeviceID, Role string
	PublicHash     [32]byte
	PairedAtUnix   int64
	RevokedEpoch   uint64
}

func generationOf(r rendezvous.PeerRecord) PairGen {
	pub, _ := r.PublicKey() // callers use records from CheckAllowed
	return PairGen{r.DeviceID, r.Role, sha256.Sum256(pub), r.PairedAt, r.RevokedEpoch}
}

// One reference identifies the actual local receive object. Several server
// profiles may use the same socket, but never two different media policies
// for the same peer on that socket.
type signalEntry struct {
	key    string
	source uint64
	direct *rendezvous.DirectConn
	server *rendezvous.Client
	closed atomic.Bool
}

func (e *signalEntry) live() bool {
	return e != nil && !e.closed.Load() && (e.direct != nil || e.server != nil && e.server.Connected())
}
func (e *signalEntry) send(peer string, env rendezvous.Envelope) error {
	if !e.live() {
		return errDirectDial
	}
	if e.direct != nil {
		return e.direct.WriteEnvelope(env)
	}
	return e.server.SendRelay(peer, env)
}
func (e *signalEntry) closeDirect() {
	if e != nil && e.direct != nil && !e.closed.Swap(true) {
		e.direct.Abort()
	}
}

type controlReturnRef struct {
	entry *signalEntry
	until time.Time
}

type SessionBinding struct {
	ID                uint64
	PeerID, SessionID string
	Pair              PairGen
	CapLimit          rendezvous.VideoHello
	HighWaterEpoch    uint64
	Terminated        bool
	ControlReturn     *controlReturnRef
	ActiveAttempt     *AttemptLease

	mu sync.Mutex
	// Serial admission is a reservation, never a mutex held across a dial.
	preparing     chan struct{}
	cancelPrepare context.CancelFunc
	contaminated  uint64
	terminalErr   error
	helloDigest   [32]byte
	baselineReady bool
	baselineEpoch uint64
}

// Called under s.mu before a HELLO may replace any live media. Only the
// original capability offer may be retried. A verified non-baseline codec
// permits a single transition, including retries of that same request.
func (s *SessionBinding) admitHelloLocked(env rendezvous.Envelope, inbound bool) error {
	digest := sha256.Sum256(env.Payload)
	old := s.ActiveAttempt
	if env.Epoch == 1 && env.Attempt != videoBaselineAttempt {
		if s.HighWaterEpoch > 1 || old != nil && s.helloDigest == ([32]byte{}) {
			return rendezvous.ErrStaleEpoch
		}
		if s.helloDigest == ([32]byte{}) {
			var caps rendezvous.VideoHello
			if json.Unmarshal(env.Payload, &caps) != nil || !caps.Video {
				return errSignalConfig
			}
			s.CapLimit, s.helloDigest = caps, digest
		}
		if digest != s.helloDigest {
			return rendezvous.ErrBadSignature
		}
		return nil
	}
	if old == nil || env.Attempt != videoBaselineAttempt || env.Epoch <= 1 || digest != s.helloDigest || !s.CapLimit.Video {
		return rendezvous.ErrStaleEpoch
	}
	if s.baselineEpoch == env.Epoch && old.MediaEpoch == env.Epoch && s.HighWaterEpoch == env.Epoch {
		return nil
	}
	if old.Stage < rendezvous.CommitMediaVerified || old.MediaEpoch != s.HighWaterEpoch ||
		env.Epoch != old.MediaEpoch+1 || inbound && !s.baselineReady || s.baselineEpoch != 0 && s.baselineEpoch != env.Epoch {
		return rendezvous.ErrStaleEpoch
	}
	s.baselineEpoch = env.Epoch
	return nil
}

func (a *AttemptLease) done() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.ctx.Done()
}

type AttemptLease struct {
	Session                                *SessionBinding
	MediaEpoch, RouteGen, NetworkGen       uint64
	AppliedRevision, ProfileID, EndpointID string
	Kind                                   rendezvous.PathPriority
	Plan                                   RoutePlan
	ApprovedEgress                         EgressBinding
	Stage                                  rendezvous.CommitStage
	AuthGate                               *EpochAuthGate

	entry     *signalEntry
	store     *localPeerStore
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (a *AttemptLease) advance(stage rendezvous.CommitStage) {
	a.Session.mu.Lock()
	a.Stage = max(a.Stage, stage)
	if stage >= rendezvous.CommitDirectReqWriteStarted {
		a.Session.contaminated = max(a.Session.contaminated, a.MediaEpoch)
	}
	a.Session.mu.Unlock()
}

func (a *AttemptLease) revoke(reason string) {
	if a == nil {
		return
	}
	a.closeOnce.Do(func() {
		a.AuthGate.Revoke(reason)
		if a.cancel != nil {
			a.cancel()
		}
	})
}

func (s *SessionBinding) current() *AttemptLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Terminated {
		return nil
	}
	return s.ActiveAttempt
}

func (a *AttemptLease) valid() bool {
	return a != nil && a.Session.current() == a && a.ctx.Err() == nil && !a.AuthGate.Revoked() && a.NetworkGen == networkGeneration()
}

func (s *SessionBinding) matches(epoch, gen uint64, pair PairGen) bool {
	a := s.current()
	return a != nil && a.MediaEpoch == epoch && a.RouteGen == gen && s.Pair == pair && a.valid()
}

func (s *SessionBinding) terminate(reason string) {
	s.mu.Lock()
	s.Terminated = true
	a, old, cancel := s.ActiveAttempt, s.ControlReturn, s.cancelPrepare
	s.ActiveAttempt, s.ControlReturn = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a != nil {
		a.revoke(reason)
		a.entry.closeDirect()
	}
	if old != nil {
		old.entry.closeDirect()
	}
}

// Only an already authenticated, time-limited path may carry terminal
// traffic. No call here can start a new dial.
func (s *SessionBinding) returnEntry(now time.Time) *signalEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Terminated {
		return nil
	}
	if a := s.ActiveAttempt; a != nil && a.entry.live() {
		return a.entry
	}
	if r := s.ControlReturn; r != nil && now.Before(r.until) && r.entry.live() {
		return r.entry
	}
	return nil
}

func (s *SessionBinding) advanceFloor(epoch uint64) {
	s.mu.Lock()
	s.HighWaterEpoch = max(epoch, s.HighWaterEpoch)
	s.mu.Unlock()
}

// Called by the media loop after verifying the envelope. A replayed control
// must have no side effects, even if it arrived via another permitted entry.
func consumeSessionNonce(client signalTransport, guard *rendezvous.ReplayGuard, m rendezvous.RelayMessage, now time.Time) error {
	env := m.Envelope
	if err := guard.CheckNonce(m.From, env.SessionID, env.Nonce, now); err != nil {
		return err
	}
	c := coordinatorFor(client)
	if c == nil {
		return nil
	}
	a := c.active(directKey{m.From, env.SessionID})
	if a == nil || m.BindingID != a.Session.ID {
		return rendezvous.ErrSessionClosed
	}
	switch env.Kind {
	case rendezvous.KindBye:
		a.Session.terminate("peer_bye")
	case rendezvous.KindStale:
		a.Session.advanceFloor(env.Epoch)
	default:
		if !a.valid() || a.RouteGen != m.RouteGen {
			return rendezvous.ErrStaleEpoch
		}
	}
	return nil
}

func (s *SessionBinding) fail(a *AttemptLease, err error) {
	s.mu.Lock()
	if s.ActiveAttempt != a || s.terminalErr != nil {
		s.mu.Unlock()
		return
	}
	s.terminalErr = err
	s.mu.Unlock()
	s.terminate("transport_failure")
}

// The session loop remains the sole nonce consumer. Retiring an attempt
// never replaces that loop's replay guard.
func activateMedia(ep endpoint) bool {
	a := ep.attemptLease()
	if a == nil {
		return true
	}
	// Re-read the grant after asynchronous Gather and DTLS. Never hold
	// the activation lock while consulting the credential store.
	if a.store != nil {
		current, _, err := a.store.resolve(a.Session.PeerID, a.Session.Pair.Role)
		if err != nil || generationOf(current) != a.Session.Pair {
			a.Session.fail(a, rendezvous.ErrPeerRevoked)
			return false
		}
	}
	if !a.valid() || !a.AuthGate.TryActivate(a.MediaEpoch, a.RouteGen, a.Session.Pair, nil) {
		return false
	}
	a.advance(rendezvous.CommitMediaVerified)
	return a.valid()
}

func mediaAuthorized(ep endpoint) bool {
	a := ep.attemptLease()
	return a == nil || a.valid() && a.AuthGate.Active()
}

func bindMediaContext(parent context.Context, ep endpoint) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if a := ep.attemptLease(); a != nil {
		stop := context.AfterFunc(a.ctx, cancel)
		return ctx, func() { stop(); a.revoke("media_closed"); cancel() }
	}
	return ctx, cancel
}
