package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/wininput"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type hostDiagLog struct {
	mu sync.Mutex
	f  *os.File
}

func hostDiagPath(flagPath string) string {
	if path := strings.TrimSpace(flagPath); path != "" {
		return path
	}
	return os.Getenv("LANDREMOTE_HOST_LOG")
}

func viewerDiagPath() string {
	return strings.TrimSpace(os.Getenv("LANDREMOTE_VIEWER_LOG"))
}

// The caller supplies redacted lines. Logging failures never interrupt the host.
func openHostDiagLog(path string) (io.Writer, func()) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, func() {}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, func() {}
	}
	w := &hostDiagLog{f: f}
	return w, func() {
		w.mu.Lock()
		if w.f != nil {
			_ = w.f.Close()
			w.f = nil
		}
		w.mu.Unlock()
	}
}

func (w *hostDiagLog) Write(p []byte) (int, error) {
	orig := len(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return orig, nil
	}
	for len(p) > 0 {
		line, rest, _ := bytes.Cut(p, []byte{'\n'})
		p = rest
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		// Write the whole line in one append so the service and worker can
		// share the file without interleaving timestamps and messages.
		_, _ = w.f.WriteString(stamp + " " + string(line) + "\n")
	}
	return orig, nil
}

func residentEndpoint(context.Context) (endpoint, error) {
	rows, e := physicalFast()
	if e != nil {
		return endpoint{}, e
	}
	return choose(rows, netip.Addr{})
}

var endpointIPv4 = regexp.MustCompile(`([0-9]{1,3}\.){3}[0-9]{1,3}`)

// The initial sample and the single status watcher share this log state.
type endpointDiagnostics struct {
	out     io.Writer
	redact  bool
	last    endpoint
	lastErr string
	lastLog time.Time
}

func (d *endpointDiagnostics) record(now time.Time, ep endpoint, err error) {
	if d.out == nil {
		return
	}
	var reason string
	if err != nil {
		reason = err.Error()
	}
	if sameEndpoint(ep, d.last) && ep.HasGateway == d.last.HasGateway && ep.PrefixLen == d.last.PrefixLen && reason == d.lastErr && !d.lastLog.IsZero() {
		if err == nil || now.Sub(d.lastLog) < 30*time.Second {
			return
		}
	}
	d.last, d.lastErr, d.lastLog = ep, reason, now
	var line string
	if err != nil {
		line = fmt.Sprintf("lan endpoint unavailable: %q", reason)
	} else {
		line = fmt.Sprintf("lan endpoint ready: interface=%q index=%d gateway=%t", ep.Interface, ep.Index, ep.HasGateway)
	}
	if d.redact {
		line = endpointIPv4.ReplaceAllString(line, "<redacted>")
	}
	fmt.Fprintln(d.out, line)
}

func ipNotifications(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	_, _ = watchOSIPChanges(ctx, func() { pulse(ch) })
	return ch
}

type networkWatch struct {
	changes     chan struct{}
	stop        func()
	sample      func() ([32]byte, error)
	poll        bool
	fingerprint [32]byte
	generation  uint64
}

// OS callbacks only invalidate the proof and pulse a coalescing channel.
// Each pulse changes the ticket so an older timer cannot reopen admission.
func (c *RouteCoordinator) invalidate(w *networkWatch) {
	c.pendingChanges.Add(1)
	invalidateNetwork()
	pulse(w.changes)
}

func (c *RouteCoordinator) subscribeNetwork(subscribe func(context.Context, func()) (func(), error), sample func() ([32]byte, error)) *networkWatch {
	w := &networkWatch{changes: make(chan struct{}, 1), sample: sample, generation: networkGeneration()}
	var err error
	w.stop, err = subscribe(c.ctx, func() { c.invalidate(w) })
	if err != nil {
		w.poll = true
		select {
		case c.events <- rendezvous.ClientEvent{Type: "watch_degraded_polling"}:
		default:
		}
		w.fingerprint, err = sample()
		if err != nil {
			c.invalidate(w)
		}
	}
	return w
}

func (c *RouteCoordinator) watchPairChanges() {
	pairs := time.NewTicker(time.Second)
	defer pairs.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-pairs.C:
			// Catch a revocation written by another process. Store I/O
			// must never delay withdrawal of a network generation.
			for _, s := range c.bindings() {
				if s.current() == nil {
					continue
				}
				rec, _, err := c.store.resolve(s.PeerID, s.Pair.Role)
				if err != nil || generationOf(rec) != s.Pair {
					c.withdrawBinding(s)
				}
			}
		}
	}
}

func (c *RouteCoordinator) withdrawNetwork() {
	for _, s := range c.bindings() {
		s.mu.Lock()
		a, cancel, old := s.ActiveAttempt, s.cancelPrepare, s.ControlReturn
		s.ControlReturn = nil
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if a != nil {
			a.revoke("network_changed")
			a.entry.closeDirect()
		}
		if old != nil {
			old.entry.closeDirect()
		}
	}
	c.closeListeners()
	for _, slot := range c.pool.unique {
		slot.entry.server.InvalidateNetwork()
	}
	pulse(c.changed)
}

func (c *RouteCoordinator) watchNetwork(w *networkWatch) {
	defer w.stop()
	defer c.closeListeners()
	var poll <-chan time.Time
	if w.poll {
		t := time.NewTicker(defaultFallbackPoll)
		defer t.Stop()
		poll = t.C
	}
	var rebuild <-chan time.Time
	var ticket uint64
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-poll:
			next, err := w.sample()
			if err != nil || next != w.fingerprint {
				w.fingerprint = next
				c.invalidate(w)
			} else if w.generation != networkGeneration() && c.pendingChanges.Load() == 0 {
				// Another runtime already withdrew this process-wide generation.
				c.pendingChanges.Add(1)
				pulse(w.changes)
			}
		case <-w.changes:
			ticket = c.pendingChanges.Load()
			c.withdrawNetwork()
			rebuild = time.After(defaultDebounceWindow)
		case <-rebuild:
			rebuild = nil
			if ticket != c.pendingChanges.Load() {
				continue
			}
			gen := networkGeneration()
			fingerprint, err := w.sample()
			if err != nil || c.openListeners() != nil {
				rebuild = time.After(defaultFallbackPoll)
				continue
			}
			if gen != networkGeneration() || !c.pendingChanges.CompareAndSwap(ticket, 0) {
				c.closeListeners()
				pulse(w.changes)
				continue
			}
			w.fingerprint, w.generation = fingerprint, gen
			c.EndpointAvailable(netip.Addr{}, netip.Addr{})
			pulse(c.changed)
		}
	}
}

type residentRun struct {
	dir                string
	reloadCh           chan struct{}
	repairFirewall     func(context.Context) desktopReply
	disableInboundHost bool
	WorkerID           string // immutable after construction (host.mu for zero-value fixtures)
	host               *HostDaemon
	tracker            *PeerStatusTracker
	router             *SignalRouter
	client             signalClient
	ctx                context.Context
	cancel             context.CancelFunc
	workers            sync.WaitGroup
	trackerErr         chan error
	closeLog           func()
	diag               io.Writer

	// Protected by router.mu. Each Begin/Abort cycle has its own identity.
	maintenanceWatch chan struct{}
}

func startResident(parent context.Context, o residentOptions, cfg runtimeSignal) (*residentRun, error) {
	if e := requireMedia(); e != nil {
		return nil, e
	}
	store := openPeerStore(o.dir)
	c, e := cfg.startRoutes(context.Background(), store, !o.disableInboundHost, lanDiscoveryEnabled)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(parent)
	mux := newSignalRouter(ctx, c)
	mux.dir = o.dir

	d := newHostDaemon(cfg.Identity, store, mux.host)
	d.status.InboundFirewallOK = localFirewall.cached().inboundOK()
	t := newPeerStatusTracker(cfg.Identity, store, mux.status)
	diagOut, closeDiag := openHostDiagLog(hostDiagPath(o.hostLog))
	r := &residentRun{
		dir: o.dir, reloadCh: make(chan struct{}), repairFirewall: repairWorkerFirewall,
		disableInboundHost: o.disableInboundHost, WorkerID: operationID(),
		host: d, tracker: t, router: mux, client: c, ctx: ctx, cancel: cancel,
		trackerErr: make(chan error, 1), closeLog: closeDiag, diag: diagOut,
	}
	redact := o.redact || diagOut != nil
	diag := endpointDiagnostics{out: diagOut, redact: redact}
	sample := profileSampler(c, "", residentEndpoint, netip.Addr{})
	sampleEndpoint := func(ctx context.Context) (endpoint, error) {
		ep, err := sample(ctx)
		diag.record(time.Now(), ep, err)
		return ep, err
	}
	ep, _ := sampleEndpoint(ctx)
	d.probeDesktop = residentDesktopState
	d.hostControlsAvailable = o.hostControlsAvailable
	d.lanIP = statusIP(ep)
	w := newEndpointWatcher(sampleEndpoint, 0, 0)
	w.onWithdraw = w.withdraw
	// This process owns signaling for both local and workbench viewers.
	w.onAvailable = c.EndpointAvailable
	d.changes = w.Changes()
	r.workers.Go(func() {
		// Publish from the ordinary host snapshot without waiting on COM
		// or invoking it under the admission lock.
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				ok := localFirewall.cached().inboundOK()
				d.mu.Lock()
				d.status.InboundFirewallOK = ok
				d.mu.Unlock()
			}
		}
	})
	if standaloneDomain() {
		mux.group = newGroupSync(o.dir, cfg.Identity, c, func() {
			d.revalidateInbound(ctx)
			t.Refresh()
			d.notifyPolicy()
		})
		if mux.group != nil {
			r.workers.Go(func() { mux.group.run(ctx) })
		}
	}
	r.workers.Add(4)
	if diagOut != nil && !o.disableInboundHost {
		r.workers.Go(r.watchHostTeardown)
	}
	go func() { defer r.workers.Done(); mux.Run(ctx) }()
	go func() { defer r.workers.Done(); w.Run(ctx, ep, ipNotifications(ctx)) }()
	go func() {
		defer r.workers.Done()
		if err := t.Run(ctx); err != nil {
			r.trackerErr <- err
			cancel()
			<-d.done
			c.Close()
		}
	}()
	go func() {
		defer r.workers.Done()
		if o.disableInboundHost {
			runControllerOnly(ctx, d, mux.host)
			return
		}
		_ = d.Run(ctx, PairedVideoHostConfig{Sharing: nativeSharing(),
			AudioPolicy:       newHostAudioPolicy(),
			Display:           windisplay.NewManager(store.displayJournal().Path),
			CertifyTextTarget: defaultMobileTextCertifier(),
			SampleEndpoint:    residentEndpoint, Source: "desktop", ControlMode: "desktop", Policy: o.policy,
			DisableAudio: o.disableAudio, SendSAS: residentSASSender(o.sasPipe), headlessDesktop: o.headlessDesktop,
			LiveDevice: func() input.Device {
				return wininput.NewAuthorizedDesktopSendInput(func() hostaccess.Desktop {
					if h := d.input.Load(); h != nil {
						return h.authorizedDesktop()
					}
					return hostaccess.Unknown
				})
			},
			ReconnectGrace: defaultReconnectGrace, Out: diagOut, Redact: redact,
		})
	}()
	return r, nil
}

// Keep the router draining so status and outbound viewers cannot be blocked
// by host traffic. No host media, input or session admission loop is started.
func runControllerOnly(ctx context.Context, d *HostDaemon, route *signalRoute) {
	defer close(d.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-route.in:
		case <-route.events:
		case <-d.policyChanged:
			if d.startRecovery(true) {
				d.completeMaintenance(DisplayCleanupResult{}, nil, d.finishRecovery())
			}
		}
	}
}

func (r *residentRun) requestReload() {
	close(r.reloadCh)
}

// The service reserves an exit margin after this budget. Leave a diagnostic
// before its hard stop without cancelling restoration or touching journals.
func (r *residentRun) watchHostTeardown() {
	select {
	case <-r.host.done:
		return
	case <-r.ctx.Done():
	}
	select {
	case <-r.host.done:
	case <-time.After(winservice.HostTeardownBudget):
		if !r.stopped() {
			fmt.Fprintf(r.diag, "host shutdown: media teardown and display recovery unconfirmed after %s\n", winservice.HostTeardownBudget)
		}
	}
}

func (r *residentRun) close() {
	r.cancel()
	r.workers.Wait()
	r.client.Close()
	if r.closeLog != nil {
		r.closeLog()
	}
}

func (r *residentRun) err() error {
	select {
	case err := <-r.trackerErr:
		return err
	default:
		return r.host.runErr
	}
}
func (r *residentRun) stopped() bool {
	select {
	case <-r.reloadCh:
		return true
	case <-r.host.done:
		return true
	default:
		return false
	}
}

// Both gates change together. No file, pipe or network operations while
// holding either lock. A change also invalidates pending maintenance snapshots.
func (r *residentRun) setPairReservation(active bool) bool {
	r.router.mu.Lock()
	defer r.router.mu.Unlock()
	d := r.host
	d.mu.Lock()
	defer d.mu.Unlock()
	if active && (r.stopped() || r.ctx.Err() != nil || d.execution != nil || d.pairingActive ||
		r.router.viewer != nil || r.router.maintenance || d.maintenance.Active || d.recoveryID != "" || d.recovering ||
		d.admissionPending || d.inboundState != "" || d.status.Busy || d.superScreenActive || localSessions.Load() != 0) {
		return false
	}
	d.pairingActive, r.router.pairingActive = active, active
	d.activityChangedLocked(active)
	d.notifyPolicy()
	return true
}

// Serialize the local and workbench route gates with the host transition.
// Existing routes stay open for the controller's signed close.
func (r *residentRun) beginMaintenance() (MaintenanceStatus, error) {
	return r.beginRound(context.Background(), "", nil, false)
}

func (r *residentRun) beginMaintenanceV2(ctx context.Context, id string, expected SessionActivitySnapshot) (MaintenanceStatus, error) {
	return r.beginRound(ctx, id, &expected, false)
}

// router.mu -> host.mu is the control domain for both the snapshot and
// compare-and-begin. No route or inbound reservation can race this check.
func (r *residentRun) beginRound(ctx context.Context, id string, expected *SessionActivitySnapshot, legacyIPC bool) (MaintenanceStatus, error) {
	if r.router != nil {
		r.router.mu.Lock()
		defer r.router.mu.Unlock()
	}
	d := r.host
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil {
		return maintenanceUnavailable(errMaintenanceOwner), errMaintenanceOwner
	}
	if d.admissionPending {
		return maintenanceUnavailable(errMaintenanceBusy), errMaintenanceBusy
	}
	if expected != nil {
		activeRetry := d.maintenance.Active && d.maintenance.ID == id
		if id == "" || expected.WorkerID == "" || expected.WorkerID != r.WorkerID ||
			!activeRetry && expected.ActivityRevision != r.activityRevisionLocked() {
			return d.maintenanceStatusLocked(), errActivityChanged
		}
	}
	s, err := d.beginMaintenanceLocked(id, legacyIPC)
	if err == nil && r.router != nil {
		if !r.router.maintenance {
			r.router.maintenanceGeneration++
		}
		r.router.maintenance = true
		if d.execution == nil && r.router.dir != "" && r.maintenanceWatch == nil {
			watch := make(chan struct{})
			r.maintenanceWatch = watch
			round := d.maintenance.ID
			r.workers.Go(func() { r.watchMaintenance(watch, round) })
		}
	}
	return s, err
}

// Begin is a one-shot RPC. Its connection closes even on success, whereas
// the elevated helper holds byte 1 continuously from before Begin through
// Setup. A timer only schedules a probe, it never authorizes admission.
func (r *residentRun) watchMaintenance(watch <-chan struct{}, round string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var ctxDone <-chan struct{}
	if r.ctx != nil {
		ctxDone = r.ctx.Done()
	}
	var hostDone <-chan struct{}
	if r.host != nil {
		hostDone = r.host.done
	}
	for {
		select {
		case <-ctxDone:
			return
		case <-hostDone:
			return
		case <-watch:
			return
		case <-tick.C:
		}
		// Only a standalone watcher may examine legacy lock bytes. A B2
		// admission barrier survives helper exit and requires a service
		// decision, including after a takeover during this watch.
		if !standaloneDomain() {
			continue
		}
		release, err := winupdate.LockMaintenanceRecovery(r.router.dir)
		if err != nil {
			continue
		}
		if !standaloneDomain() {
			release()
			continue
		}
		state := r.clearOrphanedMaintenance(watch, round)
		release()
		if state != "" && r.diag != nil {
			fmt.Fprintf(r.diag, "maintenance: owner released update locks during %s, reopened admission\n", state)
		}
		return
	}
}

// Called with both shared locks held. An Abort followed by another Begin
// may have retired this watch while we were opening the lock file.
func (r *residentRun) clearOrphanedMaintenance(watch <-chan struct{}, round string) string {
	r.router.mu.Lock()
	defer r.router.mu.Unlock()
	if r.maintenanceWatch != watch {
		return ""
	}
	d := r.host
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.execution != nil || !d.maintenance.Active || round == "" || d.maintenance.ID != round {
		return ""
	}
	r.maintenanceWatch = nil
	r.router.maintenance = false
	// Preserve diagnostics and let the media loop finish any restoration.
	// Inactive maintenance is exposed as idle, including on the status pipe.
	d.maintenance.Active = false
	d.activityChangedLocked(false)
	d.notifyPolicy()
	return d.maintenance.State
}

func (r *residentRun) abortMaintenance() MaintenanceStatus {
	return r.abortRound(context.Background(), "", false)
}

func (r *residentRun) abortMaintenanceV2(ctx context.Context, id string) MaintenanceStatus {
	if id == "" {
		return maintenanceUnavailable(errMaintenanceOwner)
	}
	return r.abortRound(ctx, id, false)
}

func (r *residentRun) abortRound(ctx context.Context, id string, legacyIPC bool) MaintenanceStatus {
	if r.router != nil {
		r.router.mu.Lock()
		defer r.router.mu.Unlock()
	}
	d := r.host
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil || d.maintenance.Active && (id != "" && d.maintenance.ID != id || legacyIPC && !d.legacyIPC) {
		return maintenanceUnavailable(errMaintenanceOwner)
	}
	if r.router != nil {
		if r.maintenanceWatch != nil {
			close(r.maintenanceWatch)
			r.maintenanceWatch = nil
		}
		r.router.maintenance = false
	}
	return d.abortMaintenanceLocked()
}

func (r *residentRun) activityRevisionLocked() uint64 {
	revision := r.host.activityRevision
	if r.router != nil {
		revision += r.router.activityRevision
	}
	return revision
}

// This snapshot must remain available while the host loop is blocked on
// display recovery. Do not consult input, display, tracker or network state.
func (r *residentRun) maintenanceStatus() (MaintenanceStatus, SessionActivitySnapshot, error) {
	return r.roundStatus(context.Background(), false)
}

func (r *residentRun) maintenanceStatusV2(ctx context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	return r.roundStatus(ctx, true)
}

func (r *residentRun) roundStatus(ctx context.Context, v2 bool) (MaintenanceStatus, SessionActivitySnapshot, error) {
	if r.host == nil || r.stopped() || ctx.Err() != nil {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	if r.router != nil {
		r.router.mu.Lock()
		defer r.router.mu.Unlock()
	}
	d := r.host
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.admissionPending {
		return maintenanceUnavailable(errMaintenanceBusy), SessionActivitySnapshot{}, errMaintenanceBusy
	}
	if r.WorkerID == "" {
		r.WorkerID = operationID()
	}
	s := d.maintenanceStatusLocked()
	if v2 {
		if d.recoveryID != "" && !s.Active {
			return maintenanceUnavailable(errMaintenanceBusy), SessionActivitySnapshot{}, errMaintenanceBusy
		}
		if s.Active {
			s.ID = d.maintenance.ID
		}
	}
	a := SessionActivitySnapshot{
		WorkerID: r.WorkerID, ActivityRevision: r.activityRevisionLocked(), AdmissionRevision: d.admissionRevision,
		Busy: d.status.Busy || d.inboundState != "", InboundState: d.inboundState,
		SuperScreenActive: d.superScreenActive, ActiveSessions: int(localSessions.Load()),
	}
	if a.Busy && a.InboundState == "" {
		a.InboundState = "connected"
	}
	a.CanDisconnectInbound = a.Busy
	if r.router != nil {
		a.AdmissionRevision += r.router.admissionRevision
		if r.router.viewer != nil {
			a.OutboundState = "active"
		}
	}
	a.SessionBusy = d.pairingActive || a.Busy || a.ActiveSessions > 0 || a.OutboundState != ""
	return s, a, nil
}

// Both the local workbench and the authenticated pipe use this exact
// observation and command path. No host objects cross the boundary.
func (r *residentRun) observation() *workbenchSnapshot {
	if r.stopped() {
		return nil
	}
	p := r.host.Snapshot()
	connected := r.client.Connected()
	peers, _ := r.tracker.Snapshot()
	n := int(localSessions.Load())
	s := &workbenchSnapshot{
		Peers: peers, Host: residentTrayLabel(p, connected), Busy: p.Busy,
		ControlAllowed: r.host.configuredControlAllowed(),
		ActiveSessions: n, SessionBusy: n > 0 || p.Busy,
		local: p, connected: connected,
	}
	if active := r.host.ActiveInbound(); active != nil && p.Busy {
		s.ActivePeerID, s.ActivePeerName, s.ActivePeerSource = active.DeviceID, active.Name, active.Source
		s.ActiveSince, s.ActiveControlPolicy = active.ConnectedAt, active.ControlPolicy
	}
	if client := defaultPairClient(r.client); client != nil {
		s.ServerConfigured = true
		s.CanPairServer = client.CanPair()
	}
	if r.disableInboundHost {
		s.Host = "需启用系统服务"
	}
	if r.host.id != nil {
		s.DeviceID = r.host.id.DeviceID
	}
	if in := r.host.input.Load(); p.Busy && in != nil {
		s.diagnostic = in.diagnosticText()
	}
	return s
}

func (r *residentRun) command(ctx context.Context, q workbenchRequest) string {
	if r.stopped() {
		return "host-unavailable"
	}
	switch q.Op {
	case "refresh":
		if r.tracker.refreshNow(ctx) != nil {
			return "refresh-failed"
		}
	case "set-control":
		if r.disableInboundHost {
			return "host-unavailable"
		}
		if r.host.SetControlAllowed(ctx, *q.Allowed) != nil || r.host.configuredControlAllowed() != *q.Allowed {
			return "policy-failed"
		}
	case "disconnect":
		if !r.host.Snapshot().Busy || q.Peer != "" && q.Peer != r.host.ActivePeerID() {
			return "not-controlled"
		}
		if r.host.disconnectPeer(ctx, q.Peer) != nil {
			return "disconnect-failed"
		}
	}
	return "ok"
}

func (r *residentRun) openSignal(ctx context.Context, peer string, cancel context.CancelFunc) (signalTransport, func(), error) {
	return r.router.openViewer(ctx, peer)
}
func (r *residentRun) networkChanges() <-chan struct{} { return r.host.networkChanged }
func (r *residentRun) peerStore() *localPeerStore      { return r.host.store }
func (r *residentRun) viewerContext() context.Context  { return r.ctx }
