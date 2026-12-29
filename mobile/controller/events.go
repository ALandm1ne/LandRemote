// Package controller is the gomobile boundary. The native proxy should
// hold a weak reference to its view and copy callback buffers synchronously.
package controller

import (
	"encoding/json"
	"strconv"

	"landremote/internal/clientcore"
)

func decimal(v uint64) string { return strconv.FormatUint(v, 10) }

func (s *videoSink) controlEvent(v clientcore.ControlEvent) {
	c := s.owner
	// A background fence suppresses frames and challenges. Still deliver
	// the final outcome to the owner before its sink is detached.
	var e Events
	if v.Phase == "revoked" || v.Event == "text_state" && (v.Phase == "unknown" || v.Phase == "cancelled") {
		e = c.acquire(nil)
	} else {
		e = c.acquire(s)
	}
	if e == nil {
		return
	}
	defer c.release()
	m := map[string]any{"event": v.Event, "epoch": decimal(v.Epoch)}
	if v.Phase != "" {
		m["phase"] = v.Phase
	}
	if v.Reason != "" {
		m["reason"] = v.Reason
	}
	g := v.Geometry
	switch v.Event {
	case "control_state":
		m["textEnabled"] = v.Text
	case "frame_geometry":
		m["configId"] = v.ConfigID
		m["auSeq"] = decimal(v.AUSeq)
		m["geometryRevision"] = decimal(v.Epoch)
		m["provisional"] = v.Provisional
		m["captureX"], m["captureY"], m["captureW"], m["captureH"] = g.CaptureX, g.CaptureY, g.CaptureW, g.CaptureH
		m["encodedW"], m["encodedH"] = g.EncodedW, g.EncodedH
		m["videoX"], m["videoY"], m["videoW"], m["videoH"] = g.VideoX, g.VideoY, g.VideoW, g.VideoH
		fallthrough
	case "source_state":
		m["sourceRevision"], m["displayRevision"] = decimal(g.SourceRevision), decimal(g.DisplayRevision)
	case "foreground_challenge", "foreground_verified":
		m["challengeId"], m["presentId"], m["auSeq"] = decimal(v.ChallengeID), decimal(v.PresentID), decimal(v.AUSeq)
	case "text_state":
		m["editorGeneration"] = decimal(v.EditorGeneration)
		if v.ActionID != 0 {
			m["editRevision"], m["actionID"] = decimal(v.EditRevision), decimal(v.ActionID)
		}
	}
	raw, _ := json.Marshal(m)
	e.OnState(string(raw))
}

// Events receives callbacks without Go locks held. OnVideoAU receives a
// borrowed complete kind-31 packet. Return 0 after copying, 1 for overload,
// or 2 to stop delivery. Unknown results also stop the video stream.
type Events interface {
	OnState(stateJSON string)
	OnVideoConfig(configJSON string, budgetJSON string)
	OnVideoAU(packet []byte) int32
	OnError(code string, message string)
}

// AudioEvents is an optional additive callback sink for negotiated Opus audio
// frames. Packet layout is [seq:uint16 BE][rtpTimestamp:uint32 BE][opusPayload].
// Callers must copy the packet synchronously and never block.
type AudioEvents interface {
	OnAudioConfig(configJSON string)
	OnAudioPacket(packet []byte)
}

// SetAudioEvents registers or clears the optional audio callback sink without
// changing the NewClientWithSecrets constructor signature.
func (c *Client) SetAudioEvents(events AudioEvents) {
	c.mu.Lock()
	c.audioEvents = events
	ports := c.ports
	c.mu.Unlock()
	if ports != nil {
		ports.setAudioEvents(events)
	}
}

// Acquire the strong reference and a drain ticket in one critical section.
// No callback may acquire a ticket after Close fences the client.
func (c *Client) acquire(s *videoSink) Events {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || s != nil && (s != c.sink || s.stopped || !c.foreground) {
		return nil
	}
	c.callbacks++
	return c.events
}

func (c *Client) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callbacks--
	if c.callbacks == 0 && c.closing {
		close(c.drained)
	}
}

func (c *Client) notify() {
	if e := c.acquire(nil); e != nil {
		defer c.release()
		e.OnState(c.status())
	}
}
