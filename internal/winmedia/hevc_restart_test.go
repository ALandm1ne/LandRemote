package winmedia

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"testing"
)

var limits444 = HEVCStreamLimits{MaxWidth: 1920, MaxHeight: 1080, MaxAU: MaxAU, ChromaFormatIDC: 3}

// The 64x64 x265 IDR from desktop/decoder/tests/presenter_formats_test.cpp.
func hevcRestartFixture(t *testing.T) [][]byte {
	t.Helper()
	au, err := hex.DecodeString(
		"0000000140010c01ffff0408000003009e0800000300001e928090000000014201010408000003009e080000" +
			"0300001e90041020b2c9524995cd404040410000030001000003001908000000014401c17030621120000001" +
			"2801af06b83373f9a09fe8fc1fd22b6db432fc1f2a375450952794e6d4b00922d5e244b3dbb83fdbd17185e2" +
			"879d8bf4f5a88d053f1493a0e7ad78f7b81f485f67f242a0e8855ecb3f848eadea1f19fdb3c709e743dab401" +
			"adefaf593e55e83ee7becf1b861eaddcfe8ffc52f919dd07b2cceaa544187f6cd4d94f3cf2c5f1a4a15e6e9f" +
			"5f9a038e3b53f40e3f42f29cda97f5fc9fdd7fa7b05a08af60ccc05d31cb37d51a747c0876c60c46199c45d9" +
			"e79e8080168e113f5bf9be6ea5b8130bd871fda670be49d6cec71aa5131742ee257b91563a566de399cec73e" +
			"70df5a0bbcf47ea68c6db6dc2e4a5365c68b20")
	if err != nil {
		t.Fatal(err)
	}
	units, err := splitAnnexB(au)
	if err != nil || len(units) != 4 {
		t.Fatal("invalid fixture", err)
	}
	return units
}

func restartAU(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = addNAL(out, n)
	}
	return out
}

func TestStrictHEVCRestart(t *testing.T) {
	n := hevcRestartFixture(t)
	for kind := byte(16); kind <= 21; kind++ {
		n[3][0] = kind << 1
		au := restartAU(n...)
		if is, ok := InspectKeyFrame("hevc", au); !is || !ok {
			t.Fatalf("legacy IRAP %d rejected", kind)
		}
		info, ok := InspectStrictHEVCRestart(au[1:], limits444) // three-byte prefix
		want := kind == 19 || kind == 20
		if ok != want || info.StrictIDR != want || want && info != (HEVCStreamInfo{64, 64, 64, 64, 3, 8, 8, true}) {
			t.Fatalf("type %d: %+v, ok=%v", kind, info, ok)
		}
	}
}

func TestHEVCReferenceChain(t *testing.T) {
	// SourceWithControl("pattern"), NVENC FRExt 4:4:4 after tag removal.
	// Preserve the complete parameter sets and slice prefixes for preflight.
	start, err := hex.DecodeString("0000000140010c01ffff0408000003009e08000003000096ac09" +
		"000000014201010408000003009e080000030000969000501005c3e11cb5a52108c96180b501010104000003000400000303c020" +
		"000000014401c1f718300cc9000000012601afe0b2be3c079d30bdd5b3a07857")
	if err != nil {
		t.Fatal(err)
	}
	delta, err := hex.DecodeString("000000010201d008be4338057643e4d643ee5547")
	if err != nil {
		t.Fatal(err)
	}
	var i HEVCRestartInspector
	if _, err := i.Inspect(delta, limits444); err == nil {
		t.Fatal("accepted delta before restart")
	}
	want := HEVCStreamInfo{1280, 736, 1280, 720, 3, 8, 8, true}
	if info, err := i.Inspect(start, limits444); err != nil || info != want {
		t.Fatal("IDR", info, err)
	}
	want.StrictIDR = false
	for range 3 {
		if info, err := i.Inspect(delta, limits444); err != nil || info != want {
			t.Fatal("delta", info, err)
		}
	}
	if _, err := i.Inspect(start[bytes.LastIndex(start, startCode):], limits444); err == nil {
		t.Fatal("IDR borrowed parameter sets")
	}
	if _, err := i.Inspect(delta, limits444); err == nil {
		t.Fatal("broken chain retained")
	}
	if _, err := i.Inspect(start, limits444); err != nil {
		t.Fatal(err)
	}
	i.Reset()
	if _, err := i.Inspect(delta, limits444); err == nil {
		t.Fatal("delta accepted after recovery")
	}
	if _, err := i.Inspect(start, limits444); err != nil {
		t.Fatal(err)
	}
	narrow := limits444
	narrow.MaxWidth = 1279
	if _, err := i.Inspect(start, narrow); err == nil {
		t.Fatal("SPS was not revalidated")
	}
}

func TestHEVCRestartRejectsMalformed(t *testing.T) {
	n := hevcRestartFixture(t)
	v, s, p, idr := n[0], n[1], n[2], n[3]
	replace := func(n []byte, index int, b byte) []byte {
		copy := bytes.Clone(n)
		copy[index] = b
		return copy
	}
	for name, invalid := range map[string][]byte{
		"parameter order":   restartAU(v, p, s, idr),
		"duplicate SPS":     restartAU(v, s, s, p, idr),
		"SPS after slice":   restartAU(v, s, p, idr, s),
		"two pictures":      restartAU(v, s, p, idr, idr),
		"mixed pictures":    restartAU(v, s, p, idr, []byte{2, 1, 0xd4}),
		"forbidden bit":     restartAU(v, s, p, replace(idr, 0, 0xa8)),
		"layer":             restartAU(v, s, p, replace(idr, 1, 9)),
		"zero temporal":     restartAU(v, s, p, replace(idr, 1, 0)),
		"temporal sublayer": restartAU(v, s, p, replace(idr, 1, 2)),
		"SPS sublayer":      restartAU(v, replace(s, 2, 3), p, idr),
		"VPS reference":     restartAU(v, replace(s, 2, 0x11), p, idr),
		"SPS reference":     restartAU(v, s, replace(p, 2, 0xa0), idr),
		"PPS reference":     restartAU(v, s, p, replace(idr, 2, 0x93)),
		"not first":         restartAU(v, s, p, replace(idr, 2, 0x2f)),
		"empty unit":        restartAU(v, nil, s, p, idr),
		"trailing prefix":   restartAU(v, s, p, idr, nil),
		"truncated VPS":     restartAU(v[:8], s, p, idr),
		"truncated SPS":     restartAU(v, s[:19], p, idr),
		"truncated PPS":     restartAU(v, s, p[:3], idr),
		"truncated IDR":     restartAU(v, s, p, idr[:3]),
		"bad escape":        restartAU(v, s, p, append(bytes.Clone(idr), 0, 0, 3, 4)),
		"oversized SPS":     restartAU(v, bytes.Repeat(s, 2048), p, idr),
		"too many NALs":     append(bytes.Repeat(restartAU([]byte{78, 1, 0x80}), 64), restartAU(n...)...),
		"oversized AU":      make([]byte, MaxAU+1),
	} {
		if info, ok := InspectStrictHEVCRestart(invalid, limits444); ok || info.StrictIDR {
			t.Errorf("accepted %s", name)
		}
	}
}

// Encode syntax prefixes to isolate conformance-window and integer checks.
func hevcTestSPS(chroma, w, h, left, right, top, bottom, luma, uv uint32, separate bool) []byte {
	ue := func(x uint32) string { return fmt.Sprintf("%0*b", 2*bits.Len32(x+1)-1, x+1) }
	syntax := ue(0) + ue(chroma)
	if chroma == 3 {
		if separate {
			syntax += "1"
		} else {
			syntax += "0"
		}
	}
	syntax += ue(w) + ue(h) + "1" + ue(left) + ue(right) + ue(top) + ue(bottom) + ue(luma) + ue(uv)
	syntax += ue(4) + "0" + ue(1) + ue(0) + ue(0) // POC and ordering
	syntax += "11111100001000001"                 // remaining mandatory values, flags and stop bit
	syntax += strings.Repeat("0", (8-len(syntax)%8)%8)
	out := []byte{66, 1, 1, 4, 8, 0, 0, 3, 0, 0x9e, 8, 0, 0, 3, 0, 0, 0x1e}
	for len(syntax) > 0 {
		v, _ := strconv.ParseUint(syntax[:8], 2, 8)
		if v <= 3 && out[len(out)-1] == 0 && out[len(out)-2] == 0 {
			out = append(out, 3)
		}
		out = append(out, byte(v))
		syntax = syntax[8:]
	}
	return out
}

func TestHEVCConformanceWindowAndLimits(t *testing.T) {
	n := hevcRestartFixture(t)
	for _, chroma := range []uint8{1, 3} {
		limits := limits444
		limits.ChromaFormatIDC = chroma
		n[1] = hevcTestSPS(uint32(chroma), 1920, 1088, 1, 2, 2, 6, 0, 0, false)
		au := restartAU(n...)
		info, ok := InspectStrictHEVCRestart(au, limits)
		unit := uint32(1)
		if chroma == 1 {
			unit = 2
		}
		if !ok || info.VisibleWidth != 1920-3*unit || info.VisibleHeight != 1088-8*unit {
			t.Fatal("crop", info)
		}
		limits.MaxAU = uint32(len(au) - 1)
		if _, ok := InspectStrictHEVCRestart(au, limits); ok {
			t.Fatal("accepted AU exceeding negotiated limit")
		}
	}
	for _, sps := range [][]byte{
		hevcTestSPS(1, 1920, 1080, 0, 0, 0, 0, 0, 0, false),
		hevcTestSPS(3, 1920, 1080, 0, 0, 0, 0, 0, 0, true),
		hevcTestSPS(3, 1920, 1080, 0, 0, 0, 0, 2, 0, false),
		hevcTestSPS(3, 1920, 1080, 0, 0, 0, 0, 0, 2, false),
		hevcTestSPS(3, 1920, 1080, 1, 1919, 0, 0, 0, 0, false),
		hevcTestSPS(3, 1920, 1080, 0, 0, 1, 1080, 0, 0, false),
		hevcTestSPS(3, 1921, 1080, 0, 0, 0, 0, 0, 0, false),
		hevcTestSPS(3, 2177, 1080, 0, 257, 0, 0, 0, 0, false),
		hevcTestSPS(3, 1920, 1337, 0, 0, 0, 257, 0, 0, false),
		hevcTestSPS(3, 0xfffffffe, 1080, 0, 0, 0, 0, 0, 0, false),
		hevcTestSPS(3, 1920, 1080, 0xfffffffe, 2, 0, 0, 0, 0, false),
	} {
		n[1] = sps
		if _, ok := InspectStrictHEVCRestart(restartAU(n...), limits444); ok {
			t.Errorf("accepted SPS %x", sps)
		}
	}
	for _, b := range [][]byte{{0x80}, {0x08}, {0, 0, 3, 0, 0, 3, 0, 0, 0x80}} {
		r := hevcHeader(b)
		r.ue(^uint32(0))
		if !r.bad {
			t.Errorf("accepted truncated/overflowing ue(v) %x", b)
		}
	}
}
