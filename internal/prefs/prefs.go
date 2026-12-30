package prefs

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Prefs struct {
	ViewerShortcuts      ViewerShortcuts `json:"viewerShortcuts"`
	ExperimentalFeatures bool            `json:"experimentalFeatures"`
	Media                MediaPrefs      `json:"media"`
	Viewport             ViewportPrefs   `json:"viewport"`
	Audio                AudioPrefs      `json:"audio"`
	Display              DisplayPrefs    `json:"display"`
	Transfer             TransferPrefs   `json:"transfer"`
}

type MediaPrefs struct {
	QualityPreset string `json:"qualityPreset"`
	BitrateMbps   int    `json:"bitrateMbps"` // 0 selects automatic rate control
	FPSCap        int    `json:"fpsCap"`      // 0 selects automatic frame rate
	Codec         string `json:"codec"`
	EncoderMode   string `json:"encoderMode"`
	Chroma444     bool   `json:"chroma444"`
	HDR           bool   `json:"hdr"`
}

type ScaleMode string

const (
	ScaleFit        ScaleMode = "fit"
	ScaleActual1To1 ScaleMode = "actual_1to1"
	ScaleFill       ScaleMode = "fill"
)

// WindowRect is in physical work-area pixels. The renderer clamps the
// nonempty rectangle to the current monitor and minimum window size.
type WindowRect struct {
	X      int32 `json:"x"`
	Y      int32 `json:"y"`
	Width  int32 `json:"width"`
	Height int32 `json:"height"`
}

func (r WindowRect) valid() bool { return r.Width > 0 && r.Height > 0 }

type ViewportPrefs struct {
	ScaleMode            ScaleMode   `json:"scaleMode"`
	DefaultWindowed      bool        `json:"defaultWindowed"`
	EdgePanEnabled       bool        `json:"edgePanEnabled"`
	RememberWindowBounds bool        `json:"rememberWindowBounds"`
	SavedWindowRect      *WindowRect `json:"savedWindowRect,omitempty"`
}

type AudioPrefs struct {
	Volume          int    `json:"volume"`
	Muted           bool   `json:"muted"`
	JitterMode      string `json:"jitterMode"`
	OpusBitrateKbps int    `json:"opusBitrateKbps"`
	OutputDeviceID  string `json:"outputDeviceId"`
}

// ResolutionMode and DPIMode use "follow_controller" to follow the client.
// Preserve custom modes and restoration intent when importing legacy peers.
type DisplayPrefs struct {
	SuperScreenOnConnect bool           `json:"superScreenOnConnect"`
	ResolutionMode       string         `json:"resolutionMode"`
	CustomWidth          int            `json:"customWidth,omitempty"`
	CustomHeight         int            `json:"customHeight,omitempty"`
	RefreshHz            int            `json:"refreshHz,omitempty"`
	DPIMode              string         `json:"dpiMode"`
	CustomDPIPercent     int            `json:"customDpiPercent,omitempty"`
	DPIByResolution      map[string]int `json:"dpiByResolution,omitempty"`
	RestoreOnDisconnect  bool           `json:"restoreOnDisconnect"`
}

type TransferPrefs struct {
	ConflictPolicy  string `json:"conflictPolicy"`
	ClipboardSync   bool   `json:"clipboardSync"`
	FileDropEnabled bool   `json:"fileDropEnabled"`
}

// Defaults is the starting point for a missing file or partial global object.
// False and zero are meaningful settings, so Normalize never infers omission.
func Defaults() Prefs {
	return Prefs{
		ViewerShortcuts: DefaultViewerShortcuts(),
		Media:           MediaPrefs{QualityPreset: "auto", Codec: "auto", EncoderMode: "auto"},
		Viewport:        ViewportPrefs{ScaleMode: ScaleFit, DefaultWindowed: true, RememberWindowBounds: true},
		Audio:           AudioPrefs{Volume: 100, JitterMode: "balanced", OpusBitrateKbps: 128},
		Display:         DisplayPrefs{ResolutionMode: "keep", DPIMode: "keep", RestoreOnDisconnect: true},
		Transfer:        TransferPrefs{ConflictPolicy: "rename", ClipboardSync: true, FileDropEnabled: true},
	}
}

func (m ScaleMode) valid() bool {
	return m == ScaleFit || m == ScaleActual1To1 || m == ScaleFill
}

func validSize(w, h int) bool {
	return w >= 640 && w <= 16384 && h >= 480 && h <= 16384
}

func validDPI(dpi int) bool {
	switch dpi {
	case 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500:
		return true
	}
	return false
}

func validResolution(key string) bool {
	a, b, ok := strings.Cut(key, "x")
	w, errW := strconv.Atoi(a)
	h, errH := strconv.Atoi(b)
	return ok && errW == nil && errH == nil && validSize(w, h) &&
		strconv.Itoa(w) == a && strconv.Itoa(h) == b
}

func (d *DisplayPrefs) normalize() {
	if !validSize(d.CustomWidth, d.CustomHeight) {
		d.CustomWidth, d.CustomHeight = 0, 0
	}
	switch d.ResolutionMode {
	case "keep", "follow_controller":
	case "custom":
		if d.CustomWidth == 0 {
			d.ResolutionMode = "keep"
		}
	default:
		d.ResolutionMode = "keep"
	}
	if d.RefreshHz < 24 || d.RefreshHz > 1000 {
		d.RefreshHz = 0
	}
	if !validDPI(d.CustomDPIPercent) {
		d.CustomDPIPercent = 0
	}
	d.DPIByResolution = maps.Clone(d.DPIByResolution)
	maps.DeleteFunc(d.DPIByResolution, func(key string, dpi int) bool {
		return !validResolution(key) || !validDPI(dpi)
	})
	switch d.DPIMode {
	case "keep", "recommended", "follow_controller":
	case "custom":
		if d.CustomDPIPercent == 0 && len(d.DPIByResolution) == 0 {
			d.DPIMode = "keep"
		}
	default:
		d.DPIMode = "keep"
	}
}

// Normalize makes a complete preference set safe to consume. Invalid display
// requests fall back to keeping the host's current settings.
func (p *Prefs) Normalize() {
	p.ViewerShortcuts.repair()
	m := &p.Media
	switch m.QualityPreset {
	case "auto", "low", "balanced", "high", "custom":
	default:
		m.QualityPreset = "auto"
	}
	m.BitrateMbps = min(300, max(0, m.BitrateMbps))
	m.FPSCap = min(240, max(0, m.FPSCap))
	if m.FPSCap > 0 && m.FPSCap < 15 {
		m.FPSCap = 15
	}
	switch m.Codec {
	case "auto", "h264", "hevc", "av1":
	default:
		m.Codec = "auto"
	}
	switch m.EncoderMode {
	case "auto", "hardware", "software":
	default:
		m.EncoderMode = "auto"
	}

	v := &p.Viewport
	if !v.ScaleMode.valid() {
		*v = Defaults().Viewport
	}
	if r := v.SavedWindowRect; r != nil {
		if !v.RememberWindowBounds || !r.valid() {
			v.SavedWindowRect = nil
		} else {
			rect := *r
			v.SavedWindowRect = &rect
		}
	}

	a := &p.Audio
	a.Volume = min(100, max(0, a.Volume))
	switch a.JitterMode {
	case "low", "balanced", "smooth":
	default:
		a.JitterMode = "balanced"
	}
	switch a.OpusBitrateKbps {
	case 0, 64, 96, 128, 192, 256, 320, 510:
	default:
		a.OpusBitrateKbps = 128
	}
	if len(a.OutputDeviceID) > 512 || !utf8.ValidString(a.OutputDeviceID) || strings.ContainsRune(a.OutputDeviceID, 0) {
		a.OutputDeviceID = ""
	}
	p.Display.normalize()
	switch p.Transfer.ConflictPolicy {
	case "rename", "overwrite", "skip":
	default:
		p.Transfer.ConflictPolicy = "rename"
	}
}

// Validate rejects noncanonical settings for callers that must not silently
// change user requests (including the legacy import path).
func (p Prefs) Validate() error {
	if err := p.ViewerShortcuts.Validate(); err != nil {
		return err
	}
	n := p
	n.Normalize()
	switch {
	case p.Media != n.Media:
		return errors.New("prefs: invalid media settings")
	case !reflect.DeepEqual(p.Viewport, n.Viewport):
		return errors.New("prefs: invalid viewport settings")
	case p.Audio != n.Audio:
		return errors.New("prefs: invalid audio settings")
	case !reflect.DeepEqual(p.Display, n.Display):
		return errors.New("prefs: invalid display settings")
	case p.Transfer != n.Transfer:
		return errors.New("prefs: invalid transfer settings")
	}
	return nil
}

// LoadExisting reports a missing file and never repairs a damaged one. This
// lets a caller migrate only on first write and cancel before publication.
func (s *Store) LoadExisting() (Config, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	snapshot, err := s.openSnapshot(false)
	if err != nil {
		return Config{}, err
	}
	defer snapshot.dir.Close()
	if snapshot.original.info == nil {
		return Config{}, &os.PathError{Op: "open", Path: s.path, Err: os.ErrNotExist}
	}
	return decodeEditable(snapshot.original.data)
}

func decodeEditable(data []byte) (Config, error) {
	c, err := decode(data)
	if err == nil {
		err = checkEditable(data)
	}
	if err != nil && !errors.Is(err, ErrVersion) {
		return Config{}, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return c, err
}
