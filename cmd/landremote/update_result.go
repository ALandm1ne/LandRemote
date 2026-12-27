package main

import (
	"context"
	"time"

	"landremote/internal/winupdate"
)

var readInstallResults = winupdate.ReadResults

func installNotice(outcome string) string {
	switch outcome {
	case "setup_failed":
		return "安装程序未能完成更新，请检查系统权限和磁盘空间。"
	case "recovery_failed":
		return "更新后未能恢复主机服务，请检查服务设置和远程连接。"
	case "reboot_required":
		return "更新需要重启 Windows 才能完成，请保存工作后手动重启。"
	case "installed":
		return "LandRemote 已成功更新。"
	case "unknown":
		return "无法确认上次更新结果，请检查当前版本和主机服务，系统不会自动重试安装。"
	}
	return ""
}

// A successful Setup exit alone cannot confirm an installation. In particular
// 3010 is sticky across desktop restarts until the new boot and version agree.
func reconcileOutcome(r winupdate.ResultRecord, version string, boot time.Time, serviceOK bool) string {
	if r.Phase != "install_done" {
		return "unknown"
	}
	code := r.SetupExitCode
	if r.Outcome == "setup_failed" || code != nil && *code != 0 && *code != 3010 {
		return "setup_failed"
	}
	if r.Outcome == "recovery_failed" || code != nil && (!r.ServiceRestored || r.ServiceRequired && !r.WorkerReady) {
		return "recovery_failed"
	}
	cmp, err := compareSemver(version, r.TargetVersion)
	current := err == nil && cmp >= 0
	if r.RebootRequired || code != nil && *code == 3010 || r.Outcome == "reboot_required" {
		if !boot.After(r.CompletedAt) || !current || !serviceOK {
			return "reboot_required"
		}
	}
	if code != nil && current && serviceOK {
		return "installed"
	}
	return "unknown"
}

func confirmInstalledService(ctx context.Context, r winupdate.ResultRecord) bool {
	if !r.ServiceRequired {
		return true
	}
	dir, running, err := installedServiceDomain()
	if err != nil || !running || dir == "" {
		return false
	}
	dial := desktopWorker(dir)
	if dial == nil {
		return false
	}
	w := workbenchBackend{ctx: ctx, dial: dial}
	_, _, err = w.maintenanceStatusV2(ctx)
	return err == nil
}

// A final record and the release of every admission/active gate are both
// required before unwinding the exact round that lost its acknowledgement.
func (r *installRound) released() bool {
	var releases []func()
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, dir := range r.stateDirs {
		release, err := winupdate.LockMaintenanceRecovery(dir)
		if err != nil {
			return false
		}
		releases = append(releases, release)
	}
	return r.abort()
}

func (b *desktopBridge) reconcileInstall(ctx context.Context, explicit bool) {
	u, c := b.updater, &b.install
	u.mu.Lock()
	busy := u.installing != nil || u.transactionPhase == "committed" || u.closed
	recheck := u.installOutcome == "unknown" || u.installOutcome == "reboot_required"
	u.mu.Unlock()
	if busy || ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !explicit && !c.checked.IsZero() && (!recheck || time.Since(c.checked) < 5*time.Second) {
		return
	}
	c.checked = time.Now()
	records, err := readInstallResults()
	var rec winupdate.ResultRecord
	if len(records) > 0 {
		rec = records[0]
	}
	resolved := false
	if pending := c.pending; pending != nil {
		for _, r := range records {
			if pending.id == r.TransactionID && pending.releaseID == r.ReleaseID && r.Phase == "install_done" {
				rec = r
				resolved = pending.released()
				break
			}
		}
		if !resolved {
			return
		}
		c.pending = nil
	}
	outcome := ""
	if rec.TransactionID != "" {
		ok := rec.Phase == "install_done" && confirmInstalledService(ctx, rec)
		outcome = reconcileOutcome(rec, currentAppVersion(), lastSystemBoot(), ok)
	} else if err != nil {
		outcome = "unknown"
	}

	u.mu.Lock()
	u.installOutcome, u.installNotice = outcome, installNotice(outcome)
	if resolved {
		u.transactionPhase = "aborted"
		u.status.State, u.status.Message = "error", u.installNotice
	}
	cache := u.cache
	u.mu.Unlock()
	if cache != nil && err == nil && (outcome == "installed" || outcome == "") {
		cache.cleanupInstalled(ctx, records)
	}
}
