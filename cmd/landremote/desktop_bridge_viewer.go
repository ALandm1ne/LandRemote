package main

import (
	"context"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

func (b *desktopBridge) fenceViewer() {
	m := b.model
	m.mu.Lock()
	if m.viewer != nil {
		m.viewer.cancel()
	}
	m.id = nil
	m.mu.Unlock()
}

func (b *desktopBridge) bindViewerIdentity(s *workbenchSnapshot) bool {
	m := b.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == nil || !cacheHex(s.DeviceID, 64) || m.id != nil && m.id.DeviceID != s.DeviceID {
		if m.viewer != nil {
			m.viewer.cancel()
		}
		m.id = nil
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
	Capabilities        viewerPipeCapabilities `json:"capabilities"`
	PipeVersions        []int                  `json:"pipeVersions,omitempty"`
	AudioOutputControls bool                   `json:"audioOutputControls,omitempty"`
	ClipboardControls   bool                   `json:"clipboardControls,omitempty"`
	SessionID           string                 `json:"sessionId"`
	DeviceID            string                 `json:"deviceId"`
	DeviceName          string                 `json:"deviceName"`
	PipeName            string                 `json:"pipeName"`
	Token               string                 `json:"token"`
	ReadOnly            bool                   `json:"readOnly"`
	State               string                 `json:"state"`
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
		if v := m.viewer; v != nil && v.verified && (q.Op == "cancel-transfer" || v.peer == q.DeviceID) {
			session = v.sharing
		}
		m.mu.Unlock()
		if q.Op == "cancel-transfer" {
			if session != nil {
				session.CancelTransfer()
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
		m.mu.Lock()
		v := m.viewer
		m.mu.Unlock()
		if v != nil && v.cancel != nil {
			v.cancel()
			wait, stop := context.WithTimeout(ctx, 2*time.Second)
			select {
			case <-v.done:
			case <-wait.Done():
				code, msg = "stop-failed", "未能确认查看器已关闭"
			}
			stop()
		}
	case "reveal":
		m.mu.Lock()
		v := m.viewer
		if v == nil || v.peer != q.DeviceID || (!v.verified && v.qt == nil) || v.reveal == nil {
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

func (b *desktopBridge) modelReply(snapshot bool, started *qtViewerSession, code, msg string) desktopReply {
	m := b.model
	m.mu.Lock()
	s := m.snapshotLocked()
	// A serverless installation may not have a status tracker yet.
	if b.managed == nil && m.r == nil && m.external == nil && m.id != nil && m.o.dir != "" {
		records, _ := openPeerStore(m.o.dir).List()
		for _, rec := range records {
			if rec.Role == rendezvous.RoleHost && !rec.IsRevoked() {
				s.peers = append(s.peers, PeerStatus{ID: rec.DeviceID, Label: rec.Label})
			}
		}
	}
	residents := makeStatusSnapshot(s.peers, false)
	var viewerSession *qtViewerSession
	if m.viewer != nil {
		connected := m.viewer.verified && m.viewer.reveal != nil
		if m.viewer.qt != nil {
			current := m.viewer.qt.snapshot()
			connected = current.State == "connected"
			if snapshot || (started != nil && started.SessionID == current.SessionID) {
				viewerSession = &current
			}
		}
		for i := range residents.Devices {
			p := &residents.Devices[i]
			switch {
			case p.DeviceID == m.viewer.peer && connected:
				p.Phase = "connected" // our own viewer, never another controller's Busy bit
			case p.Phase == "ready":
				p.Phase = "waiting" // one viewer per runtime
			}
		}
	}
	if viewerSession == nil {
		viewerSession = started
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
	var progress *desktopTransferStatus
	var readyPeer string
	if v := m.viewer; v != nil && v.sharing != nil && v.verified {
		progress = v.sharing.status()
		if v.sharing.fileReady() {
			readyPeer = v.peer
		}
	}
	pair, dir := b.pairSnapshotLocked(), m.o.dir
	canAttempt := b.managed != nil && !b.managed.recovery.Load() && m.viewer == nil && !m.maintenance && m.id != nil && !pair.Active
	m.mu.Unlock()
	// A preferences writer may be syncing the file. Snapshot the live session
	// first so waiting for that lease never stalls route or viewer callbacks.
	for i, row := range residents.Devices {
		p := s.peers[i]
		prefs, _, _ := preferencesFor(dir, row.DeviceID).snapshot()
		canSend := readyPeer != "" && readyPeer == row.DeviceID
		media, err := loadPeerMediaConfig(dir, row.DeviceID)
		// viewSession already validated the selected peer before reserving its pipe.
		if err != nil && code == "ok" && started == nil {
			code, msg = "setting-failed", err.Error()
		}
		display, displayErr := loadPeerDisplayConfig(dir, row.DeviceID)
		devices = append(devices, desktopDevice{
			statusDevice: row, CanAttemptViewer: canAttempt && row.Phase == "unknown",
			FirewallBlocked:      p.Online && p.UpdatedAt != 0 && p.InboundFirewallOK != nil && !*p.InboundFirewallOK,
			SuperScreenOnConnect: displayErr == nil && display.SuperScreenOnConnect,
			MediaPrefs:           media, ClipboardSync: prefs.Clipboard, FileTransfer: prefs.Files, CanSendFiles: canSend,
		})
	}
	return desktopReply{PairState: pair, ViewerSession: viewerSession, Transfer: progress, Version: 1, OK: code == "ok", Code: code, AudioMuted: m.audioMuted.Load(), Devices: devices, Host: s.host, Message: msg, CanDisconnect: s.busy, ControlPolicy: policy}
}
