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
