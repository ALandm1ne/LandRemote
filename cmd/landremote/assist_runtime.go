package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"landremote/internal/assist"
)

var (
	errAssistInactive = errors.New("当前没有入站协助会话")
	errAssistClosing = errors.New("正在关闭远程协助，请稍后重试")
)

type assistTask struct {
	cancel context.CancelFunc
	done chan struct{}
}

func newAssistTask(parent context.Context) (context.Context, *assistTask) {
	ctx, cancel := context.WithCancel(parent)
	return ctx, &assistTask{cancel: cancel, done: make(chan struct{})}
}

// The bridge owns signal selection and preference edits. Each worker gets
// its own immutable signal configuration and never calls back into the bridge.
type assistRuntime struct {
	model *trayModel
	dir string
	signal assistSignal
	media assistMediaHooks
	endpoints func(context.Context) ([]endpoint, error) // optional loopback fixture

	mu sync.Mutex
	state desktopAssistState
	host, outbound *assistTask
	inbound *assistInbound
	cancelSlot context.CancelFunc
	generated time.Time
	timer *time.Timer
}

func newAssistRuntime(m *trayModel, dir string, p assistPrefs) *assistRuntime {
	s := idleAssistState("")
	s.DeviceID, s.FormattedDeviceID = p.DeviceID, assist.FormatID(p.DeviceID)
	s.RefreshPolicy, s.RecentIDs = p.RefreshPolicy, p.RecentIDs
	return &assistRuntime{model:m, dir:dir, state:s}
}

func (a *assistRuntime) snapshot(reason string) desktopAssistState {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state
	s.Available, s.Reason = reason == "", reason
	s.RecentIDs = append([]string{}, s.RecentIDs...)
	if !s.Available || !s.AllowIncoming {
		s.Code, s.AllowIncoming, s.HostPhase = "", false, "disabled"
	}
	if in := a.inbound; in != nil && s.HostPhase == "active" {
		s.InboundActive, s.InboundCanDisconnect = true, true
		if in.gate.Allowed() {
			s.InboundCanRevoke, s.InboundControlPolicy = true, "allowed"
		}
	}
	return s
}

func (a *assistRuntime) editPrefs(edit func(*assistPrefs)) error {
	p, err := updateAssistPrefs(a.dir, edit)
	if err != nil {
		return errors.New("无法保存本机协助设置")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.RecentIDs = p.RecentIDs
	if a.state.RefreshPolicy != p.RefreshPolicy {
		a.state.RefreshPolicy = p.RefreshPolicy
		a.scheduleLocked()
	}
	return nil
}

func (a *assistRuntime) enable() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.AllowIncoming {
		return nil
	}
	if a.host != nil {
		return errAssistClosing
	}
	a.state.AllowIncoming = true
	if err := a.rotateLocked(); err != nil {
		return err
	}
	ctx, task := newAssistTask(a.model.ctx)
	a.host = task
	go a.publish(ctx, task, a.signal, a.state.DeviceID)
	return nil
}

func (a *assistRuntime) refresh() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.state.AllowIncoming {
		return errors.New("请先开启「允许他人远程协助」")
	}
	return a.rotateLocked()
}

func (a *assistRuntime) rotateLocked() error {
	code, err := assist.GenerateCode()
	if err != nil {
		a.disableLocked()
		return errors.New("无法生成协助验证码")
	}
	a.state.Code, a.generated = code, time.Now()
	// A consumed slot no longer accepts attempts. Leave its media and
	// channel alone, even if the next code changes during the session.
	if a.inbound == nil {
		a.state.HostPhase, a.state.HostError = "publishing", ""
		if a.cancelSlot != nil {
			a.cancelSlot()
		}
	}
	a.scheduleLocked()
	return nil
}

func (a *assistRuntime) scheduleLocked() {
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	interval := assist.RefreshInterval(a.state.RefreshPolicy)
	if !a.state.AllowIncoming || interval == 0 {
		return
	}
	deadline := a.generated.Add(interval)
	a.timer = time.AfterFunc(time.Until(deadline), func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.inbound == nil && a.dueLocked() {
			_ = a.rotateLocked()
		}
	})
}

func (a *assistRuntime) dueLocked() bool {
	interval := assist.RefreshInterval(a.state.RefreshPolicy)
	return a.state.AllowIncoming && interval > 0 && time.Since(a.generated) >= interval
}

func (a *assistRuntime) disableLocked() {
	a.state.Code, a.state.AllowIncoming = "", false
	a.state.HostPhase, a.state.HostError = "disabled", ""
	a.scheduleLocked()
	if a.inbound != nil {
		a.inbound.gate.Revoke()
	}
	if a.host != nil {
		a.host.cancel()
	}
}

// Cancel both directions before waiting. One shared budget includes a
// graceful Bye, Qt pipe close and the lifetime of the native media workers.
func (a *assistRuntime) stop(both bool) error {
	a.mu.Lock()
	a.disableLocked()
	host := a.host
	var viewer *assistTask
	if both && a.outbound != nil {
		viewer = a.outbound
		viewer.cancel()
	}
	a.mu.Unlock()
	return waitAssist(host, viewer)
}

func waitAssist(tasks ...*assistTask) error {
	deadline := time.NewTimer(1400*time.Millisecond)
	defer deadline.Stop()
	for _, task := range tasks {
		if task != nil {
			select {
			case <-task.done:
			case <-deadline.C:
				return errAssistClosing
			}
		}
	}
	return nil
}

func (a *assistRuntime) hasViewer() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.outbound != nil
}

func (a *assistRuntime) disconnectOutbound() error {
	a.mu.Lock()
	task := a.outbound
	if task != nil {
		task.cancel()
	} else {
		a.state.OutboundPhase, a.state.OutboundError, a.state.OutboundTargetID = "idle", "", ""
	}
	a.mu.Unlock()
	return waitAssist(task)
}

func (a *assistRuntime) disconnectInbound() error {
	a.mu.Lock()
	in := a.inbound
	if in == nil {
		a.mu.Unlock()
		return errAssistInactive
	}
	in.gate.Revoke()
	in.cancel()
	a.mu.Unlock()
	return waitAssist(in.assistTask)
}

func (a *assistRuntime) revoke() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	in := a.inbound
	if in == nil {
		return errAssistInactive
	}
	in.gate.Revoke()
	select {
	case in.revoked <- struct{}{}:
	default:
	}
	return nil
}
