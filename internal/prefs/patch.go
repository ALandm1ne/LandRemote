package prefs

import (
	"encoding/json"
	"errors"
	"strings"
)

type PatchAction uint8

const (
	PatchUnchanged PatchAction = iota
	PatchSet
	PatchInherit
)

// TriStatePatch records intent independently of the current effective value.
// The zero value is an omitted edit. Inherit removes a peer choice or restores
// the built-in default for a global setting.
type TriStatePatch[T any] struct {
	Action PatchAction
	Value  T
}

func Set[T any](v T) TriStatePatch[T] {
	return TriStatePatch[T]{Action: PatchSet, Value: v}
}

func (p TriStatePatch[T]) Apply(dst **T) error {
	switch p.Action {
	case PatchUnchanged:
	case PatchSet:
		*dst = new(p.Value)
	case PatchInherit:
		*dst = nil
	default:
		return ErrInvalidPatch
	}
	return nil
}

var ErrInvalidPatch = errors.New("prefs: invalid preference patch")

// HDRPreferenceMode is a device edit. Its stored form stays a sparse *bool
// so v1 readers distinguish a pinned choice from global inheritance.
type HDRPreferenceMode string

const (
	HDRInherit HDRPreferenceMode = "inherit"
	HDROff     HDRPreferenceMode = "off"
	HDROn      HDRPreferenceMode = "on"
)

func (m HDRPreferenceMode) valid() bool {
	return m == HDRInherit || m == HDROff || m == HDROn
}

func (m *HDRPreferenceMode) UnmarshalJSON(data []byte) error {
	var v string
	if err := json.Unmarshal(data, &v); err != nil || !HDRPreferenceMode(v).valid() {
		return ErrInvalidPatch
	}
	*m = HDRPreferenceMode(v)
	return nil
}

func (m HDRPreferenceMode) ApplyTo(c *Config, peer string) error {
	if !m.valid() || strings.TrimSpace(peer) == "" {
		return ErrInvalidPatch
	}
	o := c.Peers[peer]
	if m == HDRInherit {
		o.Media.HDR = nil
	} else {
		o.Media.HDR = new(m == HDROn)
	}
	c.SetPeer(peer, o)
	return nil
}

// ViewportPatch is the legacy sparse wire form. Convert resetFields into
// typed actions before editing either a global or a device snapshot.
type ViewportPatch struct {
	ScaleMode            *ScaleMode  `json:"scaleMode,omitempty"`
	DefaultWindowed      *bool       `json:"defaultWindowed,omitempty"`
	EdgePanEnabled       *bool       `json:"edgePanEnabled,omitempty"`
	RememberWindowBounds *bool       `json:"rememberWindowBounds,omitempty"`
	SavedWindowRect      *WindowRect `json:"savedWindowRect,omitempty"`
	ResetFields          []string    `json:"resetFields,omitempty"`
}

func directive[T any](v *T) TriStatePatch[T] {
	if v == nil {
		return TriStatePatch[T]{}
	}
	return Set(*v)
}

// ApplyTo edits a single viewport. An empty peer denotes global defaults.
// All fields are staged locally so an invalid edit cannot partially apply.
func (p ViewportPatch) ApplyTo(c *Config, peer string) error {
	mode, windowed := directive(p.ScaleMode), directive(p.DefaultWindowed)
	pan, remember := directive(p.EdgePanEnabled), directive(p.RememberWindowBounds)
	bounds := directive(p.SavedWindowRect)
	actions := map[string]*PatchAction{
		"scaleMode": &mode.Action, "defaultWindowed": &windowed.Action,
		"edgePanEnabled": &pan.Action, "rememberWindowBounds": &remember.Action,
		"savedWindowRect": &bounds.Action,
	}
	for _, name := range p.ResetFields {
		action := actions[name]
		if action == nil || *action != PatchUnchanged {
			return ErrInvalidPatch
		}
		*action = PatchInherit
	}
	if mode.Action == PatchSet && !mode.Value.valid() {
		return ErrInvalidPatch
	}
	if bounds.Action == PatchSet && !bounds.Value.valid() && (peer == "" || bounds.Value != (WindowRect{})) {
		return ErrInvalidPatch
	}
	if remember.Action == PatchSet && !remember.Value {
		if bounds.Action == PatchInherit || bounds.Value != (WindowRect{}) {
			return ErrInvalidPatch
		}
		if peer == "" {
			bounds.Action = PatchInherit
		} else {
			// A cleared device must not resurrect a global rectangle.
			bounds = Set(WindowRect{})
		}
	}
	if peer == "" {
		v, d := c.Global.Viewport, Defaults().Viewport
		mode.applyGlobal(&v.ScaleMode, d.ScaleMode)
		windowed.applyGlobal(&v.DefaultWindowed, d.DefaultWindowed)
		pan.applyGlobal(&v.EdgePanEnabled, d.EdgePanEnabled)
		remember.applyGlobal(&v.RememberWindowBounds, d.RememberWindowBounds)
		if err := bounds.Apply(&v.SavedWindowRect); err != nil || !v.RememberWindowBounds && v.SavedWindowRect != nil {
			return ErrInvalidPatch
		}
		c.Global.Viewport = v
		return nil
	}
	o := c.Peers[peer]
	v := &o.Viewport
	if err := errors.Join(
		mode.Apply(&v.ScaleMode), windowed.Apply(&v.DefaultWindowed),
		pan.Apply(&v.EdgePanEnabled), remember.Apply(&v.RememberWindowBounds),
		bounds.Apply(&v.SavedWindowRect),
	); err != nil {
		return err
	}
	if bounds.Action == PatchSet && bounds.Value.valid() && !o.merge(c.Global).Viewport.RememberWindowBounds {
		return ErrInvalidPatch
	}
	c.SetPeer(peer, o)
	return nil
}

func (p TriStatePatch[T]) applyGlobal(dst *T, fallback T) {
	switch p.Action {
	case PatchSet:
		*dst = p.Value
	case PatchInherit:
		*dst = fallback
	}
}
