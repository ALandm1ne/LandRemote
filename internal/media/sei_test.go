package media

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFrameTagGolden(t *testing.T) {
	tag := FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0, 0, 0, 1, 0, 0, 2, 0, 0, 3, 0, 0, 4}}
	const before = "00000001670900000001680900000001060501ee80"
	const receipt = "00000001060530c1cee24842954618b102516d79af43a900000300000300000300010000030000030000030002000003000100000302000003030000040000030080"
	const slice = "000000016507"
	au := decodeHex(t, before+slice)
	stamped, err := AttachFrameTag(au, tag)
	if err != nil || !bytes.Equal(stamped, decodeHex(t, before+receipt+slice)) {
		t.Fatalf("got %x: %v", stamped, err)
	}
	clean, got, ok, err := ExtractFrameTag(stamped)
	if err != nil || !ok || got != tag || !bytes.Equal(clean, au) {
		t.Fatalf("%+v %x: %v", got, clean, err)
	}

	foreign := decodeHex(t, "ff0102eeee0501cc") // extended type and unrelated user data
	msg := decodeHex(t, receipt)[5:]
	merged := append([]byte{6}, foreign...)
	merged = append(merged, msg[:len(msg)-1]...)
	merged = append(merged, foreign...)
	merged = append(merged, 0x80)
	want := append([]byte{6}, foreign...)
	want = append(want, foreign...)
	want = append(want, 0x80)
	clean, got, ok, err = ExtractFrameTag(AppendNAL(nil, merged))
	if err != nil || !ok || got != tag || !bytes.Equal(clean, AppendNAL(nil, want)) {
		t.Fatalf("merged: %+v %x %v", got, clean, err)
	}

	untagged := decodeHex(t, "000001060501ef80")
	clean, _, ok, err = ExtractFrameTag(untagged)
	if err != nil || ok || &clean[0] != &untagged[0] {
		t.Fatal("rewrote foreign SEI")
	}
	again, _ := AttachFrameTag(stamped, tag)
	if _, _, ok, err := ExtractFrameTag(again); !ok || err != nil {
		t.Fatal("duplicate")
	}
	tag.Proof[0]++
	other, _ := AttachFrameTag(stamped, tag)
	for _, bad := range [][]byte{nil, {5}, other, bytes.Replace(stamped, []byte{0, 0, 3}, []byte{0, 0, 2}, 1), decodeHex(t, receipt[:len(receipt)-2]), make([]byte, MaxAU+1)} {
		if _, _, _, err := ExtractFrameTag(bad); err == nil {
			t.Fatal("accepted malformed SEI")
		}
	}
	if _, err := AttachFrameTag(untagged, tag); err == nil {
		t.Fatal("no VCL")
	}
}

func TestHEVCTagPreservesStartCodes(t *testing.T) {
	tag := FrameTag{Epoch: 3, Serial: 4}
	au := decodeHex(t, "0000014e010501098000000126018000000001500180")
	stamped, err := AttachFrameTagForCodec("hevc", au, tag)
	if err != nil {
		t.Fatal(err)
	}
	clean, got, ok, err := ExtractFrameTagForCodec("hevc", stamped)
	if err != nil || !ok || got != tag || !bytes.Equal(clean, au) {
		t.Fatalf("%+v %x %v", got, clean, err)
	}
}

func TestFrameTagAV1Golden(t *testing.T) {
	tag := FrameTag{
		Epoch: 0x0102030405060708, Serial: 0xfedcba9876543210,
		Proof: [16]byte{0, 0, 0, 1, 0, 0, 2, 0, 0, 3, 0, 0, 4},
	}
	const prefix = "12000a0e0000006aa67fd9e00c10101010402a0404b5ff80"
	const receipt = "2a3304b5c1cee24842954618b102516d79af43a9" +
		"0102030405060708fedcba98765432100000000100000200000300000400000080"
	const frame = "320110"
	au := decodeHex(t, prefix+frame)
	stamped, err := AttachFrameTagForCodec("av1", au, tag)
	if err != nil || !bytes.Equal(stamped, decodeHex(t, prefix+receipt+frame)) {
		t.Fatalf("got %x: %v", stamped, err)
	}
	clean, got, ok, err := ExtractFrameTagForCodec("av1", stamped)
	if err != nil || !ok || got != tag || !bytes.Equal(clean, au) {
		t.Fatalf("round trip: %+v, %x: %v", got, clean, err)
	}
	clean, _, ok, err = ExtractFrameTagForCodec("av1", au)
	if err != nil || ok || &clean[0] != &au[0] {
		t.Fatal("rewrote foreign AV1 metadata")
	}
}
