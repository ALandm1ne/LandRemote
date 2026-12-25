package main

import (
	"context"
	"errors"
	"time"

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

func (b *desktopBridge) updatePreflight() desktopUpdatePreflight {
	p := b.inspectUpdateSessions()
	if !p.Blocked && isMaintenanceAdmissionActive(b.dir) {
		p.Blocked, p.BlockReason = true, updateMaintenanceBusy
	}
	return p
}

func (b *desktopBridge) modelUpdateActivity() desktopUpdatePreflight {
	p := desktopUpdatePreflight{ServiceManaged: b.worker != nil}
	m := b.model
	a, err := m.SessionActivity()
	if err != nil {
		// A lost worker reply does not make our local viewer disappear.
		m.mu.Lock()
		if v := m.viewer; v != nil {
			a.OutboundState = "active"
			a.SuperScreenActive = a.SuperScreenActive || v.superScreenActive
			a.CanStopOutbound = v.cancel != nil && v.done != nil
		}
		m.mu.Unlock()
	}
	p.InboundActive = a.Busy || a.InboundState != "" && a.InboundState != "idle"
	p.OutboundActive = a.OutboundState != "" && a.OutboundState != "idle" || a.SessionBusy && !p.InboundActive
	p.SuperScreenActive = a.SuperScreenActive
	p.CanDisconnectInbound, p.CanStopOutbound = a.CanDisconnectInbound, a.CanStopOutbound
	p.NeedsConfirmation = p.InboundActive || p.OutboundActive || a.ActiveSessions > 0 || a.SessionBusy
	// An authenticated service may also report a different workbench's route.
	if errors.Is(err, errMaintenanceOwner) || p.InboundActive && !p.CanDisconnectInbound ||
		p.OutboundActive && !p.CanStopOutbound || p.NeedsConfirmation && !p.InboundActive && !p.OutboundActive {
		p.Blocked, p.BlockReason = true, updateForeignSession
	} else if err != nil {
		p.Blocked, p.BlockReason = true, "无法确认远程会话状态，请稍后重试"
	}
	return p
}

func (b *desktopBridge) inspectUpdateSessions() desktopUpdatePreflight {
	var p desktopUpdatePreflight
	if b.model != nil {
		p = b.modelUpdateActivity()
	} else {
		// resident-in-use has only a read-only status pipe, never a control backend.
		activity := sessionUnknown
		if b.residentActive != nil {
			activity = b.residentActive()
		}
		p.NeedsConfirmation = activity == sessionActive
		if activity != sessionIdle {
			p.Blocked, p.BlockReason = true, updateForeignSession
		}
	}
	if !p.NeedsConfirmation {
		// A lease invisible to the model belongs to another process. Release
		// this probe immediately, especially before UAC or helper commit.
		release, activity := b.updateGuard()
		if release != nil {
			release()
		}
		if activity == sessionActive || activity != sessionIdle && b.model == nil {
			p.NeedsConfirmation = activity == sessionActive
			p.Blocked, p.BlockReason = true, updateForeignSession
		} else if activity != sessionIdle && !p.Blocked {
			p.Blocked, p.BlockReason = true, "无法确认远程会话状态，请稍后重试"
		}
	}
	switch {
	case p.InboundActive && p.OutboundActive:
		p.SessionSummary = "当前正在共享本机屏幕并已连接到其他设备"
	case p.InboundActive:
		p.SessionSummary = "当前正在共享本机屏幕"
	case p.OutboundActive:
		p.SessionSummary = "当前已连接到远程设备"
	case p.NeedsConfirmation:
		p.SessionSummary = "当前有活动远程会话"
	}
	if p.SuperScreenActive && p.SessionSummary != "" {
		p.SessionSummary += "（超级屏已开启）"
	}
	return p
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
	if b.updater.Snapshot().State != "ready" {
		return DesktopUpdateStatus{}, errors.New("请先下载并校验安装包")
	}
	supervisor := b.supervisor
	if supervisor == nil {
		var err error
		supervisor, err = installedUpdateSupervisor()
		if err != nil {
			return DesktopUpdateStatus{}, b.updater.rejectApply(err.Error())
		}
	}
	if supervisor == nil {
		err := b.applyUpdate()
		if errors.Is(err, errUpdateSessionActive) {
			message := err.Error()
			if q.AllowDisconnect {
				message = updateMissingHelper
			}
			err = b.updater.rejectApply(message)
		}
		return DesktopUpdateStatus{}, err
	}
	if err := b.updatePreflight().checkConsent(q.AllowDisconnect); err != nil {
		return DesktopUpdateStatus{}, b.updater.rejectApply(err.Error())
	}
	return b.updater.startInstall(func(ctx context.Context) {
		path, sum, version, ok := b.updater.PreparedInstaller()
		if !ok {
			return
		}
		req := winupdate.TransactionRequest{
			InstallerPath: path, ExpectedSHA256: sum, TargetVersion: version, StateDir: b.dir,
		}
		if q.ClientPID != 0 {
			req.WatchPIDs = []uint32{q.ClientPID}
		}
		if err := b.superviseUpdate(ctx, supervisor, req, q.AllowDisconnect); err != nil {
			b.updater.SetInstallPhase("ready", err.Error(), false)
			return
		}
		b.updater.SetInstallPhase("launching", "正在启动安装程序并重启 LandRemote…", true)
	})
}

// Only this worker drives the transaction. Close cancels its context and
// joins it, so Abort can never race Commit or undo an acknowledged handoff.
func (b *desktopBridge) superviseUpdate(ctx context.Context, supervisor updateSupervisor, req winupdate.TransactionRequest, allowDisconnect bool) (result error) {
	tx, err := supervisor.Begin(ctx, req)
	if tx != nil {
		defer func() {
			if result != nil {
				abortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = tx.Abort(abortCtx)
			}
		}()
	}
	if err == nil && tx != nil {
		err = tx.WaitElevationReady(ctx)
	}
	if errors.Is(err, winupdate.ErrElevationCancelled) {
		return errors.New("已取消管理员授权，当前远程会话未中断")
	}
	if err != nil || tx == nil || ctx.Err() != nil {
		return errors.New("无法启动更新助手或获得管理员授权，请检查安装目录和系统权限后重试")
	}

	// The elevated helper already holds byte 1. Recheck ownership and
	// consent under that admission barrier, without taking it a second time.
	b.updater.SetInstallPhase("draining", "已获得授权，正在安全断开远程会话并恢复显示…", false)
	if err := b.inspectUpdateSessions().checkConsent(allowDisconnect); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errors.New("更新操作已取消")
	}
	if m := b.model; m != nil {
		// Begin reserves the local model even if its IPC reply is lost.
		defer func() {
			if result != nil && !b.abortUpdateMaintenance() {
				result = errors.New(result.Error() + "。无法确认已退出维护模式，请检查主机服务")
			}
		}()
		if err := drainUpdateSessions(ctx, m); err != nil {
			return err
		}
	}
	commitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ctx.Err() != nil || tx.Commit(commitCtx, nil) != nil {
		return errors.New("更新助手未能接管安装，请确认远程会话已断开后重试")
	}
	return nil
}

func (b *desktopBridge) abortUpdateMaintenance() bool {
	status := b.model.AbortMaintenance()
	if w := b.worker; status.State != "idle" && w != nil && w.ctx != nil && w.ctx.Err() != nil {
		// The service outlives the desktop. Parent cancellation also
		// cancelled its IPC context, so retry with a fresh bounded RPC.
		cleanup := workbenchBackend{ctx: context.Background(), dial: w.dial}
		status = cleanup.abortMaintenance()
	}
	return status.State == "idle"
}

func drainUpdateSessions(parent context.Context, m *trayModel) error {
	if _, err := m.BeginMaintenance("update_maintenance"); err != nil {
		return errors.New("无法进入更新维护模式，已中止更新")
	}
	stopCtx, stop := context.WithTimeout(parent, 20*time.Second)
	err := m.StopOutbound(stopCtx)
	stop()
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New(updateDrainTimeout)
	}
	if err != nil {
		return errors.New("未能确认远程查看器已关闭，已中止更新")
	}
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		ms, a, err := m.maintenanceSnapshot()
		if err != nil {
			return errors.New("无法确认远程会话和显示器恢复状态，已中止更新")
		}
		if ms.State == "failed" {
			return errors.New(ms.Error)
		}
		if ms.Active && ms.State == "drained" && ms.DisplayRestored && ms.LeaseReleased &&
			!a.Busy && !a.SessionBusy && a.ActiveSessions == 0 && ctx.Err() == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return errors.New(updateDrainTimeout)
}
