package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

// Only serveDesktopRequests can supply this binding, shared by the stdio
// connection and all of its reserved viewers. It is never unmarshaled from JSON.
type qtViewerLaunch struct {
	parent   *qtViewerIdentity
	enhanced bool
	legacy   string
}

func (b *desktopBridge) bindQtLaunch(launch *qtViewerLaunch) error {
	if launch.enhanced && b.dir != "" {
		if !launch.parent.live() || len(launch.legacy) > 4096 {
			return errQtIdentity
		}
		if err := stageLegacyViewport(b.dir, json.RawMessage(launch.legacy)); err != nil {
			return err
		}
		b.viewport = newViewportService(b.dir, "")
	}
	b.launch = launch
	if b.model != nil {
		b.model.qtLaunch = launch
	}
	return nil
}

func (b *desktopBridge) projectViewport(ctx context.Context, edit *qtViewportEdit, reply *desktopReply) {
	if b.viewport == nil {
		if edit != nil {
			reply.OK, reply.Code = false, "access-denied"
		}
		return
	}
	var snap viewportSnapshot
	var err error
	if edit == nil {
		snap, err = b.viewport.readViewport()
	} else if reply.OK {
		snap, err = b.viewport.updateViewport(viewportScopeGlobal, edit.revision, edit.patch, func() bool {
			return ctx.Err() == nil && b.launch.parent.live() && (b.managed == nil || b.managed.serviceMode() == ManagedClient)
		})
		if err == nil && b.model != nil {
			b.model.mu.Lock()
			var pipes []*qtViewerPipe
			for _, v := range b.model.outboundLocked() {
				if v.qt != nil {
					pipes = append(pipes, v.qt)
				}
			}
			b.model.mu.Unlock()
			for _, pipe := range pipes {
				pipe.refreshViewport()
			}
		}
	} else {
		return
	}
	if err != nil && edit != nil {
		reply.OK, reply.Code, reply.Message = false, "setting-failed", "无法保存视口设置"
		if errors.Is(err, errViewportConflict) {
			reply.Code, reply.Message = "conflict", "视口设置已更改，请确认后重试"
		}
		if snap.Revision == 0 {
			snap, _ = b.viewport.readViewport()
		}
	}
	if snap.Revision != 0 {
		reply.ViewportState = qtViewportStateFor(snap, err)
	}
}

func (b *desktopBridge) fenceViewer() {
	m := b.model
	m.mu.Lock()
	viewers := m.blockOutboundLocked()
	m.id = nil
	m.mu.Unlock()
	cancelViewers(viewers)
}

func (b *desktopBridge) bindViewerIdentity(s *workbenchSnapshot) bool {
	m := b.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == nil || !cacheHex(s.DeviceID, 64) || m.id != nil && m.id.DeviceID != s.DeviceID {
		viewers := m.blockOutboundLocked()
		m.id = nil
		m.mu.Unlock()
		cancelViewers(viewers)
		m.mu.Lock()
		return false
	}
	if m.id == nil {
		m.id = &rendezvous.Identity{DeviceID: s.DeviceID}
	}
	return true
}

// The shell passes through extra descriptor keys. Only sessions advertised
// through the bridge offer v2. Older viewers continue to send Hello v1.
type qtViewerSession struct {
	Focused             bool                    `json:"focused"`
	AudioActive         bool                    `json:"audioActive"`
	Ephemeral           bool                    `json:"ephemeral,omitempty"`
	HostUpdateControls  bool                    `json:"hostUpdateControls,omitempty"`
	RemoteHostUpdate    *remoteHostUpdateStatus `json:"remoteHostUpdate,omitempty"`
	UpdateGeneration    uint64                  `json:"updateGeneration,string,omitempty"`
	UpdateOfferID       string                  `json:"updateOfferId,omitempty"`
	ServerPID           uint32                  `json:"serverPid,omitempty"`
	ViewportState       *qtViewportStateMsg     `json:"viewportState,omitempty"`
	Capabilities        viewerPipeCapabilities  `json:"capabilities"`
	PipeVersions        []int                   `json:"pipeVersions,omitempty"`
	AudioOutputControls bool                    `json:"audioOutputControls,omitempty"`
	ClipboardControls   bool                    `json:"clipboardControls,omitempty"`
	SessionID           string                  `json:"sessionId"`
	DeviceID            string                  `json:"deviceId"`
	DeviceName          string                  `json:"deviceName"`
	PipeName            string                  `json:"pipeName"`
	Token               string                  `json:"token"`
	ReadOnly            bool                    `json:"readOnly"`
	State               string                  `json:"state"`
}

// The common registry owns the presentation capabilities. Keep its legacy
// descriptor shape intact, and extend that same object for a pinned launch.
func (s qtViewerSession) MarshalJSON() ([]byte, error) {
	type descriptor qtViewerSession
	if s.Ephemeral {
		return marshalAssistViewer(s)
	}
	if s.ServerPID == 0 {
		return json.Marshal(descriptor(s))
	}
	return json.Marshal(struct {
		descriptor
		Capabilities qtWireCapabilities `json:"capabilities"`
	}{descriptor(s), qtWireCapabilities{
		viewerPipeCapabilities: s.Capabilities, ViewportControls: s.ViewportState != nil,
	}})
}

type viewerTransferStatus struct {
	*desktopTransferStatus
	DeviceID string `json:"deviceId"`
}

// [] is an authoritative empty set. Omit the set on unrelated ACKs and
// temporary assistance, which uses its own restricted v1 descriptor.
func (m *trayModel) viewerSessionsLocked(started *qtViewerSession) (*qtViewerSession, []qtViewerSession) {
	sessions := make([]qtViewerSession, 0, len(m.viewers))
	var primary *qtViewerSession
	for _, v := range m.outboundLocked() {
		if v.qt == nil {
			continue
		}
		s := snapshotDesktopViewer(v.qt)
		if s.Ephemeral {
			return &s, nil
		}
		s.Focused = !v.closing && m.focusedViewerID == v.peer
		if v.reconnecting {
			s.State = "reconnecting"
		}
		if v.playback != nil && (s.Focused || !v.focusManaged) {
			a := v.playback.current.Load()
			s.AudioActive = a.SessionAllowed && a.MediaAllowed && a.PreferenceVerified &&
				!a.Muted && !a.Closing && a.Volume != 0 && !v.closing && !v.reconnecting
		}
		isStart := started != nil && started.SessionID == s.SessionID
		if primary == nil || isStart || started == nil && s.Focused {
			copy := s
			primary = &copy
		}
		// Existing members have already consumed their one-time token.
		if !isStart {
			s.Token = ""
		}
		sessions = append(sessions, s)
	}
	return primary, sessions
}

// Match the exact instance before asking its pipe to consume a one-shot
// offer. The legacy helper has the same checks but only sees one window.
func (b *desktopBridge) requestViewerHostUpdate(q *qtHostUpdateIntent) desktopReply {
	if b.model == nil || b.managed != nil || q == nil {
		return b.requestHostUpdate(q)
	}
	b.model.mu.Lock()
	var pipe *qtViewerPipe
	for _, v := range b.model.viewers {
		if !b.model.maintenance && v.verified && !v.readOnly && !v.reconnecting && !v.closing && v.qt != nil && v.matches(q.SessionID) {
			pipe = v.qt
			break
		}
	}
	legacy := len(b.model.viewers) == 0
	b.model.mu.Unlock()
	if legacy {
		return b.requestHostUpdate(q)
	}
	if pipe == nil || b.launch == nil || !b.launch.enhanced || !b.launch.parent.live() ||
		pipe.parent != b.launch.parent || !pipe.requestHostUpdate(*q) {
		return idleDesktopReply("access-denied", "当前连接无法请求宿主更新")
	}
	return idleDesktopReply("ok", "已向宿主请求更新")
}

func (b *desktopBridge) handleModel(ctx context.Context, q desktopRequest) desktopReply {
	m := b.model
	code, msg := "ok", ""
	var started *qtViewerSession
	switch q.Op {
	case "set-super-screen-on-connect", "set-media-prefs", "set-clipboard-sync", "set-file-transfer":
		paired := false
		for _, p := range m.snapshot().peers {
			if p.ID == q.DeviceID {
				paired = true
				break
			}
		}
		if !paired {
			code, msg = "unknown-peer", "未找到已配对设备"
		} else if q.Op == "set-super-screen-on-connect" {
			_, err := updateDisplayPrefs(m.o.dir, q.DeviceID, func(c peerDisplayConfig) (peerDisplayConfig, error) {
				c.SuperScreenOnConnect = q.Enabled
				return c, nil
			})
			if err != nil {
				code, msg = "setting-failed", err.Error()
			}
		} else if q.Op == "set-media-prefs" {
			if err := m.setMediaPrefs(q.DeviceID, q.MediaPrefs, q.OutputPresent); err != nil {
				code, msg = "setting-failed", err.Error()
			}
		} else if err := preferencesFor(m.o.dir, q.DeviceID).set(q.Op == "set-file-transfer", q.Mode == "on"); err != nil {
			code, msg = "setting-failed", "无法保存设备设置"
		}
	case "send-files", "cancel-transfer":
		m.mu.Lock()
		var session *sharingEpoch
		v := m.viewerForLocked(q.DeviceID)
		ambiguous := len(m.viewers) > 1
		if q.Op == "cancel-transfer" && q.DeviceID == "" && len(m.outboundLocked()) == 1 {
			v = m.viewer
		}
		if v != nil && v.verified && !v.readOnly && !v.closing && !v.reconnecting {
			session = v.sharing
		}
		m.mu.Unlock()
		if q.Op == "cancel-transfer" {
			if session != nil {
				session.CancelTransfer()
			} else if q.DeviceID != "" || ambiguous {
				code, msg = "transfer-unavailable", "当前会话没有可取消的传输"
			}
		} else {
			kind := transfer.Downloads
			if q.DestDir != "" {
				kind = transfer.Explicit
			}
			if session == nil || session.SendFiles(q.Paths, kind, q.DestDir, false, 0, 0) != nil {
				code, msg = "transfer-unavailable", "当前会话无法发送文件"
			}
		}
	case "snapshot": // read only; a timer must not reconnect or take over a peer
	case "refresh":
		if b.worker == nil {
			m.refresh()
		}
	case "start":
		code, started = m.viewSession(q.DeviceID, "auto", q.ReadOnly, m.qtViewers)
	case "stop-viewer":
		wait, stop := context.WithTimeout(ctx, 2*time.Second)
		if m.stopViewers(wait, q.DeviceID, q.SessionID) != nil {
			code, msg = "stop-failed", "未能确认查看器已关闭"
		}
		stop()
	case "set-focused-viewer":
		if !m.focusViewer(q.DeviceID, q.SessionID) {
			code, msg = "no-viewer", "该远控窗口已关闭"
		}
	case "reveal":
		m.mu.Lock()
		v := m.viewerForLocked(q.DeviceID)
		if v == nil || v.closing || !v.matches(q.SessionID) || (!v.verified && v.qt == nil) || v.reveal == nil {
			m.mu.Unlock()
			code, msg = "no-viewer", "该设备没有可唤回的本机查看器"
		} else {
			show := v.reveal
			m.mu.Unlock()
			wait, stop := context.WithTimeout(ctx, time.Second)
			foreground := show(wait)
			stop()
			if !foreground {
				code, msg = "not-foreground", "查看器已关闭或 Windows 未允许前置；请查看任务栏"
			}
		}
	case "disconnect", "set-control":
		m.mu.Lock()
		backend := m.backendLocked()
		m.mu.Unlock()
		if backend == nil {
			code = "host-unavailable"
			if q.Op == "disconnect" {
				code = "not-controlled"
			}
		} else {
			wait, stop := context.WithTimeout(ctx, 2*time.Second)
			cmd := workbenchRequest{Op: q.Op}
			if q.Op == "set-control" {
				allow := q.Mode == "allowed"
				cmd.Allowed = &allow
			}
			code = backend.command(wait, cmd)
			stop()
			if b.worker != nil {
				code = b.checkWorkerSnapshot(code)
			}
		}
		switch code {
		case "service-unavailable", "identity-changed":
			return b.workerUnavailableReply(code)
		case "not-controlled":
			msg = "本机当前未被控制"
		case "host-unavailable":
			msg = "本机服务未就绪"
		case "policy-failed":
			msg = "未能确认本机键鼠权限已保存"
		case "disconnect-failed":
			msg = "无法确认入站远控已断开"
		}
	case "set-close": // Legacy command remains restricted to the owner.
		if err := b.setCloseMode(q.Mode); err != nil {
			code, msg = "setting-failed", "无法保存关闭设置"
		}
	default:
		return idleDesktopReply("bad-request", "未知操作")
	}
	return b.modelReply(q.Op == "snapshot", started, code, msg)
}

func (b *desktopBridge) modelReply(_ bool, started *qtViewerSession, code, msg string) desktopReply {
	m := b.model
	m.mu.Lock()
	s := m.snapshotLocked()
	// A serverless installation may not have a status tracker yet.
	if b.managed == nil && m.r == nil && m.external == nil && m.id != nil && m.o.dir != "" {
		records, _ := openPeerStore(m.o.dir).accessList(rendezvous.RoleHost)
		for _, rec := range records {
			if rec.CanControlHost() && !rec.IsRevoked() {
				s.peers = append(s.peers, PeerStatus{ID: rec.DeviceID, Label: rec.Label, GroupAccess: accessSource(rec) == "group"})
			}
		}
	}
	residents := makeStatusSnapshot(s.peers, false)
	viewerSession, sessions := m.viewerSessionsLocked(started)
	full := len(m.outboundLocked()) >= m.viewerLimitLocked()
	for i := range residents.Devices {
		p := &residents.Devices[i]
		v := m.viewerForLocked(p.DeviceID)
		switch {
		case v != nil && (v.qt != nil || v.verified && v.reveal != nil):
			// The workspace can reveal even a connecting or reconnecting window.
			p.Phase = "connected"
		case (v != nil || full) && p.Phase == "ready":
			p.Phase = "waiting"
		}
	}
	if msg == "" {
		msg = s.msg
	}
	policy := "unavailable"
	if !m.o.disableInboundHost && (m.external != nil || (m.r != nil && !m.r.stopped())) {
		policy = "read-only"
		if s.allow {
			policy = "allowed"
		}
	}
	devices := make([]desktopDevice, 0, len(residents.Devices))
	var progress *viewerTransferStatus
	fileSessions := make(map[string]*sharingEpoch)
	for _, v := range m.outboundLocked() {
		if v.sharing == nil || !v.verified || v.readOnly || v.reconnecting || v.closing {
			continue
		}
		if t := v.sharing.status(); t != nil && (progress == nil || t.Active && (!progress.Active || m.focusedViewerID == v.peer)) {
			progress = &viewerTransferStatus{desktopTransferStatus: t, DeviceID: v.peer}
		}
		if v.qt == nil || v.qt.snapshot().State == "connected" {
			fileSessions[v.peer] = v.sharing
		}
	}
	pair, dir := b.pairSnapshotLocked(), m.o.dir
	canAttempt := b.managed != nil && !b.managed.recovery.Load() && !m.hasOutboundLocked() && !m.maintenance && m.id != nil && !pair.Active
	m.mu.Unlock()
	// A preferences writer may be syncing the file. Snapshot the live session
	// first so waiting for that lease never stalls route or viewer callbacks.
	for i, row := range residents.Devices {
		p := s.peers[i]
		prefs, _, _ := preferencesFor(dir, row.DeviceID).snapshot()
		share := fileSessions[row.DeviceID]
		canSend := share != nil && share.fileReady()
		media, metadata, err := loadPeerMediaAndMetadata(dir, row.DeviceID)
		// viewSession already validated the selected peer before reserving its pipe.
		if err != nil && code == "ok" && started == nil {
			code, msg = "setting-failed", err.Error()
		}
		display, displayErr := loadPeerDisplayConfig(dir, row.DeviceID)
		devices = append(devices, desktopDevice{
			statusDevice: row, GroupAccess: p.GroupAccess, CanAttemptViewer: canAttempt && row.Phase == "unknown",
			LastConnectedAt: metadata.LastConnectedAt, LastRoute: metadata.LastRoute, LastRTTMs: metadata.LastRTTMs,
			FirewallBlocked:      p.Online && p.UpdatedAt != 0 && p.InboundFirewallOK != nil && !*p.InboundFirewallOK,
			SuperScreenOnConnect: displayErr == nil && display.SuperScreenOnConnect,
			CanFileManager:       share != nil && share.fileManagerReady(),
			MediaPrefs:           media, ClipboardSync: prefs.Clipboard, FileTransfer: prefs.Files, CanSendFiles: canSend,
		})
	}
	return desktopReply{PairState: pair, ViewerSession: viewerSession, ViewerSessions: sessions, Transfer: progress, Version: 1, OK: code == "ok", Code: code, AudioMuted: m.audioMuted.Load(), Devices: devices, Host: s.host, Message: msg, CanDisconnect: s.busy, ControlPolicy: policy}
}
