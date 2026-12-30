package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/hostaccess"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winaudio"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

type workerControl struct {
	serviceEpoch string
	worker       winservice.WorkerExitOutcome
	user         winmanage.ConsoleUser
	consoleEpoch uint64
	writer       *serviceStateWriter
	state        managedstate.Snapshot
	issuer       *winservice.LeaseIssuer
	gate         *revocationBarrier
	cancel       context.CancelFunc
	stop         func() error
	join         sync.WaitGroup
	admission    sync.Mutex
	activity     *winsecurestore.Activity
	audio        *hostAudioAuthority
	send         sync.Mutex
}

// Called under admission. A failed close keeps the owner visible and
// prevents dirty-state clearance, even if the native handle was consumed.
type ownedActivity struct {
	*winsecurestore.Activity
	owner *workerControl
}

func (a ownedActivity) Close() error {
	if err := a.Activity.Close(); err != nil {
		return err
	}
	a.owner.activity = nil
	return nil
}

func (w *workerControl) serve(ctx context.Context, loc installationLocator, console *winmanage.Console) {
	var server winmanage.Server
	for _, ch := range []manageipc.Channel{manageipc.Control, manageipc.Emergency, manageipc.Admin, manageipc.Worker} {
		cfg := winmanage.ServerConfig{Endpoint: winmanage.Endpoint{Channel: ch, InstallationID: loc.ID}, Console: console, ServiceEpoch: w.serviceEpoch}
		if ch == manageipc.Worker {
			cfg.WorkerEpoch, cfg.Endpoint.InstanceID, cfg.Persistent = w.worker.WorkerEpoch, w.worker.WorkerEpoch, true
		} else if ch == manageipc.Emergency {
			// Exact-session disconnects must also bind the WELCOME epoch.
			cfg.WorkerEpoch = w.worker.WorkerEpoch
		}
		cfg.Resolve = func(ctx context.Context, c winmanage.Caller) (winmanage.Binding, error) {
			b := winmanage.Binding{InstallationID: loc.ID, PID: c.PID, ParentPID: c.ParentPID, ProcessCreated: c.ProcessCreated, SessionID: w.user.SessionID}
			login, err := winservice.ActiveConsoleUser()
			if err != nil || login != w.user {
				w.gate.Invalidate()
				return b, winmanage.ErrIdentity
			}
			if err := ctx.Err(); err != nil {
				return b, err
			}
			switch ch {
			case manageipc.Worker:
				b.Class, b.Image = winmanage.WorkerProcess, loc.Worker
				b.PID, b.ParentPID, b.ProcessCreated = w.worker.PID, windows.GetCurrentProcessId(), w.worker.ProcessCreated
			case manageipc.Admin:
				b.Class, b.Image = winmanage.ApprovalProcess, loc.Offline
			case manageipc.Control, manageipc.Emergency:
				b.Class, b.Image = winmanage.ConsoleProcess, loc.Client
			default:
				return b, winmanage.ErrIdentity
			}
			return b, nil
		}
		w.join.Go(func() {
			_ = server.Serve(ctx, cfg, func(ctx context.Context, c *winmanage.Conn) {
				if ch == manageipc.Worker {
					w.controlPump(ctx, c, nil)
					return
				}
				_ = c.Handle(ctx, serviceDispatch{w})
			})
			// Loss of any required listener (including emergency) is fatal.
			w.gate.Invalidate()
			w.cancel()
			_ = w.stop()
		})
	}
}

// reserve publishes an update under this same mutex. The reservation stays
// exclusive even after the retiring host releases S0. Existing-session
// cleanup and emergency restrictions deliberately bypass this check.
func (w *workerControl) tryAdmission(updates *serviceUpdates) bool {
	if !w.admission.TryLock() {
		return false
	}
	if updates != nil && updates.active.Load() != nil {
		w.admission.Unlock()
		return false
	}
	return true
}

// The service owns S0. The verified session owner supplies the grant without
// a lease. Only the independent heartbeat pump can issue or renew one.
func (w *workerControl) admit(store *winsecurestore.Store, updates *serviceUpdates, s ExecutionSnapshot, reconnect bool, drain func() error) error {
	fence := func() {
		current := w.gate.Snapshot()
		if reconnect && current.Session != "" && current.Session == s.Session && current.Peer == s.Peer {
			w.gate.ApplyDenial(current.GrantDenyFloor, revokeSession)
			return
		}
		w.gate.Invalidate()
	}
	if !w.tryAdmission(updates) {
		if reconnect {
			fence()
		}
		return manageipc.ErrBusy
	}
	defer w.admission.Unlock()
	check := func() error {
		d := w.writer.latest.Load()
		paired, control, login := controllerCeiling(w.state, s.Peer)
		row := d.Policy.Policies[managedstate.ControllerPolicy]
		if !paired || d.controllerBlocked(s.Peer) || s.Control && (!control || row.Revoked) ||
			s.Login && (!login || !s.Control || !row.UnattendedLogin) || s.Sharing && (!s.Control || d.BlockSharing) ||
			s.Actor != w.user.UserSID || !manageipc.ValidID(s.Session) || s.ConsoleEpoch != w.consoleEpoch ||
			s.WorkerEpoch != w.worker.WorkerEpoch || s.ServiceEpoch != w.serviceEpoch ||
			s.GrantDenyFloor != d.Floor || s.PolicyRevision != d.Policy.Revision || s.PeerRevision != w.state.Peers.Revision ||
			s.SharingRevision != 1 || s.Lease != (winservice.WorkerLease{}) {
			return manageipc.ErrAccessDenied
		}
		return nil
	}
	if reconnect {
		if w.activity == nil || drain == nil {
			fence()
			return manageipc.ErrAccessDenied
		}
		return winservice.ReconnectAdmissionTryOnly(ownedActivity{w.activity, w}, func() error {
			if err := check(); err != nil {
				return err
			}
			if !w.gate.registerGrant(s, true) {
				return manageipc.ErrAccessDenied
			}
			return nil
		}, fence, func() error {
			if err := drain(); err != nil {
				return err
			}
			if !w.gate.Snapshot().Receipts.Complete() {
				return winservice.ErrRunState
			}
			return nil
		})
	}
	if w.activity != nil || store == nil {
		return manageipc.ErrBusy
	}
	a, err := store.Admit(check, func() error {
		if !w.gate.registerGrant(s, false) {
			return manageipc.ErrAccessDenied
		}
		return nil
	})
	if err != nil {
		w.gate.Invalidate()
		return err
	}
	w.activity = a
	return nil
}

// Use one serialized pump for both worker roles. Viewer receipts and the
// optional audio capability share a heartbeat, never a revocation receipt.
func (w *workerControl) controlPump(ctx context.Context, c *winmanage.Conn, a *workbenchAuthority) {
	if a != nil {
		defer a.acked.Store(nil)
	}
	defer w.gate.Invalidate()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A wake can interrupt the interval between heartbeats. Only one
	// exchange may occupy the authenticated duplex connection at a time.
	var audioReady bool // protected by send
	var pump sync.WaitGroup
	if w.audio != nil {
		defer w.audio.detach()
		pump.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-w.audio.wake:
					w.send.Lock()
					if audioReady && ctx.Err() == nil && w.sendAudio(ctx, c) != nil {
						cancel()
					}
					w.send.Unlock()
				}
			}
		})
	}
	// Heartbeats run independently of the policy writer. Cancellation of an
	// in-flight frame tears down the pipe and the worker fences on EOF.
	_ = w.issuer.Heartbeats(ctx, func(sendCtx context.Context, lease winservice.WorkerLease) error {
		w.send.Lock()
		defer w.send.Unlock()
		s, ok := w.gate.heartbeat(lease)
		if !ok {
			return winservice.ErrLeaseStopped
		}
		frameData := managedViewFrame{ExecutionSnapshot: s}
		var l *managedServiceViewer
		if a != nil {
			l = a.viewers.active.Load()
		}
		if l != nil && l.published.Load() {
			if l.grant.Floor != s.GrantDenyFloor || s.State != executionDisabled || s.Scope != 0 || s.Session != "" {
				l.closing.Store(true)
			}
			frameData.Viewer = &l.grant
			frameData.Stop = l.closing.Load()
			frameData.TicketHandle = l.writeHandle.Swap(0)
		}
		var payload any = s
		if a != nil {
			frameData.Host = a.host.frame(s, frameData.Viewer != nil)
			frameData.Update = a.updates.frame(frameData)
			payload = frameData
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		var index uint32
		frame := manageipc.Snapshot{Lease: manageipc.Lease{GrantRevision: &s.GrantRevision, DenyRevision: &s.GrantDenyFloor},
			SnapshotID: manageipc.NewID(), Index: &index, Count: 1, Data: raw}
		body, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		sendCtx, cancel := context.WithTimeout(sendCtx, lease.Deadline-windows.DurationSinceBoot())
		defer cancel()
		ack, err := c.Invoke(sendCtx, manageipc.Request{Operation: "state.snapshot", Body: body})
		if err != nil || ack.Code != "ok" || ack.Phase != frame.SnapshotID || ack.Revision != s.GrantDenyFloor {
			return winmanage.ErrIdentity
		}
		if frameData.Viewer != nil {
			if len(ack.Body.Page) == 0 {
				return winmanage.ErrIdentity
			}
			last := len(ack.Body.Page) - 1
			view := ack.Body.Page[last]
			if view.ID != l.grant.ID || view.Revision != s.GrantDenyFloor {
				return winmanage.ErrIdentity
			}
			ack.Body.Page = ack.Body.Page[:last]
			switch view.Status {
			case "connected":
				l.connected.Store(true)
			case "pending", "draining":
			case "unused", "drained":
				l.closing.Store(true)
				if view.Status == "unused" && !l.connected.Load() && !time.Now().Before(l.grant.Expires) {
					l.released.Store(true)
				}
				l.terminal.Store(true)
			default:
				return winmanage.ErrIdentity
			}
		}
		if a != nil && (!a.host.accept(ctx, frameData, &ack) || !a.updates.accept(frameData, &ack)) {
			return winmanage.ErrIdentity
		}
		if w.audio != nil {
			// The old snapshot and response remain wire compatible. A legacy
			// peer never sees an unknown verb and cannot arm an entitlement.
			supported := len(ack.Body.Page) == 1 && ack.Body.Page[0] == (manageipc.Projection{ID: s.WorkerEpoch, Status: "hostAudioPolicyV1", Revision: 1})
			if !supported && (audioReady || len(ack.Body.Page) > 0) {
				return winmanage.ErrIdentity
			}
			audioReady = supported
		}
		if a != nil {
			a.acked.Store(&lease)
		}
		if audioReady {
			return w.sendAudio(sendCtx, c)
		}
		return nil
	})
	w.send.Lock()
	audioReady = false
	w.send.Unlock()
	defer func() { cancel(); pump.Wait() }()
	s := w.gate.Snapshot()
	if s.Scope == 0 || s.Session == "" || ctx.Err() != nil {
		return
	}
	body, err := json.Marshal(manageipc.Lease{GrantRevision: &s.GrantRevision, DenyRevision: &s.GrantDenyFloor})
	if err != nil {
		return
	}
	ack, err := c.Invoke(ctx, manageipc.Request{Operation: "worker.restrict", OperationID: manageipc.NewID(), TargetSession: s.Session, Body: body})
	if err == nil && ack.Code == "ok" && ack.Revision == s.GrantDenyFloor {
		for _, r := range ack.Body.Page {
			if r.ID == s.Session && r.Revision == s.GrantDenyFloor {
				w.gate.Acknowledge(s.WorkerEpoch, r.Revision, ReleaseReceipts{
					InputNeutral: r.Status == "input-neutral", LockKeysRestored: r.Status == "lock-keys-restored",
					AgentsExited: r.Status == "agents-exited", CheckpointsPaused: r.Status == "checkpoints-paused",
					AudioDone: r.Status == "audio-done", DisplayReadback: r.Status == "display-readback",
				})
			}
		}
	}
}

func (w *workerControl) sendAudio(ctx context.Context, c *winmanage.Conn) error {
	s := w.audio.snapshot()
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, winservice.WorkerLeaseInterval)
	defer cancel()
	ack, err := c.Invoke(ctx, manageipc.Request{Operation: "audio.snapshot", Body: body})
	if err != nil || ack.Code != "ok" || ack.Revision != s.Revision || ack.Generation != *s.Generation || len(ack.Body.Page) != 0 {
		return winmanage.ErrIdentity
	}
	return w.audio.acknowledge(s, ack.Phase)
}

type workerEndpoint struct {
	audio          *hostAudioRuntime
	service, epoch string
	userSID        string
	gate           *revocationBarrier
	last           winservice.WorkerLease
	drain          func(context.Context) ReleaseReceipts
}

func (h *workerEndpoint) Authorize(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) (manageipc.Authorization, error) {
	a := manageipc.Authorization{Caller: manageipc.CallerWorker, State: manageipc.Ready}
	if ctx.Err() != nil || c.ProcessClass != winmanage.ServiceProcess || c.SessionID != 0 ||
		cmd.Rule.Channel != manageipc.Worker || cmd.Rule.Direction != manageipc.ToClient ||
		cmd.Request.ServiceEpoch != h.service || cmd.Request.WorkerEpoch != h.epoch {
		return a, manageipc.ErrAccessDenied
	}
	switch cmd.Request.Operation {
	case "state.snapshot", "audio.snapshot":
		a.TargetVerified = true
	case "worker.restrict":
		a.TargetVerified = cmd.Request.TargetSession != "" && cmd.Request.TargetSession == h.gate.Snapshot().Session
	}
	return a, cmd.Authorize(a)
}

func (h *workerEndpoint) Execute(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	deny := manageipc.Reply{Code: "access-denied"}
	if _, err := h.Authorize(ctx, c, cmd); err != nil {
		return deny
	}
	switch v := cmd.Body.(type) {
	case manageipc.AudioSnapshot:
		if cmd.Request.Operation != "audio.snapshot" || h.audio == nil || !h.last.ValidAt(windows.DurationSinceBoot()) {
			return deny
		}
		phase, err := h.audio.receive(v)
		if err != nil {
			return deny
		}
		return manageipc.Reply{Code: "ok", Phase: phase, Revision: v.Revision, Generation: *v.Generation}
	case manageipc.Snapshot:
		var s ExecutionSnapshot
		now := windows.DurationSinceBoot()
		if v.Index == nil || *v.Index != 0 || v.Count != 1 || v.DenyRevision == nil || v.GrantRevision == nil ||
			json.Unmarshal(v.Data, &s, json.RejectUnknownMembers(true)) != nil || s.ServiceEpoch != h.service || s.WorkerEpoch != h.epoch ||
			s.Lease.ServiceEpoch != h.service || s.Lease.WorkerEpoch != h.epoch || s.GrantDenyFloor != *v.DenyRevision ||
			s.GrantDenyFloor == 0 || s.GrantRevision != *v.GrantRevision || !s.Lease.ValidAt(now) ||
			(h.last.WorkerEpoch != "" && !s.Lease.Renews(h.last, now)) {
			h.gate.Invalidate()
			return deny
		}
		if s.State == executionEnabled {
			if s.Actor != h.userSID || !manageipc.ValidID(s.Session) || !h.gate.Publish(s) {
				h.gate.Invalidate()
				return deny
			}
		} else if !h.gate.PublishStandby(s) {
			h.gate.Invalidate()
			return deny
		}
		h.last = s.Lease
		reply := manageipc.Reply{Code: "ok", Phase: v.SnapshotID, Revision: s.GrantDenyFloor}
		if h.audio != nil {
			reply.Body.Page = []manageipc.Projection{{ID: h.epoch, Status: "hostAudioPolicyV1", Revision: 1}}
		}
		return reply
	case manageipc.Lease:
		s := h.gate.Snapshot()
		if v.DenyRevision == nil || v.GrantRevision == nil || *v.GrantRevision != s.GrantRevision {
			h.gate.Invalidate()
			return deny
		}
		h.gate.ApplyDenial(*v.DenyRevision, revokeSession)
		if h.audio != nil {
			h.audio.close()
		}
		r := manageipc.Reply{Code: "ok", Revision: h.gate.Snapshot().GrantDenyFloor}
		if h.drain != nil {
			receipts := h.drain(ctx)
			if h.audio != nil && !h.audio.drained() {
				receipts.AudioDone = false
			}
			for name, complete := range map[string]bool{"input-neutral": receipts.InputNeutral, "lock-keys-restored": receipts.LockKeysRestored,
				"agents-exited": receipts.AgentsExited, "checkpoints-paused": receipts.CheckpointsPaused,
				"audio-done": receipts.AudioDone, "display-readback": receipts.DisplayReadback} {
				if complete {
					r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: s.Session, Status: name, Revision: r.Revision})
				}
			}
		}
		return r
	}
	return deny
}

// SCM and process facts are rechecked by winmanage.Dial before HELLO and
// on every exchange. No PID, parent, image or token comes from the pipe.
func managerBinding(loc installationLocator) (winmanage.Binding, error) {
	b := winmanage.Binding{InstallationID: loc.ID, Class: winmanage.ServiceProcess, Image: loc.Manager}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return b, err
	}
	defer windows.CloseServiceHandle(scm)
	name, _ := windows.UTF16PtrFromString(defaultServiceName)
	svc, err := windows.OpenService(scm, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return b, err
	}
	defer windows.CloseServiceHandle(svc)
	var status windows.SERVICE_STATUS_PROCESS
	var needed uint32
	if windows.QueryServiceStatusEx(svc, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &needed) != nil ||
		status.CurrentState != windows.SERVICE_RUNNING || status.ProcessId == 0 {
		return b, winmanage.ErrIdentity
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, status.ProcessId)
	if err != nil {
		return b, err
	}
	defer windows.CloseHandle(p)
	var info windows.PROCESS_BASIC_INFORMATION
	var start, end, kernel, user windows.Filetime
	if windows.NtQueryInformationProcess(p, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil ||
		windows.GetProcessTimes(p, &start, &end, &kernel, &user) != nil || info.ExitStatus != windows.STATUS_PENDING {
		return b, winmanage.ErrIdentity
	}
	b.PID, b.ParentPID, b.ProcessCreated = status.ProcessId, uint32(info.InheritedFromUniqueProcessId), uint64(start.HighDateTime)<<32|uint64(start.LowDateTime)
	return b, nil
}

func managedStatus(ctx context.Context, loc installationLocator) (manageipc.Reply, error) {
	login, err := winservice.CurrentConsoleUser()
	if err != nil {
		return manageipc.Reply{}, err
	}
	server, err := managerBinding(loc)
	if err != nil {
		return manageipc.Reply{}, err
	}
	var console winmanage.Console
	console.Update(login)
	defer console.Invalidate()
	c, err := winmanage.Dial(ctx, winmanage.ClientConfig{Endpoint: winmanage.Endpoint{Channel: manageipc.Control, InstallationID: loc.ID},
		Server: server, ServiceName: defaultServiceName, Console: &console})
	if err != nil {
		return manageipc.Reply{}, err
	}
	defer c.Close()
	reply, err := c.Invoke(ctx, manageipc.Request{Operation: "service.status"})
	if err == nil && reply.Code != "ok" {
		err = errManagedUnavailable
	}
	return reply, err
}

func runManagedWorker(ctx context.Context, loc installationLocator, args []string) error {
	const prefix = `Global\LandRemote-WorkerStop-`
	if len(args) != 7 || args[0] != "managed-worker" || args[1] != "--service-epoch" || args[3] != "--worker-epoch" ||
		!manageipc.ValidID(args[2]) || !manageipc.ValidID(args[4]) || args[5] != "--stop-event" ||
		!strings.HasPrefix(args[6], prefix) || !manageipc.ValidID(args[6][len(prefix):]) {
		return winmanage.ErrIdentity
	}
	id := windows.WTSGetActiveConsoleSessionId()
	if id == 0 || id == ^uint32(0) || !isSystemSession(id) {
		return winmanage.ErrIdentity
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop, err := winservice.WatchStopEvent(args[6], cancel)
	if err != nil {
		return err
	}
	defer stop()
	login, err := winservice.ActiveConsoleUser()
	if err != nil || login.SessionID != id {
		// The login changed while this idle process was being started.
		return nil
	}
	var console winmanage.Console
	console.Update(login)
	defer console.Invalidate()
	server, err := managerBinding(loc)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	cfg := winmanage.ClientConfig{Endpoint: winmanage.Endpoint{Channel: manageipc.Worker, InstallationID: loc.ID, InstanceID: args[4]},
		Console: &console, ServiceName: defaultServiceName, Server: server, ServiceEpoch: args[2], WorkerEpoch: args[4], Persistent: true}
	dialCtx, finish := context.WithTimeout(ctx, 15*time.Second)
	defer finish()
	var conn *winmanage.Conn
	for {
		conn, err = winmanage.Dial(dialCtx, cfg)
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			break
		}
		select {
		case <-dialCtx.Done():
			if ctx.Err() != nil {
				return nil
			}
			return dialCtx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer conn.Close()
	h := &workerEndpoint{service: args[2], epoch: args[4], userSID: login.UserSID, gate: newRevocationBarrier(0, windows.DurationSinceBoot, nil, nil)}
	if !h.gate.BindWorker(h.service, h.epoch) {
		return winmanage.ErrIdentity
	}
	defer h.gate.Invalidate()
	if err := h.bindAudio(ctx, login); err != nil {
		return err
	}
	if h.audio != nil {
		defer h.audio.close()
	}
	for ctx.Err() == nil {
		current, err := winservice.ActiveConsoleUser()
		if err != nil || current != login {
			h.gate.Invalidate()
			if h.gate.Snapshot().Session == "" {
				return nil
			}
			return winmanage.ErrIdentity
		}
		window := winservice.WorkerLeaseMaxAge
		if h.last.WorkerEpoch != "" {
			window = h.last.Deadline - windows.DurationSinceBoot()
		}
		turn, done := context.WithTimeout(ctx, window)
		err = conn.Handle(turn, h)
		done()
		if err != nil {
			h.gate.Invalidate()
			if ctx.Err() != nil || h.gate.Snapshot().Session == "" {
				return nil
			}
			return err
		}
	}
	return nil
}

func (h *workerEndpoint) bindAudio(ctx context.Context, login winmanage.ConsoleUser) error {
	id := login.SessionID
	if winaudio.Available {
		pid := windows.GetCurrentProcessId()
		identity := hostConsoleIdentity{SessionID: id, UserSID: login.UserSID, LogonSID: login.LogonSID, AuthenticationID: login.AuthID,
			WorkerID: pid, WorkerCreated: hostAudioWorkerCreated(id, pid)}
		if identity.valid() {
			h.audio = newHostAudioRuntime(identity, func() bool {
				s := h.gate.Snapshot()
				return ctx.Err() == nil && s.allows(executeVideo, windows.DurationSinceBoot()) && s.Actor == login.UserSID && s.Desktop == hostaccess.UserDesktop
			})
			if !localHostAudio.CompareAndSwap(nil, h.audio) {
				return winmanage.ErrIdentity
			}
		}
	}
	return nil
}
