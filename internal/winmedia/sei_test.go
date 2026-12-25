package winmedia

import (
	"bytes"
	"testing"
)

func TestFrameTagAnnexB(t *testing.T) {
	foreign := []byte{6, 5, 1, 0xee, 0x80}
	au := addNAL(nil, []byte{0x67, 9})
	au = addNAL(au, []byte{0x68, 9})
	au = addNAL(au, foreign)
	au = addNAL(au, []byte{0x65, 7})
	tag := FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0, 0, 0, 1, 0, 0, 2, 0, 0, 3, 0, 0, 4}}
	b, e := AttachFrameTag(au, tag)
	if e != nil || !Keyframe(b) {
		t.Fatal("IDR lost", e)
	}
	ns, _ := splitAnnexB(b)
	if len(ns) != 5 || ns[3][0] != 6 || !bytes.Contains(ns[3], []byte{0, 0, 3}) {
		t.Fatal("SEI placement/escaping")
	}
	clean, got, ok, e := ExtractFrameTag(b)
	if e != nil || !ok || got != tag || !bytes.Equal(clean, au) {
		t.Fatal("round trip", e)
	}
	// Interleaved foreign messages inside the same SEI NAL survive stripping.
	merged := append(bytes.Clone(ns[3][:len(ns[3])-1]), foreign[1:]...)
	clean, got, ok, e = ExtractFrameTag(addNAL(nil, merged))
	if e != nil || !ok || got != tag || !bytes.Equal(clean, addNAL(nil, foreign)) {
		t.Fatal("compound SEI")
	}
	both := addNAL(bytes.Clone(b), ns[3])
	if _, _, ok, e = ExtractFrameTag(both); !ok || e != nil {
		t.Fatal("identical duplicate")
	}
	other := tag
	other.Proof[0]++
	bad, _ := AttachFrameTag(b, other)
	if _, _, _, e = ExtractFrameTag(bad); e == nil {
		t.Fatal("conflicting tags")
	}
	malformed := bytes.Replace(ns[3], []byte{0, 0, 3, 0}, []byte{0, 0, 3, 9}, 1)
	if _, _, _, e = ExtractFrameTag(addNAL(nil, malformed)); e == nil {
		t.Fatal("malformed escape")
	}
	for _, n := range [][]byte{ns[3][:25], ns[3][:len(ns[3])-1]} {
		if _, _, _, e = ExtractFrameTag(addNAL(nil, n)); e == nil {
			t.Fatal("truncated SEI")
		}
	}
	b = []byte{0, 0, 1, 6, 5, 1, 0xef, 0x80}
	clean, _, ok, e = ExtractFrameTag(b)
	if e != nil || ok || &clean[0] != &b[0] {
		t.Fatal("foreign NAL rewritten")
	}
}
func TestFrameReceiptsReorderAndBound(t *testing.T) {
	var r frameReceipts
	for i := range 66 {
		r.put(int64(i), FrameTag{Serial: uint64(i)})
	}
	for _, k := range []struct {
		ts      int64
		present bool
	}{{0, false}, {1, false}, {65, true}, {3, true}, {2, true}, {65, false}} {
		tag, ok := r.take(k.ts)
		if ok != k.present || ok && tag.Serial != uint64(k.ts) {
			t.Fatal("timestamp mismatch")
		}
	}
}

func TestHEVCPrefixSEI(t *testing.T) {
	tag := FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0, 0, 1, 0, 0, 2, 0, 0, 3}}
	prefix := []byte{0, 0, 1, 70, 1, 0x80, 0, 0, 1, 78, 1, 5, 1, 7, 0x80}
	au := append(bytes.Clone(prefix), 0, 0, 1, 38, 1, 0x80, 0, 0, 1, 2, 1, 0xff)
	tagged, err := AttachFrameTagForCodec("hevc", au, tag)
	if err != nil || !bytes.HasPrefix(tagged[len(prefix):], []byte{0, 0, 0, 1, 78, 1, 5, 48}) {
		t.Fatal(err)
	}
	check := func(b, want []byte) {
		t.Helper()
		clean, got, ok, err := ExtractFrameTagForCodec("hevc", b)
		if err != nil || !ok || got != tag || !bytes.Equal(clean, want) {
			t.Fatalf("clean %x tag %+v ok %v err %v", clean, got, ok, err)
		}
	}
	check(tagged, au)
	foreign := []byte{255, 1, 1, 7, 5, 2, 88, 89}
	message := framePayload(tag)
	combined := append([]byte{78, 1}, foreign...)
	combined = append(combined, message[:len(message)-1]...)
	combined = append(combined, foreign...)
	combined = append(combined, 0x80, 0, 0)
	want := append([]byte{78, 1}, foreign...)
	want = append(want, foreign...)
	check(addNAL(nil, combined), addNAL(nil, append(want, 0x80)))
	single := addNAL(nil, append([]byte{78, 1}, message...))
	check(append(bytes.Clone(single), single...), nil)
	suffix := bytes.Clone(single)
	suffix[4] = 80
	if clean, _, ok, err := ExtractFrameTagForCodec("hevc", suffix); err != nil || ok || !bytes.Equal(clean, suffix) {
		t.Fatal("suffix changed")
	}
	other := addNAL(nil, append([]byte{78, 1}, framePayload(FrameTag{Epoch: 2})...))
	wrongSize := bytes.Clone(single)
	wrongSize[7] = 47
	brokenEscape := bytes.Replace(single, []byte{0, 0, 3}, []byte{0, 0, 3, 4}, 1)
	for _, bad := range [][]byte{wrongSize, brokenEscape, append(bytes.Clone(single), 4), single[:len(single)-1],
		append(bytes.Clone(single), other...), {0, 0, 1, 78, 0, 0x80}, {0, 0, 1, 78, 1}} {
		if _, _, ok, err := ExtractFrameTagForCodec("hevc", bad); err == nil || ok {
			t.Fatalf("accepted %x", bad)
		}
	}
	for _, bad := range [][]byte{prefix, append(bytes.Clone(au), make([]byte, MaxAU-len(au))...)} {
		if _, err := AttachFrameTagForCodec("hevc", bad, tag); err == nil {
			t.Fatal("invalid AU accepted")
		}
	}
	for _, codec := range []string{"", "h264"} {
		h264 := addNAL(nil, []byte{0x65, 8})
		b, err := AttachFrameTagForCodec(codec, h264, tag)
		if err != nil {
			t.Fatal(err)
		}
		clean, got, ok, err := ExtractFrameTagForCodec(codec, b)
		if err != nil || !ok || got != tag || !bytes.Equal(clean, h264) {
			t.Fatal("H264 delegation")
		}
	}
}
