package main

import (
	"context"
	"errors"
	"time"

	"landremote/internal/assist"
	"landremote/internal/rendezvous"
)

// Only fixed, localized errors cross JSONL. Transport errors can contain
// infrastructure addresses or values from an untrusted SDP.
func assistConnectionError(err error) string {
	switch {
	case errors.Is(err, rendezvous.ErrAssistRateLimited):
		return "请求过于频繁，请稍后重试"
	case errors.Is(err, rendezvous.ErrAssistUnavailable):
		return "协助设备不可用，请检查设备 ID 和协助开关"
	case errors.Is(err, rendezvous.ErrAssistUnsupported):
		return "此信令服务器未启用临时远程协助"
	case errors.Is(err, assist.ErrAuthFailed):
		return "协助验证失败，请确认设备 ID 和最新验证码"
	case errors.Is(err, errUpdateMaintenanceActive):
		return errUpdateMaintenanceActive.Error()
	default:
		return "远程协助连接失败，请检查信令服务器和直连网络"
	}
}

func (a *assistRuntime) setOutboundError(msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.outbound == nil {
		a.state.OutboundPhase = "failed"
		a.state.OutboundError = msg
	}
}

func (a *assistRuntime) connect(target, code string, readOnly bool) (*qtViewerSession, error) {
	a.mu.Lock()
	self, busy := a.state.DeviceID == target, a.outbound != nil
	a.mu.Unlock()
	if self {
		msg := "不能连接本机设备 ID"
		a.setOutboundError(msg)
		return nil, errors.New(msg)
	}
	if busy {
		return nil, errAssistViewerBusy
	}
	release, err := acquireSessionLease(a.dir)
	if err != nil {
		msg := "暂时无法建立协助会话，请稍后重试"
		a.setOutboundError(msg)
		return nil, errors.New(msg)
	}
	ctx, task := newAssistTask(a.model.ctx)
	v, err := newAssistViewer(ctx, a.model, target, readOnly, task.cancel)
	if err != nil {
		task.cancel()
		release()
		if errors.Is(err, errAssistViewerBusy) {
			a.setOutboundError(err.Error())
			return nil, err
		}
		msg := "无法打开远程协助查看器"
		a.setOutboundError(msg)
		return nil, errors.New(msg)
	}
	if err := a.editPrefs(func(p *assistPrefs) { p.recent(target, true) }); err != nil {
		v.close()
		release()
		return nil, err
	}
	s := v.snapshot()
	a.mu.Lock()
	a.outbound = task
	a.state.OutboundPhase, a.state.OutboundTargetID, a.state.OutboundError = "connecting", target, ""
	a.mu.Unlock()
	signal := a.signal
	signal.cfg.Route = assist.RouteKey(signal.origin, target)
	go func() {
		err := a.runHelper(ctx, signal, v, target, code, readOnly)
		failed := err != nil && ctx.Err() == nil
		v.close()
		release()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.outbound = nil
		if failed {
			a.state.OutboundPhase, a.state.OutboundError = "failed", assistConnectionError(err)
		} else {
			a.state.OutboundPhase, a.state.OutboundTargetID = "idle", ""
		}
		close(task.done)
	}()
	return &s, nil
}

func (a *assistRuntime) runHelper(ctx context.Context, signal assistSignal, v *assistViewer, target, code string, readOnly bool) error {
	socket, closeSocket := context.WithCancel(context.WithoutCancel(ctx))
	defer closeSocket()
	abort := context.AfterFunc(ctx, closeSocket)
	defer abort()
	client, err := rendezvous.DialAssistHelper(socket, signal.cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	auth, cancel := context.WithTimeout(ctx, 8*time.Second)
	channel, err := assist.HandshakeHelper(auth, client.Conn(), assist.HandshakeConfig{
		Origin: signal.origin, AssistID:target, Code:code, Attempt:client.Attempt(),
	})
	cancel()
	if err != nil {
		return assist.ErrAuthFailed
	}
	defer channel.Close()
	consume, stop := context.WithTimeout(ctx, 2*time.Second)
	err = client.WaitConsumed(consume)
	stop()
	if err != nil {
		return err
	}
	abort()
	return a.runAssistSession(ctx, signal, channel, nil, v, readOnly)
}
