package prefs

import (
	"bytes"
	"encoding/json"
	"errors"
)

// FromLegacyPeerPrefsJSON combines the flat peer-transfer, peer-media and
// peer-display files, in any order. Omit missing files. A device snapshot may
// also supply the five media fields inside mediaPrefs. Unspecified fields
// remain inherited. The error result explicitly disables both sharing paths.
func FromLegacyPeerPrefsJSON(files ...[]byte) (PeerOverride, error) {
	closed := PeerOverride{Transfer: TransferOverride{ClipboardSync: new(false), FileDropEnabled: new(false)}}
	var old struct {
		DisplayOverride
		legacyMedia
		MediaPrefs *struct {
			legacyMedia
			Output json.RawMessage `json:"audioOutputDeviceId"`
		} `json:"mediaPrefs"`
		ClipboardSync sharingFlag `json:"clipboardSync"`
		FileTransfer  sharingFlag `json:"fileTransfer"`
		AudioVolume   *int        `json:"audioVolume"`
		AudioMuted    *bool       `json:"audioMuted"`
	}
	for _, data := range files {
		data = bytes.TrimSpace(data)
		if len(data) == 0 || data[0] != '{' || !ValidJSONUnicode(data) {
			return closed, ErrCorrupt
		}
		if err := json.Unmarshal(data, &old); err != nil {
			return closed, err
		}
	}
	media := old.legacyMedia
	if old.MediaPrefs != nil {
		// A v1 snapshot keeps the endpoint beside mediaPrefs. Only an
		// omitted nested field inherits it. An explicit null clears it.
		media = old.MediaPrefs.legacyMedia
		media.AudioOutputDeviceID = old.AudioOutputDeviceID
		if raw := old.MediaPrefs.Output; raw != nil {
			if err := json.Unmarshal(raw, &media.AudioOutputDeviceID); err != nil {
				return closed, err
			}
		}
	}
	if m := media.EncoderMode; m != nil && *m != "auto" && *m != "software" {
		return closed, errors.New("prefs: unknown legacy encoder mode")
	}
	o := PeerOverride{
		Media: MediaOverride{BitrateMbps: media.BitrateMbps, FPSCap: media.FPSCap, EncoderMode: media.EncoderMode},
		Audio: AudioOverride{
			Volume: old.AudioVolume, Muted: old.AudioMuted, OutputDeviceID: media.AudioOutputDeviceID,
			OpusBitrateKbps: media.AudioBitrateKbps, JitterMode: media.AudioJitterMode,
		},
		Display:  old.DisplayOverride,
		Transfer: TransferOverride{ClipboardSync: old.ClipboardSync.value, FileDropEnabled: old.FileTransfer.value},
	}
	if err := o.merge(Defaults()).Validate(); err != nil {
		return closed, err
	}
	return o, nil
}

// The first five fields are the v1 Qt bridge contract. The device ID is
// persisted separately and must stay absent from ToQtBridgeJSON.
type legacyMedia struct {
	BitrateMbps         *int    `json:"bitrateMbps"`
	FPSCap              *int    `json:"fpsCap"`
	EncoderMode         *string `json:"encoderMode"`
	AudioBitrateKbps    *int    `json:"audioBitrateKbps"`
	AudioJitterMode     *string `json:"audioJitterMode"`
	AudioOutputDeviceID *string `json:"audioOutputDeviceId,omitempty"`
}

// FromLegacyControllerAudioJSON imports only the session settings that used
// to live alongside desktop shell state.
func FromLegacyControllerAudioJSON(data []byte) (AudioOverride, error) {
	var old struct {
		Volume         *int    `json:"audioVolume"`
		OutputDeviceID *string `json:"audioOutputDeviceId"`
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !ValidJSONUnicode(data) {
		return AudioOverride{}, ErrCorrupt
	}
	if err := json.Unmarshal(data, &old); err != nil {
		return AudioOverride{}, err
	}
	a := AudioOverride{Volume: old.Volume, OutputDeviceID: old.OutputDeviceID}
	if err := (PeerOverride{Audio: a}).merge(Defaults()).Validate(); err != nil {
		return AudioOverride{}, err
	}
	return a, nil
}

// ToQtBridgeJSON returns the mediaPrefs object consumed by Bridge::setMediaPrefs.
// Hardware preference falls back to automatic selection on v1. New format
// opt-ins must be negotiated separately.
func ToQtBridgeJSON(p Prefs) ([]byte, error) {
	p.Normalize()
	if p.Media.EncoderMode == "hardware" {
		p.Media.EncoderMode = "auto"
	}
	return json.Marshal(legacyMedia{
		BitrateMbps:      &p.Media.BitrateMbps,
		FPSCap:           &p.Media.FPSCap,
		EncoderMode:      &p.Media.EncoderMode,
		AudioBitrateKbps: &p.Audio.OpusBitrateKbps,
		AudioJitterMode:  &p.Audio.JitterMode,
	})
}
