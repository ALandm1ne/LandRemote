package winmedia

import (
	"bytes"
	"encoding/hex"
	"math"
	"testing"

	"landremote/internal/rendezvous"
)

func hdrSelection(codec string) rendezvous.VideoFormat {
	f := rendezvous.HDR10VideoFormat()
	if codec == "av1" {
		f.Codec, f.Profile, f.Framing = "av1", "main", rendezvous.FramingOBUSize
	}
	return f
}

func TestColorSelection(t *testing.T) {
	for _, codec := range []string{"h264", "hevc", "av1"} {
		ctl := SourceControl{VideoCodec: codec}
		if err := ctl.resolveVideoFormat("desktop"); err != nil || ctl.hdr10() {
			t.Fatalf("legacy %s: %v", codec, err)
		}
	}
	for _, codec := range []string{"hevc", "av1"} {
		f := hdrSelection(codec)
		f.MaxWidth, f.MaxHeight, f.MaxFPS = 1920, 1080, 30
		ctl := SourceControl{VideoFormat: f}
		if err := ctl.resolveVideoFormat("desktop"); err != nil || !ctl.hdr10() || ctl.VideoCodec != codec || ctl.Chroma444 {
			t.Fatal(ctl, err)
		}
		if w, h := ctl.captureSize(3840, 2160); w != 1920 || h != 1080 || ctl.maxSourceFPS(240) != 30 {
			t.Fatal(w, h)
		}
		for _, mode := range []string{"picker", "pattern"} {
			if ctl.resolveVideoFormat(mode) == nil {
				t.Fatalf("accepted %s", mode)
			}
		}
		for _, bad := range []func(*SourceControl){
			func(c *SourceControl) { c.Chroma444 = true },
			func(c *SourceControl) { c.VideoCodec = "h264" },
			func(c *SourceControl) { c.VideoFormat.Chroma = "4:4:4" },
			func(c *SourceControl) { c.VideoFormat.ColorSpace = rendezvous.ColorSpaceSDR },
			func(c *SourceControl) { c.VideoFormat.Profile = "high" },
			func(c *SourceControl) { c.VideoFormat.BitDepth = 8 },
			func(c *SourceControl) { c.VideoFormat.MaxWidth = 1919 },
			func(c *SourceControl) { c.VideoFormat.MaxFPS = 61 },
			func(c *SourceControl) { c.VideoFormat.MaxAU = 0 },
			func(c *SourceControl) { c.VideoFormat.FrameProof = false },
			func(c *SourceControl) { c.VideoFormat.Level = 52 },
		} {
			copy := ctl
			bad(&copy)
			if copy.resolveVideoFormat("desktop") == nil {
				t.Errorf("accepted %+v", copy)
			}
		}
	}
}

func TestColorBounds(t *testing.T) {
	if n := P010FrameBytes(3840, 2160); n != 24883200 {
		t.Fatal(n)
	}
	for _, n := range []int{-2, 0, 1, 241, math.MaxInt - 1} {
		if P010FrameBytes(n, 2) != 0 || P010FrameBytes(2, n) != 0 {
			t.Fatal(n)
		}
	}
	if a, b, c := hdrRate(60, math.MaxUint32); a != 32*Mbps || b != 36800000 || c != 3066667 {
		t.Fatal(a, b, c)
	}
	if a, b, c := hdrRate(15, 300001); a != 300001 || b != 345002 || c != 115001 {
		t.Fatal(a, b, c)
	}
	for _, fps := range []int{-1, 0, 14, 61, math.MaxInt} {
		if a, _, _ := hdrRate(fps, 1); a != 0 {
			t.Fatal(fps)
		}
	}
}

func TestColorOutputIdentity(t *testing.T) {
	o := OutputColorInfo{AdapterLUID: 2, HDRCapable: true, WideColor: true, BitsPerColor: 10, ColorSpace: ColorSDR, TargetUnambiguous: true}
	if o.CanCaptureHDR10(2) {
		t.Fatal("inferred PQ from WCG")
	}
	o.ColorSpace = ColorHDR10
	if o.CanCaptureHDR10(2) {
		t.Fatal("inactive output")
	}
	o.HDRActive = true
	if !o.CanCaptureHDR10(2) || o.CanCaptureHDR10(3) {
		t.Fatal("adapter check")
	}
	o.TargetUnambiguous = false
	if o.CanCaptureHDR10(2) {
		t.Fatal("cloned target")
	}
	if !Available {
		if got, err := QueryOutputColor(0); err == nil || got != (OutputColorInfo{}) {
			t.Fatal(got, err)
		}
	}
}

const hdrAV1Fixture = "12000a0e0000006a627fb380433a12201248321c100105c100820820200080004098669d52e60883bb36cadfc548fdda"

// Synthetic 640x360 neutral frame. Only the stream headers and enough slice
// syntax for the preflight are needed here. The decoder replay uses full AUs.
func TestHDRBitstream(t *testing.T) {
	for codec, fixture := range map[string]string{
		"hevc": "0000000140010c01ffff022000000300900000030000030099ac0900000001420101022000000300900000030000030099a005020181f1ad96b4a421192c3016a122013c20000003002000000781000000014401c1f3c0cc90000000012601af0ee05e2fea8354344765c26774",
		"av1":  hdrAV1Fixture,
	} {
		t.Run(codec, func(t *testing.T) {
			au, err := hex.DecodeString(fixture)
			if err != nil {
				t.Fatal(err)
			}
			var s hdrStream
			b, err := s.sample(codec, au, 640, 360, MaxAU)
			if err != nil || !s.key || !bytes.Equal(b, au) {
				t.Fatal("keyframe", err)
			}
			if codec == "hevc" {
				limit := HEVCStreamLimits{MaxWidth: 640, MaxHeight: 360, MaxAU: MaxAU, ChromaFormatIDC: 1}
				var guard HEVCRestartInspector
				if _, err := guard.Inspect(au, limit); err == nil {
					t.Fatal("8-bit guard accepted Main 10")
				}
				info, err := guard.InspectHDR10(au, limit)
				if err != nil || !info.StrictIDR || info.BitDepthLuma != 10 || info.BitDepthChroma != 10 {
					t.Fatal("Main 10 guard", info, err)
				}
				interlaced := bytes.Clone(au)
				interlaced[16] ^= 0xc0 // VPS progressive_source and interlaced_source
				if _, err := guard.InspectHDR10(interlaced, limit); err == nil {
					t.Fatal("accepted an interlaced restart")
				}
			}
			tag := FrameTag{Epoch: 4, Serial: 2, Proof: [16]byte{42}}
			stamped, err := AttachFrameTagForCodec(codec, b, tag)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.sample(codec, stamped, 640, 360, MaxAU); err != nil {
				t.Fatal("tagged picture", err)
			}
			if key, usable := InspectKeyFrame(codec, stamped); !key || !usable {
				t.Fatal("tagged keyframe was not usable")
			}
			clean, got, ok, err := ExtractFrameTagForCodec(codec, stamped)
			if err != nil || !ok || got != tag || !bytes.Equal(clean, au) || !bytes.Equal(b, au) {
				t.Fatal("tag round trip", got, err)
			}
			if _, err = s.sample(codec, au, 640, 360, uint32(len(au)-1)); err == nil {
				t.Fatal("accepted oversized picture")
			}
			if _, err = s.sample(codec, au, 1280, 720, MaxAU); err == nil {
				t.Fatal("accepted wrong dimensions")
			}
			if codec == "av1" {
				au[15] ^= 0x20
			} else {
				au[65] ^= 0x20
			}
			if _, err = s.sample(codec, au, 640, 360, MaxAU); err == nil {
				t.Fatal("accepted changed color")
			}
		})
	}
}

func TestHDRAV1FrameBoundaries(t *testing.T) {
	au, err := hex.DecodeString(hdrAV1Fixture)
	if err != nil {
		t.Fatal(err)
	}
	if clean, _, found, err := ExtractFrameTagForCodec("av1", au); err != nil || found || !bytes.Equal(clean, au) {
		t.Fatal("untagged key", err)
	}
	hidden := bytes.Clone(au)
	hidden[20] &^= 0x10
	oddWidth := bytes.Clone(au)
	oddWidth[9] ^= 1 // last width bit
	for name, bad := range map[string][]byte{
		"hidden":           hidden,
		"odd width":        oddWidth,
		"duplicate header": append(bytes.Clone(au[:18]), au[2:]...),
		"late delimiter":   append(bytes.Clone(au[:18]), append([]byte{0x12, 0}, au[18:]...)...),
		"truncated":        au[:len(au)-1],
		"second frame":     append(bytes.Clone(au), au[18:]...),
		"too many OBUs":    append(bytes.Clone(au), bytes.Repeat([]byte{0x7a, 0}, 254)...),
	} {
		t.Run(name, func(t *testing.T) {
			if _, usable := InspectKeyFrame("av1", bad); usable {
				t.Error("usable restart")
			}
			if _, err := AttachFrameTagForCodec("av1", bad, FrameTag{}); err == nil {
				t.Error("tagged invalid AV1 restart")
			}
			if _, _, _, err := ExtractFrameTagForCodec("av1", bad); err == nil {
				t.Error("accepted invalid AV1 restart")
			}
		})
	}
}
