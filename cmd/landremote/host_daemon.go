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
	kind  hostAction
	allow bool
	reply chan error
}

// LeaseReleased describes the host's reservation. The updater must still
// acquire the exclusive lifetime guard to account for other processes.
type MaintenanceStatus struct {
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
	inboundState      string
	superScreenActive bool
}

func newHostDaemon(id *rendezvous.Identity, store *localPeerStore, c signalTransport) *HostDaemon {
	name, _ := os.Hostname()
	return &HostDaemon{id: id, store: store, client: c, guard: rendezvous.NewReplayGuard(), commands: make(chan hostCommand), policyChanged: make(chan struct{}, 1), networkChanged: make(chan struct{}, 1), done: make(chan struct{}), status: rendezvous.HostStatusPayload{Hostname: name, SessionState: hostDesktopUnknown}}
}

// Run serves successive sessions until shutdown. Call once per daemon. A future
// service can inject its own endpoint sampler, input device and capture source.
func (d *HostDaemon) Run(ctx context.Context, cfg PairedVideoHostConfig) error {
	defer close(d.done)
	cfg.Identity = d.id
	cfg.Store = d.store
	cfg.Client = d.client
	cfg.Resident = d
	d.runErr = RunPairedVideoHost(ctx, cfg)
	return d.runErr
}
func (d *HostDaemon) Snapshot() rendezvous.HostStatusPayload {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.status
	if d.maintenance.Active {
		p.Ready = false
	}
	if time.Since(d.observedAt) >= localObservationLease {
		p.SessionState, p.Ready, p.ControlMode = hostDesktopUnknown, false, ""
	}
	return p
}

// The media loop owns teardown. Never wait on that loop, a display lock or
// network I/O while acknowledging a maintenance request.
// There is only one update operation. The caller's reason is never forwarded
// to an IPC peer, to the remote controller or to a diagnostic log.
func (d *HostDaemon) BeginMaintenance(reason string) (MaintenanceStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-d.done:
		err := errors.New("主机已停止，无法确认会话清理状态")
		return maintenanceUnavailable(err), err
	default:
	}
	if !d.maintenance.Active {
		d.maintenance = MaintenanceStatus{Active: true, State: "draining"}
		d.notifyPolicy()
	}
	return d.maintenance, nil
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
	return d.maintenance
}

func (d *HostDaemon) AbortMaintenance() MaintenanceStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.maintenance = MaintenanceStatus{State: "idle"}
	d.notifyPolicy()
	return d.maintenance
}

// Called only by the media loop, after input, media, agents and the lease
// have been closed. An abort never interrupts an in-progress restoration.
func (d *HostDaemon) completeMaintenance(display DisplayCleanupResult, agentErr error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.maintenance.State != "draining" {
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
		d.inboundState = state
		d.mu.Unlock()
	}
}

func (d *HostDaemon) command(ctx context.Context, kind hostAction, allow bool) error {
	c := hostCommand{kind, allow, make(chan error, 1)}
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
	return (cfg.Resident == nil || !cfg.Resident.blockControl.Load()) &&
		(cfg.ControlAllowed == nil || cfg.ControlAllowed())
}

// configuredControlAllowed is the last local policy decision before availability
// and negotiated session constraints. Reading the tray checkbox never does I/O.
func (d *HostDaemon) configuredControlAllowed() bool {
	return d.configuredControl.Load() && !d.blockControl.Load()
}

func (d *HostDaemon) SetControlAllowed(ctx context.Context, allow bool) error {
	// Do not wait for a pending network write or SDP gather to release held keys.
	if !allow {
		d.blockControl.Store(true)
		if h := d.input.Load(); h != nil {
			h.deny()
		}
	}
	return d.command(ctx, hostSetPolicy, allow)
}

func (d *HostDaemon) DisconnectSession(ctx context.Context) error {
	return d.command(ctx, hostDisconnect, false)
}

func (d *HostDaemon) notifyPolicy() {
	select {
	case d.policyChanged <- struct{}{}:
	default:
	}
}

func (d *HostDaemon) desktopState() string {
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
func (d *HostDaemon) report(state, peer, mode string, desktopReady, superActive bool) {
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
	d.status.ActivePeer = rendezvous.ShortID(peer)
	d.status.Ready = available && !d.status.Busy && !d.maintenance.Active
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
	recs, _ := d.store.List()
	for _, rec := range recs {
		if !rec.IsRevoked() && rec.Role == rendezvous.RoleController {
			d.client.Watch(rec.DeviceID)
		}
	}
}

// A peer binding may require a different NIC from the default profile.
// Only the host loop calls this, and it never changes local control policy.
func (d *HostDaemon) peerAddress(peer string) string {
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
		recs, _ := d.store.List()
		for _, rec := range recs {
			if rec.Role == rendezvous.RoleController && !rec.IsRevoked() && d.client.PeerOnline(rec.DeviceID) {
				d.publish(rec.DeviceID)
			}
		}
		return
	}
	rec, pub, err := d.store.CheckAllowed(peer)
	if err != nil || rec.Role != rendezvous.RoleController {
		return
	}
	address := d.peerAddress(peer)
	p := d.Snapshot()
	if address != p.LANIP {
		p.LANIP = address
		available := address != "" && d.desktopReady && (p.SessionState == hostOrdinaryDesktop || p.SessionState == hostLoginScreen)
		p.Ready = available && !p.Busy && !d.MaintenanceStatus().Active
		p.ControlMode = ""
		if available {
			p.ControlMode = d.offeredMode
		}
	}
	now := time.Now()
	p.UpdatedAt = now.Unix()
	e, err := rendezvous.SignHostStatus(d.id, pub, statusSession, statusEpoch(d.client, peer, &d.clock), p, now)
	if err == nil {
		_ = d.client.SendRelay(peer, e)
	}
}
