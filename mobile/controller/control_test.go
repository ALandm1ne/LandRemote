package controller

import (
	"strings"
	"testing"

	"landremote/internal/viewerwire"
)

func TestControlRejectsNoncanonicalIDs(t *testing.T) {
	raw := `{"presentId":"1","sourceRevision":"1","displayRevision":"1","geometryRevision":"1","windowGeneration":"1","visibilityEpoch":"1","focusGeneration":"1","auSeq":"1","button":0,"down":false,"x":2,"y":3}`
	if _, err := viewerwire.DecodeMappedPointer([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{`"01"`, `"1.0"`, `"1e0"`, `"\u0031"`, `null`, `1`, `"+1"`} {
		if _, err := viewerwire.DecodeMappedPointer([]byte(strings.Replace(raw, `"1"`, id, 1))); err == nil {
			t.Fatal("noncanonical ID", id)
		}
	}
}

func TestControlRequestSchema(t *testing.T) {
	c := testClient(t, &callbacks{})
	for _, cmd := range []string{
		`{"command":"connect","peer":"x","read_only":false}`,
		`{"command":"connect","peer":"x","control_mode":"desktop"}`,
		`{"command":"connect","peer":"x","read_only":true,"control_mode":"desktop"}`,
		`{"command":"connect","peer":"x","read_only":false,"control_mode":"sim"}`,
		`{"command":"set_render_caps","reliableRenderReceipt":true,"supportsReorderID":null}`,
		`{"command":"cancel_text_target","editorGeneration":"2","editorGeneration":"3"}`,
		`{"command":"bind_text_target","editorGeneration":"2","presentId":"1","targetRef":"x"}`,
		`{"command":"submit_text_commit","text":"x","editorGeneration":"1","actionID":"2"}`,
	} {
		if c.Request(cmd) != invalid {
			t.Fatal("open command schema")
		}
	}
	for _, bad := range []string{`1`, `"01"`, `null`, `"0"`, `"-1"`, `"1.0"`, `"1e2"`, `"\u0031"`, `"18446744073709551616"`} {
		if c.Request(`{"command":"cancel_text_target","editorGeneration":`+bad+`}`) != invalid {
			t.Fatal(bad)
		}
	}
	if !strings.Contains(c.Request(budgetRequest), `"ok":true`) || c.SetForeground(true) != nil {
		t.Fatal("setup")
	}
	cmd := `{"command":"connect","peer":"x","read_only":false,"control_mode":"desktop"}`
	if !strings.Contains(c.Request(cmd), "uncertified_render") || c.Request(certify) != success || !strings.Contains(c.Request(cmd), "platform_unavailable") {
		t.Fatal("attestation gate")
	}
	if c.Request(commitJSON) != readOnly || c.Request(`{"command":"submit_text_commit","text":"x"}`) != readOnly {
		t.Fatal("read-only bypass")
	}
	for _, kind := range []viewerwire.Kind{viewerwire.KindPresent3, viewerwire.KindMappedPointer, viewerwire.KindInputEvent2, viewerwire.KindClearInput} {
		if c.SendViewerFrame(frame(kind, "{}")) == nil {
			t.Fatal(kind)
		}
	}
}
