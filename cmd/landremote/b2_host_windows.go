package main

import (
	"context"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/displayobserve"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/wininput"
	"landremote/internal/winservice"
	"landremote/internal/wintransfer"
	"landremote/internal/winupdate"
)

type b2HostWorker struct {
	endpoint *managedWorkerEndpoint
	service  *remoteUpdateHostService
	dir      string
	run      atomic.Pointer[b2HostRun]
}

type b2HostRun struct {
	owner   *b2HostWorker
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	started time.Time
	current managedstate.CurrentGeneration
	peers   uint64
	floor   uint64

	mu         sync.Mutex
	pending    b2HostRequest
	answered   chan bool
	offerUntil time.Time
	released   bool
	terminal   bool
	receipts   ReleaseReceipts
	baseline   displayobserve.TopologySnapshot
	daemon     *HostDaemon
	super      superScreenController
	display    *windisplay.Manager
	device     b2InputDevice
}

func newB2HostWorker(h *managedWorkerEndpoint, service *remoteUpdateHostService, dir string) *b2HostWorker {
	if h == nil || h.workerEndpoint == nil || service == nil || !filepath.IsAbs(dir) || dir != serviceDisplayDir() {
		return nil
	}
	b := &b2HostWorker{endpoint: h, service: service, dir: dir}
	h.drain = b.drain
	return b
}

// The control thread never waits on the network, disk, display, or media.
// An outbound viewer waits for the old signaling identity to be retired.
func (b *b2HostWorker) apply(f managedViewFrame, reply *manageipc.Reply) bool {
	if b == nil {
		return f.Host == nil
	}
	r := b.run.Load()
	if f.Host == nil {
		if r != nil {
			r.cancel()
		}
		return true
	}
	h := f.Host
	if f.Viewer != nil || f.Scope != 0 || h.Current.InstallationID != b.endpoint.loc.ID ||
		h.Current.Generation == 0 || h.Peers == 0 || h.Denied && h.Reply == "" || h.Reply != "" && !manageipc.ValidID(h.Reply) {
		return false
	}
	if r != nil && (r.ctx.Err() != nil || r.current != h.Current || r.floor != f.GrantDenyFloor || r.peers != h.Peers) {
		r.cancel()
		select {
		case <-r.done:
			if f.Session == "" {
				if time.Since(r.started) < 5*time.Second {
					return true
				}
				r = nil
			}
		default:
		}
	}
	if r == nil {
		if f.Session != "" || f.State != executionDisabled {
			return false
		}
		ctx, cancel := context.WithCancel(b.endpoint.ctx)
		r = &b2HostRun{owner: b, ctx: ctx, cancel: cancel, done: make(chan struct{}), started: time.Now(),
			current: h.Current, peers: h.Peers, floor: f.GrantDenyFloor}
		b.run.Store(r)
		go r.serve()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if f.Session != "" && (r.released || r.ctx.Err() != nil || !r.offerUntil.IsZero() && time.Now().After(r.offerUntil)) {
		op := hostEnded
		if r.terminal && r.released && r.receipts.Complete() {
			op = hostTerminal
		}
		b2HostRequest{f.Session, f.Peer, f.Session, op}.appendTo(reply)
		return true
	}
	q := r.pending
	if q.id == "" || r.ctx.Err() != nil {
		return true
	}
	if h.Reply == q.id && (h.Denied || f.Session != "") {
		allow := !h.Denied && f.Session == q.session && f.Peer == q.peer &&
			f.Desktop == hostaccess.UserDesktop && !f.Login && !f.Sharing && f.PeerRevision == r.peers &&
			f.State == executionEnabled && (q.op == hostRenew || f.Control == (q.op == hostControl))
		r.answered <- allow
		r.pending, r.answered = b2HostRequest{}, nil
		if allow && q.op != hostRenew {
			r.offerUntil = time.Now().Add(sessionTimeout)
		}
	} else if q.op == hostRenew || f.Session == "" {
		q.appendTo(reply)
	}
	return true
}

func (b *b2HostWorker) waitIdle(ctx context.Context) bool {
	if b != nil {
		if r := b.run.Load(); r != nil {
			select {
			case <-r.done:
			case <-ctx.Done():
				return false
			}
		}
	}
	return true
}

func (b *b2HostWorker) close() {
	if b != nil {
		if r := b.run.Load(); r != nil {
			r.cancel()
			<-r.done
		}
	}
}

func (b *b2HostWorker) drain(ctx context.Context) ReleaseReceipts {
	r := b.run.Load()
	if r == nil {
		return ReleaseReceipts{}
	}
	r.cancel()
	select {
	case <-r.done:
	case <-ctx.Done():
		return ReleaseReceipts{}
	}
	h := b.endpoint
	s := h.gate.Snapshot()
	receipts := r.receipts
	if h.audio != nil && !h.audio.drained() {
		receipts.AudioDone = false
	}
	if receipts.Complete() {
		h.gate.Acknowledge(h.epoch, s.GrantDenyFloor, receipts)
	}
	return receipts
}

// The session binding remains leased through commit, but its desktop input,
// capture and media have already stopped. Recheck both physical journals.
func (b *b2HostWorker) drainedForUpdate() bool {
	if b == nil {
		return false
	}
	r := b.run.Load()
	if r == nil {
		return false
	}
	r.mu.Lock()
	ok := r.released && r.receipts.Complete()
	r.mu.Unlock()
	if !ok || !r.live() || !b.endpoint.gate.Allows(executeInput) || residentDesktopState() != hostOrdinaryDesktop {
		return false
	}
	status := r.daemon.MaintenanceStatus()
	return status.Active && status.State == "drained" && status.DisplayRestored && status.LeaseReleased &&
		r.displayClean() && r.live()
}

func (r *b2HostRun) live() bool {
	h := r.owner.endpoint
	s := h.gate.Snapshot()
	now := windows.DurationSinceBoot()
	return r.ctx.Err() == nil && s.Scope == 0 && s.GrantDenyFloor == r.floor && s.WorkerEpoch == h.epoch &&
		s.ServiceEpoch == h.service && s.Lease.ValidAt(now) && (s.State == executionDisabled && s.Session == "" ||
		s.PeerRevision == r.peers && s.Desktop == hostaccess.UserDesktop && s.allows(executeVideo, now))
}

func (r *b2HostRun) displayClean() bool {
	active, ok := b2DisplayObservation(r.owner.dir, r.super, r.display)
	return ok && r.matchesBaseline(active)
}

func (r *b2HostRun) matchesBaseline(active displayobserve.TopologySnapshot) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.baseline.Paths) == 0 {
		r.baseline = active
	}
	return displayobserve.DiffTopologies(r.baseline, active).IsFullyRestored()
}

// An update worker never changes the display. Accept only an unambiguous
// physical baseline with a complete per-source DPI and exact signal readback.
// Keep native device paths in memory in the interactive worker only.
func b2DisplayObservation(dir string, super superScreenController, display *windisplay.Manager) (displayobserve.TopologySnapshot, bool) {
	var topology displayobserve.TopologySnapshot
	if !filepath.IsAbs(dir) || dir != serviceDisplayDir() || super == nil || display == nil {
		return topology, false
	}
	// OpenStore pins this exact installation's display directory. Reject
	// every journal object, including a dangling link or unreadable leaf.
	if !displayJournalsClear(dir) {
		return topology, false
	}
	cleanup := verifyDisplayCleanup(super, display)
	active, activeErr := super.HasActiveOutputs()
	snap, err := display.Query()
	if cleanup.Pending || cleanup.Err() != nil || activeErr != nil || !active || err != nil ||
		!snap.DPI.Supported || snap.DPI.Error != "" || snap.UserSID == "" {
		return topology, false
	}
	user, err := wintransfer.NewUserContext()
	if err != nil {
		return topology, false
	}
	defer user.Close()
	err = wintransfer.WithUserImpersonation(user, func() error {
		var err error
		topology, err = displayobserve.CaptureTopology()
		return err
	})
	return topology, err == nil && verifiedPhysicalDesktop(topology, snap) && displayJournalsClear(dir)
}

func verifiedPhysicalDesktop(topology displayobserve.TopologySnapshot, snap windisplay.Snapshot) bool {
	if !displayobserve.DiffTopologies(topology, topology).IsFullyRestored() {
		return false
	}
	primary := false
	for _, path := range topology.Paths {
		if path.EDIDManufactureID == 0xAB4D && path.EDIDProductCodeID == 0xD1CE {
			return false // SudoVDA can retain EDID after losing its path marker.
		}
		if path.IsPrimary && strings.EqualFold(path.MonitorDevicePath, snap.Target.MonitorDevicePath) {
			primary = path.DPIPercent == snap.DPI.CurrentPercent &&
				path.Mode.Desktop.Width == snap.CurrentMode.Width && path.Mode.Desktop.Height == snap.CurrentMode.Height
		}
	}
	return primary
}

func (r *b2HostRun) request(ctx context.Context, q b2HostRequest) error {
	if !r.live() || !manageipc.ValidID(q.session) || !cacheHex(q.peer, 64) ||
		residentDesktopState() != hostOrdinaryDesktop || !r.displayClean() {
		return errManagedUnavailable
	}
	q.id = manageipc.NewID()
	answered := make(chan bool, 1)
	r.mu.Lock()
	if r.pending.id != "" || r.released {
		r.mu.Unlock()
		return errManagedUnavailable
	}
	r.pending, r.answered = q, answered
	r.mu.Unlock()
	select {
	case allowed := <-answered:
		if allowed && r.live() && residentDesktopState() == hostOrdinaryDesktop {
			return nil
		}
	case <-ctx.Done():
		r.cancel()
	case <-time.After(4 * time.Second):
		r.cancel()
	}
	return errManagedUnavailable
}

func (r *b2HostRun) hello(ctx context.Context, peer, session string, readOnly bool) error {
	s := r.owner.endpoint.gate.Snapshot()
	if s.Session != "" {
		if s.Peer == peer && s.Session == session && s.Control != readOnly && r.live() {
			return nil
		}
		return errManagedUnavailable
	}
	op := hostControl
	if readOnly {
		op = hostRead
	}
	return r.request(ctx, b2HostRequest{peer: peer, session: session, op: op})
}

func (r *b2HostRun) admit(reconnect bool) (func(), error) {
	s := r.owner.endpoint.gate.Snapshot()
	if !r.live() || s.Session == "" {
		return nil, errManagedUnavailable
	}
	if reconnect {
		return nil, r.request(r.ctx, b2HostRequest{peer: s.Peer, session: s.Session, op: hostRenew})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released || r.offerUntil.IsZero() || !time.Now().Before(r.offerUntil) {
		return nil, errManagedUnavailable
	}
	r.offerUntil = time.Time{}
	return func() {
		r.mu.Lock()
		r.released = true
		r.mu.Unlock()
	}, nil
}

func (r *b2HostRun) drained(cleanup DisplayCleanupResult, agents error) {
	// No audio, file or clipboard channel can be negotiated by this adapter.
	// reset has joined the media workers, the capture source and input host.
	proof := r.device.receipts()
	proof.AgentsExited = agents == nil
	proof.CheckpointsPaused = true
	proof.AudioDone = true
	if audio := r.owner.endpoint.audio; audio != nil {
		audio.mu.Lock()
		proof.AudioDone = len(audio.leases) == 0
		audio.mu.Unlock()
	}
	proof.DisplayReadback = !cleanup.Pending && cleanup.Err() == nil && r.displayClean()
	r.mu.Lock()
	r.receipts = proof
	r.mu.Unlock()
}

type b2HostSignal struct {
	*rendezvous.Client
	profile rendezvous.SignalProfile
}

func (c *b2HostSignal) signalProfile(string) rendezvous.SignalProfile { return c.profile }

// Keep the protected signaling credential lease through the final WSS close.
// Restrict the inbound adapter to one authenticated WSS route. A peer whose
// effective route differs cannot silently fall back onto this connection.
func (r *b2HostRun) serve() {
	defer close(r.done)
	defer r.cancel()
	h := r.owner.endpoint
	if !r.live() || !isSystemSession(h.login.SessionID) || requireMedia() != nil {
		return
	}
	store, err := openMachineStore(h.loc)
	if err != nil {
		return
	}
	defer store.Close()
	current, state, err := loadManagedState(store, h.loc.ID)
	defer clear(state.Signal)
	defer clear(state.Identity)
	if err != nil || current != r.current || state.Peers.Revision != r.peers {
		return
	}
	writer, err := openServiceWriter(store, current, state)
	if err != nil {
		return
	}
	d := writer.latest.Load()
	clear(d.Key[:])
	if d.Floor != r.floor || d.Pending != "" || d.PendingScope != 0 {
		return
	}
	id, err := rendezvous.DecodeStoredIdentity(state.Identity)
	clear(state.Identity)
	if err != nil {
		return
	}
	defer clear(id.Private)
	if id.DeviceID != state.DeviceID {
		return
	}
	active, err := managedWorkerSignal(r.ctx)
	if err != nil {
		return
	}
	var profiles rendezvous.ProfileConfig
	if active != nil {
		defer active.release()
		profiles = active.V1
	} else if profiles, err = managedProfiles(state.Signal); err != nil {
		return
	}
	clear(state.Signal)
	peers := &b2PeerView{controllers: make(map[string]managedstate.Peer), live: r.live}
	var profile rendezvous.SignalProfile
	var cfg rendezvous.ClientConfig
	if active != nil && profiles.Version != 1 {
		v2 := effectiveSignalV2(active.V2.ProfileConfigV2)
		p, ok := simpleSignalServer(v2, v2.DefaultProfileID)
		if !ok {
			return
		}
		token, err := active.token(r.ctx, p)
		if err != nil {
			return
		}
		cfg, profile = singleServerConfig(id, p, token), signalDestinationV1(p)
		for peer, row := range state.Peers.Peers {
			paired, _, _ := controllerCeiling(state, peer)
			if route, ok := singleSignalRoute(v2, peer); ok && paired && !d.controllerBlocked(peer) && route.ID == p.ID {
				peers.controllers[peer] = row
			}
		}
	} else {
		profile = peerProfile(profiles, "")
		token, builtin := builtinTokenFor(profile)
		if !builtin && active != nil {
			token, err = active.readToken(r.ctx, profile.TokenRef, profile.TokenRequired, signalBinding(profile))
		} else if !builtin && profile.TokenRef != "" {
			return
		}
		if err != nil || profile.TokenRequired && token == "" || len(profile.ICEServers) > 0 {
			return
		}
		cfg = serverConfig(id, profile, token)
		for peer, row := range state.Peers.Peers {
			paired, _, _ := controllerCeiling(state, peer)
			if paired && !d.controllerBlocked(peer) && peerProfile(profiles, peer).ID == profile.ID {
				peers.controllers[peer] = row
			}
		}
	}
	if len(peers.controllers) == 0 || profile.ID == "" || profile.Mode != rendezvous.ModeSignalServer ||
		!strings.HasPrefix(profile.URL, "wss://") || !r.live() || !currentMatches(store, current) {
		return
	}
	r.super = windisplay.NewSuperScreenManager(filepath.Join(r.owner.dir, windisplay.SuperScreenJournalFilename))
	defer r.super.Close()
	r.display = windisplay.NewManager(filepath.Join(r.owner.dir, windisplay.JournalFilename))
	client, err := rendezvous.StartClient(r.ctx, cfg)
	if err != nil {
		return
	}
	defer client.Close()
	c := &b2HostSignal{client, profile}
	daemon := newHostDaemon(id, &localPeerStore{managed: peers}, c)
	r.daemon = daemon
	daemon.execution, daemon.probeDesktop = h.gate, residentDesktopState
	daemon.managedHello, daemon.managedAdmission, daemon.managedDrained = r.hello, r.admit, r.drained
	daemon.managedResume = func(peer, operation, session string) bool {
		if !r.live() || !r.displayClean() || residentDesktopState() != hostOrdinaryDesktop || !serviceRemoteAllowed() ||
			!currentMatches(store, current) || d.controllerBlocked(peer) {
			return false
		}
		login, err := winservice.ActiveConsoleUser()
		if err != nil || login != h.login {
			return false
		}
		subject := remoteUpdateSubject(h.loc.ID, state, peer, login)
		return subject != "" && winupdate.ServiceResumeAllowed(h.loc.ID, operation, subject, currentAppVersion(), session)
	}
	daemon.managedReady = func(peer string) (bool, bool) {
		s := h.gate.Snapshot()
		if h.updates == nil || s.State != executionDisabled || s.Session != "" || !r.live() ||
			windows.DurationSinceBoot() >= time.Duration(h.updates.until.Load()) ||
			daemon.MaintenanceStatus().Active || residentDesktopState() != hostOrdinaryDesktop {
			return false, false
		}
		paired, control, _ := controllerCeiling(state, peer)
		return paired && !d.controllerBlocked(peer), control && !d.Policy.Policies[managedstate.ControllerPolicy].Revoked
	}
	daemon.managedTerminal = func() {
		r.mu.Lock()
		r.terminal = true
		r.mu.Unlock()
	}
	sample := profileSampler(c, "", residentEndpoint, netip.Addr{})
	ep, _ := sample(r.ctx)
	daemon.lanIP = statusIP(ep)
	watcher := newEndpointWatcher(sample, 0, 0)
	watcher.onAvailable, watcher.onWithdraw = client.EndpointAvailable, watcher.withdraw
	daemon.changes = watcher.Changes()
	var workers sync.WaitGroup
	workers.Go(func() { watcher.Run(r.ctx, ep, ipNotifications(r.ctx)) })
	defer func() { r.cancel(); workers.Wait() }()
	_ = daemon.Run(r.ctx, PairedVideoHostConfig{RemoteUpdate: r.owner.service, Display: r.display, superScreen: r.super,
		DisableAudio: true, headlessDesktop: true, Redact: true, SampleEndpoint: residentEndpoint,
		Source: "desktop", ControlMode: "desktop", LiveDevice: func() input.Device {
			dev := wininput.NewAuthorizedDesktopSendInput(func() hostaccess.Desktop {
				if in := daemon.input.Load(); in != nil && (r.live() || in.access.neutralizing.Load()) &&
					in.authorizedDesktop() == hostaccess.UserDesktop {
					return hostaccess.UserDesktop
				}
				return hostaccess.Unknown
			})
			r.device.Device, r.device.locks = dev, dev
			return &r.device
		}})
}
