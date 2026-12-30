package main

import (
	"context"
	"os"
	"strings"
	"time"

	"landremote/internal/manageipc"
)

var desktopWorker = func(string) workbenchDialer { return nil }

func newServiceBridge(ctx context.Context, o residentOptions, dial workbenchDialer) *desktopBridge {
	o.redact = true
	if !standaloneDomain() {
		return blockedBridge(ManagedUnavailable)
	}
	w := standaloneWorkbench(o.dir, dial)
	m := initTrayModel(ctx, o, nil, w)
	m.qtViewers = true
	w.ctx = m.ctx
	w.changes = ipNotifications(m.ctx)
	return &desktopBridge{dir: o.dir, worker: w, model: m, updater: newAppUpdater(ctx, o.dir), residentActive: func() sessionActivity { return workerActivity(ctx, dial) }}
}

// A restarting worker may not have provisioned its identity yet. Retry on
// each poll. Never create a key, acquire the resident mutex or start WSS.
func (b *desktopBridge) pollWorker(ctx context.Context, op string) string {
	if op != "refresh" {
		op = "snapshot"
	}
	return b.checkWorkerSnapshot(b.worker.command(ctx, workbenchRequest{Op: op}))
}

// Every worker command returns a new observation. A missing observation
// invalidates readiness, but only the viewer pipe can report its own EOF.
func (b *desktopBridge) checkWorkerSnapshot(code string) string {
	m := b.model
	m.mu.Lock()
	defer m.mu.Unlock()
	s := b.worker.latest
	if s == nil {
		if m.viewer == nil {
			m.id = nil
		}
		return "service-unavailable"
	}
	if m.id == nil {
		m.id = b.worker.standaloneIdentity(b.dir)
	}
	if m.id == nil || s.DeviceID != m.id.DeviceID {
		b.worker.latest = nil
		if m.viewer != nil {
			m.viewer.cancel()
			return "identity-changed"
		} else {
			m.id = nil
		}
		return "service-unavailable"
	}
	clearWorkerStartupError(b.dir)
	return code
}

func (b *desktopBridge) workerUnavailableReply(code string) desktopReply {
	reply := idleDesktopReply(code, "正在连接后台系统服务…")
	if b.worker == nil {
		return reply
	}
	if message, ok := readWorkerStartupError(b.dir); ok {
		reply.Message, reply.ServiceStartFailed = message, true
		return reply
	}
	// Only check URL sources. Polling the UI must not read the enrollment token.
	if (b.model == nil || b.model.o.direct.listen == "" && strings.TrimSpace(b.model.o.signal) == "") && strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL")) == "" {
		cfg, err := loadSignalSettings(b.dir)
		if err == nil && cfg.source == "none" {
			reply.Message, reply.ServiceStartFailed = missingSignalMessage, true
		}
	}
	return reply
}

type desktopPolicyStatus struct {
	ManagedMode      bool   `json:"managedMode"`
	ApprovalPending  bool   `json:"approvalPending"`
	ApprovalStatus   string `json:"approvalStatus,omitempty"`
	RecoveryRequired bool   `json:"recoveryRequired"`
	UpgradeRequired  bool   `json:"upgradeRequired"`
	ServiceStatus    string `json:"serviceStatus"`
	MaintenancePhase string `json:"maintenancePhase"`
}

func standalonePolicy(r desktopReply) desktopPolicyStatus {
	status := "not-installed"
	if r.ServiceInstalled {
		status = "stopped"
	}
	if r.ServiceRunning {
		status = "running"
	}
	return desktopPolicyStatus{ServiceStatus: status, MaintenancePhase: maintenancePhase(r.Update)}
}

func blockedBridge(mode ManagedMode) *desktopBridge {
	return &desktopBridge{managed: &managedBackend{mode: mode}}
}

func newManagedBridge(ctx context.Context, m *managedBackend, dir string) *desktopBridge {
	b := &desktopBridge{managed: m, dir: dir, installed: true, running: true}
	b.model = initTrayModel(ctx, residentOptions{dir: dir, redact: true}, nil, m)
	b.model.qtViewers = true
	m.ctx = b.model.ctx
	return b
}

func (b *desktopBridge) managedPolicy(r desktopReply) desktopPolicyStatus {
	m := b.managed
	s := desktopPolicyStatus{ManagedMode: true, ApprovalPending: m.approvalID != "", ServiceStatus: "unavailable", MaintenancePhase: maintenancePhase(r.Update)}
	s.ApprovalStatus = m.approvalStatus
	switch m.serviceMode() {
	case ManagedClient:
		if r.ServiceRunning {
			s.ServiceStatus = "management-ready"
		}
	case Maintenance:
		s.ServiceStatus = "maintenance"
		if s.MaintenancePhase == "idle" {
			s.MaintenancePhase = "maintenance"
		}
		s.RecoveryRequired = r.Update.InstallOutcome == "recovery_failed"
	case UpgradeRequired:
		s.UpgradeRequired, s.ServiceStatus = true, "upgrade-required"
	case RecoveryRequired:
		s.RecoveryRequired, s.ServiceStatus = true, "recovery-required"
	}
	if m.serviceMode() == ManagedClient && b.b2RecoveryRequired() {
		s.RecoveryRequired = true
	}
	return s
}

// No fallback to standalone. In particular a failed projection must not
// trigger a local store read, an offline pairing attempt or a direct lock.
func (b *desktopBridge) handleManaged(ctx context.Context, q desktopRequest) (reply desktopReply) {
	m := b.managed
	reply = idleDesktopReply("service-unavailable", "无法确认系统服务状态")
	var ready, draining bool
	defer func() {
		reply.Mode = "service-controller"
		reply.AppVersion, reply.AppCommit = currentAppVersion(), currentAppCommit()
		reply.ServiceInstalled, reply.ServiceRunning = b.installed, ready || draining
		reply.HostClipboardAllowed = false
		reply.ControllerAvailable = ready && q.Op != "quit" && m.serviceMode() == ManagedClient
		reply.HostManageable, reply.HostObservable = reply.ControllerAvailable, reply.ControllerAvailable
		reply.desktopPolicyStatus = b.managedPolicy(reply)
		if draining && m.serviceMode() == ManagedClient {
			reply.ServiceStatus = "draining"
		}
		if reply.ServiceStatus == "recovery-required" || reply.ServiceStatus == "upgrade-required" || reply.ServiceStatus == "maintenance" {
			if q.Group == nil && q.Op != "quit" {
				reply.Code = reply.ServiceStatus
			}
		}
	}()
	if q.Op == "quit" {
		return idleDesktopReply("ok", "工作台已退出")
	}
	if q.Group != nil {
		ready = m.observation() != nil
		return b.handleGroup(ctx, q)
	}
	if m.mode != ManagedClient || b.model == nil {
		if m.mode == Maintenance && b.installed && q.Op == "snapshot" {
			reply.Update = blockedInstallHint()
		}
		return reply
	}
	if q.Op == "stop-viewer" {
		return b.handleModel(ctx, q)
	}
	if q.Op == "set-audio-mute" {
		b.model.mu.Lock()
		playback := b.model.audioLocked()
		b.model.mu.Unlock()
		playback.setMuted(q.Mode == "muted")
		wait, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if !playback.waitMute(wait, q.Mode == "muted") {
			return idleDesktopReply("setting-failed", "尚未确认播放设备已应用静音设置")
		}
		ready = m.observation() != nil
		return b.modelReply(false, nil, "ok", "")
	}
	// Restriction has an independent channel. Never wait on a normal poll,
	// approval, update scan or disk I/O before submitting an emergency.
	if q.Op == "disconnect" || q.Op == "set-control" && q.Mode == "read-only" || q.Op == "set-host-clipboard-allowed" && !q.Enabled {
		code := m.restrict(ctx, q)
		draining = code == "ok"
		return idleDesktopReply(code, "")
	}
	if s := m.observation(); s != nil && s.managedOperator &&
		(q.Op == "unpair-device" || q.Op == "host-block-controller" || q.Op == "clear-all-peers") {
		reply = b.handleManagedPeerRemoval(ctx, q)
		draining = reply.OK
		return reply
	}
	if m.serviceMode() != ManagedClient {
		b.fenceViewer()
		return reply
	}
	state, err := m.observe(ctx)
	if err != nil {
		b.fenceViewer()
		return reply
	}
	if state.Phase != "management-ready" {
		draining = true
		b.fenceViewer()
		return reply
	}
	if !b.bindViewerIdentity(m.snapshot.Load()) {
		return idleDesktopReply("identity-changed", "设备身份已更改")
	}
	ready = true
	b.scheduleAudioOutputs(q.Op == "list-audio-outputs")
	if m.approvalID != "" {
		m.pollApproval(ctx)
	}
	switch {
	case q.Op == "unpair-device" || q.Op == "host-block-controller" || q.Op == "clear-all-peers":
		return b.handleManagedPeerRemoval(ctx, q)
	case q.Op == "get-cache-info" || q.Op == "clear-cache":
		return b.handleCache(ctx, q.Op == "clear-cache")
	case q.Op == "get-firewall-status" || q.Op == "repair-firewall":
		return localFirewall.actionWith(ctx, q.Op == "repair-firewall", func(ctx context.Context) error {
			_, err := m.invoke(ctx, manageipc.Control, "firewall.repair", manageipc.Empty{})
			return err
		})
	case q.Signal != nil:
		return b.handleSignal(ctx, *q.Signal)
	case q.Pair != nil:
		return m.pairIntent(ctx, q)
	case q.Op == "request-operator" || q.Op == "set-control" && q.Mode == "allowed":
		operation, target := "operators.set", "current-user"
		if q.Op == "set-control" {
			operation, target = "policy.allow", "paired-controller"
		}
		code := m.prepareApproval(ctx, operation, target)
		reply = idleDesktopReply(code, "")
		reply.OK = code == "approval-pending"
		return reply
	case q.FileManager != nil:
		reply = b.handleFileManager(ctx, q)
	case q.Op == "start" || q.Op == "reveal" || q.Op == "set-media-prefs" || q.Op == "set-super-screen-on-connect" ||
		q.Op == "set-file-transfer" || q.Op == "set-clipboard-sync" || q.Op == "send-files" || q.Op == "cancel-transfer" || q.Op == "set-close":
		reply = b.handleModel(ctx, q)
	case q.Op == "snapshot" || q.Op == "refresh":
		reply = b.modelReply(true, nil, "ok", "")
		reply.PairState = m.pollPair(ctx)
		reply.Firewall = localFirewall.cached()
		reply.Signal = &signalSummary{Scope: "service", Source: "managed"}
	case q.Op == "set-viewer-shortcuts" || q.Op == "set-theme-mode" || q.Op == "set-close-mode" || q.Op == "set-hud-visible" || q.Op == "set-experimental-features" || q.Op == "set-audio-output" || q.Op == "set-audio-volume" || q.Op == "list-audio-outputs":
		if _, err := b.handleUIPreference(q); err != nil {
			return idleDesktopReply("setting-failed", "无法保存用户偏好")
		}
		reply = b.modelReply(false, nil, "ok", "")
	case !isDesktopUpdate(q.Op):
		return idleDesktopReply("access-denied", "此操作需要系统服务授权")
	default:
		reply = b.modelReply(false, nil, "ok", "")
	}
	reply.FileManager = b.fileManagerSnapshot()
	for i := range reply.Devices {
		d := &reply.Devices[i]
		d.CanFileManager = reply.FileManager.Available && d.DeviceID == reply.FileManager.DeviceID && d.Phase == "connected"
	}
	if q.Op == "snapshot" {
		b.takeFileManagerResult(&reply)
	}
	if b.dir != "" {
		if err := b.readUI(&reply); err != nil && reply.OK {
			reply.OK, reply.Code = false, "setting-failed"
		}
	}
	if isDesktopUpdate(q.Op) || q.Op == "snapshot" {
		if !b2TrustAvailable() || b.dir == "" {
			m.requireRecovery()
			if q.Op != "snapshot" {
				return idleDesktopReply("recovery-required", "需要修复受信任的更新组件")
			}
		} else {
			_, project := b.beginDesktopUpdate(ctx, q)
			project(&reply)
		}
	}
	return reply
}
