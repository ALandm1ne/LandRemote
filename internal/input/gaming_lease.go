package input

import (
	"crypto/rand"
	"encoding/binary"
	"sync/atomic"
	"time"
)

const (
	gameLifetime          = 150 * time.Millisecond
	gamePrepareTimeout    = 2 * time.Second
	GameChallengeInterval = 40 * time.Millisecond
)

// GameDevice must obtain the single-use claim after all platform checks,
// immediately before issuing the native batch. It must retain uncertain Downs
// for ReleaseAll. Neither method may re-enter Host.
type GameDevice interface {
	Device
	GameInputHealthy() bool
	ApplyGameBatch(move, edge Event, claim func() bool) error
}

// GameOptions is supplied by the local paired session owner after approval.
// Verify must be a nonblocking lookup in the owner's verified history, bound
// to this capture and fixed presentation generations. Return the original
// acquisition time of successfully sent new content, never a replay time.
// MouseHz == 0 requests pad-only. Each root owns a fresh pad manager.
type GameOptions struct {
	MouseHz  uint16
	Gain     GameGain
	Gamepads *GamepadManager
	Verify   func(tagEpoch uint64, p GameProof) (acquired time.Time, valid bool)
}

type GameRef struct {
	LeaseID, Generation, Q uint64
	Proof                  GameProof
}

type gameChallenge struct {
	q         uint64
	until     time.Time
	confirmed bool
}

// GameSession belongs to a single mode generation. Host.mu protects its
// protocol state and Host.held. The device and pad owners can observe a
// revocation without taking that lock.
type GameSession struct {
	host                    *Host
	options                 GameOptions
	id, epoch               uint64
	started, deadline, wake time.Time
	timer                   Timer
	challenges              [4]gameChallenge
	issued, confirmed       uint64
	lastChallenge           time.Time
	gate                    MobileGate
	activeUntil             atomic.Int64 // elapsed nanoseconds from started, zero while preparing
	mouse                   mouseState
	// Only the single in-flight device owner accesses these fields.
	claim       func() bool
	submitUntil time.Time
	claimed     bool
}

// PrepareGame is a local control operation, never dispatched from MsgView.
// Even an already presented desktop must cross a fresh presentation barrier.
func (h *Host) PrepareGame(o GameOptions) (*GameSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	if !h.eligible() || !h.ready || h.game != nil || h.mobile != nil || h.view.Mode != Desktop || o.Verify == nil {
		return nil, ErrPaused
	}
	if o.MouseHz == 0 {
		if o.Gamepads == nil || o.Gain != (GameGain{}) {
			return nil, ErrEvent
		}
	} else {
		if (o.MouseHz != 500 && o.MouseHz != 1000) || !o.Gain.Valid() {
			return nil, ErrEvent
		}
		if dev, ok := h.device.(GameDevice); !ok || !dev.GameInputHealthy() {
			return nil, ErrDevice
		}
	}
	// Bound the per-connection non-reuse ledger and never carry a tag into
	// another control epoch. Exhaustion requires a new connection.
	if len(h.gameIDs) >= 4096 || uint32(h.last.Epoch) >= ^uint32(0)-1 {
		return nil, ErrPaused
	}
	var b [8]byte
	rand.Read(b[:])
	id := binary.BigEndian.Uint64(b[:])
	if _, used := h.gameIDs[id]; used || id == 0 {
		return nil, ErrPaused
	}
	if h.gameIDs == nil {
		h.gameIDs = make(map[uint64]struct{})
	}
	h.gameIDs[id] = struct{}{}

	h.barrier()
	h.restoreLocks()
	if o.MouseHz != 0 && !h.device.(GameDevice).GameInputHealthy() {
		h.granted = false
		return nil, ErrDevice
	}
	now := h.clock.Now()
	s := &GameSession{host: h, options: o, id: id, epoch: h.last.Epoch, started: now, deadline: now.Add(gamePrepareTimeout)}
	s.mouse.segment = 1
	s.claim = func() bool {
		if !h.clock.Now().Before(s.submitUntil) || !s.gate.Claim() {
			return false
		}
		s.claimed = true
		return true
	}
	h.game, h.view.Mode = s, Game
	s.arm(now)
	return s, nil
}

// Identity supplies Prepared. The fresh input epoch also identifies the mode
// generation. A slot generation is independent of this generation.
func (s *GameSession) Identity() (leaseID, generation, tagEpoch uint64) {
	return s.id, s.epoch, s.epoch
}

func (s *GameSession) matches(r GameRef) bool {
	return r.LeaseID == s.id && r.Generation == s.epoch
}

// Close is idempotent. A delayed close on a retired object cannot release a
// later session's controls. No network acknowledgement is required.
func (s *GameSession) Close() {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.game == s {
		h.barrier()
	}
}

// Called with Host.mu held by every invalidation path. A native call already
// issued owns cleanup until it returns. No new device user can enter meanwhile.
func (h *Host) stopGame() {
	s := h.game
	s.gate.Close()
	h.game, h.view.Mode = nil, Desktop
	if s.timer != nil {
		s.timer.Stop()
	}
	// The common gate has already stopped pad reports. Release the keyboard
	// and mouse before waiting for any driver removal or notification I/O.
	if len(h.held) != 0 && !h.gameBusy {
		h.device.ReleaseAll()
		if !h.device.(GameDevice).GameInputHealthy() {
			h.seen.DeviceFailed, h.granted = true, false
		}
	}
	clear(h.held)
	if s.options.Gamepads != nil && s.options.Gamepads.Revoke() != nil {
		h.seen.DeviceFailed = true
	}
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *GameSession) ends() time.Time {
	return s.mouse.deadline(s.deadline)
}

// Timers only wake the owner. Admission and submission recheck the original
// deadlines so a late timer or an ordinary heartbeat cannot revive a lease.
func (s *GameSession) arm(now time.Time) {
	due := s.ends()
	if s.timer != nil {
		if !due.Before(s.wake) {
			return
		}
		s.timer.Stop()
	}
	s.wake = due
	h := s.host
	s.timer = h.clock.AfterFunc(due.Sub(now), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.game != s || s.wake != due {
			return
		}
		s.timer = nil
		now := h.clock.Now()
		if s.live(now) {
			s.arm(now)
		}
	})
}

func (s *GameSession) live(now time.Time) bool {
	h := s.host
	if h.game != s {
		return false
	}
	if !now.Before(s.ends()) || h.ready && !now.Before(h.deadline) {
		h.barrier()
		return false
	}
	return true
}

// Challenge records the host's outbound reliable sequence at issuance.
func (s *GameSession) Challenge(q uint64) error {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if !s.live(now) {
		return ErrPaused
	}
	if q <= s.issued || s.issued != 0 && now.Sub(s.lastChallenge) < GameChallengeInterval {
		return ErrEvent
	}
	for i, c := range s.challenges {
		if c.q == 0 || !now.Before(c.until) {
			s.challenges[i] = gameChallenge{q: q, until: now.Add(gameLifetime)}
			s.issued, s.lastChallenge = q, now
			return nil
		}
	}
	return ErrPaused
}

// evidence combines the ordinary presentation with the independent game
// challenge and the actual age of this specific AU. Called under Host.mu.
func (s *GameSession) evidence(q uint64, p GameProof, now time.Time, proving bool) (*gameChallenge, time.Time, bool) {
	h := s.host
	if !h.ready || p.PresentID == 0 || p.AUSeq == 0 || p.TagSerial == 0 ||
		p.TagSerial > h.last.Serial || p.TagProof != h.last.Proof {
		return nil, time.Time{}, false
	}
	for i := range s.challenges {
		c := &s.challenges[i]
		if c.q != q || q == 0 || c.confirmed == proving || !now.Before(c.until) {
			continue
		}
		acquired, ok := s.options.Verify(s.epoch, p)
		until := earlier(c.until, acquired.Add(gameLifetime))
		if !ok || acquired.Before(s.started) || acquired.After(now) || !now.Before(until) {
			break
		}
		return c, earlier(h.deadline, until), true
	}
	return nil, time.Time{}, false
}

// Prove is called by the ordered reader after verifying the stable binding
// and before sending Permit. No fast report or duplicate can renew the root.
func (s *GameSession) Prove(r GameRef) error {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if !s.matches(r) || !s.live(now) {
		return ErrPaused
	}
	if r.Q <= s.confirmed || s.mouse.count != 0 {
		return ErrEvent
	}
	c, until, ok := s.evidence(r.Q, r.Proof, now, true)
	if !ok {
		return ErrFrame
	}
	c.confirmed, s.confirmed, s.deadline = true, r.Q, until
	s.activeUntil.Store(int64(until.Sub(s.started)))
	s.arm(now)
	return nil
}

// GamepadAllowed is the final lock-free root check used by the device owner.
// A separately approved slot and a live sample deadline are still required.
func (s *GameSession) GamepadAllowed(leaseID uint64) bool {
	return s.options.Gamepads != nil && leaseID == s.id &&
		s.host.clock.Now().Sub(s.started) < time.Duration(s.activeUntil.Load()) && !s.gate.Closed()
}

func (s *GameSession) CheckGamepad(leaseID, q uint64, p GameProof) (time.Time, error) {
	h := s.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if leaseID != s.id || s.options.Gamepads == nil || !s.live(now) {
		return time.Time{}, ErrPaused
	}
	_, until, ok := s.evidence(q, p, now, false)
	if !ok {
		return time.Time{}, ErrFrame
	}
	return earlier(s.deadline, until), nil
}
