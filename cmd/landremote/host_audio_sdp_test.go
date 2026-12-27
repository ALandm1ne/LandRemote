package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Exercise the real StaticRTP Bind/Unbind and WriteRTP implementations.
type audioTestBinding struct {
	id    string
	pt    webrtc.PayloadType
	write func()
}

func (b *audioTestBinding) ID() string                                             { return b.id }
func (b *audioTestBinding) SSRC() webrtc.SSRC                                      { return 42 }
func (b *audioTestBinding) SSRCRetransmission() webrtc.SSRC                        { return 0 }
func (b *audioTestBinding) SSRCForwardErrorCorrection() webrtc.SSRC                { return 0 }
func (b *audioTestBinding) RTCPReader() interceptor.RTCPReader                     { return nil }
func (b *audioTestBinding) WriteStream() webrtc.TrackLocalWriter                   { return b }
func (b *audioTestBinding) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter { return nil }
func (b *audioTestBinding) CodecParameters() []webrtc.RTPCodecParameters {
	return []webrtc.RTPCodecParameters{{RTPCodecCapability: opus, PayloadType: b.pt}}
}
func (b *audioTestBinding) Write([]byte) (int, error) { return 0, errors.New("unexpected raw RTP") }
func (b *audioTestBinding) WriteRTP(h *rtp.Header, payload []byte) (int, error) {
	if h.SSRC != uint32(b.SSRC()) || h.PayloadType != uint8(b.pt) {
		return 0, errors.New("unexpected RTP binding")
	}
	if b.write != nil {
		b.write()
	}
	return len(payload), nil
}

func bindTestAudioTrack(t *testing.T, track *audioTrack) {
	t.Helper()
	b := &audioTestBinding{id: "packetizer", pt: 111}
	if _, err := track.Bind(b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := track.Unbind(b); err != nil {
			t.Error(err)
		}
	})
}

func TestAudioBindingRequired(t *testing.T) {
	const session = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	const media = "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=mid:1\r\na=rtpmap:111 opus/48000/2\r\n"
	const recv = "a=recvonly\r\n"
	const send = "a=sendonly\r\n"
	const off = "a=inactive\r\n"
	const offer = session + media + recv
	const answer = session + media + send
	const video = "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:0\r\na=rtpmap:96 H264/90000\r\n"
	for _, tc := range []struct {
		name, offer, answer string
		want                bool
	}{
		{"valid", offer, answer, true},
		{"media overrides", session + off + media + recv, session + recv + media + send, true},
		{"session inherited", session + recv + media, session + send + media, true},
		{"offer default", session + media, answer, true},
		{"sendrecv offer", session + media + "a=sendrecv\r\n", answer, true},
		{"session inactive", session + off + media, answer, false},
		{"media inactive", session + recv + media + off, answer, false},
		{"reverse", offer, session + media + "a=sendrecv\r\n", false},
		{"default reverse", offer, session + media, false},
		{"sendonly viewer", answer, answer, false},
		{"two directions", offer + off, answer, false},
		{"not SDP", "m=audio ", answer, false},
		{"no audio", session + video, answer, false},
		{"duplicate m-line", offer + strings.Replace(media, "mid:1", "mid:2", 1), answer, false},
		{"rejected offer", strings.Replace(offer, "audio 9", "audio 0", 1), answer, false},
		{"invalid port", strings.Replace(offer, "audio 9", "audio 65536", 1), answer, false},
		{"rejected answer", offer, strings.Replace(answer, "audio 9", "audio 0", 1), false},
		{"wrong codec", strings.Replace(offer, "opus", "PCMU", 1), answer, false},
		{"wrong rate", offer, strings.Replace(answer, "48000", "44100", 1), false},
		{"wrong channels", strings.Replace(offer, "/2", "/1", 1), answer, false},
		{"wrong PT", offer, strings.ReplaceAll(answer, "111", "112"), false},
		{"unlisted PT", strings.Replace(offer, "rtpmap:111", "rtpmap:112", 1), answer, false},
		{"conflicting rtpmap", offer + "a=rtpmap:111 PCMU/8000\r\n", answer, false},
		{"missing MID", strings.Replace(offer, "a=mid:1\r\n", "", 1), answer, false},
		{"wrong MID", offer, strings.Replace(answer, "mid:1", "mid:2", 1), false},
		{"duplicate MID", offer + "a=mid:1\r\n", answer, false},
		{"video MID reused", offer + strings.Replace(video, "mid:0", "mid:1", 1), answer + video, false},
		{"reordered", offer + video, session + video + media + send, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: tc.offer}
			a := &webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: tc.answer}
			if got := validAudioDescriptions(o, a); got != tc.want {
				t.Fatalf("negotiation = %v, want %v", got, tc.want)
			}
		})
	}

	for _, enabled := range []bool{false, true} {
		o := hostRemoteOffer(session+video+recv+media+"a=sendrecv\r\n", enabled)
		desc, err := o.Unmarshal()
		if err != nil || len(desc.MediaDescriptions) != 2 {
			t.Fatalf("invalid constrained offer: %v", err)
		}
		if d, ok := audioDirection(desc.MediaDescriptions[0].Attributes, ""); !ok || d != "recvonly" {
			t.Fatal("video direction changed")
		}
		if d, ok := audioDirection(desc.MediaDescriptions[1].Attributes, ""); !ok || (enabled && d != "recvonly") || (!enabled && d != "inactive") {
			t.Fatalf("unexpected audio direction %q", d)
		}
	}

	o := &webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}
	a := &webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}
	spec, ok := hostAudioOffer(offer)
	if !ok {
		t.Fatal("valid offer rejected")
	}
	newTrack := func(t *testing.T) *audioTrack {
		t.Helper()
		track, err := newAudioTrack()
		if err != nil {
			t.Fatal(err)
		}
		track.expectBinding(7, spec)
		return track
	}
	t.Run("actual binding", func(t *testing.T) {
		tr := newTrack(t)
		writes, revoked := 0, 0
		tr.onBindingLoss(func() { revoked++ })
		packet := &rtp.Packet{Payload: []byte{1}}
		if tr.bound(7) || !errors.Is(tr.WriteRTP(packet), errAudioBinding) {
			t.Fatal("zero bindings counted as delivery")
		}
		b := &audioTestBinding{id: "current", pt: 111, write: func() { writes++ }}
		if _, err := tr.Bind(b); err != nil {
			t.Fatal(err)
		}
		if tr.bound(7) || tr.WriteRTP(packet) == nil || writes != 0 {
			t.Fatal("accepted before final SDP")
		}
		if !tr.confirmBindingSDP(o, a) || !tr.bound(7) || tr.bound(8) {
			t.Fatal("incorrect generation")
		}
		if err := tr.WriteRTP(packet); err != nil || writes != 1 {
			t.Fatalf("missing write: %v", err)
		}
		if err := tr.Unbind(b); err != nil || revoked != 1 || tr.bound(7) || tr.WriteRTP(packet) == nil {
			t.Fatalf("unbind failed to revoke: %v", err)
		}
		if _, err := tr.Bind(b); err == nil || writes != 1 || revoked != 1 {
			t.Fatal("revived lost binding")
		}
	})
	t.Run("wrong actual PT", func(t *testing.T) {
		tr := newTrack(t)
		b := &audioTestBinding{id: "wrong", pt: 112}
		if _, err := tr.Bind(b); err != nil {
			t.Fatal(err)
		}
		defer tr.Unbind(b)
		if tr.confirmBindingSDP(o, a) || tr.bound(7) || tr.WriteRTP(&rtp.Packet{}) == nil {
			t.Fatal("accepted different actual PT")
		}
	})
	for _, change := range []string{"duplicate bind", "new generation", "lost path"} {
		t.Run(change, func(t *testing.T) {
			tr := newTrack(t)
			bindTestAudioTrack(t, tr)
			if !tr.confirmBindingSDP(o, a) {
				t.Fatal("valid negotiation failed")
			}
			revoked := false
			tr.onBindingLoss(func() { revoked = true })
			switch change {
			case "duplicate bind":
				if _, err := tr.Bind(&audioTestBinding{id: "other", pt: 111}); err == nil {
					t.Fatal("allowed a second destination")
				}
			case "new generation":
				tr.expectBinding(8, spec)
			case "lost path":
				if tr.awaitBinding(t.Context(), 7, nil, nil) {
					t.Fatal("accepted missing sender and path")
				}
			}
			if !revoked || tr.bound(7) || tr.bound(8) || tr.WriteRTP(&rtp.Packet{}) == nil {
				t.Fatal("previous grant survived binding change")
			}
		})
	}
	t.Run("unbind during write", func(t *testing.T) {
		tr := newTrack(t)
		entered, resume, revoked := make(chan struct{}), make(chan struct{}), make(chan struct{})
		b := &audioTestBinding{id: "blocked", pt: 111, write: func() { close(entered); <-resume }}
		tr.onBindingLoss(func() { close(revoked) })
		if _, err := tr.Bind(b); err != nil || !tr.confirmBindingSDP(o, a) {
			t.Fatalf("binding failed: %v", err)
		}
		wrote, unbound := make(chan error, 1), make(chan error, 1)
		go func() { wrote <- tr.WriteRTP(&rtp.Packet{}) }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(resume)
			t.Fatal("write never entered")
		}
		go func() { unbound <- tr.Unbind(b) }()
		select {
		case <-revoked:
		case <-time.After(2 * time.Second):
			close(resume)
			t.Fatal("blocked write held up revocation")
		}
		close(resume)
		if err := <-wrote; !errors.Is(err, errAudioBinding) {
			t.Fatalf("stale write counted as delivered: %v", err)
		}
		if err := <-unbound; err != nil {
			t.Fatal(err)
		}
	})
}
