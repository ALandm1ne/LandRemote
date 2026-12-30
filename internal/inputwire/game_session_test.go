package inputwire

import (
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

// This exchange occurs entirely at a single instant on the test clock.
type gameInstant struct{ time.Time }

func (c gameInstant) Now() time.Time                              { return c.Time }
func (c gameInstant) AfterFunc(time.Duration, func()) input.Timer { return c }
func (gameInstant) Stop() bool                                    { return true }

type wireGameDevice struct{ inputtest.Memory }

func (*wireGameDevice) GameInputHealthy() bool { return true }
func (d *wireGameDevice) ApplyGameBatch(move, edge input.Event, claim func() bool) error {
	if !claim() {
		return input.ErrPaused
	}
	for _, e := range []input.Event{move, edge} {
		if e != (input.Event{}) {
			if err := d.Apply(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func gameLink(t *testing.T, now time.Time, dir GameDirection) func(GameRecord) GameRecord {
	const epoch = 17
	route := GameRoute{Label: Label, Direction: dir}
	w, r := NewGameWriter(epoch, route), NewGameReceiver(epoch, route)
	return func(m GameRecord) GameRecord {
		t.Helper()
		var got GameRecord
		receive := func(label string, b []byte) {
			t.Helper()
			var ok bool
			var err error
			got, ok, err = r.ReceiveGame(now, epoch, label, false, b, 500, 0)
			if err != nil || !ok {
				t.Fatalf("receive %04x: accepted=%v, err=%v", m.Op, ok, err)
			}
			if m.Op == GameMotionFence {
				if _, ok, err := r.ReceiveGame(now, epoch, label, false, b, 500, 0); ok || err != nil {
					t.Fatal("duplicate fence reached the session")
				}
			}
		}
		if m.Op == GameMotion {
			var buf [MaxGameReport]byte
			b, err := EncodeGame(buf[:], GameRoute{Label: GameLabel, Direction: dir}, m)
			if err != nil {
				t.Fatal(err)
			}
			receive(GameLabel, b)
		} else if _, err := w.Send(epoch, m, func(b []byte) error { receive(Label, b); return nil }); err != nil {
			t.Fatal(err)
		}
		return got
	}
}

func TestGamingSessionThroughWire(t *testing.T) {
	now := gameInstant{time.Unix(1, 0)}
	device := new(wireGameDevice)
	h := input.NewHost(device, now)
	defer h.Disconnect()
	h.Grant()
	h.CaptureChanged(input.Rect{Width: 800, Height: 600})
	if err := h.SetView(input.ViewState{Focused: true}); err != nil {
		t.Fatal(err)
	}
	present := func() input.Frame {
		f, ok := h.IssueFrame()
		if !ok || h.Presented(f) != nil {
			t.Fatal("failed to present")
		}
		return f
	}
	desktop := present()
	toHost, toViewer := gameLink(t, now.Time, GameToHost), gameLink(t, now.Time, GameToViewer)
	open := toHost(GameRecord{Op: GameOpen, Slot: GameRootSlot, RequestID: 1, Mask: GameMaskMouseKeyboard,
		MouseHz: 500, Gain: input.GameGain{X: 65536, Y: 65536}})
	var shown input.GameProof
	s, err := h.PrepareGame(input.GameOptions{MouseHz: open.MouseHz, Gain: open.Gain,
		Verify: func(epoch uint64, p input.GameProof) (time.Time, bool) {
			return now.Time, epoch > desktop.Epoch && p == shown
		}})
	if err != nil {
		t.Fatal(err)
	}
	id, gen, tag := s.Identity()
	root := func(op GameOp) GameRecord {
		return GameRecord{Op: op, Slot: GameRootSlot, LeaseID: id, Generation: gen}
	}
	prepared := root(GamePrepared)
	prepared.RequestID, prepared.TagEpoch, prepared.Mask, prepared.MouseHz = open.RequestID, tag, open.Mask, open.MouseHz
	prepared = toViewer(prepared)
	f := present()
	if f.Epoch != prepared.TagEpoch || f.Epoch == desktop.Epoch {
		t.Fatal("missing presentation barrier")
	}
	shown = input.GameProof{PresentID: 1, AUSeq: 1, TagSerial: f.Serial, TagProof: f.Proof}
	q := toViewer(root(GameChallenge)).Q
	if err := s.Challenge(q); err != nil {
		t.Fatal(err)
	}
	prove := root(GameProve)
	prove.Q, prove.Proof, prove.Binding = q, shown, GameBinding{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}
	prove = toHost(prove)
	if err := s.Prove(input.GameRef{LeaseID: prove.LeaseID, Generation: prove.Generation, Q: prove.Q, Proof: prove.Proof}); err != nil {
		t.Fatal(err)
	}
	permit := root(GamePermit)
	permit.Q, permit.Proof.PresentID, permit.Proof.TagSerial = prove.Q, prove.Proof.PresentID, prove.Proof.TagSerial
	permit = toViewer(permit)
	if err := Dispatch(h, true, true, false, EncodeInput(StampedEvent{Epoch: tag, Event: input.Event{Kind: input.Relative, X: 7}})); err == nil {
		t.Fatal("legacy route bypassed game state")
	}
	move := root(GameMotion)
	move.Seq, move.Q, move.Proof, move.Motion = 1, permit.Q, shown, input.GameMotion{Segment: 1, CumX: 100}
	if toHost(move).QueueMouse(s) != nil || s.Tick() != nil || device.State().X != 100 {
		t.Fatal("initial fast report")
	}
	// Segment 1's final fast report is lost. Segment 2 arrives before
	// the reliable edge. Only the fence can settle the missing +20.
	future := move
	future.Motion = input.GameMotion{Segment: 2, CumX: 15}
	fence := move
	fence.Op, fence.Motion.CumX, fence.TerminalFastSeq, fence.NextSegment = GameMotionFence, 120, 2, 2
	fence.Edge = input.Event{Kind: input.Button, Code: 1, Down: true}
	if toHost(future).QueueMouse(s) != nil || toHost(fence).QueueMouse(s) != nil || s.Tick() != nil {
		t.Fatal("fence failed")
	}
	if state := device.State(); state.X != 120 || !state.Buttons[1] || state.Applied != 3 {
		t.Fatalf("residual + edge: %+v", state)
	}
	if toHost(move).QueueMouse(s) != nil || s.Tick() != nil || device.State().X != 135 {
		t.Fatal("late movement or future segment ordering")
	}
	fence.Motion, fence.TerminalFastSeq, fence.NextSegment = future.Motion, 1, 3
	fence.Edge = input.Event{Kind: input.Key, Code: 4, Down: true}
	if toHost(fence).QueueMouse(s) != nil || s.Tick() != nil || !device.State().Keys[4] {
		t.Fatal("key edge")
	}
	stop := root(GameClose)
	stop.Reason = GameUserEscape
	stop = toHost(stop)
	if stop.LeaseID != id || stop.Generation != gen {
		t.Fatal("wrong escape lease")
	}
	s.Close()
	if state := device.State(); !state.Neutral() || state.X != 135 || state.Releases != 1 {
		t.Fatal("escape did not clear both held inputs before acknowledgement")
	}
	ack := root(GameClosed)
	ack.Reason = stop.Reason
	if toViewer(ack).Reason != GameUserEscape || move.QueueMouse(s) != input.ErrPaused {
		t.Fatal("retired session accepted stale input")
	}
}
