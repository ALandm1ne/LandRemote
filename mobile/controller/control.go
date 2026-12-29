package controller

import (
	"encoding/json"
	"errors"
	"strconv"

	"landremote/internal/clientcore"
	"landremote/internal/inputwire"
	"landremote/internal/media"
)

// Capture the exact session once. No delayed request may look up a
// replacement session when it reaches the input owner.
func (c *Client) controlSession() *clientcore.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || !c.foreground || c.sink == nil || !c.sink.control || c.sink.stopped {
		return nil
	}
	return c.runtime.Current()
}

func readIDs(fields map[string]json.RawMessage, names ...string) ([]uint64, bool) {
	if len(fields) != len(names) {
		return nil, false
	}
	ids := make([]uint64, len(names))
	for i, k := range names {
		raw := fields[k]
		if len(raw) < 3 || len(raw) > 22 || raw[0] != '"' || raw[len(raw)-1] != '"' {
			return nil, false
		}
		s := string(raw[1 : len(raw)-1])
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n == 0 || decimal(n) != s {
			return nil, false
		}
		ids[i] = n
	}
	return ids, true
}

func (c *Client) controlRequest(cmd string, f map[string]json.RawMessage) string {
	if cmd == "set_render_caps" {
		var a, b *bool
		if len(f) != 2 || json.Unmarshal(f["reliableRenderReceipt"], &a) != nil || json.Unmarshal(f["supportsReorderID"], &b) != nil || a == nil || b == nil {
			return invalid
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.sink != nil || c.activePeer != "" {
			return busy
		}
		c.render = media.PresentAttestationCaps{ReliableRenderReceipt: *a, SupportsReorderID: *b}
		return success
	}
	s := c.controlSession()
	var err error
	switch cmd {
	case "submit_foreground":
		v, ok := readIDs(f, "challengeId", "presentId", "auSeq", "visibilityEpoch", "windowGeneration", "focusGeneration")
		if !ok {
			return invalid
		}
		if s == nil {
			return readOnly
		}
		err = s.SubmitForeground(clientcore.ForegroundResponse{ChallengeID: v[0], PresentID: v[1], AUSeq: v[2], VisibilityEpoch: v[3], WindowGeneration: v[4], FocusGeneration: v[5]})
	case "bind_text_target":
		v, ok := readIDs(f, "editorGeneration", "presentId")
		if !ok {
			return invalid
		}
		if s == nil {
			return readOnly
		}
		err = s.BindTextTarget(v[0], v[1])
	case "cancel_text_target":
		v, ok := readIDs(f, "editorGeneration")
		if !ok {
			return invalid
		}
		if s == nil {
			return readOnly
		}
		err = s.CancelTextTarget(v[0])
	case "submit_text_commit":
		var text string
		if json.Unmarshal(f["text"], &text) != nil || inputwire.ValidateInteractiveTextInput([]byte(text)) != nil {
			return invalid
		}
		delete(f, "text")
		v, ok := readIDs(f, "editorGeneration", "editRevision", "actionID", "presentId")
		if !ok {
			return invalid
		}
		if s == nil {
			return readOnly
		}
		err = s.SubmitTextCommit(clientcore.TextRequest{EditorGeneration: v[0], EditRevision: v[1], ActionID: v[2], PresentID: v[3], Text: text})
	default:
		return invalid
	}
	if errors.Is(err, clientcore.ErrBusy) {
		return busy
	}
	if err != nil {
		return `{"ok":false,"error":"control_denied"}`
	}
	return success
}
