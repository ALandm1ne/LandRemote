package rendezvous

import (
	"slices"
	"testing"
)

func TestVideoColorCICP(t *testing.T) {
	base, hdr := BaselineH264VideoFormat(), HDR10VideoFormat()
	for _, tc := range []struct {
		format VideoFormat
		want   VideoColor
	}{
		{base, VideoColor{1, 1, 1, false}},
		{hdr, VideoColor{9, 16, 9, false}},
	} {
		if got, err := ResolveVideoColor(tc.format); err != nil || got != tc.want || ValidateLiveVideoFormat(tc.format) != nil {
			t.Fatalf("%+v: got %+v, %v", tc.format, got, err)
		}
	}
	for _, name := range []string{"", "hlg", ColorSpaceHDR10} {
		f := base
		f.ColorSpace = name
		if _, err := ResolveVideoColor(f); err == nil {
			t.Fatal("invalid 8-bit color", name)
		}
	}
	// These tuples are expressible on the wire, outside current live policy.
	av1, sdr10, h444, oldLevel := hdr, hdr, base, base
	av1.Codec, av1.Profile, av1.Framing = VideoCodecAV1, "main", FramingOBUSize
	sdr10.ColorSpace = ColorSpaceSDR
	h444.Chroma, h444.Profile = Chroma444, "high_444"
	oldLevel.Level = 51
	for _, f := range []VideoFormat{av1, sdr10, h444, oldLevel} {
		if ValidateVideoFormat(f) != nil || ValidateLiveVideoFormat(f) == nil {
			t.Fatalf("wire/live distinction lost: %+v", f)
		}
	}
}

func TestHDR10LiveConstraints(t *testing.T) {
	for _, change := range []func(*VideoFormat){
		func(f *VideoFormat) { f.Profile = "main" },
		func(f *VideoFormat) { f.Level = 52 },
		func(f *VideoFormat) { f.Chroma = Chroma444 },
		func(f *VideoFormat) { f.BitDepth = 8 },
		func(f *VideoFormat) { f.Framing = FramingOBUSize },
		func(f *VideoFormat) { f.FrameProof = false },
		func(f *VideoFormat) { f.MaxWidth = 0 },
		func(f *VideoFormat) { f.MaxHeight = 0 },
		func(f *VideoFormat) { f.MaxWidth-- },
		func(f *VideoFormat) { f.MaxHeight-- },
		func(f *VideoFormat) { f.MaxWidth += 2 },
		func(f *VideoFormat) { f.MaxWidth, f.MaxHeight = 2160, 3840 },
		func(f *VideoFormat) { f.MaxFPS = 14 },
		func(f *VideoFormat) { f.MaxFPS++ },
		func(f *VideoFormat) { f.MaxAU = 0 },
		func(f *VideoFormat) { f.MaxAU++ },
	} {
		bad := HDR10VideoFormat()
		change(&bad)
		r := VideoReadyV2{SelectionID: "selected", Format: bad, Digest: bad.Digest()}
		s := VideoSDPV2(r)
		if ValidateLiveVideoFormat(bad) == nil || VerifyVideoSDPAgreement(&r, &s) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestLocalHDRCapabilities(t *testing.T) {
	caps := LocalHDRCapabilities{
		Enabled: true, TargetVerified: true, HDR10Active: true, SameDevice: true,
		PipelineVerified: true, VideoColorEvents: VideoColorEventsV1,
	}
	hdr := HDR10VideoFormat()
	if caps.Mode(hdr) != (LocalVideoMode{hdr, true}) || caps.Mode(BaselineH264VideoFormat()).Available {
		t.Fatal("unexpected local HDR availability")
	}
	for _, change := range []func(*LocalHDRCapabilities){
		func(c *LocalHDRCapabilities) { c.Enabled = false },
		func(c *LocalHDRCapabilities) { c.TargetVerified = false },
		func(c *LocalHDRCapabilities) { c.HDR10Active = false },
		func(c *LocalHDRCapabilities) { c.SameDevice = false },
		func(c *LocalHDRCapabilities) { c.PipelineVerified = false },
		func(c *LocalHDRCapabilities) { c.VideoColorEvents = 0 },
		func(c *LocalHDRCapabilities) { c.VideoColorEvents = 2 },
	} {
		c := caps
		change(&c)
		if c.Mode(hdr).Available {
			t.Fatalf("accepted incomplete HDR capabilities: %+v", c)
		}
	}
}

func TestVideoColorOfferAndSourceOrder(t *testing.T) {
	base, hdr := BaselineH264VideoFormat(), HDR10VideoFormat()
	main := base
	main.Codec, main.Profile = VideoCodecHEVC, "main"
	full := main
	full.Chroma, full.Profile = Chroma444, "main_444"
	av1 := hdr
	av1.Codec, av1.Profile, av1.Framing = VideoCodecAV1, "main", FramingOBUSize
	modes := []LocalVideoMode{{base, true}, {main, true}, {full, true}, {av1, true}, {hdr, true}, {full, true}}
	original := slices.Clone(modes)
	for _, tc := range []struct {
		intent           VideoIntent
		want             []VideoFormat
		hdrHost, sdrHost VideoFormat
	}{
		{VideoIntent{AllowHDR: true, Prefer444: true}, []VideoFormat{hdr, full, main, base}, hdr, full},
		{VideoIntent{PreferredCodec: "H.265", AllowHDR: true}, []VideoFormat{hdr, main, base}, hdr, main},
		{VideoIntent{PreferredCodec: "auto", Prefer444: true}, []VideoFormat{full, main, base}, main, full},
		{VideoIntent{SoftwareOnly: true, AllowHDR: true}, []VideoFormat{base}, base, base},
		{VideoIntent{PreferredCodec: "h264", AllowHDR: true, Prefer444: true}, []VideoFormat{base}, base, base},
		{VideoIntent{PreferredCodec: "av1", AllowHDR: true}, []VideoFormat{base}, base, base},
	} {
		hello, err := BuildVideoOffer(modes, tc.intent)
		if err != nil || !slices.Equal(hello.Formats, tc.want) {
			t.Fatalf("%+v: %+v, %v", tc.intent, hello, err)
		}
		if got, err := SelectVideoMode(hello, modes, false); err != nil || got != tc.hdrHost {
			t.Fatalf("HDR host: %+v %v", got, err)
		}
		if got, err := SelectVideoMode(hello, modes[:3], false); err != nil || got != tc.sdrHost {
			t.Fatalf("SDR host: %+v %v", got, err)
		}
		if !slices.Equal(modes, original) || !slices.Equal(hello.Formats, tc.want) {
			t.Fatal("negotiation mutated its inputs")
		}
	}
}

func TestVideoColorRequiresOfferedAndAvailableBaseline(t *testing.T) {
	base, hdr := BaselineH264VideoFormat(), HDR10VideoFormat()
	noProof, wrong := base, base
	noProof.FrameProof, wrong.Level = false, 51
	valid := []LocalVideoMode{{hdr, true}, {base, true}}
	intent := VideoIntent{AllowHDR: true, ControlMode: true}
	hello, err := BuildVideoOffer(valid, intent)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range [][]LocalVideoMode{
		nil, {{hdr, true}}, {{hdr, true}, {base, false}}, {{hdr, true}, {noProof, true}}, {{hdr, true}, {wrong, true}},
	} {
		if _, err := BuildVideoOffer(m, intent); err == nil {
			t.Fatalf("invented baseline in offer: %+v", m)
		}
		if _, err := SelectVideoMode(hello, m, true); err == nil {
			t.Fatalf("invented baseline on host: %+v", m)
		}
	}
	for _, formats := range [][]VideoFormat{nil, {hdr}, {hdr, noProof}, {hdr, wrong}} {
		h := VideoHelloV2{Formats: formats}
		if _, err := SelectVideoMode(h, valid, true); err == nil || ValidateVideoSelection(h, hdr, true) == nil {
			t.Fatalf("accepted unsafe remote offer: %+v", h)
		}
	}
	if f, err := SelectVideoBaseline(hello, []LocalVideoMode{{noProof, true}}, false); err != nil || f != noProof {
		t.Fatalf("read-only proof intersection: %+v, %v", f, err)
	}
}

func TestVideoColorIntersectionAndRecovery(t *testing.T) {
	base, hdr := BaselineH264VideoFormat(), HDR10VideoFormat()
	base.MaxWidth, base.MaxFPS, base.MaxAU = 1920, 30, 1<<20
	hdr.MaxWidth, hdr.MaxAU = 2560, 3<<20
	hello := VideoHelloV2{PreferredCodec: VideoCodecHEVC, Formats: []VideoFormat{hdr, base}}
	local, fallback := HDR10VideoFormat(), BaselineH264VideoFormat()
	local.MaxHeight, local.MaxFPS = 1440, 15
	fallback.MaxWidth, fallback.MaxHeight, fallback.MaxAU = 0, 1080, 0
	modes := []LocalVideoMode{{local, true}, {fallback, true}}
	wantHDR, wantSDR := hdr, base
	wantHDR.MaxHeight, wantHDR.MaxFPS = 1440, 15
	wantSDR.MaxHeight = 1080
	if got, err := SelectVideoMode(hello, modes, true); err != nil || got != wantHDR || ValidateVideoSelection(hello, got, true) != nil {
		t.Fatalf("HDR: %+v, %v", got, err)
	}
	if got, err := SelectVideoBaseline(hello, modes, true); err != nil || got != wantSDR || ValidateVideoSelection(hello, got, true) != nil {
		t.Fatalf("retry: %+v, %v", got, err)
	}
	for _, change := range []func(*VideoFormat){
		func(f *VideoFormat) { f.MaxWidth = 0 },
		func(f *VideoFormat) { f.MaxHeight = 0 },
		func(f *VideoFormat) { f.MaxFPS = 0 },
		func(f *VideoFormat) { f.MaxAU = 0 },
		func(f *VideoFormat) { f.MaxWidth += 2 },
		func(f *VideoFormat) { f.MaxFPS++ },
		func(f *VideoFormat) { f.MaxAU++ },
		func(f *VideoFormat) { f.FrameProof = false },
	} {
		bad := base
		change(&bad)
		if ValidateVideoSelection(hello, bad, true) == nil {
			t.Fatalf("accepted altered baseline: %+v", bad)
		}
	}
	if ValidateVideoSelection(hello, local, true) == nil {
		t.Fatal("accepted wider HDR limits")
	}
	// Don't repair missing HDR bounds or mix levels and ceilings across paths.
	hello.Formats[0].MaxAU = 0
	if f, err := SelectVideoMode(hello, modes, true); err != nil || f != wantSDR || ValidateVideoSelection(hello, wantHDR, true) == nil {
		t.Fatalf("invalid offer repaired: %+v %v", f, err)
	}
	main := base
	main.Codec, main.Profile = VideoCodecHEVC, "main"
	hello.Formats[0] = main
	main.Level--
	modes[0].Format = main
	if f, err := SelectVideoMode(hello, modes, true); err != nil || f != wantSDR || ValidateVideoSelection(hello, main, true) == nil {
		t.Fatalf("accepted unoffered level: %+v %v", f, err)
	}
}

func TestVideoColorCannotCombineSeparatePaths(t *testing.T) {
	base, full := BaselineH264VideoFormat(), HDR10VideoFormat()
	slow, small := full, full
	slow.MaxFPS, small.MaxWidth = 30, 1920
	h := VideoHelloV2{Formats: []VideoFormat{slow, small, base}}
	if ValidateVideoSelection(h, full, true) == nil {
		t.Fatal("combined width and frame rate from separate decoder paths")
	}
	modes := []LocalVideoMode{{small, true}, {slow, true}, {base, true}}
	h.Formats = []VideoFormat{full, base}
	if got, err := SelectVideoMode(h, modes, true); err != nil || got != small && got != slow {
		t.Fatalf("invented encoder path: %+v, %v", got, err)
	}

	// Independently legal partial edges can form an illegal combined budget.
	a, b := base, base
	a.MaxWidth, a.MaxHeight = 3000, 0
	b.MaxWidth, b.MaxHeight = 0, 3000
	h.Formats = []VideoFormat{full, a}
	if _, err := SelectVideoMode(h, []LocalVideoMode{{full, true}, {b, true}}, true); err == nil {
		t.Fatal("invalid baseline intersection authorized HDR")
	}
}
