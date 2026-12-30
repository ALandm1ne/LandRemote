package main

import (
	"context"
	"time"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/rendezvous"
)

type remotePresentation struct {
	epoch, issued, presented uint64
	at                       time.Time
}

// All issuance and desktop input dispatch are serialized by pairedHostInput.mu.
// ActivePresentation independently excludes expired leases and input barriers.
func (h *pairedHostInput) updateEvidence(ih *input.Host) (hostaccess.Evidence, remotePresentation, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ih == nil || h.active != ih || h.scope.OrdinaryOnly || h.topologySwitching != nil || h.observeLocked() != hostOrdinaryDesktop {
		return hostaccess.Evidence{}, remotePresentation{}, false
	}
	a, p := &h.access, h.presentation
	ok := !h.revoked && !a.peerLost && !a.capturePaused && !a.deviceBlocked && h.hasRect &&
		a.state.Allows(a.evidence, hostaccess.RequestOrdinaryInput) && a.allows(a.evidence) &&
		p.presented > 0 && ih.ActivePresentation(p.epoch)
	return a.evidence, p, ok
}

func remoteSharingIdle(s *sharingEpoch) bool {
	if s == nil {
		return true
	}
	if status := s.status(); status != nil && status.Active {
		return false
	}
	if fm := s.fileManager(); fm != nil {
		observer, ok := fm.(interface{ updateBusy() bool })
		if !ok || observer.updateBusy() {
			return false
		}
	}
	return s.sending.Load() == nil && len(s.staged) == 0 && len(s.autoFiles) == 0
}

func (cfg *PairedVideoHostConfig) remoteDesktopReady(super superScreenController) bool {
	if cfg.Resident == nil || cfg.Fixture != nil || cfg.Source != "desktop" || cfg.ControlMode != "desktop" ||
		cfg.Display == nil || super == nil || cfg.Resident.blockControl.Load() ||
		cfg.desktopState() != hostOrdinaryDesktop || !cfg.localControlAllowed() || cfg.controlPolicy() != nil {
		return false
	}
	result := verifyDisplayCleanup(super, cfg.Display)
	return !result.Pending && result.Err() == nil
}

func (cfg *PairedVideoHostConfig) advertiseRemoteUpdate(ctx context.Context, hello rendezvous.VideoHello, ready *rendezvous.VideoReady, super superScreenController) remoteUpdateCandidate {
	if hello.HostUpdate != 1 || hello.HasMobileFields() {
		return remoteUpdateCandidate{}
	}
	ready.HostVersion = ready.AppVersion
	candidate, ok := cfg.RemoteUpdate.candidate(ctx)
	if !ok {
		return remoteUpdateCandidate{}
	}
	ready.RemoteUpdateVersion = candidate.TargetVersion
	ready.RemoteUpdateSecurityCritical = candidate.SecurityCritical
	if !hello.ReadOnly && ready.ControlMode == "desktop" && cfg.remoteDesktopReady(super) && !cfg.Resident.MaintenanceStatus().Active {
		ready.HostUpdate = 1
		ready.RemoteUpdateEligible = true
	}
	return candidate
}

// Owned by one epoch until the unbuffered handoff to the host loop after ACK.
type remoteHostGrant struct {
	service   *remoteUpdateHostService
	candidate remoteUpdateCandidate
	peer, sid string
	epoch     uint64
	evidence  func() (hostaccess.Evidence, remotePresentation, bool)
	ready     func() bool
	refresh   func()
}

type remoteHostCommit struct {
	grant      remoteHostGrant
	id         string
	authorized func() bool
}

// A local menu releases input before its confirmation click can arrive.
// Only inspection may wait for refocus, and only on the original ordinary
// control grant. The later probe still needs a separate, newer receipt.
func (g remoteHostGrant) inspectReady(ctx context.Context) bool {
	original, _, active := g.evidence()
	if active || original.Revision == 0 {
		return active
	}
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for g.ready() {
		g.refresh()
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
		current, _, active := g.evidence()
		if current != original {
			return false
		}
		if active {
			return ctx.Err() == nil && g.ready()
		}
	}
	return false
}

func (g remoteHostGrant) serve(w *remoteUpdateWire, commit chan<- remoteHostCommit) {
	// On a successful ACK the media owner closes the channel during drain.
	// Keep its context valid through the final live check in the host loop.
	var inspect updateInspect
	select {
	case <-w.ctx.Done():
		return
	case b := <-w.incoming:
		if !w.decode(b, "inspect", &inspect) || !validMaintenanceID(inspect.RequestID) {
			w.close()
			return
		}
	}
	reject := func(reason string) {
		w.send(updateRejected{updateInspect{w.header("failed"), inspect.RequestID}, reason})
	}
	if !g.ready() {
		reject("resource_busy")
		return
	}
	if !g.inspectReady(w.ctx) {
		reject("control_required")
		return
	}
	if current, ok := g.service.candidate(w.ctx); !ok || current != g.candidate {
		reject("candidate_changed")
		return
	}
	challenge, err := rendezvous.RandomHex(32)
	if err != nil {
		return
	}
	deadline := time.Now().Add(remoteUpdateChallengeTTL)
	id, target := g.candidate.id(), g.candidate.TargetVersion
	if !w.send(updateOffer{updateInspect{w.header("offer"), inspect.RequestID}, id, target, g.candidate.SecurityCritical, challenge, int(remoteUpdateChallengeTTL / time.Millisecond)}) {
		return
	}
	var probe updateProbe
	if !w.decode(w.receive(time.Until(deadline)), "confirm_probe", &probe) || probe.RequestID != inspect.RequestID || probe.CandidateID != id || probe.Challenge != challenge {
		reject("invalid_confirmation")
		return
	}
	evidence, barrier, ok := g.evidence()
	if !ok || !g.ready() {
		reject("control_required")
		return
	}
	g.refresh()
	live := func() bool {
		e, p, ok := g.evidence()
		age := time.Since(p.at)
		if w.ctx.Err() != nil || !ok || e != evidence || p.epoch != barrier.epoch || p.presented <= barrier.issued || age >= input.InputTimeout || !g.ready() {
			return false
		}
		if age > input.InputTimeout/2 {
			// Downloads may outlast the last real frame on a static desktop.
			// Request a fresh capture without extending the presentation lease.
			g.refresh()
		}
		return true
	}
	if !waitForUpdatePresentation(w.ctx, live) {
		reject("control_required")
		return
	}
	confirm := operationID()
	if !w.send(updateConfirmed{updateInspect{w.header("confirm_ready"), inspect.RequestID}, id, confirm}) {
		return
	}
	var req updateRequestHost
	if !w.decode(w.receive(time.Until(deadline)), "request_host_update", &req) || req.ConfirmationID != confirm ||
		req.Challenge != challenge || req.RequestID != inspect.RequestID || req.CandidateID != id ||
		req.TargetVersion != "" && req.TargetVersion != target || !time.Now().Before(deadline) || !live() {
		reject("invalid_confirmation")
		return
	}
	// No request data beyond the already authenticated local candidate crosses
	// the service boundary. Request repeats official verification under its lock.
	prepare, stop := context.WithTimeout(w.ctx, 15*time.Minute)
	defer stop()
	op, err := g.service.Request(prepare, g.candidate, g.peer, g.sid, live)
	if err != nil || !validMaintenanceID(op) {
		reject("prepare_failed")
		return
	}
	handed := false
	defer func() {
		if !handed {
			g.service.Abort(op)
		}
	}()
	if !live() {
		reject("control_required")
		return
	}
	if !w.send(updateAccepted{updateInspect{w.header("accepted"), inspect.RequestID}, op, target}) ||
		!w.send(updateRestart{w.header("restart_pending"), op, target}) {
		return
	}
	var ack updateRestart
	if !w.decode(w.receive(remoteUpdateAckTimeout), "restart_ack", &ack) || ack.OperationID != op || ack.TargetVersion != target || !live() {
		reject("control_required")
		return
	}
	select {
	case commit <- remoteHostCommit{g, op, live}:
		handed = true
	case <-w.ctx.Done():
	}
}

func waitForUpdatePresentation(ctx context.Context, live func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for !live() {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
	return ctx.Err() == nil
}
