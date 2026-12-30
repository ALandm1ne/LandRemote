package main

import (
	"encoding/json"

	"landremote/internal/assist"
)

type desktopAssistState struct {
	Available bool `json:"available"`
	Reason string `json:"reason"`
	AllowIncoming bool `json:"allowIncoming"`
	DeviceID string `json:"deviceId"`
	FormattedDeviceID string `json:"formattedDeviceId"`
	Code string `json:"code"`
	RefreshPolicy string `json:"refreshPolicy"`
	HostPhase string `json:"hostPhase"`
	HostError string `json:"hostError"`
	InboundActive bool `json:"inboundActive"`
	InboundControlPolicy string `json:"inboundControlPolicy"`
	InboundCanRevoke bool `json:"inboundCanRevoke"`
	InboundCanDisconnect bool `json:"inboundCanDisconnect"`
	OutboundPhase string `json:"outboundPhase"`
	OutboundTargetID string `json:"outboundTargetId"`
	OutboundError string `json:"outboundError"`
	RecentIDs []string `json:"recentIds"`
}

func idleAssistState(reason string) desktopAssistState {
	return desktopAssistState{Reason: reason, HostPhase: "disabled", OutboundPhase: "idle",
		RefreshPolicy: assist.RefreshAfterSession, InboundControlPolicy: "read-only", RecentIDs: []string{}}
}

func parseDesktopAssist(line []byte, op string) (desktopRequest, bool) {
	var msg struct {
		Version int `json:"v"`
		Op string `json:"op"`
		Enabled *bool `json:"enabled"`
		Policy string `json:"policy"`
		TargetID string `json:"targetId"`
		Code string `json:"code"`
		ReadOnly bool `json:"readOnly"`
		Mode string `json:"mode"`
	}
	var q desktopRequest
	keys := []string{"v", "op"}
	switch op {
	case "assist-set-enabled":
		keys = append(keys, "enabled")
	case "assist-set-refresh-policy":
		keys = append(keys, "policy")
	case "assist-connect":
		keys = append(keys, "targetId", "code", "readOnly")
	case "assist-set-inbound-control":
		keys = append(keys, "mode")
	case "assist-remove-recent":
		keys = append(keys, "targetId")
	case "assist-refresh-code", "assist-disconnect-outbound", "assist-disconnect-inbound", "assist-clear-recent":
	default:
		return q, false
	}
	if _, err := qtFields(line, keys...); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || msg.Op != op {
		return q, false
	}
	q.Version, q.Op = 1, op
	switch op {
	case "assist-set-enabled":
		if msg.Enabled == nil {
			return q, false
		}
		q.Enabled = *msg.Enabled
	case "assist-set-refresh-policy":
		q.Mode = msg.Policy
		return q, assist.ValidRefreshPolicy(q.Mode)
	case "assist-set-inbound-control":
		q.Mode = msg.Mode
		return q, q.Mode == "read-only"
	case "assist-connect", "assist-remove-recent":
		if !validAssistID(msg.TargetID) {
			return q, false
		}
		q.assistTarget, q.ReadOnly = msg.TargetID, msg.ReadOnly
		if op == "assist-connect" {
			var err error
			q.assistCode, err = assist.NormalizeCode(msg.Code)
			if err != nil {
				return q, false
			}
		}
	}
	return q, true
}

// The paired snapshot advertises host updates as a side effect. A temporary
// pipe negotiates the video versions directly, without enabling that path.
func snapshotDesktopViewer(p *qtViewerPipe) qtViewerSession {
	p.mu.Lock()
	if !p.session.Ephemeral {
		p.mu.Unlock()
		return p.snapshot()
	}
	s := p.session
	s.State, s.ReadOnly = p.state.Phase, p.state.ReadOnly
	p.mu.Unlock()
	return s
}

func marshalAssistViewer(s qtViewerSession) ([]byte, error) {
	type descriptor qtViewerSession
	type capabilities struct {
		qtWireCapabilities
		FileManager bool `json:"fileManager"`
		Display bool `json:"display"`
	}
	s.RemoteHostUpdate, s.UpdateGeneration, s.UpdateOfferID = nil, 0, ""
	s.AudioOutputControls = false
	return json.Marshal(struct {
		descriptor
		HostUpdateControls bool `json:"hostUpdateControls"`
		ClipboardControls bool `json:"clipboardControls"`
		Capabilities capabilities `json:"capabilities"`
	}{descriptor: descriptor(s), Capabilities: capabilities{qtWireCapabilities: qtWireCapabilities{
		viewerPipeCapabilities: s.Capabilities, ViewportControls: s.ViewportState != nil,
	}}})
}

func (b *desktopBridge) assistBlockReason() string {
	switch {
	case b.managed != nil:
		return "托管安装暂不支持临时远程协助"
	case b.assistClosed || b.model == nil || b.model.ctx == nil || b.model.ctx.Err() != nil || b.dir == "":
		return "当前工作台无法使用临时远程协助"
	case b.b2RecoveryRequired():
		return "请先完成恢复或升级，再使用远程协助"
	}
	b.model.mu.Lock()
	maintenance := b.model.maintenance
	b.model.mu.Unlock()
	if maintenance || b.releaseUpdate != nil || b.updater != nil && maintenancePhase(b.updater.Snapshot()) != "idle" {
		return "正在维护或更新，暂时无法使用远程协助"
	}
	return ""
}

// JSONL dispatch is serial. Only the resulting runtime is shared with the
// host and helper workers. Never touch standalone state on a managed bridge.
func (b *desktopBridge) syncAssist() string {
	if reason := b.assistBlockReason(); reason != "" {
		if b.assist != nil {
			b.assist.stop(true)
		}
		return reason
	}
	if b.assist == nil {
		prefs, err := updateAssistPrefs(b.dir, nil)
		if err != nil {
			return "无法读取或保存本机协助设置"
		}
		b.assist = newAssistRuntime(b.model, b.dir, prefs)
	}
	signal, err := resolveAssistSignal(b.dir)
	a := b.assist
	if err != nil || a.signal.key != signal.key {
		a.stop(true)
	}
	a.signal = signal
	if err != nil {
		return err.Error()
	}
	return ""
}

func (b *desktopBridge) projectAssist(op string, r *desktopReply) {
	if op == "quit" {
		b.closeAssist()
	}
	if r.Assist != nil {
		return
	}
	reason := b.syncAssist()
	s := idleAssistState(reason)
	if b.assist != nil {
		s = b.assist.snapshot(reason)
	}
	r.Assist = &s
}

func (b *desktopBridge) closeAssist() {
	b.assistClosed = true
	if b.assist != nil {
		b.assist.stop(true)
	}
}

func (b *desktopBridge) handleAssist(q desktopRequest) desktopReply {
	// Drop authority before any potentially blocking settings or service read.
	a := b.assist
	var err error
	var started *qtViewerSession
	switch {
	case a != nil && q.Op == "assist-set-inbound-control":
		err = a.revoke()
	case a != nil && q.Op == "assist-disconnect-inbound":
		err = a.disconnectInbound()
	case a != nil && q.Op == "assist-set-enabled" && !q.Enabled:
		err = a.stop(false)
	case a != nil && (q.Op == "assist-disconnect-outbound" || q.Op == "stop-viewer"):
		err = a.disconnectOutbound()
	default:
		reason := b.syncAssist()
		a = b.assist
		if a == nil {
			return idleDesktopReply("assist-unavailable", reason)
		}
		if reason != "" && (q.Op == "assist-connect" || q.Op == "assist-set-enabled" && q.Enabled || q.Op == "assist-refresh-code") {
			code := "assist-unavailable"
			if q.Op == "assist-connect" {
				a.setOutboundError(reason)
			}
			r := b.modelReply(true, nil, code, reason)
			r.Mode = "resident"
			if b.worker != nil {
				r.Mode = "service-controller"
			}
			r.ControllerAvailable = true
			r.HostObservable = b.worker == nil || b.worker.latest != nil
			r.HostManageable = r.HostObservable && !b.model.o.disableInboundHost
			r.ServiceInstalled, r.ServiceRunning = b.installed, b.running
			r.AppVersion, r.AppCommit = currentAppVersion(), currentAppCommit()
			if b.updater != nil {
				r.Update = b.updater.Snapshot()
			}
			_ = b.readUI(&r)
			r.FileManager = b.fileManagerSnapshot()
			return r
		}
		switch q.Op {
		case "assist-set-enabled":
			if q.Enabled {
				err = a.enable()
			}
		case "assist-refresh-code":
			err = a.refresh()
		case "assist-set-refresh-policy":
			err = a.editPrefs(func(p *assistPrefs) { p.RefreshPolicy = q.Mode })
		case "assist-remove-recent":
			err = a.editPrefs(func(p *assistPrefs) { p.recent(q.assistTarget, false) })
		case "assist-clear-recent":
			err = a.editPrefs(func(p *assistPrefs) { p.RecentIDs = []string{} })
		case "assist-connect":
			started, err = a.connect(q.assistTarget, q.assistCode, q.ReadOnly)
		case "assist-set-inbound-control", "assist-disconnect-inbound":
			err = errAssistInactive
		}
	}
	code, message := "ok", ""
	if err != nil {
		code, message = "assist-failed", err.Error()
	}
	r := b.modelReply(true, started, code, message)
	r.Mode = "resident"
	if b.worker != nil {
		r.Mode = "service-controller"
	}
	r.ControllerAvailable = true
	r.HostObservable = b.worker == nil || b.worker.latest != nil
	r.HostManageable = r.HostObservable && !b.model.o.disableInboundHost
	r.ServiceInstalled, r.ServiceRunning = b.installed, b.running
	r.AppVersion, r.AppCommit = currentAppVersion(), currentAppCommit()
	if b.updater != nil {
		r.Update = b.updater.Snapshot()
	}
	_ = b.readUI(&r)
	r.FileManager = b.fileManagerSnapshot()
	return r
}
