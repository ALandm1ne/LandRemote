package clientcore

import (
	"testing"

	"landremote/internal/rendezvous"
)

func TestValidateSessionSDPOptInAudio(t *testing.T) {
	video := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\n"
	audio := "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=rtpmap:111 opus/48000/2\r\n"
	audioRejected := "m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n"
	app := "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"

	// Legacy video-only & control without audio stay strictly unchanged.
	if err := ValidateSessionSDP(video, false, false); err != nil {
		t.Fatalf("video-only should pass: %v", err)
	}
	if err := ValidateSessionSDP(video+audio, false, false); err == nil {
		t.Fatal("audio m-line must fail when audio not negotiated")
	}
	if err := ValidateSessionSDP(video+app, true, false); err != nil {
		t.Fatalf("control video+app should pass: %v", err)
	}
	if err := ValidateSessionSDP(video+audio+app, true, false); err == nil {
		t.Fatal("control audio m-line must fail when audio not negotiated")
	}

	// Opt-in audio succeeds in both read-only and control modes, including host port-0 downgrade.
	if err := ValidateSessionSDP(video+audio, false, true); err != nil {
		t.Fatalf("read-only audio should pass: %v", err)
	}
	if err := ValidateSessionSDP(video+audioRejected, false, true); err != nil {
		t.Fatalf("read-only rejected audio m-line should pass: %v", err)
	}
	if err := ValidateSessionSDP(video+audio+app, true, true); err != nil {
		t.Fatalf("control audio+app should pass: %v", err)
	}
	if err := ValidateSessionSDP(video+audioRejected+app, true, true); err != nil {
		t.Fatalf("control rejected audio+app should pass: %v", err)
	}

	// Reject non-Opus audio codec or extra m-lines even when audio is opted in.
	badAudio := "m=audio 9 UDP/TLS/RTP/SAVPF 0\r\na=rtpmap:0 PCMU/8000\r\n"
	if err := ValidateSessionSDP(video+badAudio+app, true, true); err == nil {
		t.Fatal("non-Opus audio must be rejected")
	}
	if err := ValidateSessionSDP(video+audio+audio+app, true, true); err == nil {
		t.Fatal("duplicate audio m-line must be rejected")
	}
}

func TestMobileControlAudioNegotiationBoundary(t *testing.T) {
	f := rendezvous.BaselineH264VideoFormat()
	f.MaxWidth, f.MaxHeight, f.MaxFPS, f.MaxAU, f.Level, f.FrameProof = 1920, 1080, 60, 512*1024, 51, true
	v := rendezvous.VideoHelloV2{PreferredCodec: f.Codec, Formats: []rendezvous.VideoFormat{f}}
	baseHello := controlHello()
	baseHello.VideoV2 = &v

	readyV2 := &rendezvous.VideoReadyV2{SelectionID: "sel-1", Format: f, Digest: f.Digest()}
	ready := rendezvous.VideoReady{
		DesktopScope:       DesktopScopeOrdinaryOnly,
		MobileForegroundV1: true,
		TextInputV1:        true,
		TextTargetV1:       true,
		VideoReadyPayload: rendezvous.VideoReadyPayload{
			ControlMode:     "desktop",
			FrameGeometryV1: true,
			SourceLeaseV1:   true,
			VideoV2:         readyV2,
			Audio:           true,
		},
	}

	// Unrequested Audio in Ready MUST still be rejected.
	if _, err := controlReady(baseHello, ready); err == nil {
		t.Fatal("unexpected ready.Audio without hello.Audio must be rejected")
	}

	// Requested Audio succeeds and populates Audio in MobileScope.
	audioHello := baseHello
	audioHello.Audio = true
	scope, err := controlReady(audioHello, ready)
	if err != nil || !scope.Audio || !scope.OrdinaryOnly || !scope.Text {
		t.Fatalf("expected opt-in audio scope, got scope=%+v err=%v", scope, err)
	}
	if !scope.Caps()[rendezvous.CapAudio] {
		t.Fatal("expected audio cap in MobileScope.Caps()")
	}

	// Clipboard / Display / FileTransfer remain strictly rejected even when audio is requested.
	for _, mutate := range []func(*rendezvous.VideoReady){
		func(r *rendezvous.VideoReady) { r.Display = true },
		func(r *rendezvous.VideoReady) { r.Clipboard = true },
		func(r *rendezvous.VideoReady) { r.FileTransfer = true },
	} {
		bad := ready
		mutate(&bad)
		if _, err := controlReady(audioHello, bad); err == nil {
			t.Fatal("unapproved capability must still be rejected")
		}
	}

	// Host audio downgrade in Answer (audio cap omitted, port-0 audio m-line) stays valid!
	video := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 H264/90000\r\n"
	audioRejected := "m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n"
	app := "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=sctp-port:5000\r\n"
	offer := rendezvous.SDPPayload{SDP: video + app, ControlMode: "desktop", Caps: scope.Caps(), VideoV2: (*rendezvous.VideoSDPV2)(readyV2)}
	ansCaps := scope.Caps()
	delete(ansCaps, rendezvous.CapAudio)
	answer := rendezvous.SDPPayload{SDP: video + audioRejected + app, ControlMode: "desktop", Caps: ansCaps, VideoV2: (*rendezvous.VideoSDPV2)(readyV2)}
	if err := controlAgreement(audioHello, ready, offer, answer, scope); err != nil {
		t.Fatalf("host audio downgrade in answer should still allow video+control: %v", err)
	}
}
