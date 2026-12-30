package prefs

import "encoding/json"

// PeerOverride stores device-specific choices and the last outbound connection.
// A nil preference inherits from the global settings. History never inherits.
type PeerOverride struct {
	LastConnectedAt int64            `json:"lastConnectedAt,omitempty"`
	LastRoute       string           `json:"lastRoute,omitempty"`
	LastRTTMs       int              `json:"lastRttMs,omitempty"`
	Media           MediaOverride    `json:"media,omitzero"`
	Viewport        ViewportOverride `json:"viewport,omitzero"`
	Audio           AudioOverride    `json:"audio,omitzero"`
	Display         DisplayOverride  `json:"display,omitzero"`
	Transfer        TransferOverride `json:"transfer,omitzero"`
}

func (o PeerOverride) validHistory() bool {
	switch o.LastRoute {
	case "", "lan", "mesh", "direct", "signal":
		return o.LastConnectedAt > 0 || o.LastConnectedAt == 0 && o.LastRoute == "" && o.LastRTTMs <= 0
	}
	return false
}

// Absent flags inherit. An explicit null must not turn a damaged sharing
// setting into permission to use the clipboard or drop files.
type sharingFlag struct{ value *bool }

func (f *sharingFlag) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		f.value = new(true)
	case "false":
		f.value = new(false)
	default:
		return ErrCorrupt
	}
	return nil
}

func (o *TransferOverride) UnmarshalJSON(data []byte) error {
	var fields struct {
		ConflictPolicy  *string     `json:"conflictPolicy"`
		ClipboardSync   sharingFlag `json:"clipboardSync"`
		FileDropEnabled sharingFlag `json:"fileDropEnabled"`
	}
	if string(data) == "null" {
		return ErrCorrupt
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*o = TransferOverride{fields.ConflictPolicy, fields.ClipboardSync.value, fields.FileDropEnabled.value}
	return nil
}

func (o TransferOverride) applyTo(p *TransferPrefs) {
	apply(&p.ConflictPolicy, o.ConflictPolicy)
	apply(&p.ClipboardSync, o.ClipboardSync)
	apply(&p.FileDropEnabled, o.FileDropEnabled)
}

func (p *TransferPrefs) UnmarshalJSON(data []byte) error {
	var o TransferOverride
	if err := o.UnmarshalJSON(data); err != nil {
		return err
	}
	o.applyTo(p)
	return nil
}

type MediaOverride struct {
	QualityPreset *string `json:"qualityPreset,omitempty"`
	BitrateMbps   *int    `json:"bitrateMbps,omitempty"`
	FPSCap        *int    `json:"fpsCap,omitempty"`
	Codec         *string `json:"codec,omitempty"`
	EncoderMode   *string `json:"encoderMode,omitempty"`
	Chroma444     *bool   `json:"chroma444,omitempty"`
	HDR           *bool   `json:"hdr,omitempty"`
}

type ViewportOverride struct {
	ScaleMode            *ScaleMode `json:"scaleMode,omitempty"`
	DefaultWindowed      *bool      `json:"defaultWindowed,omitempty"`
	EdgePanEnabled       *bool      `json:"edgePanEnabled,omitempty"`
	RememberWindowBounds *bool      `json:"rememberWindowBounds,omitempty"`
	// A non-nil empty rectangle explicitly clears inherited bounds.
	SavedWindowRect *WindowRect `json:"savedWindowRect,omitempty"`
}

// Accept both JSON booleans and the renderer's persisted integer flags.
// An invalid flag invalidates the entire viewport, including inherited flags.
func (o *ViewportOverride) UnmarshalJSON(data []byte) error {
	var raw struct {
		ScaleMode            *ScaleMode      `json:"scaleMode"`
		DefaultWindowed      json.RawMessage `json:"defaultWindowed"`
		EdgePanEnabled       json.RawMessage `json:"edgePanEnabled"`
		RememberWindowBounds json.RawMessage `json:"rememberWindowBounds"`
		SavedWindowRect      *WindowRect     `json:"savedWindowRect"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = ViewportOverride{ScaleMode: raw.ScaleMode, SavedWindowRect: raw.SavedWindowRect}
	flag := func(b json.RawMessage) *bool {
		switch string(b) {
		case "", "null":
			return nil
		case "true", "1":
			return new(true)
		case "false", "0":
			return new(false)
		default:
			o.ScaleMode = new(ScaleMode(""))
			return nil
		}
	}
	o.DefaultWindowed = flag(raw.DefaultWindowed)
	o.EdgePanEnabled = flag(raw.EdgePanEnabled)
	o.RememberWindowBounds = flag(raw.RememberWindowBounds)
	return nil
}

type AudioOverride struct {
	Volume          *int    `json:"volume,omitempty"`
	Muted           *bool   `json:"muted,omitempty"`
	JitterMode      *string `json:"jitterMode,omitempty"`
	OpusBitrateKbps *int    `json:"opusBitrateKbps,omitempty"`
	OutputDeviceID  *string `json:"outputDeviceId,omitempty"`
}

type DisplayOverride struct {
	SuperScreenOnConnect *bool   `json:"superScreenOnConnect,omitempty"`
	ResolutionMode       *string `json:"resolutionMode,omitempty"`
	CustomWidth          *int    `json:"customWidth,omitempty"`
	CustomHeight         *int    `json:"customHeight,omitempty"`
	RefreshHz            *int    `json:"refreshHz,omitempty"`
	DPIMode              *string `json:"dpiMode,omitempty"`
	CustomDPIPercent     *int    `json:"customDpiPercent,omitempty"`
	// An explicit empty map clears the global resolution table.
	DPIByResolution     map[string]int `json:"dpiByResolution,omitzero"`
	RestoreOnDisconnect *bool          `json:"restoreOnDisconnect,omitempty"`
}

type TransferOverride struct {
	ConflictPolicy  *string `json:"conflictPolicy,omitempty"`
	ClipboardSync   *bool   `json:"clipboardSync,omitempty"`
	FileDropEnabled *bool   `json:"fileDropEnabled,omitempty"`
}

func apply[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

func (o PeerOverride) merge(p Prefs) Prefs {
	apply(&p.Media.QualityPreset, o.Media.QualityPreset)
	apply(&p.Media.BitrateMbps, o.Media.BitrateMbps)
	apply(&p.Media.FPSCap, o.Media.FPSCap)
	apply(&p.Media.Codec, o.Media.Codec)
	apply(&p.Media.EncoderMode, o.Media.EncoderMode)
	apply(&p.Media.Chroma444, o.Media.Chroma444)
	apply(&p.Media.HDR, o.Media.HDR)

	// ResolveViewportPrefs checks the global mode even if a peer supplied one.
	if p.Viewport.ScaleMode.valid() {
		apply(&p.Viewport.ScaleMode, o.Viewport.ScaleMode)
	}
	apply(&p.Viewport.DefaultWindowed, o.Viewport.DefaultWindowed)
	apply(&p.Viewport.EdgePanEnabled, o.Viewport.EdgePanEnabled)
	apply(&p.Viewport.RememberWindowBounds, o.Viewport.RememberWindowBounds)
	if o.Viewport.SavedWindowRect != nil {
		p.Viewport.SavedWindowRect = o.Viewport.SavedWindowRect
	}
	if !p.Viewport.RememberWindowBounds || p.Viewport.SavedWindowRect != nil && *p.Viewport.SavedWindowRect == (WindowRect{}) {
		p.Viewport.SavedWindowRect = nil
	}

	apply(&p.Audio.Volume, o.Audio.Volume)
	apply(&p.Audio.Muted, o.Audio.Muted)
	apply(&p.Audio.JitterMode, o.Audio.JitterMode)
	apply(&p.Audio.OpusBitrateKbps, o.Audio.OpusBitrateKbps)
	apply(&p.Audio.OutputDeviceID, o.Audio.OutputDeviceID)

	apply(&p.Display.SuperScreenOnConnect, o.Display.SuperScreenOnConnect)
	apply(&p.Display.ResolutionMode, o.Display.ResolutionMode)
	apply(&p.Display.CustomWidth, o.Display.CustomWidth)
	apply(&p.Display.CustomHeight, o.Display.CustomHeight)
	apply(&p.Display.RefreshHz, o.Display.RefreshHz)
	apply(&p.Display.DPIMode, o.Display.DPIMode)
	apply(&p.Display.CustomDPIPercent, o.Display.CustomDPIPercent)
	if o.Display.DPIByResolution != nil {
		p.Display.DPIByResolution = o.Display.DPIByResolution
	}
	apply(&p.Display.RestoreOnDisconnect, o.Display.RestoreOnDisconnect)

	o.Transfer.applyTo(&p.Transfer)
	return p
}

// ResolveForPeer returns a normalized, independent snapshot. It does not modify
// the sparse override, so later global changes still reach inherited fields.
func ResolveForPeer(global Prefs, peerOverride PeerOverride) Prefs {
	p := peerOverride.merge(global)
	p.Normalize()
	return p
}
