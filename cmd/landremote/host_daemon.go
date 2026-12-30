package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/hostaccess"
	"landremote/internal/rendezvous"
)

const (
	statusSession         = "status"
	byeHostUnavailable    = "host_unavailable" // Older hosts also used this for a missing desktop.
	byeDesktopUnavailable = "desktop_unavailable"
	byeSourceFailed       = "source_failed"
	// Older hosts reported "desktop" unconditionally. Do not treat that value as evidence.
	hostOrdinaryDesktop   = "ordinary-desktop"
	hostDesktopUnknown    = "unknown"
	hostDesktopSwitching  = "switching"
	hostLoginScreen       = "login-screen"
	localObservationLease = 2 * time.Second
)

// Separate sequence space from media epochs. A wall-clock seed allows a
// normally restarted producer to supersede pre-restart messages immediately.
type statusClock uint64

func (c *statusClock) next() uint64 {
	v := uint64(time.Now().UnixNano())
	if v <= uint64(*c) {
		v = uint64(*c) + 1
	}
	*c = statusClock(v)
	return v
}

type hostAction uint8

const (
	hostDisconnect hostAction = iota
	hostReserveIdle
	hostSetPolicy
)

type hostCommand struct {
	peer  string // optional target checked by the host loop at disconnect time
	kind  hostAction
	allow bool
	reply chan error
}

// LeaseReleased describes the host's reservation. The updater must still
// acquire the exclusive lifetime guard to account for other processes.
type MaintenanceStatus struct {
	ID              string `json:",omitempty"`
	Active          bool
	State           string // idle, draining, drained, failed
	DisplayRestored bool
	LeaseReleased   bool
	Error           string
}

func maintenanceUnavailable(err error) MaintenanceStatus {
	return MaintenanceStatus{State: "failed", Error: err.Error()}
}

// HostDaemon has no HWND, registry, or service-manager dependencies. Its media
// event loop serializes admission, permission changes and encrypted broadcasts.
type HostDaemon struct {
	// Bound before Run. A managed host must never fall through to the
	// standalone lock file or local policy writer when a service is offline.
	execution          *revocationBarrier
	managedHello       func(context.Context, string, string, bool) error
	managedResume      func(peer, operation, session string) bool
	managedReady       func(string) (available, control bool)
	managedDrained     func(DisplayCleanupResult, error)
	managedTerminal    func()
	managedAdmission   func(reconnect bool) (release func(), err error)
	persistRestriction func(ExecutionSnapshot) error
	pairingActive      bool // set together with SignalRouter.pairingActive under router.mu -> host.mu
	admissionPending   bool // protected by mu

	// Presentation only; this callback never grants input or authorizes capture.
	hostControlsAvailable func() bool

	runErr            error         // published by closing done
	probeDesktop      func() string // read-only; safe from both the media loop and epoch worker
	lanIP             string        // default endpoint; media loop owns updates
	offeredMode       string
	desktopReady      bool
	observedAt        time.Time   // protected with status by mu
	configuredControl atomic.Bool // UI observation only; never used to grant input
	blockControl      atomic.Bool
	input             atomic.Pointer[pairedHostInput]
	id                *rendezvous.Identity
	store             *localPeerStore
	client            signalTransport
	guard             *rendezvous.ReplayGuard
	clock             statusClock
	commands          chan hostCommand
	policyChanged     chan struct{}
	networkChanged    chan struct{}
	changes           <-chan endpoint
	done              chan struct{}
	mu                sync.RWMutex
	status            rendezvous.HostStatusPayload
	maintenance       MaintenanceStatus
	legacyIPC         bool
	boundRound        bool
	recovering        bool
	recoveryID        string
	sessionActivityClock
	inboundState      string
	activePeerID      string
	activePeerName    string
	activePeerSource  string
	activeSince       int64
	activePair        rendezvous.PeerRecord
	superScreenActive bool
}

func newHostDaemon(id *rendezvous.Identity, store *localPeerStore, c signalTransport) *HostDaemon {
	name, _ := os.Hostname()
	return &HostDaemon{id: id, store: store, client: c, guard: mediaReplayGuard(c), commands: make(chan hostCommand), policyChanged: make(chan struct{}, 1), networkChanged: make(chan struct{}, 1), done: make(chan struct{}), status: rendezvous.HostStatusPayload{Hostname: name, SessionState: hostDesktopUnknown}}
}

// The daemon constructs its local authority once, across all video epochs.
var daemonAudioPolicy = func(*HostDaemon) HostAudioAuthorizer { return newHostAudioPolicy() }

// Run serves successive sessions until shutdown. Call once per daemon. A future
// service can inject its own endpoint sampler, input device and capture source.
func (d *HostDaemon) Run(ctx context.Context, cfg PairedVideoHostConfig) error {
	defer close(d.done)
	cfg.Identity = d.id
	cfg.Store = d.store
	cfg.Client = d.client
	cfg.Resident = d
	if cfg.AudioPolicy == nil {
		cfg.AudioPolicy = daemonAudioPolicy(d)
	}
	d.runErr = RunPairedVideoHost(ctx, cfg)
	return d.runErr
}
func (d *HostDaemon) Snapshot() rendezvous.HostStatusPayload {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.status
	if d.maintenance.Active || d.pairingActive {
		p.Ready = false
	}
	if time.Since(d.observedAt) >= localObservationLease || d.execution != nil && !d.execution.Allows(executeVideo) {
		p.SessionState, p.Ready, p.ControlMode = hostDesktopUnknown, false, ""
	}
	return p
}

func newMaintenanceID() string { return operationID() }

var errMaintenanceBusy = errors.New("另一轮更新维护或显示恢复尚未结束")

// The media loop owns teardown. The legacy reason requests an automatically
// generated round. A supplied round ID is never forwarded to a remote peer.
func (d *HostDaemon) BeginMaintenance(reason string, round ...string) (MaintenanceStatus, error) {
	id := ""
	if len(round) != 0 {
		id = round[0]
	} else if reason != "update_maintenance" {
		id = reason
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.beginMaintenanceLocked(id, false)
}

func (d *HostDaemon) beginMaintenanceLocked(id string, legacyIPC bool) (MaintenanceStatus, error) {
	select {
	case <-d.done:
		err := errors.New("主机已停止，无法确认会话清理状态")
		return maintenanceUnavailable(err), err
	default:
	}
	if d.pairingActive {
		return maintenanceUnavailable(errMaintenanceBusy), errMaintenanceBusy
	}
	if d.maintenance.Active {
		if id != "" && id != d.maintenance.ID || legacyIPC && !d.legacyIPC {
			return d.maintenance, errMaintenanceBusy
		}
		return d.maintenanceStatusLocked(), nil
	}
	if d.recoveryID != "" {
		return maintenanceUnavailable(errMaintenanceBusy), errMaintenanceBusy
	}
	d.boundRound = id != ""
	if !d.boundRound {
		id = newMaintenanceID()
	}
	d.legacyIPC = legacyIPC
	d.maintenance = MaintenanceStatus{ID: id, Active: true, State: "draining"}
	if d.recovering {
		// A normal disconnect already in progress belongs to this round.
		d.recoveryID = id
	}
	d.notifyPolicy()
	d.activityChangedLocked(false)
	return d.maintenanceStatusLocked(), nil
}

func (d *HostDaemon) MaintenanceStatus() MaintenanceStatus {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.maintenanceStatusLocked()
}

func (d *HostDaemon) maintenanceStatusLocked() MaintenanceStatus {
	if !d.maintenance.Active {
		return MaintenanceStatus{State: "idle"}
	}
	s := d.maintenance
	if d.legacyIPC {
		// Older workbench decoders reject unknown fields, including nested ID.
		s.ID = ""
	}
	return s
}

func (d *HostDaemon) AbortMaintenance(round ...string) MaintenanceStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(round) != 0 && d.maintenance.ID != round[0] {
		return d.maintenanceStatusLocked()
	}
	return d.abortMaintenanceLocked()
}

func (d *HostDaemon) abortMaintenanceLocked() MaintenanceStatus {
	if d.maintenance.Active {
		d.activityChangedLocked(false)
	}
	d.maintenance = MaintenanceStatus{State: "idle"}
	d.notifyPolicy()
	return d.maintenance
}

// The media loop claims the round before starting any blocking teardown.
// Abort may reopen admission but a second round cannot claim the same work.
func (d *HostDaemon) startRecovery(maintenance bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	draining := d.maintenance.Active && d.maintenance.State == "draining"
	if maintenance && !draining {
		return false
	}
	d.recovering = true
	if draining {
		d.recoveryID = d.maintenance.ID
	}
	return true
}

func (d *HostDaemon) finishRecovery() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	id := d.recoveryID
	d.recovering, d.recoveryID = false, ""
	return id
}

// Called only by the media loop, after input, media, agents and the lease
// have been closed. An abort never interrupts an in-progress restoration.
func (d *HostDaemon) completeMaintenance(display DisplayCleanupResult, agentErr error, round ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	completedID := d.maintenance.ID
	if len(round) != 0 {
		completedID = round[0]
	} else if d.boundRound {
		// Old, unbound callers cannot finish a supervised round.
		return
	}
	if !d.maintenance.Active || d.maintenance.State != "draining" || d.maintenance.ID != completedID {
		// Preserve orphan diagnostics without publishing a completion.
		if !d.maintenance.Active && d.maintenance.State == "draining" && d.maintenance.ID == completedID {
			if display.Pending || display.Err() != nil {
				d.maintenance.Error = "显示器恢复未完成"
			} else if agentErr != nil {
				d.maintenance.Error = errAgentExit.Error()
			}
		}
		return
	}
	var problems []string
	if display.SuperScreenErr != nil {
		problems = append(problems, "超级屏未能安全退出，请检查实体显示器")
	}
	if display.PhysicalErr != nil || (display.Pending && display.SuperScreenErr == nil) {
		problems = append(problems, "实体显示器设置尚未确认恢复，请解锁主机并检查显示设置")
	}
	d.maintenance.DisplayRestored = len(problems) == 0
	if agentErr != nil {
		problems = append(problems, errAgentExit.Error())
	}
	d.maintenance.LeaseReleased = true
	d.maintenance.State = "drained"
	if len(problems) != 0 {
		d.maintenance.State = "failed"
		d.maintenance.Error = strings.Join(problems, "。")
	}
}

func (d *HostDaemon) setInboundState(state string) {
	if d != nil {
		d.mu.Lock()
		d.setInboundStateLocked(state)
		d.mu.Unlock()
	}
}

func (d *HostDaemon) setInboundStateLocked(state string) {
	if state != d.inboundState || state == "reconnecting" {
		d.inboundState = state
		d.activityChangedLocked(state != "")
	}
}

// Each owner serializes this clock with the state it describes. A second
// counter distinguishes just closing a session from admitting and closing a
// replacement between two observations, including during a UAC prompt.
type sessionActivityClock struct {
	activityRevision, admissionRevision uint64
	activityWake                        func() // nonblocking signal only, called under the owner's mutex
}

func (c *sessionActivityClock) activityChangedLocked(admission bool) {
	c.activityRevision++
	if admission {
		c.admissionRevision++
	}
	if c.activityWake != nil {
		c.activityWake()
	}
}

// Publish a reservation or replacement epoch under the same mutex used for
// v2 Compare-and-Begin. The file lease alone cannot identify a reconnect.
func (d *HostDaemon) reserveInbound(dir string, lease *func()) error {
	if d != nil && d.execution != nil {
		return d.reserveManagedInbound(lease)
	}
	var round uint64
	if d != nil {
		d.mu.Lock()
		if d.maintenance.Active || d.admissionPending || d.pairingActive {
			d.mu.Unlock()
			return errUpdateMaintenanceActive
		}
		d.admissionPending = true
		round = d.activityRevision
		d.mu.Unlock()
	}
	reconnect := *lease != nil
	acquire := acquireSessionLease
	if reconnect {
		// S0 is already held. Only try S1, never wait for maintenance.
		acquire = acquireSessionAdmission
	}
	release, err := acquire(dir)
	if d != nil {
		d.mu.Lock()
		d.admissionPending = false
		if err == nil && (d.maintenance.Active || d.activityRevision != round) {
			err = errUpdateMaintenanceActive
		}
	}
	if err == nil && !reconnect {
		*lease = release
		if d != nil {
			d.setInboundStateLocked("connecting")
		}
	}
	if d != nil {
		if err == nil && reconnect {
			d.activityChangedLocked(true)
		}
		d.mu.Unlock()
	}
	if release != nil && (err != nil || reconnect) {
		release()
	}
	return err
}

// An authenticated service grant is the only admission evidence in a worker.
// Check the precise session again after SDP gathering, which may have outlived
// a heartbeat, revocation or desktop change.
func (d *HostDaemon) admissionBlocked(dir, peer, session string) bool {
	if d == nil || d.execution == nil {
		return isMaintenanceAdmissionActive(dir)
	}
	s := d.execution.Snapshot()
	return s.Peer != peer || s.Session != session || !d.execution.Allows(executeVideo)
}

// Keep the route lock free while the service acquires S1/S0. On reconnect the
// service already holds S0 and must use ReconnectAdmissionTryOnly. Recheck the
// local round and live grant before publishing either kind of reservation.
func (d *HostDaemon) reserveManagedInbound(lease *func()) error {
	d.mu.Lock()
	if d.maintenance.Active || d.admissionPending || d.managedAdmission == nil || !d.execution.Allows(executeVideo) {
		d.mu.Unlock()
		return errUpdateMaintenanceActive
	}
	d.admissionPending = true
	round, reconnect := d.activityRevision, *lease != nil
	expected := d.execution.Snapshot()
	d.mu.Unlock()

	release, err := d.managedAdmission(reconnect)
	d.mu.Lock()
	d.admissionPending = false
	current := d.execution.Snapshot()
	expected.Lease = current.Lease // a heartbeat can renew only the same grant
	if err == nil && (d.maintenance.Active || round != d.activityRevision || current != expected || !d.execution.Allows(executeVideo) ||
		(release == nil) != reconnect) {
		err = errUpdateMaintenanceActive
	}
	if err == nil {
		if reconnect {
			d.activityChangedLocked(true)
		} else {
			*lease = release
			d.setInboundStateLocked("connecting")
		}
	}
	d.mu.Unlock()
	if err != nil {
		if reconnect {
			d.execution.Invalidate()
		}
		if release != nil {
			release()
		}
	}
	return err
}

func (d *HostDaemon) command(ctx context.Context, kind hostAction, allow bool) error {
	return d.submitCommand(ctx, hostCommand{kind: kind, allow: allow})
}

func (d *HostDaemon) submitCommand(ctx context.Context, c hostCommand) error {
	c.reply = make(chan error, 1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.done:
		return errors.New("host stopped")
	case d.commands <- c:
	}
	select {
	case err := <-c.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (cfg PairedVideoHostConfig) localControlAllowed() bool {
	if d := cfg.Resident; d != nil && d.execution != nil {
		return !d.blockControl.Load() && d.execution.Allows(executeInput)
	}
	return (cfg.Resident == nil || !cfg.Resident.blockControl.Load()) &&
		(cfg.ControlAllowed == nil || cfg.ControlAllowed())
}

// configuredControlAllowed is the last local policy decision before availability
// and negotiated session constraints. Reading the tray checkbox never does I/O.
func (d *HostDaemon) configuredControlAllowed() bool {
	if d.execution != nil {
		return !d.blockControl.Load() && d.execution.Allows(executeInput)
	}
	return d.configuredControl.Load() && !d.blockControl.Load()
}

func (d *HostDaemon) SetControlAllowed(ctx context.Context, allow bool) error {
	if d.execution != nil {
		if allow {
			return errors.New("managed control requires administrator approval")
		}
		return d.execution.Restrict(revokeControl, d.persistRestriction)
	}
	// Do not wait for a pending network write or SDP gather to release held keys.
	if !allow {
		d.blockControl.Store(true)
		if h := d.input.Load(); h != nil {
			h.deny()
		}
	}
	return d.command(ctx, hostSetPolicy, allow)
}

func (d *HostDaemon) ActivePeerID() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.activePeerID
}

// The full local identity never enters HostStatusPayload or a remote reply.
func (d *HostDaemon) ActiveInbound() *desktopActiveInbound {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.activePeerID == "" {
		return nil
	}
	policy := "read-only"
	if d.status.ControlMode != "" && !d.blockControl.Load() {
		policy = "allowed"
	}
	return &desktopActiveInbound{DeviceID: d.activePeerID, Name: d.activePeerName, Source: d.activePeerSource, ConnectedAt: d.activeSince, ControlPolicy: policy}
}

func (d *HostDaemon) revalidateInbound(ctx context.Context) {
	d.mu.RLock()
	id, original := d.activePeerID, d.activePair
	d.mu.RUnlock()
	if id == "" {
		return
	}
	current, _, err := d.store.inbound(id)
	if err == nil && (original.DeviceID == "" || sameControllerPair(original, current)) {
		return
	}
	if d.ActivePeerID() == id {
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_ = d.disconnectPeer(wait, id)
	}
}

func (d *HostDaemon) DisconnectSession(ctx context.Context) error {
	return d.disconnectPeer(ctx, "")
}

func (d *HostDaemon) disconnectPeer(ctx context.Context, peer string) error {
	if d.execution != nil {
		return d.execution.Restrict(revokeSession, d.persistRestriction)
	}
	return d.submitCommand(ctx, hostCommand{kind: hostDisconnect, peer: peer})
}

func (d *HostDaemon) notifyPolicy() {
	select {
	case d.policyChanged <- struct{}{}:
	default:
	}
}

func (d *HostDaemon) desktopState() string {
	if b := d.execution; b != nil {
		s := b.Snapshot()
		if d.managedHello != nil && (d.probeDesktop == nil || d.probeDesktop() != hostOrdinaryDesktop || s.Desktop != hostaccess.UserDesktop) {
			return hostDesktopUnknown
		}
		if b.now == nil || !s.allows(executeVideo, b.now()) {
			return hostDesktopUnknown
		}
		if s.Desktop == hostaccess.UserDesktop {
			return hostOrdinaryDesktop
		}
		return hostLoginScreen
	}
	if d.probeDesktop != nil {
		switch state := d.probeDesktop(); state {
		case hostOrdinaryDesktop, hostDesktopSwitching, hostLoginScreen:
			return state
		}
	}
	return hostDesktopUnknown
}

// report is observational only. Neither a status request nor recovery of the
// desktop may grant input to a session that was read-only or revoked.
func (d *HostDaemon) report(state, peer, mode string, desktopReady, superActive bool, rec rendezvous.PeerRecord) {
	d.desktopReady, d.offeredMode = desktopReady, mode
	available := desktopReady && d.lanIP != ""
	if !available {
		mode = ""
	}
	d.mu.Lock()
	old := d.status
	d.status.SessionState = state
	d.status.LANIP = d.lanIP
	d.status.Busy = peer != ""
	if d.activePeerID != peer {
		d.activePeerID, d.activePair = peer, rec
		d.activePeerName, d.activePeerSource, d.activeSince = "", "", 0
		if peer != "" {
			d.activePeerName = statusDeviceName(PeerStatus{ID: peer, Label: rec.Label})
			d.activePeerSource = accessSource(rec)
			d.activeSince = time.Now().Unix()
		}
	}
	d.status.ActivePeer = rendezvous.ShortID(peer)
	if old.Busy != d.status.Busy || old.ActivePeer != d.status.ActivePeer || d.superScreenActive != superActive {
		d.activityChangedLocked(peer != "" && old.ActivePeer != d.status.ActivePeer)
	}
	d.status.Ready = available && !d.status.Busy && !d.maintenance.Active && !d.pairingActive
	d.superScreenActive = superActive
	d.status.ControlMode = mode
	changed := old != d.status || time.Since(d.observedAt) >= localObservationLease
	d.observedAt = time.Now()
	d.mu.Unlock()
	if changed {
		d.publish("")
	}
}

func privateIP(ip netip.Addr) string {
	if ip.Is4() && ip.IsPrivate() {
		return ip.String()
	}
	return ""
}

func (d *HostDaemon) watchControllers() {
	recs, _ := d.store.accessList(rendezvous.RoleController)
	for _, rec := range recs {
		if !rec.IsRevoked() && rec.CanBeControlledBy() {
			d.client.Watch(rec.DeviceID)
		}
	}
}

// A peer binding may require a different NIC from the default profile.
// Only the host loop calls this, and it never changes local control policy.
func (d *HostDaemon) peerAddress(peer string) string {
	if c := coordinatorFor(d.client); c != nil {
		if a := c.active(directKey{peer, inboundStatusKey}); a.valid() {
			return a.ApprovedEgress.Source.String()
		}
		for _, s := range c.bindings() {
			if s.PeerID == peer {
				if a := s.current(); a.valid() {
					return a.ApprovedEgress.Source.String()
				}
			}
		}
		return ""
	}
	if activeProfile(d.client, peer).ID == activeProfile(d.client, "").ID {
		return d.lanIP
	}
	ep, err := profileSampler(d.client, peer, residentEndpoint, netip.Addr{})(context.Background())
	if err != nil {
		return ""
	}
	return statusIP(ep)
}

func (d *HostDaemon) publish(peer string) {
	if !d.client.Connected() {
		return
	}
	if peer == "" {
		recs, _ := d.store.accessList(rendezvous.RoleController)
		for _, rec := range recs {
			if rec.CanBeControlledBy() && !rec.IsRevoked() && d.client.PeerOnline(rec.DeviceID) {
				d.publish(rec.DeviceID)
			}
		}
		return
	}
	rec, pub, err := d.store.inbound(peer)
	if err != nil || !rec.CanBeControlledBy() {
		return
	}
	address := d.peerAddress(peer)
	p := d.Snapshot()
	p.ActivePeer = ""
	if address != p.LANIP {
		p.LANIP = address
		available := address != "" && d.desktopReady && (p.SessionState == hostOrdinaryDesktop || p.SessionState == hostLoginScreen)
		d.mu.RLock()
		p.Ready = available && !p.Busy && !d.maintenance.Active && !d.pairingActive
		d.mu.RUnlock()
		p.ControlMode = ""
		if available {
			p.ControlMode = d.offeredMode
		}
	}
	// Only an authenticated peer receives the standby projection. It
	// conveys no authority to capture, inject input or accept an offer.
	if d.managedReady != nil && !p.Busy && address != "" {
		if ready, control := d.managedReady(peer); ready {
			p.SessionState, p.Ready, p.ControlMode = hostOrdinaryDesktop, true, ""
			if control {
				p.ControlMode = "desktop"
			}
		}
	}
	now := time.Now()
	p.UpdatedAt = now.Unix()
	e, err := rendezvous.SignHostStatus(d.id, pub, statusSession, statusEpoch(d.client, peer, &d.clock), p, now)
	if err == nil {
		_ = d.client.SendRelay(peer, e)
	}
}
