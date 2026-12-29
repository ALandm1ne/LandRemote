package rendezvous

import "testing"

func TestMobileSignedCapsStrict(t *testing.T) {
	for _, raw := range []string{`{"caps":{"mobile_foreground_v1":true,"mobile_foreground_v\u0031":true}}`, `{"caps":{"source_lease_v1":0}}`, `{"caps":{"FRAME_GEOMETRY_V1":false}}`, `{"caps":{},"caps":{}}`} {
		if DecodeVideoLeg([]byte(raw), new(SDPPayload)) == nil {
			t.Fatal(raw)
		}
	}
	var h VideoHello
	if DecodeVideoLeg([]byte(`{"video":true,"source_lease_v1":true,"frame_geometry_v1":true,"future":123}`), &h) != nil || !h.SourceLeaseV1 || !h.FrameGeometryV1 {
		t.Fatal(h)
	}
}

func TestMobileSignedTransferCaps(t *testing.T) {
	if HasMobileCaps(map[string]bool{CapFileTransfer: true, CapFileTransferV2: true}) {
		t.Fatal("legacy desktop transfer misidentified as mobile")
	}
	for _, raw := range []string{
		`{"file_transfer_version":null}`, `{"File_Transfer_Version":2}`,
		`{"clipboard_version":null}`, `{"Clipboard_Version":2}`,
	} {
		if DecodeVideoLeg([]byte(raw), new(VideoHello)) == nil || DecodeVideoLeg([]byte(raw), new(VideoReady)) == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{
		`{"file_transfer":true}`, `{"caps":{"File_Transfer_V2":true}}`,
		`{"caps":{"file_transfer":null}}`, `{"caps":{"clipboard_Lazy_Files":true}}`,
	} {
		if DecodeVideoLeg([]byte(raw), new(SDPPayload)) == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
