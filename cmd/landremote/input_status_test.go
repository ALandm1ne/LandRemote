package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
)

func TestHostStatusSeparatesSentFromApplied(t *testing.T) {
	dev := new(inputtest.Memory)
	h := input.NewHost(dev, nil)
	defer h.Disconnect()
	p := &pairedHostInput{}
	if !strings.Contains(p.diagnosticText(), "等待核验通道") {
		t.Fatal("unbound channel appeared active")
	}
	p.active = h
	h.Grant()
	h.CaptureChanged(input.Rect{Width: 32, Height: 16})
	route := func(b []byte) error { return dispatchDesktopInput(h, true, webrtc.DataChannelMessage{Data: b}) }
	if err := route(inputwire.EncodeView(input.ViewState{Focused: true})); err != nil {
		t.Fatal(err)
	}
	f, ok := h.IssueFrame()
	if !ok {
		t.Fatal("missing receipt")
	}
	key := inputwire.EncodeInput(inputwire.StampedEvent{Epoch: f.Epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if err := route(key); !errors.Is(err, input.ErrPaused) {
		t.Fatal(err)
	}
	if s := p.diagnosticText(); !strings.Contains(s, "有效回执 无") || !strings.Contains(s, "键盘按下 无") || !strings.Contains(s, "上次拒绝：尚不可输入") {
		t.Fatal(s)
	}
	if err := route(inputwire.EncodePresented(f)); err != nil {
		t.Fatal(err)
	}
	if err := route(key); err != nil {
		t.Fatal(err)
	}
	if err := route(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: f.Epoch, Event: input.Event{Kind: input.Button, Code: 1, Down: true}})); err != nil {
		t.Fatal(err)
	}
	if err := route(inputwire.EncodeView(input.ViewState{})); err != nil {
		t.Fatal(err)
	}
	if s := p.diagnosticText(); !strings.Contains(s, "有效回执 有") || !strings.Contains(s, "鼠标按下 有 / 键盘按下 有") {
		t.Fatal(s)
	}
	if !dev.State().Neutral() {
		t.Fatal("observing state retained held input after blur")
	}
	p.revoked = true
	if s := p.diagnosticText(); !strings.Contains(s, "已撤销") || strings.Contains(s, "已提交") {
		t.Fatal(s)
	}
}

type refusingLockDevice struct{ inputtest.Memory }

func (*refusingLockDevice) SyncLockKeys(input.LockKeys) error {
	return errors.New("private backend detail")
}
func (*refusingLockDevice) RestoreLockKeys() error { return nil }

func TestDetachedHostRetainsOnlySanitizedDeviceFailure(t *testing.T) {
	d := new(refusingLockDevice)
	h := input.NewHost(d, nil)
	p := &pairedHostInput{active: h, policy: tempPolicy(t)}
	h.Grant()
	h.CaptureChanged(input.Rect{Width: 8, Height: 8})
	_ = h.SetView(input.ViewState{Focused: true})
	f, ok := h.IssueFrame()
	if !ok || h.Presented(f) != nil {
		t.Fatal("fixture was not armed")
	}
	if err := h.SyncLockKeys(f.Epoch, input.CapsLock); err != input.ErrDevice {
		t.Fatal(err)
	}
	p.endEpoch(h)
	if s := p.diagnosticText(); !strings.Contains(s, "通道已断，上次") || !strings.Contains(s, "系统输入设备曾拒绝") || strings.Contains(s, "private") {
		t.Fatal(s)
	}
	next := input.NewHost(d, nil)
	defer next.Disconnect()
	p.activateEpoch(next)
	p.endEpoch(h) // stale close must not erase the new channel or its history
	if s := p.diagnosticText(); !strings.Contains(s, "本次通道") || !strings.Contains(s, "曾获焦 无") || !strings.Contains(s, "上次连接的系统输入设备曾拒绝") {
		t.Fatal(s)
	}
}
