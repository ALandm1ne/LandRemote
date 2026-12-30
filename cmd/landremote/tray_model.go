package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

type controllerBackend interface {
	observation() *workbenchSnapshot
	command(context.Context, workbenchRequest) string
	beginMaintenance() (MaintenanceStatus, error)
	maintenanceStatus() (MaintenanceStatus, SessionActivitySnapshot, error)
	abortMaintenance() MaintenanceStatus
	viewerContext() context.Context
	openSignal(context.Context, string, context.CancelFunc) (signalTransport, func(), error)
	peerStore() *localPeerStore
	networkChanges() <-chan struct{}
}

// Busy is the inbound reservation. A worker may also see another
// workbench's outbound route, which this model cannot cancel.
type SessionActivitySnapshot struct {
	ModelID, WorkerID                         string
	ModelRevision, ActivityRevision           uint64
	ModelAdmissionRevision, AdmissionRevision uint64
	Busy, SessionBusy                         bool
	ActiveSessions                            int
	InboundState, OutboundState               string
	SuperScreenActive                         bool
	CanDisconnectInbound, CanStopOutbound     bool
}

type maintenanceBackendV2 interface {
	maintenanceStatusV2(context.Context) (MaintenanceStatus, SessionActivitySnapshot, error)
	beginMaintenanceV2(context.Context, string, SessionActivitySnapshot) (MaintenanceStatus, error)
	abortMaintenanceV2(context.Context, string) MaintenanceStatus
}

var errActivityChanged = errors.New("远程会话状态已变化，请重新确认更新")

var errMaintenanceOwner = errors.New("无法确认远程会话归属，请在管理此主机的 LandRemote 实例中操作")

func (m *trayModel) backendLocked() controllerBackend {
	if m.external != nil {
		return m.external
	}
	if m.r != nil {
		return m.r
	}
	return nil
}

func initTrayModel(ctx context.Context, o residentOptions, id *rendezvous.Identity, external controllerBackend) *trayModel {
	ctx, cancel := context.WithCancel(ctx)
	return &trayModel{ModelID: operationID(), ctx: ctx, cancel: cancel, o: o, id: id, external: external}
}

// Only snapshots cross onto the Win32 thread. Native capture, WSS I/O and
// pairing never call into HWNDs or wait for the window message pump.
type trayModel struct {
	ModelID string
	sessionActivityClock
	startFailed           bool
	outputs               outputCache
	audioMuted            atomic.Bool // read-only applied mute mirror
	playback              *audioControl
	mediaTail             chan struct{} // ordered writers, never held up by enumeration
	ctx                   context.Context
	cancel                context.CancelFunc
	o                     residentOptions
	id                    *rendezvous.Identity
	mu                    sync.Mutex
	maintenanceMu         sync.Mutex // serialize begin/abort without holding mu over IPC
	maintenance           bool
	maintenanceGeneration uint64
	maintenanceID         string
	abortPendingID        string // only an unacknowledged abort can be cleared by a later idle observation
	r                     *residentRun
	external              controllerBackend
	runController         func(context.Context, PairedVideoControllerConfig) error // optional alternate media backend; fixed at construction
	qtViewers             bool                                                     // desktop-bridge owns Qt; tray and standalone retain their native viewer
	qtLaunch              *qtViewerLaunch
	viewer                *localViewer
	assistInbound         bool
	pairing               bool
	msg                   string
	pairState             desktopPairState
	pairCancel            context.CancelFunc
	expires               time.Time
	workers               sync.WaitGroup
}

// Wake functions may only signal a buffered channel. Register the signal on a
// replacement resident too, so pairing or a refresh cannot silence preemption.
func (m *trayModel) setActivityWake(wake func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activityWake = wake
	m.bindActivityWakeLocked()
}

func (m *trayModel) bindActivityWakeLocked() {
	if r := m.r; r != nil {
		if router := r.router; router != nil {
			router.mu.Lock()
			router.activityWake = m.activityWake
			router.mu.Unlock()
		}
		if d := r.host; d != nil {
			d.mu.Lock()
			d.activityWake = m.activityWake
			d.mu.Unlock()
		}
	}
}

// A nil model is the bridge's resident-in-use mode. Never attempt to
// manage that instance via the read-only resident status pipe.
func (m *trayModel) maintenanceBackend(begin bool) (controllerBackend, error) {
	if m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if b := m.backendLocked(); b != nil && !m.pairing && (!begin || m.maintenanceID == "" && !m.assistInbound) {
			if begin {
				// Reserve against pairing, restarts and new viewers before IPC.
				// A lost reply may mean the worker already began draining.
				m.maintenance = true
				m.maintenanceGeneration++
			}
			return b, nil
		}
	}
	return nil, errMaintenanceOwner
}

func (m *trayModel) maintenanceSnapshot() (MaintenanceStatus, SessionActivitySnapshot, error) {
	b, err := m.maintenanceBackend(false)
	if err != nil {
		return maintenanceUnavailable(err), SessionActivitySnapshot{}, err
	}
	s, a, err := b.maintenanceStatus()
	if err != nil {
		return s, a, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mergeViewerLocked(&s, &a)
	return s, a, nil
}

func (m *trayModel) mergeViewerLocked(s *MaintenanceStatus, a *SessionActivitySnapshot) {
	if m.ModelID == "" {
		m.ModelID = operationID()
	}
	a.ModelID, a.ModelRevision = m.ModelID, m.activityRevision
	a.ModelAdmissionRevision = m.admissionRevision
	if m.assistInbound {
		// Only the assist runtime can revoke this independent local lease.
		a.Busy, a.SessionBusy, a.CanDisconnectInbound = true, true, false
		a.InboundState = "connected"
		if m.external != nil {
			a.ActiveSessions++
		}
	}
	if v := m.viewer; v != nil {
		a.SessionBusy = true
		a.CanStopOutbound = v.cancel != nil && v.done != nil
		a.SuperScreenActive = a.SuperScreenActive || v.superScreenActive
		a.OutboundState = "connecting"
		if v.reconnecting {
			a.OutboundState = "reconnecting"
		} else if v.verified {
			a.OutboundState = "connected"
		}
		// The service does not count the workbench process's lease.
		if m.external != nil {
			a.ActiveSessions++
		}
	}
	if s.State == "drained" && a.SessionBusy {
		s.State, s.LeaseReleased = "draining", false
	}
}

// A service observation is a fresh RPC. Keep the viewer revision separate
// from the worker's counter so the server can compare its own exact value.
func (m *trayModel) maintenanceSnapshotV2(ctx context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	if m == nil || ctx.Err() != nil {
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	m.mu.Lock()
	b := m.backendLocked()
	if m.pairing || b == nil && m.startFailed {
		m.mu.Unlock()
		return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
	}
	s := MaintenanceStatus{State: "idle"}
	var a SessionActivitySnapshot
	if b == nil {
		// An unconfigured workbench owns no host. The install path must
		// separately prove that no display journal or foreign lease remains.
		a.ActiveSessions = int(localSessions.Load())
		a.SessionBusy = a.ActiveSessions != 0
		if m.maintenance {
			s = MaintenanceStatus{ID: m.maintenanceID, Active: true, State: "drained", DisplayRestored: true, LeaseReleased: true}
		}
	} else {
		revision, pending := m.activityRevision, m.abortPendingID
		m.mu.Unlock()
		backend, ok := b.(maintenanceBackendV2)
		if !ok {
			return maintenanceUnavailable(errMaintenanceOwner), SessionActivitySnapshot{}, errMaintenanceOwner
		}
		var err error
		s, a, err = backend.maintenanceStatusV2(ctx)
		if err != nil {
			return s, a, err
		}
		m.mu.Lock()
		if m.pairing || b != m.backendLocked() || revision != m.activityRevision || ctx.Err() != nil {
			m.mu.Unlock()
			return maintenanceUnavailable(errActivityChanged), SessionActivitySnapshot{}, errActivityChanged
		}
		// An older poll, failed RPC, or another active round never releases
		// the reservation. The resident may have recovered after a lost Abort.
		if pending != "" && pending == m.abortPendingID && pending == m.maintenanceID &&
			!s.Active && s.State == "idle" && s.ID == "" && validMaintenanceID(a.WorkerID) {
			m.maintenance, m.maintenanceID, m.abortPendingID = false, "", ""
		}
	}
	m.mergeViewerLocked(&s, &a)
	m.mu.Unlock()
	return s, a, nil
}

func (m *trayModel) beginMaintenanceV2(ctx context.Context, id string, expected SessionActivitySnapshot) (MaintenanceStatus, error) {
	if m == nil || id == "" || ctx.Err() != nil {
		return maintenanceUnavailable(errMaintenanceOwner), errMaintenanceOwner
	}
	m.maintenanceMu.Lock()
	defer m.maintenanceMu.Unlock()
	m.mu.Lock()
	if m.abortPendingID != "" || m.maintenance && m.maintenanceID != id {
		m.mu.Unlock()
		return maintenanceUnavailable(errMaintenanceBusy), errMaintenanceBusy
	}
	if m.pairing || m.assistInbound || expected.ModelID == "" || expected.ModelID != m.ModelID ||
		!m.maintenance && expected.ModelRevision != m.activityRevision {
		m.mu.Unlock()
		return maintenanceUnavailable(errActivityChanged), errActivityChanged
	}
	b := m.backendLocked()
	if b == nil {
		defer m.mu.Unlock()
		if m.startFailed || m.viewer != nil || localSessions.Load() != 0 || expected.WorkerID != "" {
			return maintenanceUnavailable(errActivityChanged), errActivityChanged
		}
		m.maintenance, m.maintenanceID = true, id
		return MaintenanceStatus{ID: id, Active: true, State: "drained", DisplayRestored: true, LeaseReleased: true}, nil
	}
	backend, ok := b.(maintenanceBackendV2)
	if !ok {
		m.mu.Unlock()
		return maintenanceUnavailable(errMaintenanceOwner), errMaintenanceOwner
	}
	// Reserve locally before IPC. Keep the gate on an ambiguous transport
	// error until a matching Abort confirms the worker is no longer draining.
	if !m.maintenance {
		m.maintenanceGeneration++
	}
	m.maintenance, m.maintenanceID = true, id
	m.mu.Unlock()
	s, err := backend.beginMaintenanceV2(ctx, id, expected)
	m.mu.Lock()
	defer m.mu.Unlock()
	if errors.Is(err, errActivityChanged) || errors.Is(err, errMaintenanceBusy) {
		m.maintenance, m.maintenanceID = false, ""
	}
	if err == nil {
		if !s.Active || s.ID != id {
			return maintenanceUnavailable(errMaintenanceOwner), errMaintenanceOwner
		}
		// A viewer can enter reconnect while the authenticated worker RPC
		// is pending. Do not cancel it using the previous confirmation.
		if m.admissionRevision != expected.ModelAdmissionRevision {
			return maintenanceUnavailable(errActivityChanged), errActivityChanged
		}
		if v := m.viewer; v != nil && v.cancel != nil {
			v.cancel()
			if s.State == "drained" {
				s.State, s.LeaseReleased = "draining", false
			}
		}
	}
	return s, err
}

func (m *trayModel) abortMaintenanceV2(ctx context.Context, id string) MaintenanceStatus {
	if m == nil || id == "" || ctx.Err() != nil {
		return maintenanceUnavailable(errMaintenanceOwner)
	}
	m.maintenanceMu.Lock()
	defer m.maintenanceMu.Unlock()
	m.mu.Lock()
	if !m.maintenance {
		m.mu.Unlock()
		return MaintenanceStatus{State: "idle"}
	}
	if m.maintenanceID != id {
		m.mu.Unlock()
		return maintenanceUnavailable(errMaintenanceBusy)
	}
	b := m.backendLocked()
	m.mu.Unlock()
	s := MaintenanceStatus{State: "idle"}
	if b != nil {
		backend, ok := b.(maintenanceBackendV2)
		if !ok {
			return maintenanceUnavailable(errMaintenanceOwner)
		}
		s = backend.abortMaintenanceV2(ctx, id)
	}
	m.mu.Lock()
	if m.maintenanceID == id {
		if s.State == "idle" && !s.Active && s.ID == "" {
			m.maintenance, m.maintenanceID, m.abortPendingID = false, "", ""
		} else {
			m.abortPendingID = id
		}
	}
	m.mu.Unlock()
	return s
}

func (m *trayModel) SessionActivity() (SessionActivitySnapshot, error) {
	_, a, err := m.maintenanceSnapshot()
	return a, err
}

func (m *trayModel) MaintenanceStatus() MaintenanceStatus {
	s, _, _ := m.maintenanceSnapshot()
	return s
}

func (m *trayModel) BeginMaintenance(reason string) (MaintenanceStatus, error) {
	if m == nil {
		return maintenanceUnavailable(errMaintenanceOwner), errMaintenanceOwner
	}
	m.maintenanceMu.Lock()
	defer m.maintenanceMu.Unlock()
	b, err := m.maintenanceBackend(true)
	if err != nil {
		return maintenanceUnavailable(err), err
	}
	s, err := b.beginMaintenance()
	if err == nil {
		m.mu.Lock()
		if v := m.viewer; v != nil && v.cancel != nil {
			v.cancel()
			if s.State == "drained" {
				s.State, s.LeaseReleased = "draining", false
			}
		}
		m.mu.Unlock()
	}
	return s, err
}

func (m *trayModel) AbortMaintenance() MaintenanceStatus {
	if m == nil {
		return maintenanceUnavailable(errMaintenanceOwner)
	}
	m.maintenanceMu.Lock()
	defer m.maintenanceMu.Unlock()
	m.mu.Lock()
	bound := m.maintenanceID != ""
	m.mu.Unlock()
	if bound {
		return maintenanceUnavailable(errMaintenanceBusy)
	}
	b, err := m.maintenanceBackend(false)
	if err != nil {
		return maintenanceUnavailable(err)
	}
	s := b.abortMaintenance()
	if s.State == "idle" {
		m.mu.Lock()
		m.maintenance = false
		m.mu.Unlock()
	}
	return s
}

// done is published only after the routing and byte-0 leases are released.
func (m *trayModel) StopOutbound(ctx context.Context) error {
	if m == nil {
		return errMaintenanceOwner
	}
	m.mu.Lock()
	v := m.viewer
	m.mu.Unlock()
	if v == nil {
		return nil
	}
	if v.cancel == nil || v.done == nil {
		return errMaintenanceOwner
	}
	v.cancel()
	select {
	case <-v.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newTrayModel(ctx context.Context, o residentOptions) (*trayModel, error) {
	id, e := rendezvous.LoadOrCreateIdentity(o.dir)
	if e != nil {
		return nil, e
	}
	m := initTrayModel(ctx, o, id, nil)
	m.start()
	return m, nil
}

func (m *trayModel) start() {
	if m.external != nil || m.ctx.Err() != nil {
		return
	}
	cfg, e := m.o.config(m.id)
	m.startFailed = false
	if e != nil {
		m.startFailed = !errors.Is(e, errMissingSignal)
		switch {
		case errors.Is(e, errMissingSignal):
			m.msg = "尚未配置信令服务器，请打开「设置 → 网络与信令」完成配置"
		case errors.Is(e, errSignalSecret):
			m.msg = "无法读取信令令牌，请打开「设置 → 网络与信令」重新输入"
		case errors.Is(e, errSignalConfig):
			m.msg = "信令配置无效或无法读取，请打开「设置 → 网络与信令」检查"
		default:
			m.msg = e.Error()
		}
		return
	}
	m.r, e = startResident(m.ctx, m.o, cfg)
	m.bindActivityWakeLocked()
	if e != nil {
		m.startFailed = true
		m.msg = "无法启动主机，请检查媒体组件和信令配置"
		if errors.Is(e, errDirectListen) || errors.Is(e, errDirectTLS) {
			m.msg = e.Error()
		}
	}
}

func (m *trayModel) tracker() *PeerStatusTracker {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.r == nil {
		return nil
	}
	return m.r.tracker
}

func (m *trayModel) close() {
	m.cancel()
	m.mu.Lock()
	if m.viewer != nil && m.viewer.cancel != nil {
		m.viewer.cancel()
	}
	m.mu.Unlock()
	m.workers.Wait()
	m.mu.Lock()
	r := m.r
	m.r = nil
	m.mu.Unlock()
	if r != nil {
		r.close()
	}
}

type trayState struct {
	id, ip, signal, host, msg string
	ready, busy, allow        bool
	peers                     []PeerStatus
}

func (m *trayModel) snapshot() trayState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *trayModel) snapshotLocked() trayState {
	s := trayState{signal: "未配置", host: "离线", msg: m.msg}
	if m.id != nil {
		s.id = m.id.DeviceID
	}
	if backend := m.backendLocked(); backend != nil {
		p := backend.observation()
		if p == nil {
			s.signal = "已断开"
			s.msg = "主机已停止，请检查设备存储并刷新"
		} else {
			s.allow, s.busy, s.host, s.peers = p.ControlAllowed, p.Busy, p.Host, p.Peers
			s.ready = p.connected && p.local.Ready
			s.ip = p.local.LANIP
			s.signal = "重连中"
			if p.connected {
				s.signal = "已连接"
			}
			if p.diagnostic != "" {
				s.msg = addDiagnosticLine(s.msg, p.diagnostic)
			}
		}
	} else {
		s.allow = m.o.policy.check() == nil
	}
	if m.o.disableInboundHost {
		s.ready, s.allow, s.host = false, false, "需启用系统服务"
	}
	if v := m.viewer; v != nil && v.input != nil {
		s.msg = addDiagnosticLine(s.msg, v.input.diagnosticText())
	}
	if m.o.redact && s.ip != "" {
		s.ip = "<已脱敏>"
	}
	if !m.qtViewers && m.pairState.Code != "" {
		s.msg = fmt.Sprintf("一次性配对码：%s   剩余 %d 秒", m.pairState.Code, max(0, int(time.Until(m.expires).Seconds())))
	}
	return s
}

// Presence, the user's saved grant, and control of this desktop are separate.
func residentTrayLabel(p rendezvous.HostStatusPayload, connected bool) string {
	switch {
	case p.Busy && p.SessionState == hostLoginScreen && p.ControlMode == "desktop":
		return "正在锁屏控制（" + p.ActivePeer + "）"
	case p.Busy && p.SessionState != hostOrdinaryDesktop:
		return "会话暂不可控，等待普通桌面"
	case p.Busy && p.ControlMode != "desktop":
		return "会话已占用，未开放控制（" + p.ActivePeer + "）"
	case p.Busy:
		return "正在被控（" + p.ActivePeer + "）"
	case !connected:
		return "离线重连中"
	case p.LANIP == "":
		return "等待可用局域网"
	case p.SessionState == hostDesktopSwitching:
		return "正在切换桌面，暂不可连接"
	case p.SessionState == hostLoginScreen && p.Ready:
		return "锁屏在线就绪（可解锁）"
	case p.SessionState != hostOrdinaryDesktop:
		return "已联网，等待可用的普通桌面"
	case !p.Ready:
		return "主机尚未就绪"
	case p.ControlMode != "desktop":
		return "在线就绪（仅查看）"
	default:
		return "在线就绪（可控制）"
	}
}

func (m *trayModel) message(s string) { m.mu.Lock(); m.msg = s; m.mu.Unlock() }
func (m *trayModel) action(fn func()) { m.workers.Add(1); go func() { defer m.workers.Done(); fn() }() }
func (m *trayModel) policy(allow bool) {
	m.action(func() {
		m.mu.Lock()
		if b := m.external; b != nil {
			m.mu.Unlock()
			if b.command(m.ctx, workbenchRequest{Op: "set-control", Allowed: &allow}) != "ok" {
				m.message("无法更改控制权限")
			}
			return
		}
		r := m.r
		if r == nil {
			err := m.o.policy.set(!allow)
			m.mu.Unlock()
			if err != nil {
				m.message("无法保存控制权限")
			}
			return
		}
		m.mu.Unlock()
		if err := r.host.SetControlAllowed(m.ctx, allow); err != nil {
			m.message("无法更改控制权限")
		}
	})
}

func (m *trayModel) disconnect() {
	m.action(func() {
		m.mu.Lock()
		r := m.r
		m.mu.Unlock()
		if r != nil {
			_ = r.host.DisconnectSession(m.ctx)
		}
	})
}

func (m *trayModel) refresh() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.external != nil || m.maintenance {
		return
	}
	if m.r != nil && m.r.stopped() && !m.pairing && m.viewer == nil {
		m.r.close()
		m.r = nil
	}
	if m.r == nil && !m.pairing {
		m.start()
	}
	if m.r != nil {
		m.r.tracker.Refresh()
	}
}

// localViewer is one reservation, not a remote Busy bit. Its callbacks are
// owned by this process and survive a transport reconnect, not a new viewer.
type localViewer struct {
	output            audioOutputState
	outputSeq         uint64
	playback          *audioControl
	audioDone         <-chan struct{}
	outputRequestID   uint64
	latestRequest     atomic.Uint64
	outputRevision    uint64
	media             peerMediaConfig
	ui                controllerUIConfig
	liveMedia         *viewerMediaControls
	sharing           *sharingEpoch
	peer              string
	verified          bool
	reconnecting      bool
	superScreenActive bool
	input             *pairedViewerInput // nil for a read-only viewer; observed locally only
	reveal            winmedia.RevealViewer
	qt                *qtViewerPipe
	readOnly          bool
	cancel            context.CancelFunc
	done              chan struct{}
}

func (m *trayModel) view(peer, rate string) string {
	code, _ := m.viewSession(peer, rate, false, false)
	return code
}

func (m *trayModel) viewSession(peer, rate string, readOnly, qt bool) (string, *qtViewerSession) {
	m.scheduleOutputRefresh(false)
	defer m.mediaTurn()()
	media, prefsErr := loadPeerMediaConfig(m.o.dir, peer)
	var ui controllerUIConfig
	if prefsErr == nil {
		ui, prefsErr = loadControllerUIConfig(m.o.dir)
	}
	// Prefs writers may wait for a lease. Never take it under the model lock.
	var viewport *viewportService
	var initialViewport viewportSnapshot
	if prefsErr == nil && qt && m.qtLaunch != nil {
		if !m.qtLaunch.parent.live() {
			return "identity-changed", nil
		}
		if m.qtLaunch.enhanced {
			viewport = newViewportService(m.o.dir, peer)
			initialViewport, prefsErr = viewport.readViewport()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maintenance {
		m.msg = errUpdateMaintenanceActive.Error()
		return "viewer-unavailable", nil
	}
	if m.viewer != nil || m.pairing {
		m.msg = "已有查看器或配对正在进行"
		return "viewer-busy", nil
	}
	r := m.backendLocked()
	var state *workbenchSnapshot
	if r != nil {
		state = r.observation()
	}
	if m.ctx.Err() != nil || state == nil {
		m.msg = "主机未启动，不能连接"
		return "not-ready", nil
	}
	managed, isManaged := r.(managedViewerBackend)
	for _, p := range state.Peers {
		if p.ID == peer && (peerPhase(p) == "ready" || isManaged && !p.PresenceKnown) {
			v := &localViewer{peer: peer, readOnly: readOnly, done: make(chan struct{}), media: media, ui: ui}
			if prefsErr != nil {
				m.msg = prefsErr.Error()
				return "setting-failed", nil
			}
			if rate != "auto" {
				bps, err := winmedia.ParseBitrate(rate)
				if err != nil {
					m.msg = err.Error()
					return "setting-failed", nil
				}
				v.media.BitrateMbps = bps / winmedia.Mbps
			}
			// The pending owner is visible to StopOutbound, maintenance
			// and shutdown. Neither backend may block the model mutex.
			ctx, cancel := context.WithCancel(r.viewerContext())
			v.cancel = cancel
			m.viewer = v
			m.activityChangedLocked(true)
			round, maintenance := m.activityRevision, m.maintenanceGeneration
			m.workers.Add(1)
			defer m.workers.Done()
			m.mu.Unlock()
			var release func()
			var err error
			if isManaged {
				release, err = managed.acquireViewerLease(ctx, peer, readOnly)
			} else {
				release, err = acquireSessionLease(m.o.dir)
			}
			m.mu.Lock()
			rollback := func() {
				cancel()
				m.mu.Unlock()
				if release != nil {
					release()
				}
				m.mu.Lock()
				if m.viewer == v {
					m.viewer = nil
					m.activityChangedLocked(false)
				}
				close(v.done)
			}
			if err != nil || release == nil || m.viewer != v || m.backendLocked() != r || m.activityRevision != round ||
				m.maintenanceGeneration != maintenance || m.maintenance || m.pairing || m.ctx.Err() != nil || ctx.Err() != nil {
				rollback()
				m.msg = "无法锁定会话状态，请稍后重试"
				if errors.Is(err, errUpdateMaintenanceActive) {
					m.msg = err.Error()
				}
				return "viewer-unavailable", nil
			}
			v.playback = m.audioLocked()
			var descriptor *qtViewerSession
			if qt {
				var err error
				v.qt, err = openQtViewerPipe(peer, p.Label, readOnly)
				if err != nil {
					rollback()
					m.msg = "无法打开查看器管道"
					return "viewer-unavailable", nil
				}
				if m.qtLaunch != nil {
					v.qt.parent = m.qtLaunch.parent
				}
				if viewport != nil {
					v.qt.viewport = viewport
					v.qt.viewerCtx = ctx
					v.qt.session.ServerPID = uint32(os.Getpid())
					v.qt.session.ViewportState = qtViewportStateFor(initialViewport, nil)
				}
				v.qt.playback = v.playback
				v.qt.media = makeQtMediaState(v.media, v.ui, "")
				v.qt.setMedia = func(c peerMediaConfig) error { return m.setMediaPrefs(peer, c, false) }
				v.qt.setOutput = func(id *string, req uint64) error { return m.setViewerOutput(v, id, req) }
				v.qt.listOutputs = func() { m.scheduleOutputRefresh(true) }
				v.qt.updateUI = m.updateUI
				v.qt.setVolume = m.setAudioVolume
				v.reveal = v.qt.reveal
				s := v.qt.snapshot()
				descriptor = &s
			}
			v.output.RequestedID = resolveAudioOutput(v.ui, v.media)
			initial := v.outputNotice(m.outputs.snapshot())
			m.msg = "正在连接所选设备…"
			m.action(func() {
				initial()
				m.runViewer(ctx, r, v, release)
			})
			return "ok", descriptor
		}
	}
	m.msg = "所选设备尚未就绪"
	return "not-ready", nil
}

func (m *trayModel) runViewer(ctx context.Context, r controllerBackend, v *localViewer, releaseLease func()) {
	handshake := time.AfterFunc(2*sessionTimeout, v.cancel)
	defer handshake.Stop()
	var err error
	defer func() {
		if v.qt != nil {
			reason := "local_close"
			if err != nil {
				var remote hostVideoEnd
				if errors.As(err, &remote) {
					reason = "peer_bye_" + string(remote)
				} else {
					reason = "session_error"
				}
			}
			v.qt.finish(reason)
		}
		v.cancel()
		m.finishViewer(v, releaseLease, err)
	}()
	if v.qt != nil {
		go v.qt.serve(v.cancel)
		select {
		case <-v.qt.ready:
		case <-ctx.Done():
			return
		}
	}
	onConnected := func(_ uint64, _ videoPath, mode string) {
		handshake.Stop()
		m.mu.Lock()
		if !v.verified || v.reconnecting {
			m.activityChangedLocked(true)
		}
		v.verified = true
		v.reconnecting = false
		if mode == "" {
			m.msg = "查看器已连接（仅观看）"
		} else {
			m.msg = "查看器已连接（已协商控制）"
		}
		m.mu.Unlock()
	}
	onInput := func(p *pairedViewerInput) { m.mu.Lock(); v.input = p; m.mu.Unlock() }
	onWindow := func(reveal winmedia.RevealViewer) { m.mu.Lock(); v.reveal = reveal; m.mu.Unlock() }
	route, release, err := r.openSignal(ctx, v.peer, v.cancel)
	if err == nil {
		m.mu.Lock()
		b := v.media.BitrateMbps * winmedia.Mbps
		id := m.id
		m.mu.Unlock()
		var displayCfg peerDisplayConfig
		if !v.readOnly {
			displayCfg, err = loadPeerDisplayConfig(m.o.dir, v.peer)
		}
		if err == nil {
			run := m.runController
			if run == nil {
				run = RunPairedVideoController
			}
			var viewerOut io.Writer
			if m.o.redact {
				var closeViewerLog func()
				viewerOut, closeViewerLog = openHostDiagLog(viewerDiagPath())
				defer closeViewerLog()
			}
			cfg := PairedVideoControllerConfig{
				playback:      v.playback,
				pendingAudio:  func(done <-chan struct{}) { v.audioDone = done },
				OnOutputState: func(seq uint64, s audioOutputState) { m.observeOutput(v, seq, s) },
				BindMedia:     func(live *viewerMediaControls) { m.bindMedia(v, live) },
				ReadOnly:      v.readOnly, DisplayConfig: displayCfg,
				Sharing: nativeSharing(), OnSharing: func(s *sharingEpoch) { m.mu.Lock(); v.sharing = s; m.mu.Unlock() }, AudioMuted: &m.audioMuted,
				Identity: id, Client: route, PeerID: v.peer, Bitrate: b,
				Visible: true, CaptureKeyboard: true, OnConnected: onConnected, OnViewerWindow: onWindow, OnViewerInput: onInput,
				OnTearDown: func(reason string) {
					switch reason {
					case "ip_changed", "link_lost", "rtp_timeout", "video_recovery_timeout", "host_updating":
					default:
						return
					}
					m.mu.Lock()
					v.reconnecting = v.verified && ctx.Err() == nil
					if v.reconnecting {
						m.activityChangedLocked(true)
					}
					m.mu.Unlock()
				},
				OnDisplayState: func(state displayWireState) {
					m.mu.Lock()
					if v.superScreenActive != state.SuperScreenActive {
						m.activityChangedLocked(false)
					}
					v.superScreenActive = state.SuperScreenActive
					m.mu.Unlock()
				},
				OnDisplayResult: func(result displayWireResult) {
					if result.State != nil {
						m.mu.Lock()
						if v.superScreenActive != result.State.SuperScreenActive {
							m.activityChangedLocked(false)
						}
						v.superScreenActive = result.State.SuperScreenActive
						m.mu.Unlock()
					}
				},
				SampleEndpoint: residentEndpoint, OSNotify: r.networkChanges(), Redact: m.o.redact, Out: viewerOut,
			}
			if backend, managed := r.(managedViewerBackend); managed {
				signal, ok := route.(*managedSignalRoute)
				if !ok || id == nil || id.DeviceID != signal.self || signal.peer.DeviceID != v.peer || signal.readOnly != v.readOnly {
					err = errManagedUnavailable
				} else {
					cfg.Peers, cfg.Signaling, cfg.UserDir = backend, signal, m.o.dir
					cfg.Identity = &rendezvous.Identity{DeviceID: signal.self}
				}
			} else {
				cfg.Store = r.peerStore()
			}
			if _, external := route.(*workbenchSignalTransport); external {
				profiles, e := rendezvous.NewProfileStore(m.o.dir).Load()
				if e != nil {
					err = errSignalConfig
				} else {
					cfg.SampleEndpoint = samplerForProfile(peerProfile(profiles, v.peer), residentEndpoint, cfg.LocalIP)
				}
			}
			if v.qt != nil {
				v.qt.configure(&cfg, m.o.dir)
			}
			if err == nil {
				err = run(ctx, cfg)
			}
		}
		release() // release the routing lease before another click can reserve it
	}
}

// Caller holds m.mu. A closing controller is retained until its native owner
// has returned, so a subsequent session can never inherit its callbacks.
func (m *trayModel) audioLocked() *audioControl {
	if m.playback == nil {
		m.playback = newAudioControl(&m.audioMuted)
	}
	return m.playback
}

func (m *trayModel) finishViewer(v *localViewer, releaseLease func(), err error) {
	v.latestRequest.Store(math.MaxUint64)
	if v.playback != nil {
		v.playback.close()
	}
	if v.audioDone != nil {
		m.mu.Lock()
		if m.viewer == v {
			m.msg = "正在等待播放设备清理完成"
		}
		m.mu.Unlock()
		<-v.audioDone
	}
	// The lease may involve another process. The reservation continues to
	// block admission and maintenance until that release actually returns.
	releaseLease()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewer == v {
		m.msg = viewerEndMessage(err, v.verified)
		if m.playback == v.playback {
			if v.playback != nil {
				v.playback.closed()
			}
			m.playback = nil
		}
		m.viewer = nil
		m.activityChangedLocked(false)
	}
	close(v.done)
}

// A waiting device row or local readiness cannot explain why a remote viewer ended.
func viewerEndMessage(err error, wasConnected bool) string {
	switch {
	case err == nil:
		return "查看器已关闭"
	case errors.Is(err, hostVideoEnd(byeDesktopUnavailable)):
		if wasConnected {
			return "远控会话已结束：被控端的普通桌面不可用。回到已解锁桌面后可重新连接。"
		}
		return "暂不可连接：被控端的普通桌面不可用。请等被控端回到已解锁桌面。"
	case errors.Is(err, hostVideoEnd(byeHostUnavailable)):
		return "被控端暂未就绪，请等设备就绪后再连接。"
	case errors.Is(err, hostVideoEnd(byeSourceFailed)):
		return "被控端无法继续共享画面，请检查被控端后再连接。"
	case wasConnected:
		return "远控会话已中断，请检查设备状态。"
	default:
		return "查看器连接失败，请刷新设备状态"
	}
}

// The native tray uses the same admission and persistence path as Qt.
func (m *trayModel) pair(host bool, code string) {
	req := desktopPairRequest{Role: rendezvous.RoleController, Transport: rendezvous.ModeSignalServer, Code: code}
	if host {
		req.Role = rendezvous.RoleHost
	}
	if msg := m.startPair(req, nil); msg != "" {
		m.message(msg)
	}
}

// Keep saved choices for both editors. Only project the gate into negotiation.
func (v *localViewer) effectiveMedia() peerMediaConfig {
	c := v.media
	c.Chroma444 = v.ui.ExperimentalFeatures && c.Chroma444
	return c
}

// Serialize edits from the two readers and live bindings in admission order.
// Only linking a turn needs the model lock. The filesystem lease, callbacks
// and any wait for the previous turn are all outside the model and pipe locks.
func (m *trayModel) mediaTurn() func() {
	done := make(chan struct{})
	m.mu.Lock()
	prev := m.mediaTail
	m.mediaTail = done
	m.mu.Unlock()
	if prev != nil {
		<-prev
	}
	return func() { close(done) }
}

func (m *trayModel) bindMedia(v *localViewer, live *viewerMediaControls) {
	defer m.mediaTurn()()
	m.mu.Lock()
	if m.viewer != v {
		m.mu.Unlock()
		return
	}
	v.liveMedia = live
	if live == nil {
		m.mu.Unlock()
		return
	}
	media, volume := v.effectiveMedia(), v.ui.AudioVolume
	send := v.prepareOutput(m.outputs.snapshot())
	m.mu.Unlock()
	live.setMedia(media)
	live.setVolume(volume)
	send()
}

func (m *trayModel) setMediaPrefs(id string, c peerMediaConfig, outputPresent bool) error {
	defer m.mediaTurn()()
	m.mu.Lock()
	v := m.viewer
	targetsOutput := outputPresent && v != nil && v.peer == id
	m.mu.Unlock()
	if targetsOutput && v.playback != nil {
		v.playback.suspendOutput()
	}
	saved, err := changeMediaPrefs(m.o.dir, id, "media-wire", nil, func(old peerMediaConfig) (peerMediaConfig, error) {
		if !outputPresent {
			c.AudioOutputDeviceID = old.AudioOutputDeviceID
		}
		return c, nil
	})
	if err != nil {
		if targetsOutput {
			m.outputSaveFailed(v, 0)
		}
		return err
	}
	m.mu.Lock()
	if v == nil || m.viewer != v || v.peer != id {
		m.mu.Unlock()
		return nil
	}
	v.media = saved
	var send func()
	if outputPresent || v.output.RequestedID != resolveAudioOutput(v.ui, v.media) {
		send = v.prepareOutput(m.outputs.snapshot())
	}
	live, media := v.liveMedia, v.effectiveMedia()
	m.mu.Unlock()
	if send != nil {
		send()
	}
	if live != nil {
		live.setMedia(media)
	}
	v.publishMedia()
	return nil
}

type audioPreferenceEdit uint8

const (
	unchangedAudio audioPreferenceEdit = iota
	editingVolume
	editingOutput
)

func (m *trayModel) setAudioVolume(volume int) error {
	if volume < 0 || volume > 100 {
		return errors.New("volume must be 0..100")
	}
	return m.editUI(func(c *controllerUIConfig) { c.AudioVolume = volume }, editingVolume)
}

func (m *trayModel) setGlobalOutput(id string) error {
	if !validOutputID(id) {
		return errors.New("invalid audio output")
	}
	return m.editUI(func(c *controllerUIConfig) { c.AudioOutputDeviceID = id }, editingOutput)
}

func (m *trayModel) updateUI(edit func(*controllerUIConfig)) error {
	return m.editUI(edit, unchangedAudio)
}

func (m *trayModel) editUI(edit func(*controllerUIConfig), change audioPreferenceEdit) error {
	defer m.mediaTurn()()
	m.mu.Lock()
	v := m.viewer
	targetsOutput := change == editingOutput && v != nil && v.media.AudioOutputDeviceID == nil
	m.mu.Unlock()
	if v != nil && v.playback != nil {
		if targetsOutput {
			v.playback.suspendOutput()
		}
		if change == editingVolume {
			next := v.ui
			edit(&next)
			if uint32(next.AudioVolume) < v.playback.current.Load().Volume {
				v.playback.setVolume(next.AudioVolume)
			}
		}
	}
	ui, err := updateControllerUI(m.o.dir, edit)
	if err != nil {
		if targetsOutput {
			m.outputSaveFailed(v, 0)
		}
		return err
	}
	m.mu.Lock()
	if v == nil || m.viewer != v {
		m.mu.Unlock()
		return nil
	}
	gateChanged := v.ui.ExperimentalFeatures != ui.ExperimentalFeatures
	changed := change == editingOutput || ui.AudioOutputDeviceID != v.ui.AudioOutputDeviceID
	volumeChanged := change == editingVolume || ui.AudioVolume != v.ui.AudioVolume
	v.ui = ui
	var send func()
	if changed && v.media.AudioOutputDeviceID == nil {
		send = v.prepareOutput(m.outputs.snapshot())
	}
	live, media := v.liveMedia, v.effectiveMedia()
	m.mu.Unlock()
	if send != nil {
		send()
	}
	if live != nil {
		if volumeChanged {
			live.setVolume(ui.AudioVolume)
		}
		if gateChanged {
			live.setMedia(media)
		}
	}
	v.publishMedia()
	return nil
}

// Only a media writer changes v.media or v.ui. The pipe lock protects its
// own snapshot and queue, never an external callback.
func (v *localViewer) publishMedia() {
	if p := v.qt; p != nil {
		state := makeQtMediaState(v.media, v.ui, "")
		frame := qtJSON(qtMsgMediaState, state)
		p.mu.Lock()
		p.media = state
		if p.authed && p.mediaControls {
			p.enqueueControl(frame)
		}
		p.mu.Unlock()
	}
}

func (m *trayModel) scheduleOutputRefresh(force bool) {
	m.outputs.schedule(force, func() {
		// The catalog is global. Project the current viewer and its current
		// intent at completion, never a selection captured before enumeration.
		m.mu.Lock()
		v := m.viewer
		if v == nil {
			m.mu.Unlock()
			return
		}
		notify := v.outputNotice(m.outputs.snapshot())
		m.mu.Unlock()
		notify()
	})
}

func (m *trayModel) observeOutput(v *localViewer, seq uint64, s audioOutputState) {
	m.mu.Lock()
	if m.viewer != v || v.outputSeq != seq || v.output.RequestedID != s.RequestedID {
		m.mu.Unlock()
		return
	}
	changed := s.ActiveID != v.output.ActiveID || s.Fallbacks != v.output.Fallbacks
	v.output = s
	notify := v.outputNotice(m.outputs.snapshot())
	m.mu.Unlock()
	notify()
	if changed {
		m.scheduleOutputRefresh(true)
	}
}

func (m *trayModel) setViewerOutput(v *localViewer, id *string, requestID uint64) error {
	if requestID == 0 || requestID > math.MaxInt64 || id != nil && !validOutputID(*id) {
		return errors.New("invalid audio output request")
	}
	// Revoke an older staged write before waiting for its turn. This check
	// is also safe inside the prefs writer lease, including at rename time.
	m.mu.Lock()
	last := v.latestRequest.Load()
	if m.viewer != v || requestID <= last || !v.latestRequest.CompareAndSwap(last, requestID) {
		m.mu.Unlock()
		return context.Canceled
	}
	m.mu.Unlock()
	defer m.mediaTurn()()
	current := func() bool { return v.latestRequest.Load() == requestID }
	if !current() {
		return context.Canceled
	}
	if v.playback != nil {
		v.playback.suspendOutput()
	}
	saved, err := updateMediaPrefsIf(m.o.dir, v.peer, current, func(c peerMediaConfig) (peerMediaConfig, error) {
		c.AudioOutputDeviceID = id
		return c, nil
	})
	if err != nil {
		if !m.outputSaveFailed(v, requestID) {
			return context.Canceled
		}
		return err
	}
	m.mu.Lock()
	if m.viewer != v || !current() {
		m.mu.Unlock()
		return context.Canceled
	}
	v.outputRequestID = requestID
	v.media.AudioOutputDeviceID = saved.AudioOutputDeviceID
	send := v.prepareOutput(m.outputs.snapshot())
	m.mu.Unlock()
	send()
	return nil
}

// A failed save leaves playback suspended. Invalidate the old render
// callback so it cannot report an audible endpoint until a successful retry.
func (m *trayModel) outputSaveFailed(v *localViewer, requestID uint64) bool {
	m.mu.Lock()
	if m.viewer != v || requestID != 0 && v.latestRequest.Load() != requestID {
		m.mu.Unlock()
		return false
	}
	if requestID != 0 {
		v.outputRequestID = requestID
	}
	v.outputSeq++
	v.output.ActiveID, v.output.ActiveName = "", ""
	v.output.Status, v.output.Error = "failed", "未能保存播放设备，请重试"
	notify := v.outputNotice(m.outputs.snapshot())
	m.mu.Unlock()
	notify()
	return true
}

// The render sequence covers desktop edits and reconnects too. Only the
// local viewer's requestId is echoed over the pipe.
func (v *localViewer) prepareOutput(list outputList) func() {
	v.outputSeq++
	v.output.RequestedID = resolveAudioOutput(v.ui, v.media)
	v.output.ActiveID, v.output.ActiveName = "", ""
	v.output.Status, v.output.Error = "idle", ""
	live := v.liveMedia
	if live != nil && live.setOutputDevice != nil {
		v.output.Status = "switching"
	}
	r := outputRequest{v.outputSeq, v.output.RequestedID}
	notify := v.outputNotice(list)
	return func() {
		if live != nil && live.setOutputDevice != nil {
			live.setOutputDevice(r)
		}
		notify()
	}
}

// Standalone viewers have no model lock to release before dispatch.
func (v *localViewer) requestOutput(list outputList) {
	v.prepareOutput(list)()
}

// Capture immutable values under the model lock. A newer notification may
// finish encoding first, even for the same request (e.g. opening → playing).
func (v *localViewer) outputNotice(list outputList) func() {
	p := v.qt
	if p == nil {
		return func() {}
	}
	v.outputRevision++
	revision, requestID := v.outputRevision, v.outputRequestID
	output, override := v.output, v.media.AudioOutputDeviceID
	return func() {
		s := list.describe(output)
		state := qtOutputState{
			Supported: list.Supported, Effective: s.RequestedID,
			ActiveID: s.ActiveID, ActiveName: s.ActiveName, Status: s.Status,
			Fallbacks: s.Fallbacks, Error: s.Error, RequestID: requestID, Outputs: list.Devices,
		}
		if override != nil {
			state.Override, state.OverrideID = true, *override
		}
		if state.Error == "" {
			state.Error = list.Error
		}
		state = state.bounded()
		frame := qtJSON(qtAudioOutputState, state)
		p.mu.Lock()
		defer p.mu.Unlock()
		if revision <= p.outputRevision || requestID < p.output.RequestID || p.closing {
			return
		}
		p.outputRevision, p.output = revision, state
		if p.authed && p.audioOutputControls {
			p.enqueueControl(frame)
		}
	}
}
