package prefs

import (
	"encoding/json"
	"errors"
	"strings"
)

// ViewerShortcuts is global to this client. Canonical modifier order is
// Ctrl, Alt, Shift, Win. "disabled" explicitly passes the chord through.
type ViewerShortcuts struct {
	Fullscreen string `json:"fullscreen"`
	Mute       string `json:"mute"`
	SAS        string `json:"sas"`
}

func DefaultViewerShortcuts() ViewerShortcuts {
	return ViewerShortcuts{"Ctrl+Alt+F", "Ctrl+Alt+M", "Ctrl+Alt+End"}
}

func validChord(chord string) bool {
	if chord == "disabled" {
		return true
	}
	key := chord
	for _, mod := range []string{"Ctrl+", "Alt+", "Shift+", "Win+"} {
		key = strings.TrimPrefix(key, mod)
	}
	if key == chord || key == "Delete" && strings.HasPrefix(chord, "Ctrl+Alt+") {
		return false
	}
	if len(key) == 1 {
		return key[0] >= 'A' && key[0] <= 'Z' || key[0] >= '0' && key[0] <= '9'
	}
	switch key {
	case "F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10", "F11", "F12",
		"Home", "End", "Insert", "Delete", "PageUp", "PageDown", "Left", "Right", "Up", "Down",
		"Minus", "Equal", "BracketLeft", "BracketRight":
		return true
	}
	return false
}

func (v ViewerShortcuts) Validate() error {
	if !validChord(v.Fullscreen) || !validChord(v.Mute) || !validChord(v.SAS) {
		return errors.New("请使用修饰键和有效按键，不能使用系统保留的 Ctrl+Alt+Delete")
	}
	if v.Fullscreen != "disabled" && (v.Fullscreen == v.Mute || v.Fullscreen == v.SAS) ||
		v.Mute != "disabled" && v.Mute == v.SAS {
		return errors.New("启用的远控快捷键不能重复")
	}
	return nil
}

func (v *ViewerShortcuts) repair() {
	d := DefaultViewerShortcuts()
	if !validChord(v.Fullscreen) {
		v.Fullscreen = d.Fullscreen
	}
	if !validChord(v.Mute) {
		v.Mute = d.Mute
	}
	if !validChord(v.SAS) {
		v.SAS = d.SAS
	}
	// A repaired value may collide with a previously valid custom chord.
	if v.Validate() != nil {
		if v.Fullscreen != "disabled" {
			v.Fullscreen = d.Fullscreen
		}
		if v.Mute != "disabled" {
			v.Mute = d.Mute
		}
		if v.SAS != "disabled" {
			v.SAS = d.SAS
		}
	}
}

// UnmarshalJSON tolerates damaged fields on disk. Bridge edits decode into
// a plain wire type and must pass Validate before publication.
func (v *ViewerShortcuts) UnmarshalJSON(data []byte) error {
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	v.Fullscreen, _ = fields["fullscreen"].(string)
	v.Mute, _ = fields["mute"].(string)
	v.SAS, _ = fields["sas"].(string)
	v.repair()
	return nil
}
