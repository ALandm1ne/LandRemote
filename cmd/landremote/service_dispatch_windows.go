package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
)

// Only the typed subset owned by this supervisor is reachable from Session 0.
// Approval, grants, viewer routes and installer commands require their own
// authorities. Membership in Administrators is never an implicit approval.
type serviceDispatch struct {
	control *workerControl
}

var _ winmanage.Handler = serviceDispatch{}

func (h serviceDispatch) Authorize(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) (manageipc.Authorization, error) {
	w := h.control
	var a manageipc.Authorization
	denied := manageipc.ErrAccessDenied
	if ctx.Err() != nil || w == nil || cmd.Request.ServiceEpoch != w.serviceEpoch || cmd.Rule.Direction != manageipc.ToServer ||
		c.ConsoleEpoch != w.consoleEpoch || c.SessionID != w.user.SessionID || c.PID == 0 || c.ProcessCreated == 0 {
		return a, denied
	}
	switch cmd.Rule.Channel {
	case manageipc.Control, manageipc.Emergency:
		if c.ProcessClass != winmanage.ConsoleProcess || c.AuthID != w.user.AuthID || c.UserSID != w.user.UserSID || c.LogonSID != w.user.LogonSID {
			return a, denied
		}
		a.Caller = manageipc.CallerC0
	case manageipc.Admin:
		if c.ProcessClass != winmanage.ApprovalProcess || !c.Elevated || !c.AdminEnabled {
			return a, denied
		}
		a.Caller = manageipc.CallerAdmin
	default:
		return a, denied
	}
	a.State = manageipc.Ready
	s := w.gate.Snapshot()
	if s.Scope != 0 || !w.gate.Persisted() {
		a.State = manageipc.Draining
	}
	switch cmd.Request.Operation {
	case "audio.status":
		if cmd.Rule.Channel != manageipc.Control {
			return a, denied
		}
	case "audio.stop":
		if cmd.Rule.Channel != manageipc.Emergency {
			return a, denied
		}
	case "audio.apply":
		v, ok := cmd.Body.(manageipc.AudioChoice)
		if !ok || cmd.Rule.Channel != manageipc.Admin || v.Consent == nil || cmd.Request.IfRevision == nil ||
			w.audio == nil || !audioAdminMatches(c, w.user) {
			return a, denied
		}
		a.TargetVerified = v.Worker == w.worker.WorkerEpoch
		a.Approved = s.Session == "" && s.Scope == 0 && s.State == executionDisabled && a.TargetVerified
	case manageipc.SignalExport:
		if cmd.Rule.Channel != manageipc.Control || w.writer == nil {
			return a, denied
		}
		store, ok := w.writer.store.(*winsecurestore.Store)
		if !ok {
			return a, denied
		}
		authority := workbenchAuthority{serviceDispatch: h, store: store}
		if authority.load() != nil || !authority.operator(c.UserSID) {
			return a, denied
		}
		a.Caller = manageipc.CallerO
	case "service.status", "maintenance.status", "policy.get", "state.snapshot", "identity.public":
		if cmd.Rule.Channel != manageipc.Control {
			return a, denied
		}
	case "policy.revoke", "policy.login.revoke", "sharing.restrict":
		if cmd.Rule.Channel != manageipc.Emergency {
			return a, denied
		}
	case "inbound.disconnect":
		ref, ok := cmd.Body.(manageipc.Reference)
		a.TargetVerified = ok && s.Session != "" && ref.ID == s.Session && cmd.Request.TargetSession == s.Session && cmd.Request.WorkerEpoch == s.WorkerEpoch
	case "peers.revoke":
		target, ok := cmd.Body.(manageipc.PeerTarget)
		a.TargetVerified = ok && matchesController(w.state, target)
	default:
		return a, denied
	}
	return a, cmd.Authorize(a)
}

func (h serviceDispatch) Execute(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	auth, err := h.Authorize(ctx, c, cmd)
	if err != nil {
		return manageipc.Reply{Code: "access-denied"}
	}
	w := h.control
	latest := w.writer.latest.Load()
	reply := manageipc.Reply{Code: "ok", Generation: latest.Current.Generation, Revision: latest.Floor, Phase: "management-ready"}
	if auth.State != manageipc.Ready {
		reply.Phase = "draining"
	}
	switch cmd.Request.Operation {
	case "audio.status", "audio.apply", "audio.stop":
		return w.dispatchAudio(ctx, cmd)
	case manageipc.SignalExport:
		store, ok := w.writer.store.(*winsecurestore.Store)
		if !ok {
			return manageipc.Reply{Code: "access-denied"}
		}
		// Local refs and owner identities stay inside the verified B2 root.
		// This query grants no write authority and never reads a secret.
		s := managedSignalStore(store)
		files, owner, e := s.lock(ctx)
		if e != nil {
			return manageipc.Reply{Code: "access-denied"}
		}
		defer files.Close()
		if j, e := readSignalJournal(files); e != nil || j != nil {
			return manageipc.Reply{Code: "unavailable"}
		}
		disk, e := readSignalDisk(files, signalCurrent, owner)
		if e != nil || disk.V2.OwnerSubject != owner {
			return manageipc.Reply{Code: "unavailable"}
		}
		public, e := rendezvous.EncodeBundleV2(effectiveSignalV2(disk.V2.ProfileConfigV2))
		if e != nil {
			return manageipc.Reply{Code: "unavailable"}
		}
		reply.Body.Page = []manageipc.Projection{{ID: "signal", Status: string(public), Revision: latest.Floor}}
		encoded, e := json.Marshal(reply)
		if e != nil || len(encoded) > manageipc.StatusLimit-1024 {
			return manageipc.Reply{Code: "unavailable"}
		}
		if _, e = h.Authorize(ctx, c, cmd); e != nil || w.writer.latest.Load() != latest {
			return manageipc.Reply{Code: "access-denied"}
		}
		return reply
	case "service.status", "maintenance.status":
		return reply
	case "state.snapshot", "policy.get", "identity.public":
		// Deliberately project only the public identifier and control status.
		status := "disabled"
		if !latest.Policy.Policies[managedstate.ControllerPolicy].Revoked && auth.State == manageipc.Ready && !w.state.Receipt.Policy.NeedsReview {
			status = "allowed"
		}
		reply.Body.Page = []manageipc.Projection{{ID: w.state.DeviceID, Status: status, Revision: latest.Policy.Revision}}
		return reply
	}
	scope := map[string]revocationScope{
		"policy.revoke": revokeControl, "policy.login.revoke": revokeLogin, "sharing.restrict": revokeSharing,
		"inbound.disconnect": revokeSession, "peers.revoke": revokePair,
	}[cmd.Request.Operation]
	if scope == 0 {
		return manageipc.Reply{Code: "access-denied"}
	}
	actor := fmt.Sprintf("%s/%s/%d/%d/%d/%d", c.UserSID, c.LogonSID, c.AuthID, c.SessionID, c.PID, c.ProcessCreated)
	binding := manageipc.Binding{Caller: actor, Target: latest.Current.InstallationID}
	attempt, prior, err := w.writer.replay.Begin(cmd, binding, latest.Floor, time.Now())
	if prior != nil {
		reply.Code, reply.Generation, reply.Revision, reply.Committed = prior.Code, prior.Generation, prior.Revision, true
		return reply
	}
	if err != nil {
		if errors.Is(err, manageipc.ErrBusy) {
			// Even exhausted durable receipt capacity cannot keep a live grant.
			_ = w.gate.Restrict(scope, nil)
		}
		return manageipc.Reply{Code: err.Error()}
	}
	err = w.gate.Restrict(scope, func(s ExecutionSnapshot) error {
		reply.Revision = s.GrantDenyFloor
		return w.writer.restrict(attempt, cmd, s, nil)
	})
	if err != nil {
		return manageipc.Reply{Code: "recovery-required", Phase: "revoking"}
	}
	s := w.gate.Snapshot()
	reply.Phase, reply.Committed = "revoking", true
	reply.Applied = s.WorkerEpoch == w.worker.WorkerEpoch && s.GrantDenyFloor == reply.Revision && s.Receipts.Complete()
	if reply.Applied {
		reply.Phase = "disabled"
	}
	return reply
}

func (w *workerControl) dispatchAudio(ctx context.Context, cmd manageipc.Command) manageipc.Reply {
	if w.audio == nil {
		return manageipc.Reply{Code: "unsupported"}
	}
	q := hostAudioRequest{Version: 1, RequestID: cmd.Request.OperationID, ExpectedGeneration: "0"}
	switch cmd.Request.Operation {
	case "audio.status":
		q.Op, q.Intent, q.RequestID = audioStatusOp, "query", manageipc.NewID()
	case "audio.stop":
		q.Op, q.Intent = audioStopOp, "off"
	case "audio.apply":
		v := cmd.Body.(manageipc.AudioChoice)
		q.Op, q.Intent, q.Consent, q.WorkerInstance = audioApplyOp, v.Mode, int(*v.Consent), v.Worker
		q.ExpectedGeneration = strconv.FormatUint(*cmd.Request.IfRevision, 10)
	}
	ctx = context.WithValue(ctx, audioAuthorityKey{}, w.audio)
	status, err := applyHostAudioPolicy(ctx, q)
	return audioProjection(status, err)
}
