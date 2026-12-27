package viewerwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"landremote/internal/media"
)

func testHeader(t *testing.T, k Kind, n uint32, dir Direction, caps Capabilities, want bool) {
	t.Helper()
	// Never read past the header even when the length is accepted.
	var buf [9]byte
	binary.LittleEndian.PutUint32(buf[:], n)
	binary.LittleEndian.PutUint16(buf[4:], uint16(k))
	r := bytes.NewReader(buf[:])
	h, err := ReadHeader(r, dir, caps)
	if (err == nil) != want || r.Len() != 1 || err != nil && h != (Header{}) ||
		err == nil && (h.PayloadLen != n || h.Kind != k) {
		t.Fatalf("kind %d length %d direction %d caps %+v got %+v, %v", k, n, dir, caps, h, err)
	}
}

func TestRejectReserved61To63(t *testing.T) {
	for _, k := range []Kind{61, 62, 63} {
		for _, dir := range []Direction{ViewerToCore, CoreToViewer} {
			for _, caps := range []Capabilities{{}, {Version: 1}, {Version: 2}, {Version: 2, Extensions: map[Kind]bool{61: true, 62: true, 63: true}}} {
				for _, n := range []uint32{0, 1, 2, 100, 1024, 65537, math.MaxUint32} {
					testHeader(t, k, n, dir, caps, false)
				}
			}
		}
	}
}

func TestB5RejectWrongRole(t *testing.T) {
	caps := Capabilities{Version: 2, Extensions: map[Kind]bool{}}
	for _, tc := range []struct {
		k     Kind
		dir   Direction
		limit uint32
	}{
		{KindCursor, CoreToViewer, 131072},
		{KindConfigAck, ViewerToCore, 65536},
		{KindPresent2, ViewerToCore, 65536},
		{KindVideoConfig, CoreToViewer, 65536},
		{KindVideoAU2, CoreToViewer, 48 + (4 << 20)},
		{KindPathStats, CoreToViewer, 65536},
		{KindInputEvent2, ViewerToCore, 1024},
		{KindMappedPointer, ViewerToCore, 512},
		{KindSourcePresentationState, CoreToViewer, 2048},
		{KindViewportState, CoreToViewer, 8192},
	} {
		if tc.k > KindPathStats {
			testHeader(t, tc.k, tc.limit, tc.dir, caps, false)
			caps.Extensions[tc.k] = true
		}
		testHeader(t, tc.k, tc.limit, tc.dir, caps, true)
		testHeader(t, tc.k, tc.limit+1, tc.dir, caps, false)
		testHeader(t, tc.k, tc.limit, CoreToViewer+ViewerToCore-tc.dir, caps, false)
		testHeader(t, tc.k, tc.limit, 0, caps, false)
		for _, n := range []uint32{0, 1, math.MaxUint32} {
			testHeader(t, tc.k, n, tc.dir, caps, false)
		}
		forged := tc.k + 0x100
		caps.Extensions[forged] = true
		testHeader(t, forged, tc.limit, tc.dir, caps, false)
	}
	for _, k := range []Kind{0, 42, 43, 47, 48, 49, 59, 64, math.MaxUint16} {
		caps.Extensions[k] = true
		testHeader(t, k, 128, ViewerToCore, caps, false)
		testHeader(t, k, 128, CoreToViewer, caps, false)
	}
}

func TestNegotiatedHeader(t *testing.T) {
	v1, v2 := Capabilities{Version: 1}, Capabilities{Version: 2, MaxAU: 5}
	testHeader(t, KindHello, 45, ViewerToCore, Capabilities{}, true)
	testHeader(t, KindHello, 45, ViewerToCore, v2, false)
	testHeader(t, KindPresent, 12, ViewerToCore, v1, true)
	testHeader(t, KindPresent, 12, ViewerToCore, v2, false)
	testHeader(t, KindVideoAU, 33, CoreToViewer, v1, true)
	testHeader(t, KindVideoAU, 33, CoreToViewer, v2, false)
	testHeader(t, KindVideoAU2, 53, CoreToViewer, v1, false)
	testHeader(t, KindVideoAU2, 53, CoreToViewer, v2, true)
	testHeader(t, KindVideoAU2, 54, CoreToViewer, v2, false)
	testHeader(t, KindVideoAU2, 48, CoreToViewer, v2, false)
	testHeader(t, KindConfigAck, 2, ViewerToCore, v2, false)
	testHeader(t, KindSetClipboardSync, 12, ViewerToCore, v2, false)
	testHeader(t, KindAudioOutputState, 12, CoreToViewer, v2, false)
	testHeader(t, KindMediaState, 12, CoreToViewer, v2, false)
	v2.ClipboardControls, v2.AudioOutputControls, v2.MediaControls = true, true, true
	testHeader(t, KindSetClipboardSync, 12, ViewerToCore, v2, true)
	testHeader(t, KindAudioOutputState, 12, CoreToViewer, v2, true)
	testHeader(t, KindMediaState, 12, CoreToViewer, v2, true)
}

func TestMalformedAU2(t *testing.T) {
	au := media.AccessUnit{ID: media.AUIdentity{Epoch: 1, ConfigID: 1, Seq: 1}, Data: []byte{0, 0, 1, 0x65}}
	wire, err := EncodeAU2(au)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < len(wire); n++ {
		if _, err := DecodeAU2(wire[:n]); err == nil {
			t.Fatalf("accepted truncation at %d", n)
		}
	}
	if _, err := DecodeAU2(append(wire, 0)); err == nil {
		t.Fatal("accepted trailing data")
	}
	for i, value := range map[int]byte{4: 30, 5: 1, 6: 1, 7: 1, 8: 0, 16: 0, 20: 4, 23: 128, 24: 0, 36: 1, 39: 1, 56: 1, 58: 2} {
		b := bytes.Clone(wire)
		b[i] = value
		if _, err := DecodeAU2(b); err == nil {
			t.Fatalf("accepted corruption at %d", i)
		}
	}
	for _, data := range [][]byte{nil, {0, 0, 1}, {0, 0, 0, 2, 0x65, 1}, make([]byte, media.MaxAU+1)} {
		au.Data = data
		if _, err := EncodeAU2(au); err == nil {
			t.Fatal("accepted invalid Annex B or size")
		}
	}
}

func TestMalformedJSON(t *testing.T) {
	const valid = `{"configId":7,"epoch":"9","ok":true,"reason":""}`
	for _, raw := range []string{
		valid + " {}", valid + "x", "[]", "null", valid + strings.Repeat(" ", MaxJSON),
		`{"configId":7,"epoch":"9","ok":true}`,
		`{"configId":7,"epoch":"9","ok":false,"reason":null}`,
		`{"configId":7,"epoch":"9","ok":true,"reason":"","ok":false}`,
		`{"configId":7,"epoch":"9","ok":true,"reason":"","o\u006b":false}`,
		`{"configId":7,"epoch":"9","ok":true,"reason":"","other":1}`,
		strings.Replace(valid, `"ok"`, `"OK"`, 1),
		strings.Replace(valid, `""`, `"\ud800"`, 1),
		strings.Replace(valid, `""`, `"\udfff"`, 1),
		strings.Replace(valid, `""`, "\"\xff\"", 1),
		strings.Replace(valid, `""`, `"`+strings.Repeat("a", 129)+`"`, 1),
	} {
		if _, err := DecodeConfigAck([]byte(raw)); err == nil {
			t.Errorf("accepted %.128q", raw)
		}
	}
	for _, bad := range []string{"0", "-1", "7.0", "7e0", "4294967296", `"7"`} {
		if _, err := DecodeConfigAck([]byte(strings.Replace(valid, "7", bad, 1))); err == nil {
			t.Errorf("accepted configId %s", bad)
		}
	}
	for _, bad := range []string{"9", `"0"`, `"09"`, `"+9"`, `"9.0"`, `"9e0"`, `"\u0039"`, `"18446744073709551616"`} {
		if _, err := DecodeConfigAck([]byte(strings.Replace(valid, `"9"`, bad, 1))); err == nil {
			t.Errorf("accepted epoch %s", bad)
		}
	}
	var dst struct {
		Body json.RawMessage `json:"body"`
	}
	for _, raw := range []string{`{"body":{"x":1,"x":2}}`, `{"body":[{"a":1,"\u0061":2}]}`, `{"body":"\ud800"}`} {
		if err := DecodeStrictJSON([]byte(raw), &dst); err == nil {
			t.Errorf("accepted nested malformed record %q", raw)
		}
	}
	if err := DecodeStrictJSON([]byte(`{"body":"\ud83d\ude42"}`), &dst); err != nil {
		t.Fatal(err)
	}
}
