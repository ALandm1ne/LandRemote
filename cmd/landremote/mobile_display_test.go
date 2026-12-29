package main

import (
	"testing"
	"time"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
)

func TestMobileDisplayRebuildsInputOnlyForAnnouncedCapture(t *testing.T) {
	x := newMobileHarnessWithDisplay(t, nil, true)
	h := x.h
	ds := hostDisplaySession{host: h}
	x.guard(t, replyTo(x.reply))
	for i, size := range [][2]int32{{1260, 2800}, {1260, 2728}, {1260, 2728}, {1920, 1080}} {
		x.send(t, x.edge(true))
		held := x.device.State()
		if held.Neutral() {
			t.Fatal("button not held before switch")
		}
		old, frame, challenge, g := h.mobile, x.frame, x.reply, h.geometry
		release, err := ds.beforeTopologyChange(false)
		if err != nil {
			t.Fatal(err)
		}
		if !h.mobileDisplay.paused || !old.execution.Closed() || !x.device.State().Neutral() || h.controlAvailable() {
			t.Fatal("old execution not neutralized")
		}
		// Records sent before display_switching may arrive during or
		// after capture replacement on their own ordered SCTP stream.
		state := x.device.State()
		x.send(t, x.edge(true))
		x.send(t, inputwire.EncodePresented(frame))
		x.now = x.now.Add(3 * time.Second)
		if _, ok := h.issue(); ok {
			t.Fatal("issued during switch")
		}
		release(i == 2)
		if err := h.selectedGeometry(hostaccess.UserDesktop, input.Rect{Width: 720, Height: 1280}, input.CursorSeparate,
			input.Rect{Width: size[0], Height: size[1]}, 720, 1280); err != nil {
			t.Fatal(err)
		}
		if h.mobile == old || h.mobile.execution.Closed() || h.mobileDisplay.paused || h.mobile.live(frame.Epoch) {
			t.Fatal("old proof or execution reused")
		}
		tag, ok := h.issue()
		if !ok || tag.Epoch <= frame.Epoch || tag.Proof == frame.Proof {
			t.Fatal("failed to rotate proof", tag.Epoch)
		}
		geometry, ok := h.frameGeometry(tag)
		if !ok || geometry.SourceRevision != g.SourceRevision+1 || geometry.DisplayRevision != g.DisplayRevision+1 ||
			geometry.EncodedW != 720 || geometry.CaptureH != uint32(size[1]) || h.mobile.source.reply(x.now, 1).State != media.LeaseRunning {
			t.Fatal("geometry", geometry)
		}
		x.send(t, inputwire.EncodePresented(frame))
		x.send(t, x.edge(true))
		x.guard(t, replyTo(challenge))
		if x.device.State() != state || h.mobile.live(tag.Epoch) || h.active.ActivePresentation(tag.Epoch) {
			t.Fatal("stale input, challenge, or presentation crossed display switch")
		}
		x.frame = input.Frame(tag)
		x.send(t, inputwire.EncodePresented(x.frame))
		if x.reply.InputEpoch != tag.Epoch || x.reply.RequestSeq <= challenge.RequestSeq || h.mobile.live(tag.Epoch) {
			t.Fatal("foreground must be proved again")
		}
		reply := replyTo(x.reply)
		reply.PresentID = uint64(i + 2)
		x.guard(t, reply)
		if !h.mobile.live(tag.Epoch) {
			t.Fatal("fresh presentation and challenge did not resume input")
		}
	}
	last := h.mobile
	h.endEpoch(x.ih)
	if !last.execution.Closed() || h.active != nil || h.mobile != nil || h.controlAvailable() {
		t.Fatal("disconnect did not fence replacement")
	}
}

func TestMobileDisplayNeverRearmsAfterAuthorityLoss(t *testing.T) {
	for _, reason := range []string{"local_revoke", "desktop_changed", "unannounced", "lease_expired", "blur"} {
		t.Run(reason, func(t *testing.T) {
			x := newMobileHarnessWithDisplay(t, nil, true)
			h := x.h
			if reason == "lease_expired" {
				x.now = x.now.Add(sourceStale)
			}
			if reason != "unannounced" {
				ds := hostDisplaySession{host: h}
				resume, err := ds.beforeTopologyChange(false)
				if err != nil {
					t.Fatal(err)
				}
				switch reason {
				case "local_revoke":
					h.deny()
				case "desktop_changed":
					x.desktop = hostLoginScreen
					h.refreshAccess()
					x.desktop = hostOrdinaryDesktop
				case "blur":
					if err := x.dispatch(inputwire.EncodeView(input.ViewState{})); err == nil {
						t.Fatal("accepted blur during switch")
					}
				}
				resume(false)
			}
			_ = h.selected(input.Rect{Width: 1280, Height: 720}, input.CursorSeparate)
			if _, ok := h.issue(); ok || h.controlAvailable() || !x.m.execution.Closed() {
				t.Fatal("lost authority regained without a new session")
			}
		})
	}
}
