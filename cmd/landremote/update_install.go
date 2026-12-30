package main

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/windisplay"
	"landremote/internal/winupdate"
)

const (
	updateMaintenanceBusy = "其他更新正在进行，请稍后重试"
	updateForeignSession  = "当前存在其他 LandRemote 进程的活动会话，请先手动断开后再安装更新"
	updateMissingHelper   = "未找到更新助手 landremote-update.exe，请先断开远程会话后手动安装更新"
	updateDrainTimeout    = "断开远程会话或恢复显示器超时，已中止更新"
)

var errUpdateSessionActive = errors.New("当前有活动远程会话，请先断开后再安装更新")

type updateSupervisor interface {
	Begin(context.Context, winupdate.TransactionRequest) (updateTransaction, error)
}

type updateTransaction interface {
	WaitElevationReady(context.Context) error
	Commit(context.Context, []uint32) error
	Abort(context.Context) error
}

type desktopUpdatePreflight struct {
	RequestID            string `json:"requestId,omitempty"`
	PreflightID          string `json:"preflightId,omitempty"`
	ReleaseID            string `json:"releaseId,omitempty"`
	ExpiresAt            string `json:"expiresAt,omitempty"`
	NeedsConfirmation    bool   `json:"needsConfirmation"`
	InboundActive        bool   `json:"inboundActive"`
	OutboundActive       bool   `json:"outboundActive"`
	SuperScreenActive    bool   `json:"superScreenActive"`
	CanDisconnectInbound bool   `json:"canDisconnectInbound"`
	CanStopOutbound      bool   `json:"canStopOutbound"`
	ServiceManaged       bool   `json:"serviceManaged"`
	Blocked              bool   `json:"blocked"`
	BlockReason          string `json:"blockReason,omitempty"`
	SessionSummary       string `json:"sessionSummary,omitempty"`
}

// A permit belongs to this bridge connection only. Nothing from the client
// can supply an activity revision, path, session identity or consent scope.
type installPermit struct {
	ServiceIntent              bool
	ID, ReleaseID, BridgeEpoch string
	SourceRev                  uint64
	Activity                   installActivityScope
	ExpiresAt                  time.Time
	NeedsConsent, Consumed     bool
}

type installControl struct {
	recovery     atomic.Bool
	mu           sync.Mutex
	epoch        string
	permit       *installPermit
	pending      *installRound
	checked      time.Time
	retryResults bool
}

type installEnvironment struct {
	SessionID      uint32
	StateDirs      []string
	ServiceDir     string
	ServiceRunning bool
}

type installActivityScope struct {
	installEnvironment
	Domains []installDomain
	Managed managedInstallScope
}

// Managed clients hold no machine directory or raw lock. A service restart,
// policy change or even a transient session invalidates an idle observation.
type managedInstallScope struct {
	InstallationID, ServiceEpoch                string
	Generation, DenyRevision, AdmissionRevision uint64
	ModelID                                     string
	ModelRevision, ModelAdmissionRevision       uint64
}

type installDomain struct {
	dir      string
	model    *trayModel
	worker   *workbenchBackend // additional service domain only
	activity SessionActivitySnapshot
	status   MaintenanceStatus
}

type installRound struct {
	id, maintenanceID, releaseID string
	stateDirs                    []string
	domains                      []installDomain
}

var errInstallPermit = errors.New("安装确认无效或已过期，请重新确认更新")

const (
	updateReadOnly           = "此窗口仅可查看状态，请在管理本机的 LandRemote 窗口中安装更新"
	updateConsoleUnknown     = "无法确认当前 Windows 用户和控制台会话，请解锁本机后重新确认"
	updateDomainUnknown      = "无法确认所有主机的维护和显示恢复状态，请检查后台服务后重试"
	updateHelperIncompatible = "缺少兼容的更新助手，请修复 LandRemote 安装后重试"
)

var queryInstallEnvironment = platformInstallEnvironment
var queryManagedSession = func() (uint32, error) { return 0, winupdate.ErrUnsupported }

// A B2 first hop may run before a service exists. A broken or incomplete
// build must still project recovery and may never launch a bare installer.
func (b *desktopBridge) b2RecoveryRequired() bool {
	return b.install.recovery.Load() || b.managed != nil && b.managed.recovery.Load() ||
		(updateReleaseChannel != "" || b.managed != nil) && !b2TrustAvailable()
}

func (b *desktopBridge) updateRecoveryRequired() error {
	b.install.recovery.Store(true)
	if b.managed != nil {
		b.managed.requireRecovery()
	}
	return b.updater.rejectApply(updateHelperIncompatible)
}

func (b *desktopBridge) checkUpdateChannel() error {
	if b.managed == nil && updateReleaseChannel == "" {
		return nil
	}
	if b.b2RecoveryRequired() {
		return b.updateRecoveryRequired()
	}
	if !b.updateNegotiated {
		return errInstallPermit
	}
	b.updater.mu.Lock()
	outcome := b.updater.installOutcome
	b.updater.mu.Unlock()
	switch outcome {
	case "reboot_required", "unknown", "recovery_failed":
		return errors.New(installNotice(outcome))
	}
	return nil
}

func (u *appUpdater) installInProgress() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.installing != nil || u.transactionPhase == "committed" || u.transactionPhase == "outcome_unknown"
}

func (b *desktopBridge) prepareUpdate(ctx context.Context, q desktopRequest) (*desktopUpdatePreflight, error) {
	if err := b.checkUpdateChannel(); err != nil {
		return nil, err
	}
	u := b.updater
	u.mu.Lock()
	ready := u.installAllowedLocked()
	id, rev := u.status.ReleaseID, u.sourceRev
	matched := validUpdateID(q.UpdateRequestID) && cacheHex(q.ReleaseID, 64) && id == q.ReleaseID &&
		u.stable.Release != nil && u.stable.Release.ReleaseID == id
	u.mu.Unlock()
	if !ready {
		return nil, errors.New("请先下载并校验安装包")
	}
	if b.updateNegotiated && !matched {
		return nil, errInstallPermit
	}
	p, scope := b.inspectInstall(ctx, false)
	if !b.updateNegotiated {
		return &p, nil
	}
	p.RequestID, p.ReleaseID = q.UpdateRequestID, id
	ctl := &b.install
	ctl.mu.Lock()
	defer ctl.mu.Unlock()
	ctl.permit = nil
	if p.Blocked {
		return &p, nil
	}
	if ctl.epoch == "" {
		ctl.epoch = operationID()
	}
	permit := &installPermit{ID: operationID(), ReleaseID: id, SourceRev: rev, BridgeEpoch: ctl.epoch,
		Activity: scope, ExpiresAt: time.Now().Add(time.Minute), NeedsConsent: p.NeedsConfirmation}
	ctl.permit = permit
	p.PreflightID, p.ExpiresAt = permit.ID, permit.ExpiresAt.UTC().Format(time.RFC3339Nano)
	return &p, nil
}

func (b *desktopBridge) consumePermit(q desktopRequest) (installPermit, error) {
	c := &b.install
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.permit
	if p == nil || p.Consumed || p.ID != q.PreflightID || p.BridgeEpoch != c.epoch || !time.Now().Before(p.ExpiresAt) ||
		!validUpdateID(q.UpdateRequestID) || q.ClientPID == 0 || q.ReleaseID != p.ReleaseID {
		return installPermit{}, errInstallPermit
	}
	p.Consumed = true
	u := b.updater
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.installAllowedLocked() || u.sourceRev != p.SourceRev || u.status.ReleaseID != p.ReleaseID ||
		u.stable.Release == nil || u.stable.Release.ReleaseID != p.ReleaseID {
		return installPermit{}, errInstallPermit
	}
	if p.NeedsConsent && !q.AllowDisconnect {
		return installPermit{}, errUpdateSessionActive
	}
	return *p, nil
}

func (d installDomain) snapshot(ctx context.Context) (MaintenanceStatus, SessionActivitySnapshot, error) {
	switch {
	case d.model != nil:
		return d.model.maintenanceSnapshotV2(ctx)
	case d.worker != nil:
		return d.worker.maintenanceStatusV2(ctx)
	default:
		// A stopped service has no media loop to restore either journal.
		return MaintenanceStatus{State: "idle"}, SessionActivitySnapshot{}, nil
	}
}

func displayJournalsClear(dir string) bool {
	for _, name := range []string{windisplay.JournalFilename, windisplay.SuperScreenJournalFilename} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func managedInstallProjection(installationID string, reply manageipc.Reply) (managedInstallScope, error) {
	if !manageipc.ValidID(installationID) || !manageipc.ValidID(reply.ServiceEpoch) || reply.Generation == 0 ||
		!reply.RuntimeReady || reply.Phase != "management-ready" || len(reply.Body.Page) != 1 {
		return managedInstallScope{}, errManagedUnavailable
	}
	a := reply.Body.Page[0]
	if a.ID != installationID || a.Status != "idle" || a.Revision == 0 {
		return managedInstallScope{}, errManagedUnavailable
	}
	return managedInstallScope{InstallationID: installationID, ServiceEpoch: reply.ServiceEpoch,
		Generation: reply.Generation, DenyRevision: reply.Revision, AdmissionRevision: a.Revision}, nil
}

func (b *desktopBridge) inspectInstall(ctx context.Context, elevated bool) (desktopUpdatePreflight, installActivityScope) {
	var scope installActivityScope
	p := desktopUpdatePreflight{ServiceManaged: b.worker != nil || b.managed != nil}
	block := func(reason string) (desktopUpdatePreflight, installActivityScope) {
		p.Blocked, p.BlockReason = true, reason
		return p, scope
	}
	if b.managed != nil {
		session, err := queryManagedSession()
		if err != nil || session == 0 || session == ^uint32(0) {
			return block(updateConsoleUnknown)
		}
		reply, err := b.managed.managedMaintenance(ctx)
		if err != nil {
			return block(updateDomainUnknown)
		}
		if !reply.RuntimeReady {
			return block(updateMaintenanceBusy)
		}
		// The elevated maintainer alone may take X1/X0. A busy service
		// cannot be drained via legacy worker RPC or an unbound PID.
		scope.Managed, err = managedInstallProjection(b.managed.installationID, reply)
		if err != nil {
			return block(updateDomainUnknown)
		}
		if m := b.model; m != nil {
			m.mu.Lock()
			busy := m.viewer != nil || m.pairing || m.maintenance || m.external != b.managed
			scope.Managed.ModelID = m.ModelID
			scope.Managed.ModelRevision = m.activityRevision
			scope.Managed.ModelAdmissionRevision = m.admissionRevision
			m.mu.Unlock()
			if busy {
				return block(updateForeignSession)
			}
		}
		scope.SessionID, scope.ServiceRunning = session, true
		return p, scope
	}
	if !standaloneDomain() {
		return block(updateDomainUnknown)
	}
	if b.model == nil {
		if b.residentActive != nil && b.residentActive() == sessionActive {
			p.NeedsConfirmation = true
			return block(updateForeignSession)
		}
		return block(updateReadOnly)
	}
	env, err := queryInstallEnvironment(b.dir)
	if err != nil || len(env.StateDirs) == 0 {
		return block(updateDomainUnknown)
	}
	if env.SessionID == 0 || env.SessionID == ^uint32(0) {
		return block(updateConsoleUnknown)
	}
	// A service can start, stop or move after the bridge chose its backend.
	// The local model cannot attest to a worker newly sharing its directory.
	if (b.worker != nil) != (env.ServiceRunning && len(env.StateDirs) == 1) {
		return block(updateDomainUnknown)
	}
	scope.installEnvironment = env
	// All domains must be known before the first disconnect. The helper
	// independently pins this exact directory set and holds byte 1 on each.
	for _, dir := range env.StateDirs {
		d := installDomain{dir: dir}
		if len(env.StateDirs) > 1 && strings.EqualFold(dir, env.ServiceDir) {
			if env.ServiceRunning {
				dial := desktopWorker(dir)
				if dial == nil {
					return block(updateDomainUnknown)
				}
				d.worker = &workbenchBackend{dial: dial, ctx: ctx}
				p.ServiceManaged = true
			}
		} else {
			d.model = b.model
		}
		if !elevated && isMaintenanceAdmissionActive(dir) {
			return block(updateMaintenanceBusy)
		}
		d.status, d.activity, err = d.snapshot(ctx)
		a := d.activity
		if err != nil {
			if errors.Is(err, errMaintenanceOwner) {
				return block(updateForeignSession)
			}
			return block(updateDomainUnknown)
		}
		if d.status.Active || d.status.State != "idle" || d.status.ID != "" {
			return block(updateMaintenanceBusy)
		}
		if a.WorkerID == "" && (d.worker != nil || d.model != nil && b.worker != nil || !displayJournalsClear(dir)) {
			return block(updateDomainUnknown)
		}
		in, out := activeDirections(a)
		p.InboundActive = p.InboundActive || in
		p.OutboundActive = p.OutboundActive || out
		p.SuperScreenActive = p.SuperScreenActive || a.SuperScreenActive
		p.CanDisconnectInbound = p.CanDisconnectInbound || a.CanDisconnectInbound
		p.CanStopOutbound = p.CanStopOutbound || a.CanStopOutbound
		p.NeedsConfirmation = p.NeedsConfirmation || in || out || a.ActiveSessions > 0 || a.SessionBusy
		if in && !a.CanDisconnectInbound || out && !a.CanStopOutbound || !in && !out && (a.ActiveSessions > 0 || a.SuperScreenActive) {
			return block(updateForeignSession)
		}
		if !in && !out {
			guard := b.guard
			if guard == nil {
				guard = guardUpdate
			}
			release, activity := guard(dir)
			if release != nil {
				release()
			}
			if activity == sessionActive {
				p.NeedsConfirmation = true
				return block(updateForeignSession)
			}
			if activity != sessionIdle || release == nil {
				return block(updateDomainUnknown)
			}
		}
		scope.Domains = append(scope.Domains, d)
	}
	switch {
	case p.InboundActive && p.OutboundActive:
		p.SessionSummary = "当前正在共享本机屏幕并已连接到其他设备"
	case p.InboundActive:
		p.SessionSummary = "当前正在共享本机屏幕"
	case p.OutboundActive:
		p.SessionSummary = "当前已连接到远程设备"
	}
	if p.SuperScreenActive && p.SessionSummary != "" {
		p.SessionSummary += "（超级屏已开启）"
	}
	return p, scope
}

func activeDirections(a SessionActivitySnapshot) (bool, bool) {
	in := a.Busy || a.InboundState != "" && a.InboundState != "idle"
	return in, a.OutboundState != "" && a.OutboundState != "idle" || a.SessionBusy && !in
}

// Once all formerly active sessions have ended, no consent is needed to
// disconnect them. A different worker or even one new reservation requires
// a fresh user decision, including a transient reconnect during UAC.
func (s installActivityScope) permits(next installActivityScope) bool {
	if s.Managed != next.Managed || s.SessionID != next.SessionID || !strings.EqualFold(s.ServiceDir, next.ServiceDir) || s.ServiceRunning != next.ServiceRunning ||
		!slices.EqualFunc(s.StateDirs, next.StateDirs, strings.EqualFold) || len(s.Domains) != len(next.Domains) {
		return false
	}
	wasActive, idle, changed := false, true, false
	for i, d := range s.Domains {
		n := next.Domains[i]
		a, b := d.activity, n.activity
		if a.ModelID != b.ModelID || a.WorkerID != b.WorkerID || d.status != n.status || d.model != n.model ||
			a.AdmissionRevision != b.AdmissionRevision || a.ModelAdmissionRevision != b.ModelAdmissionRevision ||
			(d.worker == nil) != (n.worker == nil) || !strings.EqualFold(d.dir, n.dir) {
			return false
		}
		ai, ao := activeDirections(a)
		bi, bo := activeDirections(b)
		wasActive = wasActive || ai || ao
		idle = idle && !bi && !bo
		different := ai != bi || ao != bo || a.ActivityRevision != b.ActivityRevision || a.ModelRevision != b.ModelRevision ||
			a.SuperScreenActive != b.SuperScreenActive || a.CanDisconnectInbound != b.CanDisconnectInbound ||
			a.CanStopOutbound != b.CanStopOutbound || a.ActiveSessions != b.ActiveSessions
		if different && !ai && !ao {
			return false
		}
		changed = changed || different
	}
	return !changed || wasActive && idle
}

func (p desktopUpdatePreflight) checkConsent(allowDisconnect bool) error {
	if !allowDisconnect && p.NeedsConfirmation {
		return errUpdateSessionActive
	}
	if p.Blocked {
		return errors.New(p.BlockReason)
	}
	return nil
}

func (b *desktopBridge) startUpdate(q desktopRequest) (DesktopUpdateStatus, error) {
	if err := b.checkUpdateChannel(); err != nil {
		return DesktopUpdateStatus{}, err
	}
	u := b.updater
	var permit installPermit
	var err error
	if b.updateNegotiated {
		permit, err = b.consumePermit(q)
		if err != nil {
			return DesktopUpdateStatus{}, err
		}
	} else {
		u.mu.Lock()
		ok := u.installAllowedLocked()
		permit.SourceRev, permit.ReleaseID = u.sourceRev, u.status.ReleaseID
		u.mu.Unlock()
		if !ok {
			return DesktopUpdateStatus{}, errors.New("请先下载并校验安装包")
		}
	}
	supervisor := b.supervisor
	if supervisor == nil {
		route := b.serviceInstallRoute(u.ctx, u.Snapshot())
		if route.blocked {
			return DesktopUpdateStatus{}, u.rejectApply(route.reason)
		}
		if route.eligible() {
			issued := permit.Activity.Managed
			issued.ModelID, issued.ModelRevision, issued.ModelAdmissionRevision = "", 0, 0
			if route.scope != issued {
				return DesktopUpdateStatus{}, u.rejectApply(errActivityChanged.Error())
			}
			supervisor = serviceInstallSupervisor{backend: b.managed, route: route}
			permit.ServiceIntent = true
		}
	}
	if supervisor == nil {
		supervisor, err = installedUpdateSupervisor()
		if b2ReleaseEnabled() && (supervisor == nil || err != nil) {
			return DesktopUpdateStatus{}, b.updateRecoveryRequired()
		}
		if err != nil {
			return DesktopUpdateStatus{}, u.rejectApply(err.Error())
		}
	}
	if b.supervisor == nil {
		// Both production routes retain the audio recovery preflight.
		if err := verifyAudioUpdatePreflight(u); err != nil {
			return DesktopUpdateStatus{}, u.rejectApply(err.Error())
		}
	}
	if supervisor == nil && (strings.TrimSpace(defaultUpdatePublicKey) != "" || strings.TrimSpace(defaultUpdateRepo) != "" || strings.TrimSpace(defaultUpdateMirror) != "") {
		return DesktopUpdateStatus{}, u.rejectApply(updateHelperIncompatible)
	}
	// Preserve the legacy idle-only development launcher for old Qt builds.
	if supervisor == nil && !b.updateNegotiated && b.worker == nil {
		return DesktopUpdateStatus{}, b.launchDevelopmentUpdate(q, nil)
	}
	p, scope := b.inspectInstall(u.ctx, false)
	if err := p.checkConsent(q.AllowDisconnect); err != nil {
		return DesktopUpdateStatus{}, u.rejectApply(err.Error())
	}
	if b.updateNegotiated && !permit.Activity.permits(scope) {
		return DesktopUpdateStatus{}, u.rejectApply(errActivityChanged.Error())
	}
	permit.Activity = scope
	if supervisor == nil {
		if p.NeedsConfirmation || len(scope.Domains) != 1 || b.worker != nil {
			return DesktopUpdateStatus{}, u.rejectApply(updateMissingHelper)
		}
		return DesktopUpdateStatus{}, b.launchDevelopmentUpdate(q, &permit)
	}
	return u.startInstall(permit, func(ctx context.Context) {
		path, sum, version, ok := u.PreparedInstaller()
		if !ok {
			u.setTransactionPhase("aborted")
			return
		}
		id := permit.ReleaseID
		if id == "" {
			// Legacy checksum-only releases still need a nonempty binding in
			// the helper journal. They cannot authorize a negotiated permit.
			id = updateDigest("legacy-installer", version, sum)
		}
		req := winupdate.TransactionRequest{
			ProtocolVersion: winupdate.ProtocolVersionV2, TransactionID: operationID(), MaintenanceID: operationID(), ReleaseID: id,
			InstallerPath: path, ExpectedSHA256: sum, TargetVersion: version, StateDir: b.dir, StateDirs: scope.StateDirs,
		}
		if q.ClientPID != 0 {
			req.WatchPIDs = []uint32{q.ClientPID}
		}
		if b2ReleaseEnabled() {
			if err := b.bindB2Update(&req, permit); err != nil {
				u.setTransactionPhase("aborted")
				u.SetInstallPhase("error", err.Error(), false)
				return
			}
		}
		err := b.superviseUpdate(ctx, supervisor, req, permit, q.AllowDisconnect)
		switch {
		case errors.Is(err, winupdate.ErrCommitUnknown):
			u.mu.Lock()
			u.transactionPhase = "outcome_unknown"
			u.installOutcome, u.installNotice = "unknown", installNotice("unknown")
			u.setInstallPhaseLocked("outcome_unknown", u.installNotice, false)
			u.mu.Unlock()
		case err != nil:
			u.setTransactionPhase("aborted")
			u.SetInstallPhase("ready", err.Error(), false)
		default:
			u.setTransactionPhase("committed")
			u.SetInstallPhase("launching", "正在启动安装程序并重启 LandRemote…", true)
		}
	})
}

func (b *desktopBridge) launchDevelopmentUpdate(q desktopRequest, permit *installPermit) error {
	if b.managed != nil || updateReleaseChannel != "" || !standaloneDomain() {
		return b.updateRecoveryRequired()
	}
	err := b.applyDevelopmentUpdate(permit)
	if errors.Is(err, errUpdateSessionActive) {
		if q.AllowDisconnect {
			return b.updater.rejectApply(updateMissingHelper)
		}
		return b.updater.rejectApply(err.Error())
	}
	return err
}

func (b *desktopBridge) bindB2Update(req *winupdate.TransactionRequest, permit installPermit) error {
	u := b.updater
	u.mu.Lock()
	defer u.mu.Unlock()
	r := u.stable.Release
	if !b2TrustAvailable() || !u.currentLocked(u.installing) || u.stable.Cache == nil || r == nil ||
		permit.SourceRev != u.sourceRev || r.ReleaseID != permit.ReleaseID || req.ReleaseID != r.ReleaseID ||
		req.TargetVersion != r.Tag || req.ExpectedSHA256 != hex.EncodeToString(r.Expected[:]) ||
		r.Installer.Name != filepath.Base(req.InstallerPath) || len(r.Descriptor) == 0 {
		return errInstallPermit
	}
	req.B2Evidence = &winupdate.B2Evidence{Sums: slices.Clone(r.Sums), Signature: slices.Clone(r.Signature), Descriptor: slices.Clone(r.Descriptor)}
	if b.managed != nil {
		if permit.Activity.Managed.InstallationID != b.managed.installationID || !manageipc.ValidID(b.managed.installationID) {
			return errInstallPermit
		}
		req.StateDir, req.StateDirs = "", nil
		req.Managed = &winupdate.ManagedUpdateRequest{
			Version: winupdate.ManagedProtocolVersion, OperationID: req.TransactionID, InstallationID: b.managed.installationID,
			Kind: "update", TargetVersion: req.TargetVersion, ReleaseBundleID: r.SumsSHA256, WatchPIDs: slices.Clone(req.WatchPIDs),
		}
	}
	return nil
}

// Revalidate the exact consumed permit and the application-side copy after
// elevation. The helper independently pins and verifies its protected copy.
func (b *desktopBridge) recheckB2Permit(p installPermit) (func(), error) {
	b.install.mu.Lock()
	issued := b.install.permit
	bound := b.install.epoch == p.BridgeEpoch && issued != nil && issued.ID == p.ID && issued.Consumed && p.Consumed &&
		issued.BridgeEpoch == p.BridgeEpoch && issued.SourceRev == p.SourceRev && issued.ReleaseID == p.ReleaseID &&
		issued.ExpiresAt == p.ExpiresAt && (time.Now().Before(p.ExpiresAt) || p.ServiceIntent && time.Now().Before(p.ExpiresAt.Add(15*time.Minute)))
	b.install.mu.Unlock()
	u := b.updater
	u.mu.Lock()
	op := u.installing
	bound = bound && u.currentLocked(op) && u.sourceRev == p.SourceRev && u.status.ReleaseID == p.ReleaseID && u.stable.Cache != nil
	u.mu.Unlock()
	if !bound || !b2ReleaseEnabled() || b.b2RecoveryRequired() {
		return nil, errInstallPermit
	}
	return u.verifyForInstall(op)
}

func (u *appUpdater) setTransactionPhase(phase string) {
	u.mu.Lock()
	u.transactionPhase = phase
	u.mu.Unlock()
}

// Only this worker decides between Commit and Abort. The detached watcher
// continues independently of the desktop once commit may have been received.
func (b *desktopBridge) superviseUpdate(ctx context.Context, supervisor updateSupervisor, req winupdate.TransactionRequest, permit installPermit, allowDisconnect bool) (result error) {
	tx, err := supervisor.Begin(ctx, req)
	round := &installRound{id: req.TransactionID, maintenanceID: req.MaintenanceID, releaseID: req.ReleaseID, stateDirs: req.StateDirs}
	if tx != nil {
		defer func() {
			if result == nil || errors.Is(result, winupdate.ErrCommitUnknown) {
				return
			}
			if !round.abort() {
				result = errors.New(result.Error() + "。无法确认已退出维护模式，请检查主机服务")
			}
			abortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = tx.Abort(abortCtx)
		}()
	}
	if err == nil && tx != nil {
		err = tx.WaitElevationReady(ctx)
	}
	if errors.Is(err, winupdate.ErrElevationCancelled) {
		return errors.New("已取消管理员授权，当前远程会话未中断")
	}
	if permit.ServiceIntent && (err != nil || tx == nil || ctx.Err() != nil) {
		return errors.New("系统服务未能安全准备更新，请检查官方发行、活动会话和显示恢复状态")
	}
	if req.B2Evidence != nil && (errors.Is(err, managedstate.ErrRecovery) || errors.Is(err, winupdate.ErrUnsupported)) {
		return b.updateRecoveryRequired()
	}
	if err != nil || tx == nil || ctx.Err() != nil {
		return errors.New("无法启动更新助手或获得管理员授权，请检查安装目录和系统权限后重试")
	}
	u := b.updater
	u.setTransactionPhase("elevation_ready")
	if req.B2Evidence != nil {
		release, err := b.recheckB2Permit(permit)
		if err != nil {
			return err
		}
		defer release()
	}
	p, scope := b.inspectInstall(ctx, true)
	if err := p.checkConsent(allowDisconnect); err != nil {
		return err
	}
	if !permit.Activity.permits(scope) {
		return errActivityChanged
	}
	if ctx.Err() != nil {
		return errors.New("更新操作已取消")
	}

	u.setTransactionPhase("maintenance")
	u.SetInstallPhase("draining", "已获得授权，正在安全断开远程会话并恢复显示…", false)
	if err := round.drain(ctx, scope.Domains); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errors.New("更新操作已取消")
	}
	commitTimeout := 15 * time.Second
	if permit.ServiceIntent {
		commitTimeout = time.Minute
	}
	commitCtx, cancel := context.WithTimeout(ctx, commitTimeout)
	defer cancel()
	u.setTransactionPhase("commit_sent")
	err = tx.Commit(commitCtx, nil)
	if err == nil {
		return nil
	}
	if errors.Is(err, winupdate.ErrCommitUnknown) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		b.install.mu.Lock()
		b.install.pending = round
		b.install.mu.Unlock()
		return winupdate.ErrCommitUnknown
	}
	return errors.New("更新助手未能接管安装，请确认远程会话已断开后重试")
}

// A failed precommit abort has no result journal. Keep checking only that
// reservation on ordinary desktop polls, even with automation disabled.
func (b *desktopBridge) reconcileAbortedMaintenance(ctx context.Context) {
	m := b.model
	if b.managed != nil || m == nil {
		return
	}
	m.mu.Lock()
	pending := m.abortPendingID != ""
	m.mu.Unlock()
	if pending {
		ctx, cancel := context.WithTimeout(ctx, workbenchTimeout)
		defer cancel()
		_, _, _ = m.maintenanceSnapshotV2(ctx)
	}
}

func (r *installRound) abort() bool {
	ok := true
	for i := len(r.domains) - 1; i >= 0; i-- {
		d := r.domains[i]
		ctx, cancel := context.WithTimeout(context.Background(), workbenchTimeout)
		var s MaintenanceStatus
		if d.model != nil {
			s = d.model.abortMaintenanceV2(ctx, r.maintenanceID)
		} else {
			s = d.worker.abortMaintenanceV2(ctx, r.maintenanceID)
		}
		cancel()
		ok = ok && s.State == "idle" && !s.Active
	}
	return ok
}

func (r *installRound) drain(parent context.Context, domains []installDomain) error {
	for _, d := range domains {
		if d.model == nil && d.worker == nil {
			continue
		}
		// Even a lost begin acknowledgement may have reserved this round.
		r.domains = append(r.domains, d)
		var s MaintenanceStatus
		var err error
		if d.model != nil {
			s, err = d.model.beginMaintenanceV2(parent, r.maintenanceID, d.activity)
		} else {
			s, err = d.worker.beginMaintenanceV2(parent, r.maintenanceID, d.activity)
		}
		if errors.Is(err, errActivityChanged) {
			return errActivityChanged
		}
		if err != nil || !s.Active || s.ID != r.maintenanceID {
			return errors.New("无法进入更新维护模式，已中止更新")
		}
	}
	stopCtx, stop := context.WithTimeout(parent, 20*time.Second)
	defer stop()
	for _, d := range r.domains {
		if d.model == nil {
			continue
		}
		err := d.model.StopOutbound(stopCtx)
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New(updateDrainTimeout)
		}
		if err != nil {
			return errors.New("未能确认远程查看器已关闭，已中止更新")
		}
	}
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		drained := true
		for _, d := range domains {
			if d.activity.WorkerID == "" && !displayJournalsClear(d.dir) {
				return errors.New(updateDomainUnknown)
			}
			if d.model == nil && d.worker == nil {
				continue
			}
			ms, a, err := d.snapshot(ctx)
			if err != nil || !ms.Active || ms.ID != r.maintenanceID || a.WorkerID != d.activity.WorkerID || a.ModelID != d.activity.ModelID {
				return errors.New("无法确认远程会话和显示器恢复状态，已中止更新")
			}
			if ms.State == "failed" {
				return errors.New(ms.Error)
			}
			in, out := activeDirections(a)
			drained = drained && ms.State == "drained" && ms.DisplayRestored && ms.LeaseReleased &&
				!in && !out && !a.SessionBusy && a.ActiveSessions == 0 && !a.SuperScreenActive
		}
		if drained && ctx.Err() == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return errors.New(updateDrainTimeout)
}
