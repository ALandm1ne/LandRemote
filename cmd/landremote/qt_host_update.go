package main

import (
	"errors"
	"math"
	"strconv"

	"landremote/internal/manageipc"
)

// These fields are private to the authenticated local viewer. A one-use offer
// binds even two candidates with the same target version to separate clicks.
type qtHostUpdateIntent struct {
	Version       int    `json:"v"`
	Op            string `json:"op"`
	SessionID     string `json:"sessionId"`
	Generation    uint64 `json:"generation,string"`
	OfferID       string `json:"offerId"`
	TargetVersion string `json:"targetVersion"`
}

func decodeHostUpdateIntent(data []byte) (qtHostUpdateIntent, error) {
	var q qtHostUpdateIntent
	fields, err := qtFields(data, "v", "op", "sessionId", "generation", "offerId", "targetVersion")
	if len(data) > 4096 || err != nil || len(fields) != 6 || decodeQtJSON(data, &q) != nil ||
		q.Version != 1 || q.Op != "request_host_update" || !manageipc.ValidID(q.SessionID) ||
		!manageipc.ValidID(q.OfferID) || q.Generation == 0 || q.Generation > math.MaxInt64 ||
		string(fields["generation"]) != strconv.Quote(strconv.FormatUint(q.Generation, 10)) ||
		!remoteUpdateNewer(q.TargetVersion, "0.0.0") {
		return qtHostUpdateIntent{}, errors.New("invalid viewer update request")
	}
	return q, nil
}

// p.mu guards these fields. The desktop descriptor and negotiated v2 pipe
// share one authority, including offer consumption and cancellation.
type qtHostUpdate struct {
	negotiated bool
	status     remoteHostUpdateStatus
	offer      string
	request    func(string) error
}

func (p *qtViewerPipe) bindHostUpdate(cfg *PairedVideoControllerConfig) {
	// The process-pinned desktop bridge can relay the same intent through
	// its descriptor even when the viewer library lacks frames 40 and 41.
	if p.parent == nil || p.session.ServerPID == 0 || p.version != 2 || !p.authed {
		return
	}
	cfg.OnRemoteHostUpdate = func(status remoteHostUpdateStatus) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closing {
			return
		}
		if status != p.hostUpdate.status {
			p.hostUpdate.offer = ""
		}
		p.hostUpdate.status = status
		p.publishHostUpdateLocked()
	}
	cfg.BindRemoteHostUpdate = func(request func(string) error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.hostUpdate.offer = ""
		p.hostUpdate.request = request
		p.publishHostUpdateLocked()
	}
}

func (p *qtViewerPipe) projectHostUpdateLocked(s *qtViewerSession) {
	h := &p.hostUpdate
	status := h.status
	status.Eligible = status.Eligible && status.State == "available" && remoteUpdateNewer(status.TargetVersion, status.HostVersion) &&
		h.request != nil && p.version == 2 && p.authed && p.acked && p.progress.lastPresentedSeq != 0 &&
		!p.closing && !p.detached && p.generation != 0 && p.generation <= math.MaxInt64 && p.epoch != 0 &&
		!p.session.ReadOnly && !p.state.ReadOnly && p.state.ControlAuthorized && p.state.Phase == "connected"
	if !status.Eligible {
		h.offer = ""
	} else if h.offer == "" {
		h.offer = manageipc.NewID()
	}
	s.RemoteHostUpdate = &status
	s.UpdateGeneration = p.generation
	s.UpdateOfferID = h.offer
}

func (p *qtViewerPipe) publishHostUpdateLocked() {
	if !p.hostUpdate.negotiated || p.generation == 0 || p.generation > math.MaxInt64 || p.closing {
		return
	}
	var state qtViewerSession
	p.projectHostUpdateLocked(&state)
	frame := qtJSON(qtHostUpdateState, struct {
		SessionID  string                  `json:"sessionId"`
		Generation uint64                  `json:"generation,string"`
		OfferID    string                  `json:"offerId,omitempty"`
		Status     *remoteHostUpdateStatus `json:"remoteHostUpdate"`
	}{p.session.SessionID, p.generation, state.UpdateOfferID, state.RemoteHostUpdate})
	// Adjacent snapshots supersede each other. Preserve ordering around
	// SessionState, VideoConfig and other control records.
	if n := len(p.controls); n != 0 && p.controls[n-1].kind == qtHostUpdateState && frame.kind == qtHostUpdateState {
		p.controls[n-1] = frame
		return
	}
	p.enqueueControl(frame)
}

func (p *qtViewerPipe) requestHostUpdate(q qtHostUpdateIntent) bool {
	p.mu.Lock()
	var s qtViewerSession
	p.projectHostUpdateLocked(&s)
	if !s.RemoteHostUpdate.Eligible || q.Version != 1 || q.Op != "request_host_update" ||
		q.SessionID != p.session.SessionID || q.Generation != p.generation ||
		q.OfferID == "" || q.OfferID != s.UpdateOfferID || q.TargetVersion != s.RemoteHostUpdate.TargetVersion {
		p.mu.Unlock()
		return false
	}
	request := p.hostUpdate.request
	p.hostUpdate.offer = ""
	p.hostUpdate.status.Eligible = false
	p.hostUpdate.status.State = "requesting"
	p.hostUpdate.status.Message = "正在请求宿主更新"
	p.publishHostUpdateLocked()
	p.mu.Unlock()
	// The controller can publish a reply synchronously.
	if err := request(q.TargetVersion); err != nil {
		p.mu.Lock()
		if p.generation == q.Generation && p.hostUpdate.status.State == "requesting" {
			p.hostUpdate.status.State = "failed"
			p.hostUpdate.status.Message = "宿主未接受更新请求，请检查控制权限和显示状态"
			p.publishHostUpdateLocked()
		}
		p.mu.Unlock()
		return false
	}
	return true
}

func (b *desktopBridge) requestHostUpdate(q *qtHostUpdateIntent) desktopReply {
	denied := idleDesktopReply("access-denied", "当前连接无法请求宿主更新")
	if b.model == nil || b.launch == nil || !b.launch.enhanced || !b.launch.parent.live() || q == nil ||
		b.managed != nil && (b.managed.serviceMode() != ManagedClient || b.managed.recovery.Load()) {
		return denied
	}
	b.model.mu.Lock()
	var pipe *qtViewerPipe
	if v := b.model.viewer; v != nil && v.verified && !v.reconnecting && !b.model.maintenance {
		pipe = v.qt
	}
	b.model.mu.Unlock()
	if pipe == nil || pipe.parent != b.launch.parent || !pipe.requestHostUpdate(*q) {
		return denied
	}
	return idleDesktopReply("ok", "已向宿主请求更新")
}
