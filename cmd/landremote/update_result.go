package main

import (
	"context"
	"slices"
	"time"

	"landremote/internal/winupdate"
)

var readInstallResults = winupdate.ReadResults
var resolveInstallResult = winupdate.ResolveResult
var resultMaintenanceDirs = winupdate.MaintenanceDirs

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

func resultNotice(r winupdate.ResultRecord, outcome string, boot time.Time) string {
	notice := installNotice(outcome)
	if outcome == "setup_failed" && r.SetupExitCode != nil && r.ServiceRequired {
		if !r.ServiceRestored {
			notice += "上次更新后未能确认主机服务已恢复，请检查本机服务。"
		} else if !r.WorkerReady {
			notice += "上次服务已启动，但未能确认工作进程就绪，请检查远程连接。"
		}
	}
	if outcome == "recovery_failed" && r.RebootRequired && !boot.After(r.CompletedAt) {
		notice += installNotice("reboot_required")
	}
	return notice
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

// A newer settled transaction or a superseding release makes an unresolved
// installer's cache pin obsolete. Keep the result itself for the next launch.
func obsoleteResult(r, newest winupdate.ResultRecord, version, outcome string) bool {
	if cmp, err := compareSemver(version, r.TargetVersion); err == nil && cmp >= 0 {
		return true
	}
	// A live preparing journal can still disappear on UAC cancellation.
	// Only a terminal record can supersede another release's pin.
	if (newest.Phase != "install_done" && newest.Phase != "retired") || !newest.CompletedAt.After(r.CompletedAt) {
		return false
	}
	cmp, err := compareSemver(newest.TargetVersion, r.TargetVersion)
	return outcome == "installed" || newest.ReleaseID != r.ReleaseID && err == nil && cmp >= 0
}

func (r *installRound) matchesResult(rec winupdate.ResultRecord) bool {
	return r != nil && r.id == rec.TransactionID && r.releaseID == rec.ReleaseID
}

// Hold shared admission and active locks in every domain. ResolveResult also
// checks the exact watcher is gone before changing any incomplete journal.
// A desktop restart has no local round to abort, only a journal to reconcile.
func (b *desktopBridge) reconcileRounds(records []winupdate.ResultRecord, version, outcome string) (resolved, retry bool) {
	pending := b.install.pending
	needsWrite := func(r winupdate.ResultRecord) bool {
		return r.Outcome == "unknown" && r.Phase != "retired" &&
			(r.Phase != "install_done" || obsoleteResult(r, records[0], version, outcome))
	}
	if pending == nil && !slices.ContainsFunc(records, needsWrite) {
		return false, false
	}
	var dirs []string
	if pending != nil {
		dirs = pending.stateDirs
	} else {
		// A restarted desktop only needs to identify and lock the domains.
		// Reconciliation is also safe outside the interactive console.
		var err error
		dirs, err = resultMaintenanceDirs(b.dir)
		if err != nil {
			return false, true
		}
	}
	release, err := winupdate.LockResultRecovery(dirs)
	if err != nil {
		return false, true
	}
	defer release()
	for i, r := range records {
		if needsWrite(r) {
			next, err := resolveInstallResult(r, obsoleteResult(r, records[0], version, outcome))
			if err != nil {
				retry = true
				continue
			}
			records[i], r = next, next
		}
		if pending.matchesResult(r) && (r.Phase == "install_done" || r.Phase == "retired") {
			resolved = pending.abort()
		}
	}
	return resolved, retry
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
	if !explicit && !c.checked.IsZero() && (!recheck && !c.retryResults || time.Since(c.checked) < 5*time.Second) {
		return
	}
	c.checked, c.retryResults = time.Now(), false
	records, err := readInstallResults()
	outcome, notice := "", ""
	resolved := false
	if err != nil {
		// Even one unreadable result may be newer than every readable record.
		outcome = "unknown"
		notice = "更新结果记录损坏或无法读取。" + installNotice(outcome)
		// Unrelated damage cannot keep an exactly identified, abandoned
		// round in maintenance. Never infer supersession from a partial list.
		if i := slices.IndexFunc(records, c.pending.matchesResult); i >= 0 {
			resolved, c.retryResults = b.reconcileRounds(records[i:i+1], currentAppVersion(), outcome)
		}
	} else if len(records) > 0 {
		rec := records[0]
		version, boot := currentAppVersion(), lastSystemBoot()
		ok := rec.Phase == "install_done" && rec.Outcome != "recovery_failed" && confirmInstalledService(ctx, rec)
		outcome = reconcileOutcome(rec, version, boot, ok)
		notice = resultNotice(rec, outcome, boot)
		resolved, c.retryResults = b.reconcileRounds(records, version, outcome)
		c.retryResults = c.retryResults || rec.RebootRequired && !boot.After(rec.CompletedAt)
	}
	if resolved {
		c.pending = nil
	} else if c.pending != nil && err == nil {
		return
	}

	u.mu.Lock()
	u.installOutcome, u.installNotice = outcome, notice
	if resolved {
		u.transactionPhase = "aborted"
		u.status.State, u.status.Message = "error", u.installNotice
	}
	cache := u.cache
	u.mu.Unlock()
	if err == nil && (outcome == "installed" || outcome == "") {
		if u.Active() {
			c.retryResults = true
			return
		}
		if cache != nil {
			cache.cleanupInstalled(ctx, records)
		}
		collectLegacyCache()
	}
}
