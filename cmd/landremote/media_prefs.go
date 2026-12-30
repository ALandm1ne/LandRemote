package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"

	"landremote/internal/audio"
	"landremote/internal/prefs"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

type peerMediaConfig struct {
	VideoCodec          string `json:"videoCodec,omitempty"`
	Chroma444           bool   `json:"chroma444,omitempty"`
	chroma444Present    bool   // distinguishes explicit false from a v1 replacement
	HDR                 bool   `json:"-"` // desktopDevice.mediaPrefs has an exact v1 key count
	hdrPresent          bool
	AudioOutputDeviceID *string `json:"audioOutputDeviceId,omitempty"`
	BitrateMbps         uint32  `json:"bitrateMbps"`
	FPSCap              uint32  `json:"fpsCap"`
	EncoderMode         string  `json:"encoderMode"`
	AudioBitrateKbps    uint32  `json:"audioBitrateKbps"`
	AudioJitterMode     string  `json:"audioJitterMode"`
}

func defaultPeerMediaConfig() peerMediaConfig {
	return peerMediaConfig{EncoderMode: "auto", AudioBitrateKbps: 128, AudioJitterMode: "balanced"}
}
func validAudioRate(k uint32) bool {
	switch k {
	case 0, 64, 96, 128, 192, 256, 320, 510:
		return true
	default:
		return false
	}
}
func validatePeerMediaConfig(c peerMediaConfig) error {
	if c.AudioOutputDeviceID != nil && !validOutputID(*c.AudioOutputDeviceID) {
		return fmt.Errorf("invalid audio output device")
	}
	codec, known := rendezvous.NormalizeVideoCodec(c.VideoCodec)
	if c.VideoCodec != "" && (!known || c.VideoCodec != codec) {
		return fmt.Errorf("unknown videoCodec %q", c.VideoCodec)
	}
	_, validMode := winmedia.ParseEncoderMode(c.EncoderMode)
	switch {
	case c.BitrateMbps > winmedia.MaxUserBitrateMbps:
		return fmt.Errorf("bitrateMbps must be 0..300")
	case !winmedia.ValidFPSCap(c.FPSCap):
		return fmt.Errorf("fpsCap must be 0 or 15..240")
	case !validMode:
		return fmt.Errorf("unknown encoderMode %q", c.EncoderMode)
	case !validAudioRate(c.AudioBitrateKbps):
		return fmt.Errorf("unsupported audioBitrateKbps %d", c.AudioBitrateKbps)
	}
	if _, ok := audio.JitterPolicyConfig(c.AudioJitterMode); !ok {
		return fmt.Errorf("unknown audioJitterMode %q", c.AudioJitterMode)
	}
	return nil
}

type controllerUIConfig struct {
	ViewerShortcuts      prefs.ViewerShortcuts `json:"viewerShortcuts"`
	ExperimentalFeatures bool                  `json:"experimentalFeatures"`
	AudioOutputDeviceID  string                `json:"audioOutputDeviceId,omitempty"`
	ThemeMode            string                `json:"themeMode,omitempty"`
	CloseModeConfigured  bool                  `json:"closeModeConfigured,omitempty"`
	AudioVolume          int                   `json:"audioVolume"`
	HudVisible           bool                  `json:"hudVisible"`
	HudExpanded          bool                  `json:"hudExpanded"`
	HudPosX              float64               `json:"hudPosX"`
	HudPosY              float64               `json:"hudPosY"`
}

func defaultControllerUIConfig() controllerUIConfig {
	return controllerUIConfig{ViewerShortcuts: prefs.DefaultViewerShortcuts(), ThemeMode: "light", AudioVolume: 100, HudVisible: true, HudPosX: -1, HudPosY: -1}
}
func validateControllerUI(c controllerUIConfig) error {
	if !validOutputID(c.AudioOutputDeviceID) {
		return fmt.Errorf("invalid audio output device")
	}
	if c.ThemeMode != "" && c.ThemeMode != "light" && c.ThemeMode != "dark" {
		return fmt.Errorf("unknown themeMode %q", c.ThemeMode)
	}
	if c.AudioVolume < 0 || c.AudioVolume > 100 {
		return fmt.Errorf("audio volume must be 0..100")
	}
	coord := func(v float64) bool { return v == -1 || v >= 0 && v <= 1 }
	if !coord(c.HudPosX) || !coord(c.HudPosY) {
		return fmt.Errorf("HUD coordinates must be -1 or in [0,1]")
	}
	return nil
}

func mediaConfig(p prefs.Prefs, o prefs.PeerOverride) peerMediaConfig {
	// Keep the implicit auto default absent on legacy JSON and Go values.
	codec := p.Media.Codec
	if codec == rendezvous.VideoCodecAuto && o.Media.Codec == nil {
		codec = ""
	}
	mode := p.Media.EncoderMode
	// The v1 bridge expresses hardware preference via auto.
	if mode == "hardware" {
		mode = "auto"
	}
	return peerMediaConfig{
		VideoCodec: codec, Chroma444: p.Media.Chroma444, HDR: p.Media.HDR,
		BitrateMbps: uint32(p.Media.BitrateMbps), FPSCap: uint32(p.Media.FPSCap), EncoderMode: mode,
		AudioBitrateKbps: uint32(p.Audio.OpusBitrateKbps), AudioJitterMode: p.Audio.JitterMode,
		AudioOutputDeviceID: o.Audio.OutputDeviceID, // nil must continue to follow global audio
	}
}

func loadPeerMediaConfig(dir, id string) (peerMediaConfig, error) {
	media, _, err := loadPeerMediaAndMetadata(dir, id)
	return media, err
}

// The workbench can project history from the same locked snapshot as media.
func loadPeerMediaAndMetadata(dir, id string) (peerMediaConfig, prefs.PeerOverride, error) {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return defaultPeerMediaConfig(), prefs.PeerOverride{}, err
	}
	c, err := k.readPrefs("media")
	if err != nil {
		return defaultPeerMediaConfig(), prefs.PeerOverride{}, err
	}
	o := c.Peers[k.id]
	return mediaConfig(c.ForPeer(k.id), o), o, nil
}

func updateMediaPrefs(dir, id string, edit func(peerMediaConfig) (peerMediaConfig, error)) (peerMediaConfig, error) {
	return updateMediaPrefsIf(dir, id, nil, edit)
}

// allowed runs under the writer lease before editing and again before
// publication. It must not acquire the tray or viewer locks.
func updateMediaPrefsIf(dir, id string, allowed func() bool, edit func(peerMediaConfig) (peerMediaConfig, error)) (peerMediaConfig, error) {
	return changeMediaPrefs(dir, id, "media", allowed, edit)
}

func savePeerMediaConfig(dir, id string, c peerMediaConfig) error {
	_, err := changeMediaPrefs(dir, id, "", nil, func(peerMediaConfig) (peerMediaConfig, error) { return c, nil })
	return err
}

func changeMediaPrefs(dir, id, required string, allowed func() bool, edit func(peerMediaConfig) (peerMediaConfig, error)) (peerMediaConfig, error) {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return defaultPeerMediaConfig(), err
	}
	result := defaultPeerMediaConfig()
	err = k.updatePrefs(required, allowed, func(o *prefs.PeerOverride, p prefs.Prefs) error {
		old := mediaConfig(p, *o)
		// In-place edits can clear either switch. Older callers replacing
		// the whole value omit newer fields. Merge under the store lock.
		old.chroma444Present, old.hdrPresent = true, true
		c, err := edit(old)
		if err != nil {
			return err
		}
		if err := validatePeerMediaConfig(c); err != nil {
			return err
		}
		// A partial edit must not pin the current values of inherited fields.
		replace := required == "" || required == "media-wire"
		if c.VideoCodec != "" {
			setOverride(&o.Media.Codec, p.Media.Codec, c.VideoCodec, replace)
		}
		if c.chroma444Present || c.Chroma444 {
			setOverride(&o.Media.Chroma444, old.Chroma444, c.Chroma444, replace)
		}
		if c.hdrPresent || c.HDR {
			setOverride(&o.Media.HDR, old.HDR, c.HDR, replace)
		}
		setOverride(&o.Media.BitrateMbps, int(old.BitrateMbps), int(c.BitrateMbps), replace)
		setOverride(&o.Media.FPSCap, int(old.FPSCap), int(c.FPSCap), replace)
		setOverride(&o.Media.EncoderMode, old.EncoderMode, c.EncoderMode, replace)
		setOverride(&o.Audio.OpusBitrateKbps, int(old.AudioBitrateKbps), int(c.AudioBitrateKbps), replace)
		setOverride(&o.Audio.JitterMode, old.AudioJitterMode, c.AudioJitterMode, replace)
		output := prefs.TriStatePatch[string]{Action: prefs.PatchInherit}
		if c.AudioOutputDeviceID != nil {
			output = prefs.Set(*c.AudioOutputDeviceID)
		}
		if err := output.Apply(&o.Audio.OutputDeviceID); err != nil {
			return err
		}
		result = mediaConfig(prefs.ResolveForPeer(p, *o), *o)
		return nil
	})
	return result, err
}

// Keep desktop-only fields separate on disk without changing the Go or wire
// representation used by the tray and viewer.
type controllerShell struct {
	ThemeMode           string  `json:"themeMode,omitempty"`
	CloseModeConfigured bool    `json:"closeModeConfigured,omitempty"`
	HudVisible          bool    `json:"hudVisible"`
	HudExpanded         bool    `json:"hudExpanded"`
	HudPosX             float64 `json:"hudPosX"`
	HudPosY             float64 `json:"hudPosY"`
}

func (c controllerUIConfig) shell() controllerShell {
	return controllerShell{c.ThemeMode, c.CloseModeConfigured, c.HudVisible, c.HudExpanded, c.HudPosX, c.HudPosY}
}

func (s *lockedPrefs) readUI() (controllerUIConfig, error) {
	c := defaultControllerUIConfig()
	shell := c.shell()
	global := s.config.Global
	raw, err := os.ReadFile(s.uiPath())
	if err == nil {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
			return c, prefs.ErrCorrupt
		}
		if err = json.Unmarshal(raw, &shell); err != nil {
			return c, err
		}
		if s.missing {
			global, err = legacyGlobal(raw)
			if err != nil {
				return c, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	c.ThemeMode, c.CloseModeConfigured = shell.ThemeMode, shell.CloseModeConfigured
	if c.ThemeMode == "" {
		c.ThemeMode = "light"
	}
	c.HudVisible, c.HudExpanded, c.HudPosX, c.HudPosY = shell.HudVisible, shell.HudExpanded, shell.HudPosX, shell.HudPosY
	c.ViewerShortcuts = global.ViewerShortcuts
	c.ExperimentalFeatures = global.ExperimentalFeatures
	c.AudioVolume, c.AudioOutputDeviceID = global.Audio.Volume, global.Audio.OutputDeviceID
	return c, validateControllerUI(c)
}

func loadControllerUIConfig(dir string) (controllerUIConfig, error) {
	return controllerUISettings(dir, nil, nil)
}

func updateControllerUI(dir string, edit func(*controllerUIConfig)) (controllerUIConfig, error) {
	return controllerUISettings(dir, nil, edit)
}

func saveControllerUIConfig(dir string, c controllerUIConfig) error {
	_, err := controllerUISettings(dir, &c, nil)
	return err
}

func controllerUISettings(dir string, replacement *controllerUIConfig, edit func(*controllerUIConfig)) (controllerUIConfig, error) {
	result := defaultControllerUIConfig()
	path, err := prefsStorePath(dir)
	if err != nil {
		return result, err
	}
	err = withLockedPrefs(path, nil, func(s *lockedPrefs) error {
		var c controllerUIConfig
		if replacement != nil {
			c = *replacement
			// Older callers replace only the settings known to them.
			if c.ViewerShortcuts == (prefs.ViewerShortcuts{}) {
				c.ViewerShortcuts = s.config.Global.ViewerShortcuts
			}
		} else {
			current, err := s.readUI()
			if err != nil {
				return err
			}
			if edit == nil {
				result = current
				return nil
			}
			c = current
			edit(&c)
		}
		if err := validateControllerUI(c); err != nil {
			return err
		}
		if s.missing {
			if err := s.importLegacy("", ""); err != nil {
				return err
			}
		}
		// Persist audio before stripping the only legacy copy from the shell.
		a := &s.config.Global.Audio
		if s.missing || replacement != nil || s.config.Global.ViewerShortcuts != c.ViewerShortcuts ||
			a.Volume != c.AudioVolume || a.OutputDeviceID != c.AudioOutputDeviceID ||
			s.config.Global.ExperimentalFeatures != c.ExperimentalFeatures {
			s.config.Global.ViewerShortcuts = c.ViewerShortcuts
			s.config.Global.ExperimentalFeatures = c.ExperimentalFeatures
			a.Volume, a.OutputDeviceID = c.AudioVolume, c.AudioOutputDeviceID
			if err := s.store.Save(s.config); err != nil {
				return err
			}
		}
		if err := writePreferenceJSON(s.uiPath(), ".controller-ui-*", c.shell()); err != nil {
			return err
		}
		result = c
		return nil
	})
	return result, err
}
