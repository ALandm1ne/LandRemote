package main

import (
	"fmt"
	"sync/atomic"
)

// One small record per attached controller transport. The window, channel and
// input payloads are not retained when the paired viewer keeps its last record.
type viewerInputStatus struct{ flags atomic.Uint32 }

const (
	sawFocus uint32 = 1 << iota
	sawTaggedFrame
	showedTaggedFrame
	sentReceipt
	sawButton
	sentButton
	sawKey
	sentKey
)

// Only viewerInput writes, under its existing mutex. A status query never
// needs that mutex (it can be held across a send). Nothing to do for unpaired viewers.
func (s *viewerInputStatus) note(bits uint32) {
	if s == nil {
		return
	}
	if old := s.flags.Load(); old&bits != bits {
		s.flags.Store(old | bits)
	}
}

func edgeStatus(flags, seen, sent uint32) string {
	switch {
	case flags&sent != 0:
		return "已发"
	case flags&seen != 0:
		return "已见未发"
	default:
		return "未见未发"
	}
}

// The sink callback has no epoch. A delayed AU must never count as a tag,
// presentation or receipt on the currently attached input transport.
func (p *pairedViewerInput) noteTagReceived() {
	if !p.tagReceived.Load() {
		p.tagReceived.Store(true)
	}
}

// diagnosticText describes local observations, not delivery or host acceptance.
func (p *pairedViewerInput) diagnosticText() string {
	p.mu.Lock()
	channel := "未绑定"
	var flags uint32
	if p.status != nil {
		flags = p.status.flags.Load()
		if p.active != nil {
			channel = "已绑定"
		} else {
			channel = "已断开（上次连接）"
		}
	}
	p.mu.Unlock()

	received, focus, frame, receipt := "否", "否", "未见", "未发"
	if p.tagReceived.Load() {
		received = "是"
	}
	if flags&sawFocus != 0 {
		focus = "是"
	}
	if flags&showedTaggedFrame != 0 {
		frame = "已呈现"
	} else if flags&sawTaggedFrame != 0 {
		frame = "已解码未呈现"
	}
	if flags&sentReceipt != 0 {
		receipt = "已发"
	}
	return fmt.Sprintf("窗口曾收到帧标记（跨连接）：%s / 通道：%s / 曾获焦：%s / 解码后的带标记帧：%s / 回执：%s / 鼠标按钮：%s / 按键：%s", received, channel, focus, frame, receipt, edgeStatus(flags, sawButton, sentButton), edgeStatus(flags, sawKey, sentKey))
}
