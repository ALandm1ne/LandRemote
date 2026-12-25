package main

import (
	"fmt"

	"landremote/internal/input"
)

// Only the local resident UI reads this text; it is not part of peer presence,
// the signaling protocol, a log file or the public status pipe.
func addDiagnosticLine(message, line string) string {
	if message == "" {
		return line
	}
	return message + "\n" + line
}

func (p *pairedHostInput) rememberLocked(h *input.Host) {
	o := h.Observation()
	p.previous = &o
}

func (p *pairedHostInput) diagnosticText() string {
	p.mu.Lock()
	h, prev, revoked := p.active, p.previous, p.revoked
	p.mu.Unlock()
	if revoked {
		return "被控端输入：本次授权已撤销"
	}
	if h == nil {
		if prev != nil {
			return hostObservationText("通道已断，上次", *prev)
		}
		return "被控端输入：等待核验通道"
	}
	s := hostObservationText("本次通道", h.Observation())
	if prev != nil && prev.DeviceFailed {
		s += " · 上次连接的系统输入设备曾拒绝"
	}
	return s
}

func hostObservationText(channel string, o input.Observation) string {
	yn := func(v bool) string {
		if v {
			return "有"
		}
		return "无"
	}
	s := fmt.Sprintf("被控端输入（%s）：曾获焦 %s · 已签发标记 %s · 有效回执 %s · 已提交鼠标按下 %s / 键盘按下 %s", channel, yn(o.FocusSeen), yn(o.FrameIssued), yn(o.FrameConfirmed), yn(o.ButtonApplied), yn(o.KeyApplied))
	var why string
	switch o.LastRejection {
	case input.PausedInput:
		why = "尚不可输入"
	case input.StaleInput:
		why = "画面代次已变"
	case input.OutsidePicture:
		why = "画面范围外"
	case input.InvalidInput:
		why = "无效事件"
	case input.DeviceUnavailable:
		why = "系统暂时拒绝输入提交"
	}
	if o.DeviceFailed && o.LastRejection != input.DeviceUnavailable {
		s += " · 系统输入设备曾拒绝"
	}
	if why != "" {
		s += " · 上次拒绝：" + why
	}
	return s
}
