package main

import (
	"errors"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

// A quiet, visible picture can renew an existing grant, but cannot create one.
// Model the window-thread observations; do not open a viewer or install a hook.
func TestViewerKeyboardPresentationLease(t *testing.T) {
	device := new(inputtest.Memory)
	h := input.NewHost(device, nil)
	defer h.Disconnect()
	h.CaptureChanged(input.Rect{Width: 1, Height: 1})
	h.Grant()
	var receipts int
	v := &viewerInput{send: func(b []byte) error {
		if b[0] == inputwire.MsgPresented {
			receipts++
		}
		err := dispatchDesktopInput(h, true, webrtc.DataChannelMessage{Data: b})
		if b[0] == inputwire.MsgNotPresented && errors.Is(err, input.ErrPaused) {
			return nil
		} // host already revoked locally
		return err
	}}
	p := newPairedViewerInput()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p.Attach(v, func(err error) { t.Fatalf("verified input: %v", err) })
	check(p.event(winmedia.ViewerEvent{Focused: true}))
	check(p.visibility(true))
	if p.keyboardActive() {
		t.Fatal("visibility granted control before the first tagged presentation")
	}
	frame := func() winmedia.FrameTag {
		f, ok := h.IssueFrame()
		if !ok {
			t.Fatal("no current frame")
		}
		return winmedia.FrameTag(f)
	}
	first := frame()
	check(p.presented(true, first, true))
	press := func() {
		for _, key := range []uint16{0xe3, 0xe1} { // left Windows and Shift
			check(p.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: key, Down: true}}))
		}
	}
	press()
	// No new frame or receipt, including after repainting for fullscreen.
	v.lastVisible = time.Now().Add(-2 * input.InputTimeout)
	check(p.visibility(true))
	check(p.heartbeatFor(v))
	if !p.keyboardActive() || device.State().Neutral() || receipts != 1 {
		t.Fatal("lost a visible static presentation or replayed a receipt")
	}
	check(p.visibility(false)) // non-activating opaque overlay; focus did not change
	if p.keyboardActive() || !device.State().Neutral() {
		t.Fatal("occlusion kept held keys")
	}
	check(p.visibility(true))
	check(p.presented(true, first, true))
	if p.keyboardActive() {
		t.Fatal("cached pixels or old epoch rearmed after occlusion")
	}
	check(p.presented(true, frame(), true))
	press()
	check(p.event(winmedia.ViewerEvent{Focused: false}))
	if p.keyboardActive() || !device.State().Neutral() {
		t.Fatal("focus loss kept held keys")
	}
	check(p.event(winmedia.ViewerEvent{Focused: true}))
	check(p.presented(true, frame(), true))
	press()
	v.lastVisible = time.Now().Add(-2 * input.InputTimeout) // hung window: no visibility observations either
	check(p.heartbeatFor(v))
	if p.keyboardActive() || !device.State().Neutral() {
		t.Fatal("stalled viewer kept input alive")
	}
	check(p.presented(true, frame(), true))
	press()
	h.Revoke()
	check(p.presented(true, winmedia.FrameTag{}, false)) // untagged read-only stream
	check(p.visibility(true))
	if p.keyboardActive() || !device.State().Neutral() {
		t.Fatal("revocation left control active")
	}
	p.Detach(v)
	p.Attach(&viewerInput{send: func([]byte) error { return nil }}, nil)
	check(p.visibility(true))
	if p.keyboardActive() {
		t.Fatal("cached presentation leaked into replacement session")
	}
}
