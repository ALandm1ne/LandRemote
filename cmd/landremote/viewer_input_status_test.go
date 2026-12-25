package main

import (
	"errors"
	"strings"
	"testing"

	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

func checkViewerStatus(t *testing.T, p *pairedViewerInput, want ...string) {
	t.Helper()
	got := p.diagnosticText()
	if strings.ContainsAny(got, "\r\n") {
		t.Fatal("multi-line status", got)
	}
	for _, field := range want {
		if !strings.Contains(got, field) {
			t.Fatalf("status %q missing %q", got, field)
		}
	}
}

// Drive only the local callback boundaries; the fake sender discards all bytes.
func TestViewerInputStatusLifecycle(t *testing.T) {
	p := newPairedViewerInput()
	checkViewerStatus(t, p, "通道：未绑定", "曾获焦：否", "带标记帧：未见", "回执：未发")
	p.event(winmedia.ViewerEvent{Focused: true}) // observed before verified attach
	transport := uint64(2)
	v := &viewerInput{transportEpoch: transport, send: func([]byte) error { return nil }}
	p.Attach(v, nil)
	checkViewerStatus(t, p, "通道：已绑定", "曾获焦：是")
	tag := winmedia.FrameTag{Epoch: transport<<32 | 1, Serial: 1}
	p.presented(true, winmedia.FrameTag{}, false) // visible, read-only picture
	p.presented(true, winmedia.FrameTag{Epoch: (transport-1)<<32 | 1, Serial: 1}, true)
	p.visibility(true)
	p.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Absolute}})
	checkViewerStatus(t, p, "带标记帧：未见", "回执：未发", "鼠标按钮：未见未发", "按键：未见未发")
	key := winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 4, Down: true}}
	button := winmedia.ViewerEvent{Event: input.Event{Kind: input.Button, Code: 1, Down: true}}
	p.event(key)
	p.presented(false, tag, true)
	checkViewerStatus(t, p, "带标记帧：已解码未呈现", "回执：未发", "按键：已见未发")
	p.presented(true, tag, true)
	p.event(button)
	p.event(key)
	p.event(winmedia.ViewerEvent{Focused: false}) // Alt-Tab must not erase evidence
	if p.keyboardActive() {
		t.Fatal("focus loss kept input active")
	}
	checkViewerStatus(t, p, "曾获焦：是", "带标记帧：已呈现", "回执：已发", "鼠标按钮：已发", "按键：已发")
	p.Detach(v)
	checkViewerStatus(t, p, "通道：已断开（上次连接）", "回执：已发", "按键：已发")
	next := &viewerInput{transportEpoch: transport + 1, send: v.send}
	p.Attach(next, nil)
	p.Detach(v) // late cleanup cannot discard or pollute the replacement
	p.presented(true, tag, true)
	checkViewerStatus(t, p, "通道：已绑定", "曾获焦：否", "带标记帧：未见", "回执：未发", "鼠标按钮：未见未发", "按键：未见未发")
}

func TestViewerInputStatusSendFailure(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		failKind             byte
		edge                 input.Kind
		receipt, button, key string
	}{
		{"receipt", inputwire.MsgPresented, 0, "未发", "未见未发", "未见未发"},
		{"button", inputwire.MsgInput, input.Button, "已发", "已见未发", "未见未发"},
		{"key", inputwire.MsgInput, input.Key, "已发", "未见未发", "已见未发"},
		{"lock-sync after receipt", input.MsgLockKeys, 0, "已发", "未见未发", "未见未发"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPairedViewerInput()
			sendErr := errors.New("fixture send error")
			v := &viewerInput{transportEpoch: 1, send: func(b []byte) error {
				if b[0] == tc.failKind {
					return sendErr
				}
				return nil
			}}
			var failed error
			p.Attach(v, func(err error) { failed = err })
			p.event(winmedia.ViewerEvent{Focused: true})
			locks := input.LockKeys(0)
			p.event(winmedia.ViewerEvent{LockState: &locks})
			p.presented(true, winmedia.FrameTag{Epoch: 1<<32 | 1, Serial: 1}, true)
			if tc.edge != 0 {
				p.event(winmedia.ViewerEvent{Event: input.Event{Kind: tc.edge, Code: 1, Down: true}})
			}
			if failed != sendErr || p.keyboardActive() {
				t.Fatal("send failure did not detach")
			}
			checkViewerStatus(t, p, "通道：已断开（上次连接）", "带标记帧：已呈现", "回执："+tc.receipt, "鼠标按钮："+tc.button, "按键："+tc.key)
		})
	}
}

// Reporting a visible matching tag is not permission to send its receipt.
func TestViewerInputStatusUnfocusedPresentation(t *testing.T) {
	p := newPairedViewerInput()
	p.Attach(&viewerInput{transportEpoch: 1, send: func([]byte) error {
		t.Fatal("observation triggered a send without focus")
		return nil
	}}, nil)
	tag := winmedia.FrameTag{Epoch: 1<<32 | 1, Serial: 1}
	edge := winmedia.ViewerEvent{Event: input.Event{Kind: input.Button, Code: 1, Down: true}}
	if n := testing.AllocsPerRun(100, func() { p.presented(true, tag, true); p.event(edge) }); n != 0 {
		t.Fatalf("diagnostic observations allocated: %v", n)
	}
	checkViewerStatus(t, p, "曾获焦：否", "带标记帧：已呈现", "回执：未发", "鼠标按钮：已见未发")
	if p.keyboardActive() {
		t.Fatal("observation activated input")
	}
}

func TestViewerInputStatusCompressedTagAcrossReconnect(t *testing.T) {
	p := newPairedViewerInput()
	bind := func(transport uint64) *viewerInput {
		v := &viewerInput{transportEpoch: transport, send: func([]byte) error { t.Fatal("receiving a tag triggered a send"); return nil }}
		p.Attach(v, nil)
		return v
	}
	old := bind(1)
	checkViewerStatus(t, p, "窗口曾收到帧标记（跨连接）：否")
	p.Detach(old)
	p.noteTagReceived() // late AU: cannot be attributed to either transport
	checkViewerStatus(t, p, "窗口曾收到帧标记（跨连接）：是", "通道：已断开", "带标记帧：未见", "回执：未发")
	bind(2)
	p.noteTagReceived()
	checkViewerStatus(t, p, "窗口曾收到帧标记（跨连接）：是", "通道：已绑定", "带标记帧：未见", "回执：未发")
	checkViewerStatus(t, newPairedViewerInput(), "窗口曾收到帧标记（跨连接）：否")
}
