package clientcore

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"landremote/internal/inputwire"
)

func textFixture(t *testing.T) (*controlFixture, inputwire.MobileGuard) {
	f := activeControl(t)
	c := f.control
	checkControl(t, f.BindTextTarget(1, 10))
	checkControl(t, c.textReply(inputwire.MobileGuard{Op: inputwire.OpTargetBound, RequestSeq: 1, InputEpoch: 8, TargetRef: [16]byte{123}, RemainingMS: 30000}, f.at))
	r := TextRequest{EditorGeneration: 1, EditRevision: 1, ActionID: 3, PresentID: 10, Text: "private🦉"}
	checkControl(t, f.SubmitTextCommit(r))
	r.ActionID++
	r.EditRevision++
	if f.SubmitTextCommit(r) == nil || f.BindTextTarget(2, 10) == nil {
		t.Fatal("multiple slots")
	}
	m, err := inputwire.DecodeMobileGuard(false, f.sent[len(f.sent)-1], inputwire.ControllerToHost)
	if err != nil || m.ByteCount != 11 || m.UnitCount != 9 || m.TargetRef[0] != 123 || m.Op != inputwire.OpPrepareText {
		t.Fatal("prepare")
	}
	return f, inputwire.MobileGuard{Op: inputwire.OpTextReady, RequestSeq: m.RequestSeq, Serial: m.Serial, InputEpoch: m.InputEpoch, RemainingMS: 500}
}

func TestControlTextRequiresMatchingReady(t *testing.T) {
	f, m := textFixture(t)
	c := f.control
	wrong := m
	wrong.Serial++
	n := len(f.sent)
	checkControl(t, c.textReply(wrong, f.at))
	if len(f.sent) != n {
		t.Fatal("unmatched commit")
	}
	raw := c.text.pending.raw
	checkControl(t, c.textReply(m, f.at))
	checkControl(t, c.textReply(m, f.at))
	if len(f.sent) != n+1 || f.sent[n][0] != inputwire.MsgTextCommit || !bytes.Equal(raw, make([]byte, len(raw))) {
		t.Fatal("single use")
	}
	f, m = textFixture(t)
	checkControl(t, f.CancelTextTarget(1))
	n = len(f.sent)
	checkControl(t, f.control.textReply(m, f.at))
	if len(f.sent) != n {
		t.Fatal("late ready")
	}
}
func TestControlTextResultTimeoutNeverRetries(t *testing.T) {
	f, m := textFixture(t)
	checkControl(t, f.control.textReply(m, f.at))
	n := len(f.sent)
	f.control.expireText(f.at.Add(time.Second))
	if f.control.text.pending != nil || !f.control.closed || len(f.sent) != n {
		t.Fatal("timeout")
	}
	var last ControlEvent
	for len(f.control.events) > 0 {
		last = <-f.control.events
	}
	if last.Phase != "unknown" || last.ActionID != 3 {
		t.Fatal("missing outcome")
	}
}
func TestControlTextNeverAppearsInDiagnostics(t *testing.T) {
	f, m := textFixture(t)
	checkControl(t, f.control.textReply(m, f.at))
	f.control.fence()
	for len(f.control.events) > 0 {
		b, err := json.Marshal(<-f.control.events)
		if err != nil || bytes.Contains(b, []byte("private")) || bytes.Contains(b, []byte("TargetRef")) {
			t.Fatal("private data")
		}
	}
}
