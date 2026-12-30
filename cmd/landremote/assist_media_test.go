package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

func assistTestMedia(dev input.Device) assistMediaHooks {
	return assistMediaHooks{device: dev, source: assistTestSource}
}

func assistTestSource(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
	if ctl.AllowLoginDesktop != nil || ctl.SelectedDesktop != nil || ctl.Mode == winmedia.ViewerControlLive {
		return errors.New("assist fixture received privileged desktop controls")
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var stamp uint32
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			data := pairedTestIDR(0x55)
			if ctl.Issue != nil {
				if ctl.NeedsSelection() {
					if err := ctl.Selected(input.Rect{Width: 640, Height: 480}, input.CursorInVideo); err != nil {
						return err
					}
				}
				if tag, ok := ctl.Issue(); ok {
					var err error
					data, err = winmedia.AttachFrameTag(data, tag)
					if err != nil {
						return err
					}
				}
			}
			stamp += 1800
			if err := emit(winmedia.Sample{Data: data, Stamp: stamp}); err != nil {
				return err
			}
		}
	}
}

func TestAssistInputGate(t *testing.T) {
	var gate assistInputGate
	dev := new(inputtest.Memory)
	ordinary := true
	desktop := func() bool { return ordinary }
	if gate.bind(dev, desktop) != nil || gate.Allowed() {
		t.Fatal("ungranted session bound an input device")
	}
	gate.Allow()
	gate.bind(dev, desktop)
	defer gate.Revoke()
	send := func(b []byte) error { return gate.dispatch(webrtc.DataChannelMessage{Data: b}) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Focus may precede the first capture, but cannot authorize input.
	must(send(inputwire.EncodeView(input.ViewState{Mode: input.Desktop, Focused: true})))
	rect := input.Rect{Width: 640, Height: 480}
	must(gate.selectCapture(rect, input.CursorInVideo))
	tag, ok := gate.issue()
	if !ok || tag.Epoch>>32 != 1 {
		t.Fatal("missing assistance presentation proof")
	}
	key := func(epoch uint64) []byte {
		return inputwire.EncodeInput(inputwire.StampedEvent{
			Epoch: epoch, Event: input.Event{Kind: input.Key, Code: 4, Down: true},
		})
	}
	if send(key(tag.Epoch)) == nil {
		t.Fatal("input before presentation")
	}
	must(send(inputwire.EncodePresented(input.Frame(tag))))
	for _, msg := range [][]byte{
		inputwire.EncodeSAS(tag.Epoch), {inputwire.MsgTextCommit}, {inputwire.MsgMobileGuard},
		inputwire.EncodeView(input.ViewState{Mode: input.Game, Focused: true}),
		inputwire.EncodeInput(inputwire.StampedEvent{Epoch: tag.Epoch, Event: input.Event{Kind: input.Relative}}),
	} {
		if send(msg) == nil {
			t.Fatalf("accepted out-of-scope input type %d", msg[0])
		}
	}
	if dev.State().Applied != 0 {
		t.Fatal("out-of-scope input reached device")
	}
	must(send(key(tag.Epoch)))
	if !dev.State().Keys[4] {
		t.Fatal("ordinary desktop did not receive key")
	}
	ordinary = false
	if send(inputwire.EncodeHeartbeat(tag.Epoch)) == nil || !dev.State().Neutral() || !gate.needsSelection() {
		t.Fatal("non-ordinary desktop retained control")
	}
	ordinary = true
	must(gate.selectCapture(rect, input.CursorInVideo))
	if send(inputwire.EncodePresented(input.Frame(tag))) == nil {
		t.Fatal("old capture proof survived desktop switch")
	}
	tag, ok = gate.issue()
	if !ok {
		t.Fatal("missing restored capture proof")
	}
	must(send(inputwire.EncodePresented(input.Frame(tag))))
	must(send(input.EncodeLockKeys(tag.Epoch, input.CapsLock)))
	must(send(key(tag.Epoch)))
	gate.Revoke()
	if s := dev.State(); !s.Neutral() || s.Locks != 0 || s.Releases != 2 {
		t.Fatalf("revocation did not release the device: %+v", s)
	}
	gate.Allow()
	must(gate.selectCapture(rect, input.CursorInVideo))
	if _, ok := gate.issue(); ok || gate.Allowed() || send(key(tag.Epoch)) == nil || dev.State().Applied != 2 {
		t.Fatal("input resumed after final revocation")
	}
}
