package media

import (
	"bytes"
	"testing"
)

const (
	sps1080 = "6764002aacb403c0113f2a"
	pps1080 = "68ce3c80"
	spsVUI  = "6764002aacb403c0113f2cd4040405000003000100000300788fee"
)

func TestH264ParamSets(t *testing.T) {
	sps, pps := decodeHex(t, sps1080), decodeHex(t, pps1080)
	b := ProductBudget()
	b.MaxWidth, b.MaxHeight = 1920, 1080
	b.MaxMemoryBytes = 1920*1088*3/2*5 + MaxAU
	for _, raw := range []string{sps1080, spsVUI, "674d002ada01e0089f95", "6742402ada01e0089f95"} {
		s, err := ParseH264SPS(decodeHex(t, raw))
		if err != nil || s.CodedWidth != 1920 || s.CodedHeight != 1088 || s.Width != 1920 || s.Height != 1080 || s.MaxRefs != 1 {
			t.Fatalf("%s %+v %v", raw, s, err)
		}
		if raw == spsVUI && (s.DPB != 2 || s.TimeScale != 120 || s.NumUnitsInTick != 1) {
			t.Fatalf("VUI %+v", s)
		}
		if err := ValidateH264ParamSets(AppendNAL(nil, decodeHex(t, raw)), AppendNAL(nil, pps), b); err != nil {
			t.Fatalf("%s %v", raw, err)
		}
	}
	if err := ValidateH264ParamSets(decodeHex(t, "67640034acb401e0021f20"), pps, ProductBudget()); err != nil {
		t.Fatal("4K", err)
	}
	for _, mutate := range []func(*DecodeBudget){
		func(v *DecodeBudget) { v.MaxWidth-- }, func(v *DecodeBudget) { v.MaxHeight-- },
		func(v *DecodeBudget) { v.MaxDPB = 3 }, func(v *DecodeBudget) { v.MaxMemoryBytes-- },
		func(v *DecodeBudget) { v.MaxProfile = 77 }, func(v *DecodeBudget) { v.MaxLevel = 41 },
		func(v *DecodeBudget) { v.MaxRefs = 0 }, func(v *DecodeBudget) { v.MaxAU = 0 },
	} {
		limited := b
		mutate(&limited)
		if err := ValidateH264ParamSets(sps, pps, limited); err == nil {
			t.Fatalf("accepted %+v", limited)
		}
	}
	b.MaxFPS = 59
	if err := ValidateH264ParamSets(decodeHex(t, spsVUI), pps, b); err == nil {
		t.Fatal("frame rate")
	}
	b.MaxRefs = 1
	if err := ValidateH264ParamSets(decodeHex(t, "6764002aacb603c0113f2a"), pps, b); err == nil {
		t.Fatal("references")
	}
}

func TestH264PortraitProductBudget(t *testing.T) {
	// High profile, progressive 4:2:0. The 1260-wide picture is cropped
	// from 79 macroblocks, all of which must fit the level and memory limits.
	pps := decodeHex(t, pps1080)
	for _, tc := range []struct {
		sps  string
		w, h uint32
	}{
		{"67640033acb402780aff7a", 1260, 2800},                                 // 5.1
		{"67640034acb402780aff7a", 1260, 2800},                                 // 5.2
		{"67640033acb402780aff7cd4040405000003000100000300788fee", 1260, 2800}, // 5.1, 60 fps, DPB 2
		{"67640034acb4010e03c320", 2160, 3840},
	} {
		raw := decodeHex(t, tc.sps)
		au := AppendNAL(AppendNAL(AppendNAL(nil, raw), pps), decodeHex(t, "65b84a80"))
		b := ProductBudget()
		s, key, err := ValidateH264AU(au, b)
		if err != nil || !key || s.Width != tc.w || s.Height != tc.h || s.CodedWidth != (tc.w+15)/16*16 {
			t.Fatalf("%s: %+v key=%v err=%v", tc.sps, s, key, err)
		}
		b.MaxWidth, b.MaxHeight = tc.w, tc.h
		if err := ValidateH264ParamSets(raw, pps, b); err != nil {
			t.Fatal("explicit portrait", err)
		}
		for _, narrow := range []func(*DecodeBudget){
			func(b *DecodeBudget) { b.MaxWidth-- }, func(b *DecodeBudget) { b.MaxHeight-- },
			func(b *DecodeBudget) { b.MaxWidth, b.MaxHeight = 3200, 2000 },
			func(b *DecodeBudget) {
				b.MaxMemoryBytes = uint64(s.CodedWidth)*uint64(s.CodedHeight)*3/2*uint64(s.DPB+1) + MaxAU - 1
			},
		} {
			restricted := b
			narrow(&restricted)
			if err := ValidateH264ParamSets(raw, pps, restricted); err == nil {
				t.Fatalf("exceeded %+v", restricted)
			}
		}
	}
	for reason, raw := range map[string]string{
		"long edge 3856":        "67640034acb4010e03c720",
		"short edge 2176":       "67640034acb40110022320",
		"level 4.2 frame limit": "6764002aacb402780aff7a",
		"level 5.1 MB rate":     "67640033acb402780aff7cd4040405000003000100000300908fee",
	} {
		if _, err := ParseH264SPS(decodeHex(t, raw)); err == nil {
			t.Error(reason)
		}
	}
}

func TestH264VUIRange(t *testing.T) {
	for raw, full := range map[string]bool{
		sps1080: false, spsVUI: false,
		"6764002aacb403c0113f2cdc040405000003000100000300788fee": true,
	} {
		s, err := ParseH264SPS(decodeHex(t, raw))
		if err != nil || s.FullRange != full {
			t.Fatalf("range of %s = %v, want %v: %v", raw, s.FullRange, full, err)
		}
	}
}

func TestH264Malformed(t *testing.T) {
	for reason, raw := range map[string]string{
		"empty crop":                   "6764002aacb4811389ca80",
		"excessive padding":            "6764002aacb403e8113829ca80",
		"width overflow":               "6764002aacb40000030001fffffffe044fca80",
		"height overflow":              "6764002aacb403c0000003000fffffffffca80",
		"over 4K":                      "6764002aacb401e2044fca80",
		"too many refs":                "6764002aacb300f0044fca80",
		"422":                          "6764002abcb403c0113f2a",
		"10-bit":                       "6764002aa72d00f0044fca80",
		"interlace":                    "6764002aacb403c0111f2a",
		"VUI DPB above level":          "6764002aacb403c0113f2cd4040405000003000100000300788fe680",
		"VUI reorder":                  "6764002aacb403c0113f2cd4040405000003000100000300788fc8e0",
		"VUI DPB below refs":           "6764002aacb603c0113f2cd4040405000003000100000300788fea",
		"VUI MB rate":                  "6764002aacb403c0113f2cd4040405000003000100000300828fee",
		"non-709":                      "6764002aacb403c0113f2cd4040425000003000100000300788fee",
		"level":                        "6764003cacb403c0113f2a",
		"profile":                      "676e002aacb403c0113f2a",
		"overrun":                      "6764002aacb403c0113f2a80",
		"invalid emulation prevention": "6764002a00000304",
	} {
		if _, err := ParseH264SPS(decodeHex(t, raw)); err == nil {
			t.Error(reason)
		}
	}
	sps, pps := decodeHex(t, sps1080), decodeHex(t, pps1080)
	for i := range sps {
		if _, err := ParseH264SPS(sps[:i]); err == nil {
			t.Fatalf("truncated SPS %d", i)
		}
	}
	for i := range pps {
		if err := ValidateH264ParamSets(sps, pps[:i], ProductBudget()); err == nil {
			t.Fatalf("truncated PPS %d", i)
		}
	}
	for _, bad := range []string{"68ae3c80", "68ce3c8080", "e8ce3c80", "08ce3c80"} {
		if err := ValidateH264ParamSets(sps, decodeHex(t, bad), ProductBudget()); err == nil {
			t.Fatal("invalid PPS", bad)
		}
	}
}

func TestH264InBandParameterChanges(t *testing.T) {
	b := ProductBudget()
	sps := AppendNAL(nil, decodeHex(t, sps1080))
	pps := AppendNAL(nil, decodeHex(t, pps1080))
	idr := AppendNAL(nil, decodeHex(t, "65b84a80"))
	delta := AppendNAL(nil, decodeHex(t, "41e280"))
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	key := join(sps, pps, idr)
	if s, ok, err := ValidateH264AU(key, b); !ok || s.Height != 1080 || err != nil {
		t.Fatal(s, ok, err)
	}
	if s, ok, err := ValidateH264AU(delta, b); ok || s != (H264SPS{}) || err != nil {
		t.Fatal(s, ok, err)
	}
	for _, bad := range [][]byte{nil, pps, idr, join(idr, sps, pps), join(sps, idr), join(sps, pps, delta), join(key, delta), join(key, sps), join(sps, sps, pps, idr), join(key, pps), join(delta, pps)} {
		if _, _, err := ValidateH264AU(bad, b); err == nil {
			t.Fatalf("accepted %x", bad)
		}
	}
	b.MaxAU = uint32(len(key) - 1)
	if _, _, err := ValidateH264AU(key, b); err == nil {
		t.Fatal("oversized AU")
	}
}

func FuzzH264ParamSets(f *testing.F) {
	f.Add([]byte{0x67, 100, 0, 42, 0xac, 0xb4, 3, 0xc0, 0x11, 0x3f, 0x2a}, []byte{0x68, 0xce, 0x3c, 0x80})
	f.Fuzz(func(t *testing.T, sps, pps []byte) {
		if ValidateH264ParamSets(sps, pps, ProductBudget()) == nil {
			s, err := ParseH264SPS(sps)
			if err != nil || s.Width == 0 || s.Height == 0 || s.Width > s.CodedWidth || s.Height > s.CodedHeight || max(s.CodedWidth, s.CodedHeight) > 3840 || min(s.CodedWidth, s.CodedHeight) > 2160 || s.MaxRefs > s.DPB || s.DPB > 16 {
				t.Fatalf("unexpected SPS: %+v %v", s, err)
			}
		}
	})
}
