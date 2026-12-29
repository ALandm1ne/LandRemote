package media

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestSourceGeometryPrivateSEI(t *testing.T) {
	g := SourceGeometry{1, 2, -100, 10, 2560, 1440, 1920, 1080, 1, 2, 1918, 1076}
	body, err := EncodeSourceGeometry(g)
	if err != nil || len(body) != SourceGeometryBodySize || binary.BigEndian.Uint64(body[4:]) != 1 || binary.BigEndian.Uint32(body[20:]) != 0xffffff9c || geometryUUID == frameUUID {
		t.Fatal("wire")
	}
	for i := range body {
		if _, err := DecodeSourceGeometry(body[:i]); err == nil {
			t.Fatal("truncation", i)
		}
	}
	for i := range 4 {
		b := bytes.Clone(body)
		b[i] ^= 1
		if _, err := DecodeSourceGeometry(b); err == nil {
			t.Fatal("header", i)
		}
	}
	for _, codec := range []string{"h264", "hevc"} {
		b := []byte{0, 0, 0, 1, 0x65, 1, 2}
		if codec == "hevc" {
			b[4] = 19 << 1
		}
		tag := FrameTag{Epoch: 1, Serial: 3, Proof: [16]byte{1}}
		legacy, err := AttachFrameTagForCodec(codec, b, tag)
		if err != nil {
			t.Fatal(err)
		}
		au, err := AttachSourceGeometryForCodec(codec, legacy, g)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := AttachSourceGeometryForCodec(codec, au, g); err == nil {
			t.Fatal("duplicate")
		}
		clean, got, ok, err := ExtractSourceGeometryForCodec(codec, au)
		if !ok || err != nil || got != g || !bytes.Equal(clean, legacy) {
			t.Fatal(codec, err)
		}
		clean, tagged, ok, err := ExtractFrameTagForCodec(codec, au)
		if !ok || tagged != tag || err != nil {
			t.Fatal(codec, err)
		}
		clean, got, ok, err = ExtractSourceGeometryForCodec(codec, clean)
		if !ok || err != nil || got != g || !bytes.Equal(clean, b) {
			t.Fatal(codec, err)
		}
	}
	g.VideoX = ^uint32(0)
	if g.Valid() {
		t.Fatal("overflow")
	}
}
func TestSourceLeaseBody(t *testing.T) {
	for state := byte(0); state <= 4; state++ {
		l := SourceLease{State: state, ProbeSeq: 9, MediaEpoch: 7, SourceRevision: 2, DisplayRevision: 1}
		b, err := EncodeSourceLease(l)
		if err != nil || len(b) != 32 || b[0] != 1 || b[1] != state || b[7] != 9 || b[15] != 7 || b[23] != 2 || b[31] != 1 {
			t.Fatal("layout")
		}
		if r, err := DecodeSourceLease(b); err != nil || r != l {
			t.Fatal(r, err)
		}
		b[1] = 5
		if _, err := DecodeSourceLease(b); err == nil {
			t.Fatal("invalid state")
		}
	}
}
