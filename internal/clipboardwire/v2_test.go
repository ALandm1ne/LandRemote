package clipboardwire

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"reflect"
	"testing"
)

var testRef = Ref{[16]byte{0xaa, 0x11}, 0x12345678, 4}

func testRequest() Message {
	return Message{Ref: testRef, Opcode: OpRequest, Format: FormatUTF8, RequestID: 5}
}

func TestV2Layout(t *testing.T) {
	for op := OpOffer; op <= OpError; op++ {
		m := testRequest()
		m.Opcode = op
		n := 44
		switch op {
		case OpOffer:
			m.RequestID = 0
			m.Format |= FormatPNG
			m.TextLen = MaxTextBytes
			m.PNGLen = MaxPNGBytesV2
			n += 8
		case OpBegin:
			m.Total = 17
			m.SHA256[3] = 4
			n += 36
		case OpChunk:
			m.Offset = 19
			m.Data = []byte{1}
			n += 5
		case OpCancel, OpError:
			m.Code = CodeTimeout
			n++
		}
		b, err := EncodeV2(m)
		if err != nil || len(b) != n || b[0] != 2 || b[1] != byte(op) || b[2] != byte(m.Format) || b[3] != 0 || !bytes.Equal(b[4:20], testRef.Origin[:]) || binary.BigEndian.Uint64(b[20:]) != testRef.UpdateID || binary.BigEndian.Uint64(b[28:]) != 4 || binary.BigEndian.Uint64(b[36:]) != m.RequestID {
			t.Fatal(op, b, err)
		}
		got, err := DecodeV2(b)
		if err != nil || !reflect.DeepEqual(got, m) {
			t.Fatal(got, err)
		}
		for i := 0; i < len(b); i++ {
			if _, err := DecodeV2(b[:i]); err == nil {
				t.Fatal(op, i)
			}
		}
		if _, err := DecodeV2(append(bytes.Clone(b), 0)); op != OpChunk && err == nil {
			t.Fatal("trailing bytes", op)
		}
		for _, i := range []int{0, 1, 2, 3, 36, 44} {
			if i >= len(b) || i == 44 && op == OpChunk {
				continue
			}
			bad := bytes.Clone(b)
			bad[i] = 255
			if i == 36 && op != OpOffer {
				clear(bad[36:44])
			}
			if _, err := DecodeV2(bad); err == nil {
				t.Fatal(op, i)
			}
		}
	}
	for _, mod := range []func(*Message){
		func(m *Message) { m.Flags = 1 }, func(m *Message) { m.RequestID = 0 }, func(m *Message) { m.Generation = 0 }, func(m *Message) { m.Opcode = 0 }, func(m *Message) { m.Format = 3 }, func(m *Message) { m.Data = []byte{1} },
		func(m *Message) { m.Opcode = OpBegin; m.Total = MaxTextBytes + 1 },
		func(m *Message) { m.Opcode = OpError; m.Code = CodeBusy + 1 },
		func(m *Message) { m.Opcode = OpChunk; m.Data = make([]byte, MaxChunkPayload+1) },
		func(m *Message) { m.Opcode = OpChunk; m.Data = []byte{1}; m.Offset = ^uint32(0) },
	} {
		m := testRequest()
		mod(&m)
		if _, err := EncodeV2(m); err == nil {
			t.Fatal("accepted invalid message")
		}
	}
}

func TestPNGStructureAndText(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	p := b.Bytes()
	insert := func(tag string, n int) []byte {
		x := binary.BigEndian.AppendUint32(bytes.Clone(p[:33]), uint32(n))
		x = append(x, tag...)
		x = append(x, make([]byte, n)...)
		x = binary.BigEndian.AppendUint32(x, crc32.ChecksumIEEE(x[37:]))
		return append(x, p[33:]...)
	}
	corrupt := bytes.Clone(p)
	corrupt[41] ^= 1
	end := 41 + int(binary.BigEndian.Uint32(p[33:]))
	binary.BigEndian.PutUint32(corrupt[end:], crc32.ChecksumIEEE(corrupt[37:end]))
	for i, bad := range [][]byte{p[:33], p[:len(p)-1], append(bytes.Clone(p), 0), corrupt, insert("acTL", 8), insert("tEXt", 1<<20), insert("BADX", 0)} {
		if ValidatePNG(bad) == nil {
			t.Fatal(i)
		}
	}
	for _, s := range []string{"a\x00b", "\xff"} {
		if _, err := Digest(Item{Kind: KindText, Text: s}); err == nil || ValidateData(FormatUTF8, []byte(s)) == nil {
			t.Fatal(s)
		}
	}
}

func TestDelayedEchoSequences(t *testing.T) {
	var f EchoFilter
	f.RecordOffer(testRef, 17)
	hash := [32]byte{1}
	f.RecordMaterialized(testRef, 18, hash)
	f.ReleaseOffer(testRef)
	f.RecordMaterialized(testRef, 19, hash)
	next := testRef
	next.Generation++
	if !f.SuppressOffer(testRef) || f.SuppressOffer(next) || !f.Suppress(Item{}, 17) || !f.Suppress(Item{}, 18) || f.Suppress(Item{SHA256: hash}, 19) {
		t.Fatal("ownership or recopy")
	}
}
