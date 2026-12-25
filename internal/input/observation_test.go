package input_test

import (
	"errors"
	"testing"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
)

func TestHostInputObservationReportsOnlyVerifiedWork(t *testing.T) {
	d := new(inputtest.Memory)
	h := input.NewHost(d, nil)
	defer h.Disconnect()
	if h.Observation() != (input.Observation{}) {
		t.Fatal("new transport inherited diagnostics")
	}
	if err := h.Input(1, press); !errors.Is(err, input.ErrPaused) {
		t.Fatal(err)
	}
	if h.Observation().ButtonApplied || h.Observation().LastRejection != input.PausedInput {
		t.Fatal("ungranted click reported as applied")
	}
	h.CaptureChanged(picture)
	h.Grant()
	if _, ok := h.IssueFrame(); ok {
		t.Fatal("observing armed an unfocused transport")
	}
	if err := h.SetView(input.ViewState{Focused: true}); err != nil {
		t.Fatal(err)
	}
	f, ok := h.IssueFrame()
	if !ok {
		t.Fatal("no frame")
	}
	bad := f
	bad.Proof[0] ^= 1
	if err := h.Presented(bad); !errors.Is(err, input.ErrFrame) {
		t.Fatal(err)
	}
	s := h.Observation()
	if !s.FocusSeen || !s.FrameIssued || s.FrameConfirmed {
		t.Fatal("unaccepted proof reported as confirmed")
	}
	if err := h.Presented(f); err != nil {
		t.Fatal(err)
	}
	if err := h.Input(f.Epoch, press); err != nil {
		t.Fatal(err)
	}
	if err := h.Input(f.Epoch, backspace); err != nil {
		t.Fatal(err)
	}
	if err := h.SetView(input.ViewState{}); err != nil {
		t.Fatal(err)
	}
	s = h.Observation()
	if !s.FrameConfirmed || !s.ButtonApplied || !s.KeyApplied {
		t.Fatal("alt-tab erased evidence")
	}
	if err := h.Input(f.Epoch, press); !errors.Is(err, input.ErrPaused) {
		t.Fatal("observations must not renew input eligibility")
	}
}
