package viewerwire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"testing/iotest"

	"landremote/internal/media"
)

func TestB5ViewerGolden(t *testing.T) {
	data, err := os.ReadFile("../../testdata/viewer-pipe-v2-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases map[string]struct {
			Type       Kind
			JSON       string
			WireBase64 []byte
		}
		InvalidFrames []struct {
			Name       string
			WireBase64 []byte
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden.Cases) < 6 || len(golden.InvalidFrames) < 11 {
		t.Fatal("incomplete viewer corpus")
	}
	for name, tc := range golden.Cases {
		t.Run(name, func(t *testing.T) {
			dir := CoreToViewer
			if tc.Type == KindPresent2 || tc.Type == KindConfigAck {
				dir = ViewerToCore
			}
			r := bytes.NewReader(tc.WireBase64)
			h, err := ReadHeader(iotest.OneByteReader(r), dir, Capabilities{Version: 2})
			if err != nil || h.Kind != tc.Type || int(h.PayloadLen) != r.Len() {
				t.Fatalf("header = %+v, %v", h, err)
			}
			raw := tc.WireBase64[HeaderSize:]
			var got any
			switch h.Kind {
			case KindVideoConfig:
				got, err = DecodeVideoConfig(raw)
			case KindConfigAck:
				got, err = DecodeConfigAck(raw)
			case KindPresent2:
				got, err = DecodePresentReceipt(raw)
			case KindVideoAU2:
				// Only the envelope is common to desktop and mobile kind 31.
				if _, err := DecodeAU2(tc.WireBase64); err == nil {
					t.Fatal("accepted legacy AU as mobile")
				}
				return
			case KindPathStats:
				return // Framing only.
			default:
				t.Fatalf("unhandled golden record %d", h.Kind)
			}
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(got)
			if err != nil || !bytes.Equal(encoded, raw) || string(encoded) != tc.JSON {
				t.Fatalf("lossy JSON: %s, %v", encoded, err)
			}
		})
	}
	for _, tc := range golden.InvalidFrames {
		t.Run(tc.Name, func(t *testing.T) {
			if _, err := DecodeAU2(tc.WireBase64); err == nil {
				t.Fatal("accepted invalid AU")
			}
			if _, err := DecodePresentReceipt(tc.WireBase64[HeaderSize:]); err == nil {
				t.Fatal("accepted invalid receipt")
			}
		})
	}
}

func TestMobileAU2Golden(t *testing.T) {
	au := media.AccessUnit{
		ID:        media.AUIdentity{Epoch: 0x0807060504030201, ConfigID: 0x0c0b0a09, Seq: 0x1817161514131211},
		RawRTP90k: 0x1c1b1a19, ReceivedNS: 0x2827262524232221, CaptureNS: -2,
		Keyframe: true, Tagged: true, Data: []byte{0, 0, 0, 1, 0x65, 0x80},
		ContinuousPTS: 15, MonoRecvNS: 23, Tag: media.FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0xbb, 0xaa}},
	}
	const want = "360000001f000000" +
		"0102030405060708090a0b0c03000000" +
		"1112131415161718191a1b1c00000000" +
		"2122232425262728feffffffffffffff" +
		"000000016580"
	wire, err := EncodeAU2(au)
	if err != nil || hex.EncodeToString(wire) != want {
		t.Fatalf("packet %x, %v", wire, err)
	}
	au.Data[4] = 0
	if wire[60] != 0x65 {
		t.Fatal("packet still aliases source")
	}
	au.Data[4] = 0x65
	au.ContinuousPTS, au.MonoRecvNS, au.Tag = 0, 0, media.FrameTag{}
	got, err := DecodeAU2(wire)
	if err != nil || !reflect.DeepEqual(got, au) {
		t.Fatalf("decoded %+v, %v", got, err)
	}
}
