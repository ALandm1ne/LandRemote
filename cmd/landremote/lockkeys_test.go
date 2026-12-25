package main

import (
	"errors"
	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
	"testing"
)

// Exercise both ends of the ordered control route using memory only. A lock
// snapshot received during focus acquisition must wait for a presented receipt.
func TestViewerLockSnapshotAcrossFocus(t *testing.T) {
	d := new(inputtest.Memory)
	h := input.NewHost(d, nil)
	defer h.Disconnect()
	h.CaptureChanged(input.Rect{Width: 1, Height: 1})
	h.Grant()
	var kinds []byte
	v := viewerInput{send: func(b []byte) error {
		kinds = append(kinds, b[0])
		return dispatchDesktopInput(h, true, webrtc.DataChannelMessage{Data: b})
	}}
	focus := func(on bool) {
		t.Helper()
		if err := v.event(winmedia.ViewerEvent{Focused: on}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(k input.LockKeys) {
		t.Helper()
		if err := v.event(winmedia.ViewerEvent{LockState: &k}); err != nil {
			t.Fatal(err)
		}
	}
	present := func() {
		t.Helper()
		f, ok := h.IssueFrame()
		if !ok {
			t.Fatal("frame")
		}
		if err := v.presented(true, winmedia.FrameTag(f), true); err != nil {
			t.Fatal(err)
		}
	}
	focus(true)
	snapshot(3)
	if len(kinds) != 1 {
		t.Fatal("ungated lock")
	}
	present()
	if len(kinds) != 3 || kinds[1] != inputwire.MsgPresented || kinds[2] != input.MsgLockKeys || d.State().Locks != 3 {
		t.Fatal("lock order", kinds)
	}
	snapshot(4)
	focus(false)
	if v.active() {
		t.Fatal("focus loss")
	}
	focus(true)
	snapshot(1)
	present()
	if d.State().Locks != 1 {
		t.Fatal("focus regain")
	}
	m := webrtc.DataChannelMessage{Data: input.EncodeLockKeys(v.epoch, 7)}
	if !errors.Is(dispatchDesktopInput(h, false, m), inputwire.ErrRoute) {
		t.Fatal("unverified")
	}
	m.IsString = true
	if !errors.Is(dispatchDesktopInput(h, true, m), inputwire.ErrWire) {
		t.Fatal("text")
	}
	h.Disconnect()
	if d.State().Locks != 0 {
		t.Fatal("restore")
	}
}
