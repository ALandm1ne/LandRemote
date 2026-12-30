package main

import (
	"encoding/hex"
	"strings"

	"landremote/internal/rendezvous"
)

// Desktop media edits preserve an omitted peer override. Explicit null
// removes it, whereas an empty string pins the policy to system default.
func parseDesktopMedia(line []byte, op string) (desktopRequest, bool) {
	type envelope struct {
		Version int    `json:"v"`
		Op      string `json:"op"`
	}
	q := desktopRequest{Version: 1, Op: op}
	switch op {
	case "list-audio-outputs":
		var msg envelope
		_, err := qtFields(line, "v", "op")
		return q, err == nil && decodeQtJSON(line, &msg) == nil && msg.Version == 1
	case "set-audio-output":
		var msg struct {
			envelope
			ID string `json:"audioOutputDeviceId"`
		}
		if _, err := qtFields(line, "v", "op", "audioOutputDeviceId"); err != nil || decodeSettings(line, &msg, "audioOutputDeviceId") != nil || msg.Version != 1 || !validOutputID(msg.ID) {
			return q, false
		}
		q.AudioOutputDeviceID = msg.ID
	case "set-media-prefs":
		var msg struct {
			envelope
			peerMediaConfig
			DeviceID string `json:"deviceId"`
			ID       string `json:"id"`
			HDR      *bool  `json:"hdr"`
		}
		if err := decodeSettings(line, &msg, mediaFields...); err != nil || msg.Version != 1 || validatePeerMediaConfig(msg.peerMediaConfig) != nil {
			return q, false
		}
		id := msg.DeviceID
		if msg.ID != "" {
			if id != "" {
				return q, false
			}
			id = msg.ID
		}
		_, err := hex.DecodeString(id)
		allowed := append([]string{"v", "op", "deviceId", "id", "videoCodec", "chroma444", "hdr", "audioOutputDeviceId"}, mediaFields...)
		fields, fieldErr := qtFieldsWithNullable(line, []string{"audioOutputDeviceId"}, allowed...)
		if fieldErr != nil {
			return q, false
		}
		_, q.OutputPresent = fields["audioOutputDeviceId"]
		if raw, present := fields["videoCodec"]; present {
			if string(raw) == "null" {
				return q, false
			}
			if msg.VideoCodec == "" {
				msg.VideoCodec = rendezvous.VideoCodecAuto
			}
		}
		if raw, present := fields["chroma444"]; present {
			if string(raw) == "null" {
				return q, false
			}
			msg.chroma444Present = true
		}
		if msg.HDR != nil {
			msg.peerMediaConfig.HDR, msg.hdrPresent = *msg.HDR, true
		}
		q.MediaPrefs, q.DeviceID = msg.peerMediaConfig, id
		return q, err == nil && len(id) == 64 && strings.ToLower(id) == id
	case "set-audio-volume":
		var msg struct {
			envelope
			Volume int `json:"volume"`
		}
		if _, err := qtFields(line, "v", "op", "volume"); err != nil || decodeSettings(line, &msg, "volume") != nil || msg.Version != 1 || msg.Volume < 0 || msg.Volume > 100 {
			return q, false
		}
		q.Volume = msg.Volume
	default:
		return q, false
	}
	return q, true
}

func (b *desktopBridge) handleAudioPreference(q desktopRequest) (bool, error) {
	switch q.Op {
	case "list-audio-outputs":
		return true, nil
	case "set-audio-output":
		if b.model != nil {
			return true, b.model.setGlobalOutput(q.AudioOutputDeviceID)
		}
		return true, b.updateUI(func(c *controllerUIConfig) { c.AudioOutputDeviceID = q.AudioOutputDeviceID })
	case "set-audio-volume":
		if b.model != nil {
			return true, b.model.setAudioVolume(q.Volume)
		}
		return true, b.updateUI(func(c *controllerUIConfig) { c.AudioVolume = q.Volume })
	default:
		return false, nil
	}
}

func (b *desktopBridge) scheduleAudioOutputs(force bool) {
	if b.model != nil {
		b.model.scheduleOutputRefresh(force)
	} else {
		b.outputs.schedule(force, nil)
	}
}

func (b *desktopBridge) readAudioOutputs(reply *desktopReply, ui controllerUIConfig) {
	// The legacy bridge can only describe receiver preferences. Do not
	// infer host authorization or a completed stop from an output device.
	audio := unavailableAudio()
	reply.HostAudio = &audio
	reply.AudioVolume = ui.AudioVolume
	reply.AudioOutputDeviceID = ui.AudioOutputDeviceID
	s := audioOutputState{RequestedID: ui.AudioOutputDeviceID}
	list := b.outputs.snapshot()
	if m := b.model; m != nil {
		m.mu.Lock()
		if m.viewer != nil {
			s = m.viewer.output
		}
		list = m.outputs.snapshot()
		m.mu.Unlock()
	}
	reply.AudioOutputsSupported, reply.AudioOutputs, reply.AudioOutputError = list.Supported, list.Devices, list.Error
	reply.AudioOutputState = list.describe(s)
}
