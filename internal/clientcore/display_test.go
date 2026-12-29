package clientcore

import (
	"errors"
	"testing"
	"time"

	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/viewerwire"
)

func activeDisplay(t *testing.T) *controlFixture {
	t.Helper()
	f := activeControl(t)
	f.control.display = &displayTransition{changed: make(chan struct{}, 1), config: f.receipt.ConfigID}
	return f
}

func TestMobileDisplayRequiresFreshInputProof(t *testing.T) {
	f := activeDisplay(t)
	c := f.control
	old := c.source
	late, err := c.lease.probe(f.at)
	checkControl(t, err)
	late.State = media.LeaseRunning
	checkControl(t, f.Pointer(viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID, Button: 1, Down: true}))
	checkControl(t, c.switchDisplay(true, 0, 0))
	f.at = f.at.Add(7 * time.Second)
	if c.active(f.at) || c.current.Fresh(f.at) || len(c.queue)+len(c.planned) != 0 || c.phase != "display_switching" {
		t.Fatal("old input not fenced")
	}
	if _, err := f.presentation.Current(f.at); err == nil {
		t.Fatal("retained pre-switch presentation")
	}
	checkControl(t, c.step(f.at, inputwire.MobileGuard{}, late, true))
	if err := c.present(f.receipt); !errors.Is(err, errDisplayFrame) {
		t.Fatal("accepted a late receipt during pause", err)
	}
	checkControl(t, c.switchDisplay(false, 6, 8))
	au := foregroundAU(3)
	au.Keyframe, au.Tag.Epoch, au.Tag.Serial = true, 9, 1
	au.ID.ConfigID++
	g := old
	g.SourceRevision, g.DisplayRevision = 6, 8
	g.CaptureW, g.CaptureH = 1260, 2800
	au.SourceGeometry = &g
	for _, stale := range []func(*media.AccessUnit, *media.SourceGeometry){
		func(a *media.AccessUnit, _ *media.SourceGeometry) { a.Keyframe = false },
		func(a *media.AccessUnit, _ *media.SourceGeometry) { a.Tag.Epoch = 8 },
		func(a *media.AccessUnit, _ *media.SourceGeometry) { a.Tagged = false },
		func(_ *media.AccessUnit, g *media.SourceGeometry) { g.SourceRevision-- },
		func(_ *media.AccessUnit, g *media.SourceGeometry) { g.DisplayRevision-- },
	} {
		a, geo := au, g
		a.SourceGeometry = &geo
		stale(&a, &geo)
		if _, err := c.planFrame(a, 4, false); !errors.Is(err, errDisplayFrame) {
			t.Fatal("accepted stale frame", err)
		}
	}
	if changed, err := c.planFrame(au, 4, false); !changed || err != nil {
		t.Fatal("same encoding must still reconfigure on a new capture", err)
	}
	cfg := VideoConfig{Epoch: 3, ConfigID: 5, VisibleW: 1920, VisibleH: 1080}
	events := make(chan ViewerEvent, 3)
	events <- ViewerEvent{Present3: &f.receipt}
	events <- ViewerEvent{Ack: &viewerwire.ConfigAck{Epoch: 3, ConfigID: 4, OK: true}}
	f.req.Sink = &testSink{events: events}
	checkControl(t, f.configure(cfg, media.ProductBudget(), events))
	if len(events) != 0 {
		t.Fatal("configured using a stale ack")
	}
	_, err = c.geometry(au, cfg)
	checkControl(t, err)
	if err := c.present(f.receipt); !errors.Is(err, errDisplayFrame) {
		t.Fatal("accepted stale presentation on new capture")
	}
	id := f.receipt.PresentationID
	id.SourceRevision, id.DisplayRevision, id.PresentID, id.AUSeq = 6, 8, 11, 3
	checkControl(t, c.present(viewerwire.Present3{PresentationID: id, PresentReceipt: foregroundRecord(&f.presentation, au, f.at)}))
	checkControl(t, c.step(f.at, inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, InputEpoch: 8, RequestSeq: 1}, late, true))
	if c.active(f.at) || c.lease.accepted != 0 || c.challenge.message.RequestSeq != 0 {
		t.Fatal("credited stale guard or lease")
	}
	q, err := c.lease.probe(f.at)
	checkControl(t, err)
	if q.ProbeSeq <= late.ProbeSeq {
		t.Fatal("replayed probe sequence")
	}
	q.State, q.SourceRevision, q.DisplayRevision = media.LeaseRunning, 6, 8
	checkControl(t, c.step(f.at, inputwire.MobileGuard{Op: inputwire.OpForegroundChallenge, InputEpoch: 9, RequestSeq: 2, FrameRef: c.frameRef()}, q, true))
	if c.active(f.at) {
		t.Fatal("lease without foreground")
	}
	checkControl(t, f.SubmitForeground(ForegroundResponse{ChallengeID: 2, PresentID: 11, AUSeq: 3, WindowGeneration: 4, VisibilityEpoch: 5, FocusGeneration: 6}))
	if !c.active(f.at) || f.Pointer(viewerwire.MappedPointer{PresentationID: f.receipt.PresentationID}) == nil {
		t.Fatal("wrong presentation active")
	}
	checkControl(t, f.Pointer(viewerwire.MappedPointer{PresentationID: id}))
	if err := c.step(f.at, inputwire.MobileGuard{}, media.SourceLease{MediaEpoch: wireEpoch, State: media.LeasePaused}, true); err == nil || !c.closed {
		t.Fatal("ignored unsolicited pause on current capture")
	}
}

func TestMobileDisplayRejectsUnannouncedChanges(t *testing.T) {
	for _, test := range []string{"no_capability", "no_switch", "regressed_source", "regressed_display", "unannounced_config", "revoked"} {
		t.Run(test, func(t *testing.T) {
			f := activeDisplay(t)
			c := f.control
			var err error
			switch test {
			case "no_capability":
				c.display = nil
				err = c.switchDisplay(true, 0, 0)
			case "no_switch":
				err = c.switchDisplay(false, 6, 8)
			case "unannounced_config":
				_, err = c.planFrame(foregroundAU(3), 4, true)
			case "revoked":
				checkControl(t, c.switchDisplay(true, 0, 0))
				err = c.step(f.at, inputwire.MobileGuard{}, media.SourceLease{MediaEpoch: wireEpoch, State: media.LeaseRevoked}, true)
			default:
				checkControl(t, c.switchDisplay(true, 0, 0))
				if test == "regressed_source" {
					err = c.switchDisplay(false, 5, 8)
				} else {
					err = c.switchDisplay(false, 6, 7)
				}
			}
			if !errors.Is(err, ErrRetired) {
				t.Fatal("not retired", err)
			}
		})
	}
}

func TestMobileDisplayEarlySwitchDoesNotPinOldBootstrap(t *testing.T) {
	f := testControl(t)
	c := f.control
	c.display = &displayTransition{changed: make(chan struct{}, 1)}
	c.focused = false
	checkControl(t, c.switchDisplay(true, 0, 0))
	checkControl(t, c.switchDisplay(false, 6, 8))
	boot := media.AccessUnit{ID: media.AUIdentity{Epoch: 3, ConfigID: 1, Seq: 3}, Keyframe: true}
	_, err := c.planFrame(boot, 0, true)
	checkControl(t, err)
	_, err = c.geometry(boot, VideoConfig{ConfigID: 1, VisibleW: 1920, VisibleH: 1080})
	checkControl(t, err)
	if c.source.Valid() || c.active(f.at) {
		t.Fatal("provisional frame authorized")
	}
	c.focused = true
	newFrame := foregroundAU(4)
	newFrame.Keyframe = true
	newFrame.SourceGeometry = &media.SourceGeometry{SourceRevision: 6, DisplayRevision: 8, EncodedW: 1260, EncodedH: 2800, VideoW: 1260, VideoH: 2800, CaptureW: 1260, CaptureH: 2800}
	if changed, err := c.planFrame(newFrame, 1, true); !changed || err != nil {
		t.Fatal("late bootstrap pinned old decoder", err)
	}
	_, err = c.geometry(newFrame, VideoConfig{ConfigID: 2, VisibleW: 1260, VisibleH: 2800})
	checkControl(t, err)
}
