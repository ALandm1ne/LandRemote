package rendezvous

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestVideoCodecAndFormat(t *testing.T) {
	for input, want := range map[string]string{
		"AUTO": "auto", "H264": "h264", "H.264": "h264", "h265": "hevc", "H.265": "hevc", "HEVC": "hevc", "Av1": "av1", "vp9": "", "": "",
	} {
		if got, ok := NormalizeVideoCodec(input); got != want || ok != (want != "") {
			t.Errorf("normalize %q: %q, %v", input, got, ok)
		}
	}
	base := BaselineH264VideoFormat()
	want := VideoFormat{Codec: "h264", Profile: "high", Level: 52, Chroma: "4:2:0", BitDepth: 8, ColorSpace: "sdr_bt709", Framing: "annexb", MaxWidth: 3840, MaxHeight: 2160, MaxFPS: 240, MaxAU: 4 << 20, FrameProof: true}
	if base != want || ValidateVideoFormat(base) != nil {
		t.Fatal(base)
	}
	for _, change := range []func(*VideoFormat){
		func(f *VideoFormat) { f.Codec = "auto" },
		func(f *VideoFormat) { f.Codec = "H.264" },
		func(f *VideoFormat) { f.Profile = "main" },
		func(f *VideoFormat) { f.BitDepth = 10 },
		func(f *VideoFormat) { f.Chroma = "4:2:2" },
		func(f *VideoFormat) { f.ColorSpace = ColorSpaceHDR10 },
		func(f *VideoFormat) { f.ColorSpace = "unknown" },
		func(f *VideoFormat) { f.Framing = FramingOBUSize },
		func(f *VideoFormat) { f.Level = -1 },
		func(f *VideoFormat) { f.MaxAU++ },
		func(f *VideoFormat) { f.Codec, f.Profile, f.Chroma, f.BitDepth = "hevc", "main_444", Chroma444, 10 },
		func(f *VideoFormat) {
			f.Codec, f.Profile, f.Chroma, f.Framing = "av1", "main", Chroma444, FramingOBUSize
		},
	} {
		bad := base
		change(&bad)
		if ValidateVideoFormat(bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestControllerVideoOffer(t *testing.T) {
	all := VideoCodecCaps{NV12: true, P010: true, YUV444: true}
	caps := VideoEndpointCaps{MaxWidth: 1920, MaxHeight: 1080, MaxFPS: 60, Codecs: map[string]VideoCodecCaps{
		"h264": all, "hevc": all, "av1": all,
	}}
	base := BaselineH264VideoFormat()
	base.MaxWidth, base.MaxHeight, base.MaxFPS = 1920, 1080, 60
	for _, tc := range []struct {
		codec              string
		prefer444, control bool
		first              string
		count              int
	}{
		{"auto", false, false, "av1", 5},
		{"auto", true, false, "hevc", 7},
		{"H.265", true, false, "hevc", 4},
		{"h264", true, false, "h264", 2},
		{"av1", true, false, "av1", 3},
		{"auto", true, true, "h264", 1},
	} {
		h := BuildControllerVideoOffer(caps, tc.codec, tc.prefer444, tc.control)
		codec, _ := NormalizeVideoCodec(tc.codec)
		if h.PreferredCodec != codec || h.Prefer444 != tc.prefer444 || len(h.Formats) != tc.count || h.Formats[0].Codec != tc.first || h.Formats[len(h.Formats)-1] != base {
			t.Fatalf("%+v: %+v", tc, h)
		}
		seen := map[VideoFormat]bool{}
		for _, f := range h.Formats {
			if ValidateVideoFormat(f) != nil || seen[f] || f.ColorSpace != ColorSpaceSDR ||
				(!tc.prefer444 && f.Chroma == Chroma444) || (tc.control && !f.FrameProof) ||
				f.MaxWidth != 1920 || f.MaxHeight != 1080 || f.MaxFPS != 60 {
				t.Fatalf("bad offer %+v", h)
			}
			seen[f] = true
		}
	}
}

func TestNegotiateVideoFormat(t *testing.T) {
	base := BaselineH264VideoFormat()
	host := VideoEndpointCaps{MaxWidth: 1280, MaxHeight: 1440, MaxFPS: 60, Codecs: map[string]VideoCodecCaps{
		"hevc": {P010: true, YUV444: true, FrameProof: true},
	}}
	for _, hello := range []*VideoHelloV2{nil, {}} {
		if f, v2 := NegotiateVideoFormat(hello, host, true); v2 || f != base {
			t.Fatal(f, v2)
		}
	}
	controller := VideoEndpointCaps{MaxHeight: 1080, Codecs: map[string]VideoCodecCaps{
		"hevc": {P010: true, YUV444: true, NV12: true, FrameProof: true},
	}}
	h := BuildControllerVideoOffer(controller, "hevc", true, true)
	if len(h.Formats) != 4 || h.Formats[0].Chroma != Chroma444 {
		t.Fatal(h)
	}
	h.Formats[0].MaxAU = 1 << 20
	want := h.Formats[0]
	want.MaxWidth, want.MaxFPS = 1280, 60
	if got, v2 := NegotiateVideoFormat(&h, host, true); !v2 || got != want || h.Formats[0].MaxWidth != 3840 {
		t.Fatal(got, v2, h)
	}
	// An invalid 10-bit 444 and an unsupported NV12 precede valid SDR P010.
	h.Formats[0].BitDepth = 10
	h.Formats[2].MaxAU = 0
	if got, v2 := NegotiateVideoFormat(&h, host, true); !v2 || got.Profile != "main10" || got.BitDepth != 10 || got.Chroma != Chroma420 || got.MaxAU != 4<<20 {
		t.Fatal(got, v2)
	}
	h.Formats = h.Formats[2:3]
	// P010 and proof alone cannot authorize HDR, even with valid bounds.
	hdr := VideoHelloV2{Formats: []VideoFormat{HDR10VideoFormat(), base}}
	if got, v2 := NegotiateVideoFormat(&hdr, host, true); !v2 || got != base {
		t.Fatal("legacy negotiation accepted HDR", got, v2)
	}
	for _, proof := range []bool{true, false} {
		h.Formats[0].FrameProof = proof
		host.Codecs["hevc"] = VideoCodecCaps{P010: true, FrameProof: !proof}
		if got, v2 := NegotiateVideoFormat(&h, host, true); !v2 || got != base {
			t.Fatal("unproven control", got, v2)
		}
		if got, v2 := NegotiateVideoFormat(&h, host, false); !v2 || got.Codec != "hevc" || got.FrameProof {
			t.Fatal("read-only", got, v2)
		}
	}
	if got, v2 := NegotiateVideoFormat(&h, VideoEndpointCaps{}, false); !v2 || got != base {
		t.Fatal(got, v2)
	}
}

func TestVideoFormatWireGolden(t *testing.T) {
	sdr := BaselineH264VideoFormat()
	sdr.Codec, sdr.Profile, sdr.Chroma = VideoCodecHEVC, "main_444", Chroma444
	for _, tc := range []struct {
		format       VideoFormat
		wire, digest string
	}{
		{sdr, `{"codec":"hevc","profile":"main_444","level":52,"chroma":"4:4:4","bit_depth":8,"color_space":"sdr_bt709","framing":"annexb","max_width":3840,"max_height":2160,"max_fps":240,"max_au":4194304,"frame_proof":true}`,
			"662738a94b0c4c17d6cd1d18d9743aaf7e70496af7e0e6c0d596c4ade5738305"},
		{HDR10VideoFormat(), `{"codec":"hevc","profile":"main10","level":51,"chroma":"4:2:0","bit_depth":10,"color_space":"hdr10_pq_bt2020","framing":"annexb","max_width":3840,"max_height":2160,"max_fps":60,"max_au":4194304,"frame_proof":true}`,
			"823606ef4b5e56588e4c119ee8bdc9db68bb4545b1c05362402d0a2b6486dfcd"},
	} {
		raw, err := json.Marshal(tc.format)
		if err != nil || string(raw) != tc.wire || tc.format.Digest() != tc.digest {
			t.Fatalf("wire = %s, digest = %s, err = %v", raw, tc.format.Digest(), err)
		}
		ready := VideoReadyV2{SelectionID: "epoch-1", Format: tc.format, Digest: tc.digest}
		echo := VideoSDPV2(ready)
		if err := VerifyVideoSDPAgreement(&ready, &echo); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVideoFormatBaselineLimits(t *testing.T) {
	hello := BuildControllerVideoOffer(VideoEndpointCaps{MaxWidth: 1920}, "h264", false, true)
	host := VideoEndpointCaps{MaxHeight: 1080, MaxFPS: 60, Codecs: map[string]VideoCodecCaps{
		"h264": {NV12: true, FrameProof: true},
	}}
	want := BaselineH264VideoFormat()
	want.MaxWidth, want.MaxHeight, want.MaxFPS = 1920, 1080, 60
	if got, v2 := NegotiateVideoFormat(&hello, host, true); !v2 || got != want {
		t.Fatal(got, v2)
	}
}

func TestVideoFormatPortraitProductBudget(t *testing.T) {
	for _, size := range [][2]uint32{{1260, 2800}, {2800, 1260}, {2160, 3840}, {3840, 2160}} {
		caps := VideoEndpointCaps{MaxWidth: size[0], MaxHeight: size[1]}
		hello := BuildControllerVideoOffer(caps, VideoCodecH264, false, true)
		host := VideoEndpointCaps{Codecs: map[string]VideoCodecCaps{VideoCodecH264: {NV12: true, FrameProof: true}}}
		f, v2 := NegotiateVideoFormat(&hello, host, true)
		if !v2 || f.MaxWidth != size[0] || f.MaxHeight != size[1] || ValidateVideoFormat(f) != nil {
			t.Errorf("%v: %+v", size, f)
		}
	}
	for _, size := range [][2]uint32{{3841, 720}, {720, 3841}, {2161, 2161}, {2800, 3000}, {0, ^uint32(0)}, {^uint32(0), ^uint32(0)}} {
		f := BaselineH264VideoFormat()
		f.MaxWidth, f.MaxHeight = size[0], size[1]
		if ValidateVideoFormat(f) == nil {
			t.Errorf("accepted oversized %v", size)
		}
	}
}

func TestVerifyVideoSDPAgreement(t *testing.T) {
	f := BaselineH264VideoFormat()
	alias := f
	alias.Codec = "H.264"
	// Keep the compact JSON field order stable for other implementations.
	const baselineDigest = "d1647ebef39f210400509558ac4d3279688a6a443510339b0fd70a6296a32386"
	if f.Digest() != baselineDigest || alias.Digest() != baselineDigest {
		t.Fatal(f.Digest())
	}
	ready := VideoReadyV2{SelectionID: "epoch-1", Format: f, Digest: f.Digest()}
	echo := VideoSDPV2(ready)
	if VerifyVideoSDPAgreement(nil, nil) != nil || VerifyVideoSDPAgreement(&ready, &echo) != nil {
		t.Fatal("valid agreement rejected")
	}
	if VerifyVideoSDPAgreement(nil, &echo) == nil || VerifyVideoSDPAgreement(&ready, nil) == nil {
		t.Fatal("one-sided extension")
	}
	for _, change := range []func(*VideoReadyV2, *VideoSDPV2){
		func(_ *VideoReadyV2, s *VideoSDPV2) { s.SelectionID = "other" },
		func(r *VideoReadyV2, s *VideoSDPV2) { r.SelectionID, s.SelectionID = "", "" },
		func(_ *VideoReadyV2, s *VideoSDPV2) { s.Digest = "wrong" },
		func(r *VideoReadyV2, s *VideoSDPV2) { r.Digest, s.Digest = "wrong", "wrong" },
		func(_ *VideoReadyV2, s *VideoSDPV2) { s.Format.MaxFPS-- },
		func(r *VideoReadyV2, s *VideoSDPV2) { r.Format.FrameProof = false; s.Format = r.Format },
		func(r *VideoReadyV2, s *VideoSDPV2) {
			r.Format.Codec = "auto"
			r.Digest = r.Format.Digest()
			*s = VideoSDPV2(*r)
		},
	} {
		r, s := ready, echo
		change(&r, &s)
		if VerifyVideoSDPAgreement(&r, &s) == nil {
			t.Fatalf("accepted %+v %+v", r, s)
		}
	}
}

func TestSignedVideoV2Payloads(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	now := time.Now()
	h := BuildControllerVideoOffer(VideoEndpointCaps{}, "auto", false, true)
	f := h.Formats[0]
	r := VideoReadyV2{SelectionID: "selection", Format: f, Digest: f.Digest()}
	s := VideoSDPV2(r)
	for _, tc := range []struct {
		kind            string
		payload, legacy any
		wire            string
	}{
		{KindHello, VideoHelloPayload{Video: true, VideoV2: &h}, &VideoHelloPayload{Video: true}, `{"video":true}`},
		{KindReady, VideoReadyPayload{VideoV2: &r}, &VideoReadyPayload{}, `{}`},
		{KindOffer, SDPPayload{SDP: "offer", VideoV2: &s}, &SDPPayload{SDP: "offer"}, `{"sdp":"offer"}`},
		{KindAnswer, SDPPayload{SDP: "answer", VideoV2: &s}, &SDPPayload{SDP: "answer"}, `{"sdp":"answer"}`},
	} {
		raw, err := json.Marshal(tc.legacy)
		if err != nil || string(raw) != tc.wire {
			t.Fatal(string(raw), err)
		}
		env, err := SignEnvelope(from, to.DeviceID, tc.kind, "session", 1, 0, tc.payload, now)
		if err != nil || VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) != nil {
			t.Fatal(tc.kind, err)
		}
		if !bytes.Contains(env.Payload, []byte(`"video_v2":`)) || json.Unmarshal(env.Payload, tc.legacy) != nil {
			t.Fatal(string(env.Payload))
		}
		raw, err = json.Marshal(tc.legacy)
		if err != nil || !bytes.Equal(raw, env.Payload) {
			t.Fatal(string(raw), err)
		}
		env.Payload = bytes.Replace(env.Payload, []byte("h264"), []byte("hevc"), 1)
		if VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) == nil {
			t.Fatal("unsigned format change")
		}
	}
}
