package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

type audioSection struct {
	index int
	mid   string
	pt    webrtc.PayloadType
}

func audioDirection(attrs []sdp.Attribute, fallback string) (string, bool) {
	var direction string
	for _, a := range attrs {
		if webrtc.NewRTPTransceiverDirection(a.Key) == webrtc.RTPTransceiverDirectionUnknown {
			continue
		}
		if direction != "" || a.Value != "" {
			return "", false
		}
		direction = a.Key
	}
	if direction == "" {
		direction = fallback
	}
	return direction, true
}

// Inspect rtpmap within this section only. A codec found elsewhere in a
// bundled SDP cannot prove that the audio m-line offers that payload type.
func opusPayload(m *sdp.MediaDescription) (webrtc.PayloadType, bool) {
	formats := make(map[string]bool)
	for _, f := range m.MediaName.Formats {
		n, err := strconv.ParseUint(f, 10, 7)
		if _, duplicate := formats[f]; duplicate || err != nil || strconv.FormatUint(n, 10) != f {
			return 0, false
		}
		formats[f] = false
	}
	var pt webrtc.PayloadType
	var found bool
	for _, a := range m.Attributes {
		if a.Key != "rtpmap" {
			continue
		}
		v := strings.Fields(a.Value)
		if len(v) != 2 {
			return 0, false
		}
		if seen, listed := formats[v[0]]; !listed || seen {
			return 0, false
		}
		formats[v[0]] = true
		if strings.EqualFold(v[1], "opus/48000/2") {
			if found {
				return 0, false
			}
			n, _ := strconv.Atoi(v[0])
			pt, found = webrtc.PayloadType(n), true
		}
	}
	return pt, found
}

func parseAudioSection(raw string, offer bool) (audioSection, bool) {
	var desc sdp.SessionDescription
	if desc.UnmarshalString(raw) != nil {
		return audioSection{}, false
	}
	session, ok := audioDirection(desc.Attributes, "sendrecv")
	if !ok {
		return audioSection{}, false
	}
	var section audioSection
	mids := make(map[string]bool)
	for i, m := range desc.MediaDescriptions {
		var mid string
		for _, a := range m.Attributes {
			if a.Key == "mid" {
				if mid != "" || a.Value == "" || strings.ContainsAny(a.Value, " \t\r\n") || mids[a.Value] {
					return audioSection{}, false
				}
				mid = a.Value
				mids[mid] = true
			}
		}
		if m.MediaName.Media != "audio" {
			continue
		}
		port := m.MediaName.Port
		if section.mid != "" || mid == "" || port.Value <= 0 || port.Value > 65535 || port.Range != nil || !slices.Contains(m.MediaName.Protos, "RTP") {
			return audioSection{}, false
		}
		direction, ok := audioDirection(m.Attributes, session)
		if !ok || (offer && direction != "recvonly" && direction != "sendrecv") || (!offer && direction != "sendonly") {
			return audioSection{}, false
		}
		pt, ok := opusPayload(m)
		if !ok {
			return audioSection{}, false
		}
		section = audioSection{i, mid, pt}
	}
	return section, section.mid != ""
}

func hostAudioOffer(raw string) (audioSection, bool) {
	return parseAudioSection(raw, true)
}

func negotiatedAudio(offer, answer *webrtc.SessionDescription) (audioSection, bool) {
	if offer == nil || answer == nil || offer.Type != webrtc.SDPTypeOffer || answer.Type != webrtc.SDPTypeAnswer {
		return audioSection{}, false
	}
	remote, offered := hostAudioOffer(offer.SDP)
	local, accepted := parseAudioSection(answer.SDP, false)
	return remote, offered && accepted && remote == local
}

func validAudioDescriptions(offer, answer *webrtc.SessionDescription) bool {
	_, ok := negotiatedAudio(offer, answer)
	return ok
}

// Pion promotes a sendonly transceiver to sendrecv for a sendrecv offer,
// and can create a receiver even without a local track. Narrow the signed,
// already checked offer for Pion so neither case opens a reverse audio path.
func hostRemoteOffer(raw string, send bool) webrtc.SessionDescription {
	offer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: raw}
	var desc sdp.SessionDescription
	if desc.UnmarshalString(raw) != nil {
		return offer // SetRemoteDescription rejects the malformed SDP.
	}
	direction := "inactive"
	if send {
		direction = "recvonly"
	}
	changed := false
	for _, m := range desc.MediaDescriptions {
		if m.MediaName.Media != "audio" {
			continue
		}
		if d, ok := audioDirection(m.Attributes, ""); ok && d == direction {
			continue
		}
		m.Attributes = slices.DeleteFunc(m.Attributes, func(a sdp.Attribute) bool {
			return webrtc.NewRTPTransceiverDirection(a.Key) != webrtc.RTPTransceiverDirectionUnknown
		})
		m.WithPropertyAttribute(direction)
		changed = true
	}
	if changed {
		b, err := desc.Marshal()
		if err != nil {
			return webrtc.SessionDescription{}
		}
		offer.SDP = string(b)
	}
	return offer
}

var errAudioBinding = errors.New("audio: no unique active track binding")

// Each track belongs to one peer connection. Once lost, its binding can
// never become usable again, even if Pion tries to rebind the same track.
type audioBinding struct {
	mu         sync.Mutex
	generation uint64
	expected   audioSection
	confirmed  bool
	pending    chan struct{}
	id         string
	codec      webrtc.RTPCodecParameters
	lost       bool
	revoke     func()
}

func (b *audioBinding) signalLocked() {
	if b.pending != nil {
		close(b.pending)
		b.pending = nil
	}
}

func (b *audioBinding) invalidate() {
	b.mu.Lock()
	if b.lost {
		b.mu.Unlock()
		return
	}
	b.lost = true
	b.signalLocked()
	revoke := b.revoke
	b.mu.Unlock()
	if revoke != nil {
		revoke()
	}
}

func (t *audioTrack) expectBinding(generation uint64, spec audioSection) {
	b := &t.binding
	b.mu.Lock()
	if generation == 0 || spec.mid == "" || b.generation != 0 || b.id != "" || b.lost {
		b.mu.Unlock()
		b.invalidate()
		return
	}
	b.generation, b.expected, b.pending = generation, spec, make(chan struct{})
	b.mu.Unlock()
}

func (t *audioTrack) onBindingLoss(revoke func()) {
	b := &t.binding
	b.mu.Lock()
	b.revoke = revoke
	lost := b.lost
	b.mu.Unlock()
	if lost {
		revoke()
	}
}

func (t *audioTrack) confirmBindingSDP(offer, answer *webrtc.SessionDescription) bool {
	spec, ok := negotiatedAudio(offer, answer)
	b := &t.binding
	b.mu.Lock()
	ok = ok && !b.lost && spec == b.expected
	b.confirmed = ok
	b.mu.Unlock()
	if !ok {
		b.invalidate()
	}
	return ok
}

func (t *audioTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	b := &t.binding
	b.mu.Lock()
	// Never add a second destination, even transiently. Before the first
	// successful Bind no writer has access to the underlying track.
	if b.id != "" || b.lost {
		b.mu.Unlock()
		b.invalidate()
		return webrtc.RTPCodecParameters{}, errAudioBinding
	}
	codec, err := t.TrackLocalStaticRTP.Bind(ctx)
	valid := err == nil && ctx.ID() != "" && ctx.WriteStream() != nil && strings.EqualFold(codec.MimeType, opus.MimeType) &&
		codec.ClockRate == opus.ClockRate && codec.Channels == opus.Channels &&
		(b.generation == 0 || codec.PayloadType == b.expected.pt)
	if valid {
		b.id, b.codec = ctx.ID(), codec
		b.signalLocked()
	}
	b.mu.Unlock()
	if !valid {
		b.invalidate()
	}
	return codec, err
}

func (t *audioTrack) Unbind(ctx webrtc.TrackLocalContext) error {
	// Pion may wait on a blocked write. Stop admission before that wait.
	b := &t.binding
	b.invalidate()
	err := t.TrackLocalStaticRTP.Unbind(ctx)
	if err == nil {
		b.mu.Lock()
		b.id, b.codec = "", webrtc.RTPCodecParameters{}
		b.mu.Unlock()
	}
	return err
}

func (t *audioTrack) bound(generation uint64) bool {
	b := &t.binding
	b.mu.Lock()
	defer b.mu.Unlock()
	return generation != 0 && generation == b.generation && !b.lost && b.confirmed && b.id != "" && b.codec.PayloadType == b.expected.pt
}

func (t *audioTrack) awaitBinding(ctx context.Context, generation uint64, tx *webrtc.RTPSender, path *webrtc.DTLSTransport) bool {
	b := &t.binding
	b.mu.Lock()
	pending := b.pending
	b.mu.Unlock()
	if pending != nil {
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
			b.invalidate()
			return false
		case <-pending:
		}
	}
	if ctx.Err() != nil || tx == nil || path == nil || tx.Track() != t || tx.Transport() != path || !t.bound(generation) {
		b.invalidate()
		return false
	}
	return true
}

func (b *audioBinding) writable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.lost && b.id != "" && (b.generation == 0 || b.confirmed && b.codec.PayloadType == b.expected.pt)
}

func (t *audioTrack) WriteRTP(p *rtp.Packet) error {
	if !t.binding.writable() {
		return errAudioBinding
	}
	if err := t.TrackLocalStaticRTP.WriteRTP(p); err != nil {
		return err
	}
	// StaticRTP also returns nil for a now-empty binding list.
	if !t.binding.writable() {
		return errAudioBinding
	}
	return nil
}
