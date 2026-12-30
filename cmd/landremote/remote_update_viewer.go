package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
)

var errUpdateReconnectTimeout = errors.New("等待宿主更新超时，请稍后手动连接")

func remoteStatus(hello rendezvous.VideoHello, ready rendezvous.VideoReady) remoteHostUpdateStatus {
	status := remoteHostUpdateStatus{HostVersion: string(ready.AppVersion)}
	if hello.HostUpdate != 1 || ready.HostVersion != ready.AppVersion || !remoteUpdateNewer(ready.RemoteUpdateVersion, status.HostVersion) {
		return status
	}
	status.TargetVersion = ready.RemoteUpdateVersion
	status.SecurityCritical = ready.RemoteUpdateSecurityCritical
	status.State = "available"
	status.Eligible = !hello.ReadOnly && !hello.HasMobileFields() && ready.HostUpdate == 1 && ready.ControlMode == "desktop" && ready.RemoteUpdateEligible
	if !status.Eligible {
		status.Message = "请确认宿主已解锁、已授权完整控制、系统服务可用，并已关闭超级屏、恢复物理显示"
	}
	return status
}

type plannedRemoteUpdate struct {
	sid     string
	epoch   uint64
	op      string
	status  remoteHostUpdateStatus
	expires time.Time
}

func (p *plannedRemoteUpdate) match(env rendezvous.Envelope, now time.Time) (rendezvous.ByePayload, bool) {
	var bye rendezvous.ByePayload
	ok := p != nil && env.Kind == rendezvous.KindBye && env.SessionID == p.sid && p.epoch != 0 && p.epoch != ^uint64(0) &&
		env.Epoch == p.epoch+1 && env.Attempt == 0 && now.Before(p.expires) &&
		json.Unmarshal(env.Payload, &bye, json.RejectUnknownMembers(true)) == nil && bye.Reason == rendezvous.ByeHostUpdating &&
		validMaintenanceID(bye.UpdateID) && bye.UpdateID == p.op && bye.TargetVersion == p.status.TargetVersion &&
		bye.RetryAfterMS >= 1000 && bye.RetryAfterMS <= 30000
	return bye, ok
}

type remoteViewer struct {
	publish func(remoteHostUpdateStatus)
	bind    func(func(string) error)
	pending atomic.Pointer[plannedRemoteUpdate]
}

func (v *remoteViewer) show(status remoteHostUpdateStatus, state, message string) {
	if v.publish != nil {
		status.State, status.Message = state, message
		if state != "available" {
			status.Eligible = false
		}
		v.publish(status)
	}
}

func (v *remoteViewer) run(w *remoteUpdateWire, status remoteHostUpdateStatus) {
	defer v.bind(nil)
	// Bind only the actual negotiated channel on the verified input transport.
	if w.dc.ReadyState() != webrtc.DataChannelStateOpen {
		opened := make(chan struct{}, 1)
		w.dc.OnOpen(func() { opened <- struct{}{} })
		select {
		case <-w.ctx.Done():
			return
		case <-time.After(5 * time.Second):
			v.show(status, "failed", "宿主更新通道未就绪")
			return
		case <-opened:
		}
	}
	var requested atomic.Bool
	request := make(chan struct{}, 1)
	v.bind(func(target string) error {
		if w.ctx.Err() != nil || target != "" && target != status.TargetVersion || !requested.CompareAndSwap(false, true) {
			return errRemoteUpdateUnavailable
		}
		request <- struct{}{}
		return nil
	})
	v.show(status, "available", "")
	select {
	case <-w.ctx.Done():
		v.show(status, "", "")
		return
	case <-request:
	}
	v.show(status, "requesting", "正在向宿主请求更新")
	if !v.exchange(w, status) {
		v.show(status, "failed", "宿主未接受更新。请确认普通桌面控制权限，结束文件传输，关闭超级屏并恢复物理显示后重试")
		w.close()
	}
}

func (v *remoteViewer) exchange(w *remoteUpdateWire, status remoteHostUpdateStatus) bool {
	reqID := operationID()
	if !w.send(updateInspect{w.header("inspect"), reqID}) {
		return false
	}
	var offer updateOffer
	if !w.decode(w.receive(8*time.Second), "offer", &offer) || offer.RequestID != reqID ||
		!cacheHex(offer.CandidateID, 64) || !cacheHex(offer.Challenge, 64) || offer.TargetVersion != status.TargetVersion ||
		offer.Critical != status.SecurityCritical || offer.ExpiresInMS <= 0 || offer.ExpiresInMS > 60000 {
		return false
	}
	probe := updateProbe{updateInspect{w.header("confirm_probe"), reqID}, offer.CandidateID, offer.Challenge}
	if !w.send(probe) {
		return false
	}
	var confirmed updateConfirmed
	if !w.decode(w.receive(5*time.Second), "confirm_ready", &confirmed) || confirmed.RequestID != reqID || confirmed.CandidateID != offer.CandidateID || !validMaintenanceID(confirmed.ConfirmationID) {
		return false
	}
	probe.updateHeader = w.header("request_host_update")
	if !w.send(updateRequestHost{probe, status.TargetVersion, confirmed.ConfirmationID}) {
		return false
	}
	var accepted updateAccepted
	if !w.decode(w.receive(16*time.Minute), "accepted", &accepted) || accepted.RequestID != reqID || !validMaintenanceID(accepted.OperationID) || accepted.TargetVersion != status.TargetVersion {
		return false
	}
	var restart updateRestart
	if !w.decode(w.receive(remoteUpdateAckTimeout), "restart_pending", &restart) || restart.OperationID != accepted.OperationID || restart.TargetVersion != status.TargetVersion {
		return false
	}
	plan := &plannedRemoteUpdate{w.sid, w.epoch, accepted.OperationID, status, time.Now().Add(remoteUpdateTerminalTimeout)}
	// Publish before ACK so a fast signed termination cannot overtake it.
	v.pending.Store(plan)
	if !w.send(updateRestart{w.header("restart_ack"), restart.OperationID, restart.TargetVersion}) {
		v.pending.CompareAndSwap(plan, nil)
		return false
	}
	v.show(status, "updating", "宿主正在更新，断开后将自动重连，最长等待 10 分钟")
	return true
}

// A single budget covers every retry of one replacement SID, including HELLO,
// adapter sampling, SDP negotiation and verified media admission.
type remoteReconnect struct {
	plan     *plannedRemoteUpdate
	until    time.Time
	delay    time.Duration
	attempts int
	timer    *time.Timer
}

func (r *remoteReconnect) wait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if !time.Now().Before(r.until) || r.attempts >= 30 {
		return errUpdateReconnectTimeout
	}
	delays := [...]time.Duration{2, 3, 5, 8, 13, 20, 30}
	delay := max(r.delay, delays[min(r.attempts, len(delays)-1)]*time.Second)
	r.attempts++
	r.delay = 0
	if !sleepContext(ctx, delay) {
		return ctx.Err()
	}
	if !time.Now().Before(r.until) {
		return errUpdateReconnectTimeout
	}
	return nil
}

func (r *remoteReconnect) stop() {
	if r != nil && r.timer != nil {
		r.timer.Stop()
	}
}
