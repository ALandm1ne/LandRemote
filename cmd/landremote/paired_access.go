package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

const sasMinInterval = 2 * time.Second

var errSASRateLimited = errors.New("input: SAS request rate limited")

func sasDispatchResult(err error) string {
	var reason string
	switch {
	case err == nil:
		return "input: SAS request accepted"
	case errors.Is(err, inputwire.ErrRoute):
		reason = "channel or route not verified"
	case errors.Is(err, inputwire.ErrWire):
		reason = "invalid request"
	case errors.Is(err, input.ErrPaused):
		reason = "control or presentation unavailable"
	case errors.Is(err, errSASRateLimited):
		reason = "rate limited"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "service request timed out"
	default:
		reason = "service dispatch failed"
	}
	return "input: SAS request rejected: " + reason
}

// pairedHostInput.mu serializes authority changes, receipt issuance, and device
// dispatch. instance is pinned at admission; viewer identifies a verified SCTP path.
type pairedAccess struct {
	execution                             *revocationBarrier // immutable for the authenticated binding
	neutralizing                          atomic.Bool
	peer, instance, viewer                string
	session, desktop                      func() string
	paired                                func() bool
	policy                                func() (policyRow, bool)
	lastDesktop, policyGeneration         string
	state                                 hostaccess.State
	evidence                              hostaccess.Evidence
	policyWasAllowed, peerLost, exhausted bool
	capturePaused, deviceBlocked          bool
}

func (cfg PairedVideoHostConfig) desktopState() string {
	if cfg.Resident != nil {
		return cfg.Resident.desktopState()
	}
	if cfg.Fixture != nil && cfg.Source == "pattern" {
		return hostOrdinaryDesktop
	}
	return residentDesktopState()
}

func sameControllerPair(original, current rendezvous.PeerRecord) bool {
	return current.Role == rendezvous.RoleController && samePair(original, current)
}

func (h *pairedHostInput) configureAccess(cfg PairedVideoHostConfig, rec rendezvous.PeerRecord) {
	a := &h.access
	a.peer = rec.DeviceID
	if cfg.Resident != nil && cfg.Resident.execution != nil {
		a.execution = cfg.Resident.execution
		s := a.execution.Snapshot()
		a.instance = s.Session
		a.state.GrantDenyFloor = s.GrantDenyFloor
		a.peerLost = rec.Role != rendezvous.RoleController || rec.IsRevoked() || rec.DeviceID != s.Peer
		h.observeManagedLocked()
		return
	}
	a.session = hostLogonSession
	a.desktop = cfg.desktopState
	if cfg.Fixture != nil {
		// The local synthetic source and memory device have no OS logon.
		instance := rand.Text()
		a.session = func() string { return instance }
	}
	a.instance = a.session()
	a.paired = func() bool {
		record, _, err := cfg.Store.CheckAllowed(rec.DeviceID)
		return err == nil && sameControllerPair(rec, record)
	}
	readPolicy := h.policy.accessReader()
	a.policy = func() (policyRow, bool) {
		row, err := readPolicy()
		return row, err == nil && cfg.localControlAllowed()
	}
	row, available := a.policy()
	a.policyGeneration, a.policyWasAllowed = row.LastRevocation, available && !row.revoked()
	if !a.policyWasAllowed {
		h.denyLocked()
	}
}

func (h *pairedHostInput) invalidateLocked() {
	h.presentation = remotePresentation{}
	a := &h.access
	if !a.exhausted {
		a.state.Revision++
		a.exhausted = a.state.Revision == 0
	}
	if h.active != nil {
		h.releaseInputLocked(h.active, false)
	}
	a.evidence = hostaccess.Evidence{}
	h.inputTarget.Store(uint32(hostaccess.Unknown))
}

// A disconnect can be the first observation after lease expiry. Keep the
// old desktop target solely for synchronous cleanup of the active epoch.
// Remote actions still need an enabled snapshot and cannot enter under mu.
func (h *pairedHostInput) releaseInputLocked(ih *input.Host, disconnect bool) {
	if h.access.execution != nil && ih == h.active {
		h.access.neutralizing.Store(true)
		defer h.access.neutralizing.Store(false)
	}
	if h.mobile != nil && ih == h.active && (disconnect || h.access.evidence.Revision != 0 || h.revoked || h.access.peerLost || h.access.capturePaused) {
		h.mobile.revoke()
	}
	if disconnect {
		ih.Disconnect()
	} else {
		ih.Revoke()
	}
}

// The expected logon instance remains pinned across transport reconnects. The
// independently observed token, current pairing, policy and desktop form the grant.
func (h *pairedHostInput) observeLocked() string {
	a := &h.access
	if a.execution != nil {
		return h.observeManagedLocked()
	}
	if a.session == nil {
		return hostDesktopUnknown
	}
	session := a.session()
	desktop := a.desktop()
	kind := hostaccess.Unknown
	switch desktop {
	case hostOrdinaryDesktop:
		kind = hostaccess.UserDesktop
	case hostLoginScreen:
		kind = hostaccess.LoginScreen
	}
	if !a.paired() {
		a.peerLost = true
	}
	row, available := a.policy()
	generation, allowed := row.LastRevocation, available && !row.revoked()
	policyChanged := generation != a.policyGeneration || allowed != a.policyWasAllowed
	if !allowed || generation != a.policyGeneration {
		h.denyLocked()
	}
	grant := hostaccess.Grant{
		Binding: hostaccess.Binding{Peer: a.peer, Viewer: a.viewer, Session: session},
		Paired:  !a.peerLost, OrdinaryInput: allowed && !h.revoked,
		UnattendedLogin: !h.scope.OrdinaryOnly && available && row.loginAllowed() && !h.revoked,
	}
	if a.lastDesktop != desktop || a.state.Grant != grant || policyChanged {
		h.mobileDisplay.paused = false
		if policyChanged || a.lastDesktop != desktop || a.state.Grant.Binding.Session != session ||
			!grant.Paired || (kind == hostaccess.LoginScreen && !grant.UnattendedLogin) {
			h.hasRect = false
		}
		h.invalidateLocked()
		a.state.Desktop, a.state.Grant = kind, grant
		a.lastDesktop, a.policyGeneration, a.policyWasAllowed = desktop, generation, allowed
	}
	return desktop
}

// Managed input never invokes the standalone peer, policy or session readers.
// The authenticated snapshot pins their common generation for this connection.
func (h *pairedHostInput) observeManagedLocked() string {
	a := &h.access
	b := a.execution
	s := b.Snapshot()
	valid := b.now != nil && s.validAt(b.now()) && s.Peer == a.peer && s.Session == a.instance
	if !valid || !s.Paired {
		a.peerLost = true
	}
	kind, desktop := hostaccess.Unknown, hostDesktopUnknown
	if valid && !a.peerLost {
		kind = s.Desktop
		if kind == hostaccess.UserDesktop {
			desktop = hostOrdinaryDesktop
		} else {
			desktop = hostLoginScreen
		}
	}
	if a.peerLost || !s.Control || s.GrantDenyFloor != a.state.GrantDenyFloor {
		h.revoked = true
	}
	grant := hostaccess.Grant{
		Binding: hostaccess.Binding{Peer: a.peer, Viewer: a.viewer, Session: s.Session},
		Paired:  !a.peerLost, OrdinaryInput: !h.revoked, UnattendedLogin: !h.scope.OrdinaryOnly && !h.revoked && s.Login,
	}
	if a.lastDesktop != desktop || a.state.Grant != grant || a.state.LocalDenyFloor != s.GrantDenyFloor {
		if a.lastDesktop != desktop || h.revoked {
			h.hasRect = false
		}
		h.invalidateLocked()
		a.lastDesktop, a.state.Desktop, a.state.Grant = desktop, kind, grant
		a.state.LocalDenyFloor = s.GrantDenyFloor
	}
	return desktop
}

func (h *pairedHostInput) refreshAccess() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.observeLocked()
	if h.topologySwitching != nil || h.access.capturePaused && !h.revoked &&
		(state == hostOrdinaryDesktop || state == hostLoginScreen && h.access.state.Grant.UnattendedLogin) {
		return hostDesktopSwitching
	}
	return state
}

func (h *pairedHostInput) peerRemoved() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.access.peerLost
}

func (a *pairedAccess) allows(e hostaccess.Evidence) bool {
	if a.execution != nil && !a.execution.Allows(executeInput) {
		return false
	}
	switch a.state.Desktop {
	case hostaccess.UserDesktop:
		return a.state.Allows(e, hostaccess.RequestOrdinaryInput)
	case hostaccess.LoginScreen:
		return a.state.Allows(e, hostaccess.RequestLoginInput)
	default:
		return false
	}
}

func (h *pairedHostInput) installGrantLocked() {
	a := &h.access
	if h.topologySwitching != nil || h.active == nil || !h.hasRect {
		return
	}
	e := hostaccess.Evidence{
		Binding:        hostaccess.Binding{Peer: a.peer, Viewer: a.viewer, Session: a.instance},
		Revision:       a.state.Revision,
		GrantDenyFloor: a.state.GrantDenyFloor,
	}
	if a.allows(e) {
		if h.scope.OrdinaryOnly {
			if h.mobile == nil || a.execution != nil || a.state.Desktop != hostaccess.UserDesktop || !h.geometry.Valid() || h.mobile.execution.Closed() || h.active.EnableMobile(h.mobile.execution) != nil {
				return
			}
			h.mobile.source.observe(h.geometry, h.observedSource)
		}
		h.active.SelectCapture(h.rect, h.owner)
		h.active.Grant()
		a.evidence = e
		h.inputTarget.Store(uint32(a.state.Desktop))
	}
}

func (h *pairedHostInput) activateEpoch(ih *input.Host) { h.activateWithMobile(ih, nil) }
func (h *pairedHostInput) activateWithMobile(ih *input.Host, m *mobileGeneration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active != nil {
		h.releaseInputLocked(h.active, true)
		h.rememberLocked(h.active)
	}
	h.mobile = nil
	h.mobileDisplay = mobileDisplayBinding{}
	h.active = ih
	h.access.viewer = rand.Text()
	h.observeLocked()
	h.mobile = m
	if h.scope.Display && m != nil {
		h.mobileDisplay.transport = ih
		h.mobileDisplay.slot = m.slot
	}
	h.installGrantLocked()
}

func (h *pairedHostInput) endEpoch(ih *input.Host) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ih == nil {
		return
	}
	if h.matchesEpochLocked(ih) {
		h.releaseInputLocked(h.active, true)
		h.rememberLocked(h.active)
		h.active = nil
		h.mobile = nil
		// Disconnect closes the gate immediately, but held-edge cleanup
		// may still be running when display restoration starts.
		h.mobileDisplay = mobileDisplayBinding{slot: h.mobileDisplay.slot}
		h.access.viewer = ""
		h.access.state.Grant.Binding.Viewer = ""
		h.invalidateLocked()
	} else {
		h.releaseInputLocked(ih, true)
	}
}

func (h *pairedHostInput) needsSelection() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.observeLocked()
	eligible := h.access.state.Desktop == hostaccess.UserDesktop ||
		(h.access.state.Desktop == hostaccess.LoginScreen && h.access.state.Grant.UnattendedLogin)
	return !h.hasRect && !h.revoked && !h.access.peerLost && eligible
}

func (h *pairedHostInput) loginInputAllowed() bool {
	if h.scope.OrdinaryOnly {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.observeLocked()
	a := &h.access
	return h.topologySwitching == nil && a.state.Grant.UnattendedLogin && a.state.Grant.Paired && a.viewer != "" &&
		a.instance != "" && a.state.Grant.Binding.Session == a.instance
}

func (h *pairedHostInput) loginInputActive() bool {
	return h.authorizedDesktop() == hostaccess.LoginScreen
}

func (h *pairedHostInput) authorizedDesktop() hostaccess.Desktop {
	a := &h.access
	if a.execution != nil && !a.neutralizing.Load() && !a.execution.Allows(executeInput) {
		return hostaccess.Unknown
	}
	return hostaccess.Desktop(h.inputTarget.Load())
}

func (h *pairedHostInput) suspend() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.access.capturePaused && !h.hasRect {
		return
	}
	h.invalidateCaptureLocked()
}

func (h *pairedHostInput) invalidateCaptureLocked() {
	h.hasRect = false
	h.access.capturePaused = true
	h.invalidateLocked()
}

// Existing native selection callbacks attest only an ordinary desktop.
func (h *pairedHostInput) selected(r input.Rect, owner input.CursorOwner) error {
	return h.selectedDesktop(hostaccess.UserDesktop, r, owner)
}

func (h *pairedHostInput) selectedDesktop(captured hostaccess.Desktop, r input.Rect, owner input.CursorOwner) error {
	if h.scope.OrdinaryOnly {
		return h.selectedGeometry(captured, r, owner, input.Rect{Width: r.Width, Height: r.Height}, int(r.X+r.Width), int(r.Y+r.Height))
	}
	return h.selectCapture(captured, r, owner, media.SourceGeometry{})
}
func (h *pairedHostInput) selectCapture(captured hostaccess.Desktop, r input.Rect, owner input.CursorOwner, g media.SourceGeometry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.observeLocked()
	if h.revoked {
		return nil
	}
	if h.topologySwitching != nil || captured != h.access.state.Desktop || captured != hostaccess.UserDesktop &&
		(captured != hostaccess.LoginScreen || !h.access.state.Grant.UnattendedLogin) {
		return winmedia.ErrOrdinaryDesktopUnavailable
	}
	if h.scope.OrdinaryOnly {
		g.SourceRevision, g.DisplayRevision = h.geometry.SourceRevision+1, h.geometry.DisplayRevision+1
		if !g.Valid() || captured != hostaccess.UserDesktop {
			return winmedia.ErrOrdinaryDesktopUnavailable
		}
		h.geometry, h.observedSource = g, h.now()
	}
	h.rect, h.owner, h.hasRect = r, owner, true
	h.access.capturePaused = false
	h.invalidateLocked()
	if h.mobileDisplay.paused && !h.resumeMobileLocked() {
		h.hasRect = false
		return winmedia.ErrOrdinaryDesktopUnavailable
	}
	h.installGrantLocked()
	return nil
}

func (h *pairedHostInput) sharingRevision(station func() bool) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	// A sharing probe may be the first observer of a desktop or grant change.
	desktop := h.observeLocked()
	a := &h.access
	if (station != nil && !station()) || a.instance == "" || a.state.Grant.Binding.Session != a.instance {
		if h.hasRect {
			h.hasRect = false
			h.invalidateLocked()
		}
		return 0
	}
	if desktop != hostOrdinaryDesktop || a.capturePaused || !a.allows(a.evidence) ||
		(a.execution != nil && !a.execution.Allows(executeSharing)) {
		return 0
	}
	// Foreground, source and route revocations can precede desktop or
	// policy changes. Check them here as well as in the lease worker.
	if h.scope.OrdinaryOnly {
		m := h.mobile
		if !h.scope.FileTransfer || h.active == nil || m == nil || m.execution.Closed() ||
			!m.route() || m.source.reply(m.now(), 1).State != media.LeaseRunning {
			return 0
		}
	}
	return a.state.Revision
}

func (h *pairedHostInput) controlAvailable() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.access.allows(h.access.evidence)
}

func (h *pairedHostInput) issue() (winmedia.FrameTag, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.observeLocked()
	if h.access.deviceBlocked {
		// A rejected submission already neutralized the device and barred
		// old receipts. Only a newly issued frame can restore presentation.
		h.installGrantLocked()
		h.access.deviceBlocked = false
	}
	if h.active == nil || !h.access.allows(h.access.evidence) {
		return winmedia.FrameTag{}, false
	}
	f, ok := h.active.IssueFrame()
	if ok {
		if h.presentation.epoch != f.Epoch {
			h.presentation = remotePresentation{epoch: f.Epoch}
		}
		h.presentation.issued = f.Serial
	}
	if ok && h.scope.OrdinaryOnly {
		m := h.mobile
		if m == nil || m.execution.Closed() || m.source.reply(m.now(), 1).State != media.LeaseRunning {
			return winmedia.FrameTag{}, false
		}
		m.inputEpoch.Store(f.Epoch)
		if m.text != nil {
			m.focus.Associate(m.now(), f.Epoch, f.Serial)
		}
	}
	return winmedia.FrameTag(f), ok
}

func (h *pairedHostInput) inputActivity() time.Time {
	if ns := h.lastInputNano.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

func (h *pairedHostInput) dispatch(ih *input.Host, bound bool, m webrtc.DataChannelMessage) error {
	h.mu.Lock()
	if !bound || ih == nil || !h.matchesEpochLocked(ih) {
		if ih != nil && h.matchesEpochLocked(ih) && h.mobile != nil {
			h.mobileDisplay.paused = false
			h.mobile.revoke()
		}
		h.mu.Unlock()
		return inputwire.ErrRoute
	}
	h.observeLocked()
	if h.scope.OrdinaryOnly {
		gen := h.mobile
		view := len(m.Data) > 0 && m.Data[0] == inputwire.MsgView
		if h.scope.Display && gen != nil && h.mobileAuthorizedLocked() {
			ih = h.active
			if h.mobileDisplay.retired(m) {
				h.mu.Unlock()
				return nil
			}
			if view {
				if m.IsString || len(m.Data) != 3 || m.Data[1] != 1 || m.Data[2] != byte(input.Desktop) {
					h.mobileDisplay.paused, h.mobileDisplay.focused = false, false
					gen.revoke()
					h.mu.Unlock()
					return inputwire.ErrWire
				}
				h.mobileDisplay.focused = true
				if h.mobileDisplay.paused {
					h.mu.Unlock()
					return nil
				}
			}
		}
		allowed := h.access.execution == nil && h.access.state.Desktop == hostaccess.UserDesktop && !h.revoked && !h.access.peerLost && (view || h.access.allows(h.access.evidence))
		h.mu.Unlock()
		if gen == nil {
			return input.ErrPaused
		}
		if !allowed {
			gen.revoke()
			return input.ErrPaused
		}
		err := gen.dispatch(ih, m)
		if err != nil {
			// Dispatch may have raced a host-initiated fence outside mu.
			if h.scope.Display {
				h.mu.Lock()
				retired := (h.mobileDisplay.paused || gen != h.mobile) && (view || h.mobileDisplay.retired(m))
				if !retired {
					h.mobileDisplay.paused = false
				}
				h.mu.Unlock()
				if retired {
					return nil
				}
			}
			gen.revoke()
		} else if m.Data[0] == inputwire.MsgInput {
			h.lastInputNano.Store(time.Now().UnixNano())
		}
		return err
	}
	if len(m.Data) != 0 && m.Data[0] == inputwire.MsgSAS {
		send, err := h.authorizeSASLocked(ih, m)
		h.mu.Unlock()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return send(ctx)
	}
	defer h.mu.Unlock()
	// Focus is connection metadata. A blur must still clear state during a
	// pause, and a focus change cannot inject an event or prove presentation.
	view := len(m.Data) != 0 && m.Data[0] == inputwire.MsgView
	if !view && !h.access.allows(h.access.evidence) {
		return input.ErrPaused
	}
	err := dispatchDesktopInput(ih, true, m)
	// The input host has already authenticated the issued proof. Never
	// advance the update barrier on a heartbeat, replay, or stale receipt.
	if err == nil && len(m.Data) == 33 && m.Data[0] == inputwire.MsgPresented {
		p := &h.presentation
		serial := binary.BigEndian.Uint64(m.Data[9:])
		if p.epoch == binary.BigEndian.Uint64(m.Data[1:]) && serial > p.presented && serial <= p.issued {
			p.presented = serial
			p.at = time.Now()
		}
	}
	if err == nil && len(m.Data) != 0 && m.Data[0] == inputwire.MsgInput {
		h.lastInputNano.Store(time.Now().UnixNano())
	}
	if err == input.ErrDevice {
		h.access.deviceBlocked = true
		h.invalidateLocked()
	}
	return err
}

func (h *pairedHostInput) authorizeSASLocked(ih *input.Host, m webrtc.DataChannelMessage) (func(context.Context) error, error) {
	epoch, err := inputwire.DecodeSAS(m.IsString, m.Data)
	if err != nil {
		return nil, err
	}
	if !h.access.state.Grant.UnattendedLogin || !h.access.allows(h.access.evidence) ||
		!ih.ActivePresentation(epoch) || h.sendSAS == nil {
		return nil, input.ErrPaused
	}
	clock := h.now
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	if !h.lastSAS.IsZero() && now.Before(h.lastSAS.Add(sasMinInterval)) {
		return nil, errSASRateLimited
	}
	h.lastSAS = now
	if b := h.access.execution; b != nil {
		send := h.sendSAS
		return func(ctx context.Context) error {
			if !b.Allows(executeSAS) {
				return input.ErrPaused
			}
			return send(ctx)
		}, nil
	}
	return h.sendSAS, nil
}
