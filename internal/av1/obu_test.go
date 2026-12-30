package av1

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

// 1280x720 Main, level 5.1, explicit BT.709, limited range. Test frames
// contain just the prefix consumed by the inspector, without coded pixels.
const sequence = "0a0e0000006aa67fd9e00c1010101040"

// RTX 5070 Ti NVENC, forced key, 640x360 uniform NV12, 60 fps, BT.709 limited.
const nvencKey = "12000a0e00000046627fb380433202020208321c100102c100820820200080004098669d52e60883bb36cadfc548fdda"

func fromHex(t testing.TB, src string) []byte {
	t.Helper()
	b, err := hex.DecodeString(src)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAV1InspectKeyFrame(t *testing.T) {
	for _, tc := range []struct {
		name, hex   string
		key, usable bool
	}{
		{"NVENC", nvencKey, true, true},
		{"key", "1200" + sequence + "320110", true, true},
		{"frame header and tile", sequence + "1a0110220101", true, true},
		{"extension and padded length", sequence + "362081800010", true, true},
		{"no sequence", "320110", true, false},
		{"hidden key", sequence + "320100", true, false},
		{"inter", sequence + "320130", false, false},
		{"show existing", sequence + "1a0188", false, false},
		{"intra only", sequence + "320150", false, false},
		{"switch", sequence + "320170", false, false},
		{"reduced still", "0a07182a67fd9e0004320180", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tu := fromHex(t, tc.hex)
			if err := ValidateTemporalUnit(tu); err != nil {
				t.Fatal(err)
			}
			if key, usable := InspectKeyFrame(tu); key != tc.key || usable != tc.usable {
				t.Fatalf("got key=%v usable=%v", key, usable)
			}
		})
	}
}

func TestAV1NVENCSequenceDimensions(t *testing.T) {
	tu := fromHex(t, nvencKey)
	s, err := ParseSequenceHeader(tu[4:18])
	if err != nil || s.MaxWidth != 640 || s.MaxHeight != 360 {
		t.Fatalf("got %+v, %v", s, err)
	}
}

func TestAV1SequenceHeader(t *testing.T) {
	for _, tc := range []struct {
		payload                       string
		frameIDBits, presentationBits int
	}{
		{sequence[4:], 0, 0},
		{"182a67fd9e0004", 0, 0}, // reduced still, color description absent
		{"0400000004000000f2600000d54cffb3c0182020202080", 0, 0}, // timing with equal picture interval
		// Decoder model, two operating points, initial display delay, order hints, frame IDs.
		{"0400000004000000f13800000009cf0800350101c8404254cffb3e68075a0808080820", 8, 8},
	} {
		payload := fromHex(t, tc.payload)
		s, err := ParseSequenceHeader(payload)
		if err != nil || s.MaxWidth != 1280 || s.MaxHeight != 720 ||
			s.frameIDBits != tc.frameIDBits || s.presentationBits != tc.presentationBits {
			t.Fatalf("%x: %+v, %v", payload, s, err)
		}
		if tc.frameIDBits != 0 {
			header := append([]byte{0x0a, byte(len(payload))}, payload...)
			if err := ValidateTemporalUnit(append(header, 0x32, 2, 0x10, 0)); err == nil {
				t.Fatal("accepted truncated frame ID")
			}
			if _, usable := InspectKeyFrame(append(header, 0x32, 3, 0x10, 0, 0)); !usable {
				t.Fatal("rejected complete frame ID")
			}
		}
	}
	for name, bit := range map[string]int{
		"profile": 2, "invalid reduced still": 4, "high bitdepth": 73, "monochrome": 74,
		"primaries": 83, "transfer": 91, "matrix": 99, "full range": 100, "trailing bit": 105,
	} {
		tu := fromHex(t, sequence+"320110")
		tu[2+bit/8] ^= 0x80 >> (bit % 8)
		if err := ValidateTemporalUnit(tu); err == nil {
			t.Errorf("accepted invalid %s", name)
		}
		if _, usable := InspectKeyFrame(tu); usable {
			t.Errorf("usable with invalid %s", name)
		}
	}
}

var testUUID = [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

func TestAV1Malformed(t *testing.T) {
	bad := [][]byte{
		{0xb2, 1, 0x10}, {0x33, 1, 0x10}, {0x30, 0x10}, // forbidden, reserved, no size
		{0x36}, {0x36, 1, 1, 0x10}, // truncated or reserved extension
		{0x32, 0}, {0x32, 2, 0x10}, {0x32, 0x80}, // empty, truncated frame, unfinished size
		{0x32, 0x81, 0x80, 0x80, 0x80, 0x10, 0x10},                      // size exceeds uint32
		{0x32, 0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0, 0x10}, // nine-byte size
		{0x32, 0x81, 0x80, 0x80, 2},                                     // declaration exceeds MaxAU
		{0x32, 1, 0x10, 0x12}, {0x32, 1, 0x10, 0x2a, 1, 0x80},           // malformed suffix
		{0x0a, 1, 0x80, 0x32, 1, 0x10}, {0x32, 1, 0x10, 0x32, 1, 0x10},
		fromHex(t, "320110"+sequence), make([]byte, MaxAU+1),
	}
	tu := fromHex(t, "1200"+sequence+"320110")
	for i := range tu {
		bad = append(bad, tu[:i])
	}
	for i, b := range bad {
		if err := ValidateTemporalUnit(b); err == nil {
			t.Errorf("accepted malformed unit %d", i)
		}
		if _, err := AttachFrameTag(b, testUUID, 1, 2, [16]byte{}); err == nil {
			t.Errorf("tagged malformed unit %d", i)
		}
		if _, _, _, _, _, err := ExtractFrameTag(b, testUUID); err == nil {
			t.Errorf("passed through malformed unit %d", i)
		}
	}
}

func TestAV1TagBounds(t *testing.T) {
	// At this size the frame uses a four-byte LEB128 length.
	tu := make([]byte, MaxAU)
	tu[0] = 0x32
	for _, n := range []int{MaxAU - tagSize, MaxAU - tagSize + 1, MaxAU} {
		binary.PutUvarint(tu[1:], uint64(n-5))
		if err := ValidateTemporalUnit(tu[:n]); err != nil {
			t.Fatal(err)
		}
		out, err := AttachFrameTag(tu[:n], testUUID, 1, 2, [16]byte{})
		if (err == nil) != (n+tagSize <= MaxAU) || len(out) > MaxAU {
			t.Fatalf("size %d: %d, %v", n, len(out), err)
		}
	}
	tu = append(bytes.Repeat([]byte{0x7a, 0}, maxOBUs-1), 0x32, 1, 0x10)
	if err := ValidateTemporalUnit(tu); err != nil {
		t.Fatal(err)
	}
	if _, err := AttachFrameTag(tu, testUUID, 1, 2, [16]byte{}); err != ErrResourceLimit {
		t.Fatalf("tag exceeded OBU count: %v", err)
	}
	if err := ValidateTemporalUnit(append(tu, 0x7a, 0)); err != ErrResourceLimit {
		t.Fatalf("OBU count limit: %v", err)
	}
}

func TestAV1FrameTag(t *testing.T) {
	// Include foreign extended metadata, a UUID collision in an unrelated
	// message and raw start-code bytes in the tile. Preserve padded lengths.
	prefix := fromHex(t, "1200"+sequence+"2e00840004b5aa802a1304b6")
	prefix = append(prefix, testUUID[:]...)
	prefix = append(prefix, 0x80)
	tu := append(bytes.Clone(prefix), fromHex(t, "1a011022030000017a00")...)
	proof := [16]byte{0, 0, 1, 2, 3}
	stamped, err := AttachFrameTag(tu, testUUID, 1, 2, proof)
	if err != nil || !bytes.HasPrefix(stamped, prefix) || stamped[len(prefix)] != 0x2a {
		t.Fatalf("misplaced tag: %x, %v", stamped, err)
	}
	again, err := AttachFrameTag(stamped, testUUID, 1, 2, proof)
	if err != nil {
		t.Fatal(err)
	}
	clean, e, s, p, found, err := ExtractFrameTag(again, testUUID)
	if err != nil || !found || e != 1 || s != 2 || p != proof || !bytes.Equal(clean, tu) {
		t.Fatalf("round trip: %x %d %d %x %v %v", clean, e, s, p, found, err)
	}
	conflict, err := AttachFrameTag(stamped, testUUID, 1, 3, proof)
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(stamped)
	bad[len(prefix)+tagSize-1] ^= 0x80
	short := append([]byte{0x2a, 18, 4, 0xb5}, testUUID[:]...)
	for _, b := range [][]byte{conflict, bad, append(short, tu[len(prefix):]...)} {
		if _, _, _, _, found, err := ExtractFrameTag(b, testUUID); err == nil || found {
			t.Fatal("accepted invalid or conflicting tag")
		}
	}
	untagged := fromHex(t, sequence+"320110")
	allocs := testing.AllocsPerRun(100, func() {
		clean, _, _, _, found, err := ExtractFrameTag(untagged, testUUID)
		if err != nil || found || &clean[0] != &untagged[0] {
			t.Fatal("rewrote untagged frame")
		}
	})
	if allocs != 0 {
		t.Fatalf("allocated %g times on passthrough", allocs)
	}
}

func FuzzAV1FrameTag(f *testing.F) {
	f.Add(fromHex(f, nvencKey))
	f.Add(fromHex(f, "1200"+sequence+"2a0404b5aa801a0110220101"))
	f.Add([]byte{0x32, 1, 0x30})
	f.Fuzz(func(t *testing.T, tu []byte) {
		_, _, _, _, found, err := ExtractFrameTag(tu, testUUID)
		if err != nil || found {
			return
		}
		tagged, err := AttachFrameTag(tu, testUUID, 1, 2, testUUID)
		if err == ErrResourceLimit {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		clean, e, s, proof, found, err := ExtractFrameTag(tagged, testUUID)
		if err != nil || !found || e != 1 || s != 2 || proof != testUUID || !bytes.Equal(tu, clean) {
			t.Fatal("frame tag did not round trip")
		}
	})
}
