package main

import (
	"context"
	"errors"
	"fmt"
)

func isDesktopUpdate(op string) bool {
	switch op {
	case "set-update-automation", "set-update-config", "prepare-update", "apply-update", "probe-update-sources", "download-update", "cancel-update", "check-update":
		return true
	}
	return false
}

func maintenancePhase(s desktopUpdateStatus) string {
	switch s.InstallOutcome {
	case "reboot_required", "recovery_failed", "unknown":
		return s.InstallOutcome
	}
	if s.HandoffCommitted {
		return "handoff_committed"
	}
	switch s.State {
	case "authorizing", "applying", "outcome_unknown", "maintenance", "draining":
		return s.State
	}
	return "idle"
}

type updateAutomationChange struct {
	RequestID      string `json:"requestId"`
	ConfigRevision string `json:"configRevision"`
	AutoCheck      *bool  `json:"autoCheck"`
	AutoDownload   *bool  `json:"autoDownload"`
}

type updateReceipt struct {
	PreviousConfigRevision string `json:"previousConfigRevision,omitempty"`
	ConfigRevision         string `json:"configRevision,omitempty"`
	ReleaseID              string `json:"releaseId,omitempty"`
	PreflightID            string `json:"preflightId,omitempty"`
	DownloadID             string `json:"downloadId,omitempty"`
	RequestID              string `json:"requestId"`
	Operation              string `json:"operation"`
	Status                 string `json:"status"`
	Applied                bool   `json:"applied"`
	Persisted              bool   `json:"persisted"`
	Reason                 string `json:"reason"`
}

func validUpdateID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if c < '!' || c > '~' || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func parseDesktopUpdate(line []byte, op string) (desktopRequest, bool) {
	var q desktopRequest
	switch op {
	case "snapshot":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			Schema  *int   `json:"updateSchema"`
			Resume  *bool  `json:"updateResume"`
		}
		if _, err := qtFields(line, "v", "op", "updateSchema", "updateResume"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || msg.Schema != nil && *msg.Schema != 4 || msg.Resume != nil && !*msg.Resume {
			return q, false
		}
		q.Version, q.Op, q.UpdateResume = 1, msg.Op, msg.Resume != nil
		if msg.Schema != nil {
			q.UpdateSchema = *msg.Schema
		}
		return q, true
	case "set-update-automation":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			updateAutomationChange
		}
		if _, err := qtFields(line, "v", "op", "requestId", "configRevision", "autoCheck", "autoDownload"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || !validUpdateID(msg.RequestID) || !validUpdateID(msg.ConfigRevision) || msg.AutoCheck == nil && msg.AutoDownload == nil {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, Automation: msg.updateAutomationChange}, true
	case "set-update-config":
		fields, err := qtFieldsWithNullable(line, []string{"repo", "source", "mirrorUrl"},
			"v", "op", "requestId", "configRevision", "repo", "source", "mirrorUrl", "token", "clearToken")
		if err != nil {
			return q, false
		}
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			updateConfigChange
		}
		if decodeQtJSON(line, &msg) != nil || msg.Version != 1 ||
			fields["requestId"] != nil && !validUpdateID(msg.RequestID) || fields["configRevision"] != nil && !validUpdateID(msg.ConfigRevision) ||
			(msg.Repo == nil && msg.Source == nil && msg.MirrorURL == nil && msg.Token == "" && !msg.ClearToken) {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateConfig: msg.updateConfigChange}, true
	case "prepare-update", "apply-update":
		var msg struct {
			Version         int    `json:"v"`
			Op              string `json:"op"`
			RequestID       string `json:"requestId"`
			ReleaseID       string `json:"releaseId"`
			PreflightID     string `json:"preflightId"`
			AllowDisconnect bool   `json:"allowDisconnect"`
			ClientPID       uint32 `json:"clientPid"`
		}
		keys := []string{"v", "op", "requestId", "releaseId"}
		if op == "apply-update" {
			keys = append(keys, "preflightId", "allowDisconnect", "clientPid")
		}
		fields, err := qtFields(line, keys...)
		if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		if fields["requestId"] != nil || fields["releaseId"] != nil || fields["preflightId"] != nil {
			if len(fields) != len(keys) || !validUpdateID(msg.RequestID) || !cacheHex(msg.ReleaseID, 64) ||
				op == "apply-update" && (!cacheHex(msg.PreflightID, 32) || msg.ClientPID == 0) {
				return q, false
			}
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateRequestID: msg.RequestID, ReleaseID: msg.ReleaseID,
			PreflightID: msg.PreflightID, AllowDisconnect: msg.AllowDisconnect, ClientPID: msg.ClientPID}, true
	case "probe-update-sources", "download-update", "cancel-update":
		var msg struct {
			Version    int    `json:"v"`
			Op         string `json:"op"`
			RequestID  string `json:"requestId"`
			Manual     *bool  `json:"manual"`
			ReleaseID  string `json:"releaseId"`
			DownloadID string `json:"downloadId"`
		}
		field := map[string]string{"probe-update-sources": "manual", "download-update": "releaseId", "cancel-update": "downloadId"}[op]
		fields, err := qtFields(line, "v", "op", "requestId", field)
		if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 ||
			fields["requestId"] != nil && !validUpdateID(msg.RequestID) ||
			fields["downloadId"] != nil && !validUpdateID(msg.DownloadID) ||
			fields["releaseId"] != nil && !cacheHex(msg.ReleaseID, 64) && (msg.ReleaseID != "" || msg.RequestID == "") ||
			msg.Op == "probe-update-sources" && (msg.Manual == nil || msg.RequestID == "") {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateRequestID: msg.RequestID, ReleaseID: msg.ReleaseID, DownloadID: msg.DownloadID, Manual: msg.Manual != nil && *msg.Manual}, true
	case "check-update":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
		}
		if decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op}, true
	}
	return q, false
}
func (b *desktopBridge) updateGuard() (func(), sessionActivity) {
	guard := b.guard
	if guard == nil {
		guard = guardUpdate
	}
	release, activity := guard(b.dir)
	if activity == sessionIdle && release == nil {
		activity = sessionUnknown
	}
	return release, activity
}

// Bare development builds have no detached helper. Hold byte 0 from
// the inactivity check through ShellExecute and until the bridge exits.
func (b *desktopBridge) applyUpdate() error {
	return b.applyDevelopmentUpdate(nil)
}

func (b *desktopBridge) applyDevelopmentUpdate(permit *installPermit) error {
	if b.managed != nil || !standaloneDomain() {
		return errManagedUnavailable
	}
	release, activity := b.updateGuard()
	if activity == sessionIdle {
		if isMaintenanceAdmissionActive(b.dir) {
			release()
			return b.updater.rejectApply(updateMaintenanceBusy)
		}
		if b.model != nil {
			ms, a, err := b.model.maintenanceSnapshotV2(b.updater.ctx)
			in, out := activeDirections(a)
			if err != nil || ms.Active || !displayJournalsClear(b.dir) {
				activity = sessionUnknown
			} else if in || out || a.ActiveSessions != 0 || a.SuperScreenActive {
				activity = sessionActive
			}
		}
		if (b.model == nil || b.worker != nil) && b.residentActive == nil {
			activity = sessionUnknown
		}
		if activity == sessionIdle && b.residentActive != nil {
			activity = b.residentActive()
			if activity == sessionPipeDenied && b.model == nil && b.worker == nil {
				// Only the already acquired kernel lease can substitute for this RPC.
				activity = sessionIdle
			}
		}
	}
	if activity == sessionIdle {
		if err := b.updater.applyInstaller(permit); err != nil {
			release()
			return err
		}
		// ShellExecute returns before Setup stops the worker.
		b.releaseUpdate = release
		return nil
	}
	if release != nil {
		release()
	}
	if activity == sessionActive {
		return errUpdateSessionActive
	}
	return b.updater.rejectApply("无法确认远程会话状态，请稍后重试")
}

// The UI and worker observations between dispatch and projection must not
// change the request IDs or consent associated with this operation.
func (b *desktopBridge) beginDesktopUpdate(ctx context.Context, q desktopRequest) (bool, func(*desktopReply)) {
	if b.updater == nil {
		b.updater = newAppUpdater(ctx, b.dir)
	}
	b.reconcileInstall(ctx, q.Op == "check-update" || q.Op == "prepare-update")
	var initial desktopUpdateStatus
	var preflight *desktopUpdatePreflight
	var err error
	updateOp := true
	operation := q.Op
	var requestID string
	var result automationResult
	negotiationErr := errors.New("请先协商更新设置版本")
	switch q.Op {
	case "snapshot":
		updateOp = false
		b.reconcileAbortedMaintenance(ctx)
		if q.UpdateResume && !b.updateNegotiated {
			err = negotiationErr
		} else {
			if q.UpdateSchema == 4 {
				b.updateNegotiated = true
			}
			if b.updateNegotiated {
				if !b.updater.installInProgress() {
					b.updater.refreshConfig(ctx)
				}
				b.startDesktopUpdateScheduler()
				if q.UpdateResume {
					b.updater.invalidateProbes()
					b.updater.resumeUpdates()
				}
			}
		}
	case "set-update-automation":
		a := q.Automation
		requestID = a.RequestID
		if !b.updateNegotiated {
			err = negotiationErr
		} else if b.updater.installInProgress() {
			err = errors.New("更新操作进行中")
		} else {
			result, err = b.updater.setAutomation(ctx, a.ConfigRevision, a.AutoCheck, a.AutoDownload)
			b.updater.wakeUpdates()
		}
	case "set-update-config":
		c := q.UpdateConfig
		requestID = c.RequestID
		if !b.updateNegotiated && (c.RequestID != "" || c.ConfigRevision != "" || c.Source != nil && *c.Source == "auto") {
			err = negotiationErr
		} else if b.updateNegotiated && c.ConfigRevision == "" {
			err = errStaleRevision
		} else {
			err = b.updater.setConfig(c)
			b.updater.wakeUpdates()
			result.Applied, result.Persisted = err == nil, err == nil
		}
	case "check-update":
		initial, err = b.updater.startCheck()
	case "probe-update-sources", "download-update", "cancel-update":
		requestID = q.UpdateRequestID
		if !b.updateNegotiated && (q.Op == "probe-update-sources" || requestID != "" || q.ReleaseID != "" || q.DownloadID != "") {
			err = negotiationErr
			break
		}
		switch q.Op {
		case "probe-update-sources":
			initial, err = b.updater.startProbe(q.Manual)
		case "download-update":
			initial, err = b.updater.startDownload(q.ReleaseID, b.updateNegotiated)
		case "cancel-update":
			initial, err = b.updater.cancelDownload(q.DownloadID)
			result.Applied = err == nil
		}
	case "prepare-update", "apply-update":
		requestID = q.UpdateRequestID
		if !b.updateNegotiated && (requestID != "" || q.ReleaseID != "" || q.PreflightID != "") {
			err = negotiationErr
		} else if q.Op == "prepare-update" {
			if b.supervisor == nil {
				if err = verifyAudioUpdatePreflight(b.updater); err != nil {
					break
				}
			}
			preflight, err = b.prepareUpdate(ctx, q)
			if err == nil && preflight.OutboundActive && b.model != nil {
				b.model.mu.Lock()
				n := len(b.model.viewers)
				b.model.mu.Unlock()
				if n > 1 {
					preflight.SessionSummary = fmt.Sprintf("当前存在 %d 个活动远控窗口", n)
					if preflight.InboundActive {
						preflight.SessionSummary += "，本机屏幕也正在共享"
					}
					if preflight.SuperScreenActive {
						preflight.SessionSummary += "（超级屏已开启）"
					}
				}
			}
			result.Applied = err == nil && !preflight.Blocked
		} else {
			initial, err = b.startUpdate(q)
		}
	default:
		updateOp = false
	}
	return updateOp, func(reply *desktopReply) {
		reply.Update = b.updater.Snapshot()
		reply.UpdatePreflight = preflight
		if initial.State != "" {
			reply.Update = initial
		}
		reply.Update.UpdateNegotiated = b.updateNegotiated
		if reply.Update.State == "ready" {
			route := b.serviceInstallRoute(ctx, reply.Update)
			reply.Update.UACFreeEligible, reply.Update.UACFreeReason = route.eligible(), route.reason
		}
		if b.updateNegotiated {
			b.updater.mu.Lock()
			cfg := b.updater.config
			if cfg.Source != "" {
				reply.Update.Source = cfg.Source
			}
			if cfg.Source == "auto" && cfg.MirrorURL != "" {
				reply.Update.MirrorURL = cfg.MirrorURL
			}
			b.updater.mu.Unlock()
		}
		if requestID != "" || b.updateNegotiated && (operation == "download-update" || operation == "cancel-update" || operation == "prepare-update" || operation == "apply-update") {
			receipt := &updateReceipt{RequestID: requestID, Operation: operation, Status: "applied", Applied: result.Applied, Persisted: result.Persisted}
			receipt.PreviousConfigRevision, receipt.ConfigRevision = result.PreviousConfigRevision, result.ConfigRevision
			if operation == "download-update" || operation == "prepare-update" || operation == "apply-update" {
				receipt.ReleaseID, receipt.PreflightID = q.ReleaseID, q.PreflightID
				if receipt.ReleaseID == "" {
					receipt.ReleaseID = reply.Update.ReleaseID
				}
				if preflight != nil {
					receipt.PreflightID = preflight.PreflightID
				}
			}
			if err != nil {
				receipt.Status, receipt.Reason = "rejected", err.Error()
			} else if preflight != nil && preflight.Blocked {
				receipt.Status, receipt.Reason = "rejected", preflight.BlockReason
			} else if operation == "download-update" || operation == "probe-update-sources" || operation == "apply-update" {
				receipt.Status = "accepted"
				if operation == "download-update" {
					receipt.DownloadID = initial.DownloadID
				}
			} else if operation == "cancel-update" {
				receipt.DownloadID = q.DownloadID
			} else if result.Pending {
				receipt.Status, receipt.Reason = "pending", "正在等待后台操作停止"
			}
			reply.UpdateReceipt = receipt
		}
		if !updateOp && err == negotiationErr {
			reply.OK, reply.Code, reply.Message = false, "update_failed", err.Error()
		}
		if updateOp {
			reply.OK, reply.Code, reply.Message = true, "ok", reply.Update.Message
			if err != nil {
				reply.OK, reply.Code, reply.Message = false, "update_failed", err.Error()
				if reply.Update.State != "error" && reply.Update.State != "ready" {
					reply.Update.Message = err.Error()
				}
			} else if reply.Update.State == "applying" {
				reply.Code = "update_launching"
			}
		}
	}
}
