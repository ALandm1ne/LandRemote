package prefs

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestTriStatePatchZeroAndInherit(t *testing.T) {
	v := new(7)
	if err := (TriStatePatch[int]{}).Apply(&v); err != nil || *v != 7 {
		t.Fatal("omitted field changed")
	}
	if err := Set(0).Apply(&v); err != nil || v == nil || *v != 0 {
		t.Fatal("zero did not pin the field")
	}
	if err := (TriStatePatch[int]{Action: PatchInherit}).Apply(&v); err != nil || v != nil {
		t.Fatal("reset did not remove the override")
	}
	if err := (TriStatePatch[int]{Action: 99}).Apply(&v); !errors.Is(err, ErrInvalidPatch) || v != nil {
		t.Fatal("accepted an unknown action")
	}
}

func TestHDRDeviceEdit(t *testing.T) {
	c := DefaultConfig()
	var mode HDRPreferenceMode
	if err := json.Unmarshal([]byte(`"on"`), &mode); err != nil || mode != HDROn {
		t.Fatal("valid mode rejected", mode, err)
	}
	for _, bad := range []string{`null`, `""`, `"unknown"`, `false`, `{"mode":"on"}`} {
		if err := json.Unmarshal([]byte(bad), &mode); !errors.Is(err, ErrInvalidPatch) || mode != HDROn {
			t.Fatalf("invalid HDR mode %s: %v", bad, err)
		}
	}
	if !errors.Is(mode.ApplyTo(&c, ""), ErrInvalidPatch) || !reflect.DeepEqual(c, DefaultConfig()) {
		t.Fatal("device edit reached global preferences")
	}
	if err := mode.ApplyTo(&c, "a"); err != nil || !c.ForPeer("a").Media.HDR {
		t.Fatal(err)
	}
	if err := HDRInherit.ApplyTo(&c, "a"); err != nil || len(c.Peers) != 0 {
		t.Fatal("HDR reset kept a wholly inherited device")
	}
}

func TestViewportPatchExplicitChoices(t *testing.T) {
	c := DefaultConfig()
	edit := func(peer string, p ViewportPatch) {
		t.Helper()
		if err := p.ApplyTo(&c, peer); err != nil {
			t.Fatal(err)
		}
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	r := WindowRect{X: -1220, Y: -53, Width: 1100, Height: 750}
	edit("device", ViewportPatch{ScaleMode: new(ScaleFit), EdgePanEnabled: new(false)})
	edit("", ViewportPatch{ScaleMode: new(ScaleFill), EdgePanEnabled: new(true), SavedWindowRect: &r})
	v := c.ForPeer("device").Viewport
	if v.EdgePanEnabled || v.ScaleMode != ScaleFit || !reflect.DeepEqual(v.SavedWindowRect, &r) {
		t.Fatal("lost explicit choices equal to old global settings", v)
	}
	edit("device", ViewportPatch{RememberWindowBounds: new(false)})
	o := c.Peers["device"].Viewport
	if !reflect.DeepEqual(o.SavedWindowRect, &WindowRect{}) || c.ForPeer("device").Viewport.SavedWindowRect != nil {
		t.Fatal("disabled memory did not mask global bounds", o)
	}
	edit("device", ViewportPatch{ResetFields: []string{"rememberWindowBounds"}})
	if c.ForPeer("device").Viewport.SavedWindowRect != nil {
		t.Fatal("clear marker became a rectangle")
	}
	edit("device", ViewportPatch{ResetFields: []string{"savedWindowRect", "scaleMode", "edgePanEnabled"}})
	if len(c.Peers) != 0 || !reflect.DeepEqual(c.ForPeer("device"), c.Global) {
		t.Fatal("did not restore inheritance")
	}
	edit("device", ViewportPatch{RememberWindowBounds: new(true), SavedWindowRect: &r})
	edit("", ViewportPatch{RememberWindowBounds: new(false)})
	if c.Global.Viewport.SavedWindowRect != nil || !reflect.DeepEqual(c.ForPeer("device").Viewport.SavedWindowRect, &r) {
		t.Fatal("global setting affected an independent device")
	}
	edit("", ViewportPatch{ResetFields: []string{"scaleMode", "edgePanEnabled", "rememberWindowBounds"}})
	if c.Global.Viewport != Defaults().Viewport {
		t.Fatal("global reset failed")
	}
}

func TestViewportPatchRejectedAtomically(t *testing.T) {
	c := DefaultConfig()
	for _, p := range []ViewportPatch{
		{ScaleMode: new(ScaleMode("native"))},
		{EdgePanEnabled: new(false), ResetFields: []string{"edgePanEnabled"}},
		{ResetFields: []string{"defaultWindowed", "defaultWindowed"}},
		{ResetFields: []string{"unknown"}},
		{SavedWindowRect: &WindowRect{Width: 1, Height: -1}},
		{SavedWindowRect: &WindowRect{X: -1}},
		{RememberWindowBounds: new(false), SavedWindowRect: &WindowRect{Width: 1, Height: 1}},
	} {
		for _, peer := range []string{"", "device"} {
			before, _ := json.Marshal(c)
			err := p.ApplyTo(&c, peer)
			after, _ := json.Marshal(c)
			if !errors.Is(err, ErrInvalidPatch) || string(before) != string(after) {
				t.Fatalf("unsafe edit %+v: %s %v", p, after, err)
			}
		}
	}
	if err := (ViewportPatch{SavedWindowRect: &WindowRect{}}).ApplyTo(&c, ""); err == nil {
		t.Fatal("zero global bounds accepted")
	}
	c.Peers["device"] = PeerOverride{Viewport: ViewportOverride{RememberWindowBounds: new(false), SavedWindowRect: &WindowRect{Width: 100}}}
	if err := c.Validate(); err == nil {
		t.Fatal("invalid dormant bounds accepted")
	}
}
