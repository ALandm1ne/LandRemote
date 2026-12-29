package main

import (
	"encoding/json"
	"testing"

	"landremote/internal/rendezvous"
)

func mobileHello() rendezvous.VideoHello {
	v := rendezvous.BuildControllerVideoOffer(baselineVideoCaps(), "h264", false, true)
	return rendezvous.VideoHello{DesktopScope: rendezvous.DesktopScopeOrdinaryOnly, MobileForegroundV1: true, TextInputV1: true, TextTargetV1: true, VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, VideoV2: &v, FrameGeometryV1: true, SourceLeaseV1: true}}
}
func TestMobileContractFourLegIntersection(t *testing.T) {
	h := mobileHello()
	r := rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop", VideoV2: selectVideo(h.VideoV2, baselineVideoCaps(), true, "mobile")}}
	if mobileReady(h, &r, false) != nil || r.TextInputV1 || r.TextTargetV1 {
		t.Fatal("uncertified host must not advertise mobile text")
	}
	if mobileReady(h, &r, true) != nil || !r.TextInputV1 || !r.TextTargetV1 {
		t.Fatal("ready")
	}
	full := rendezvous.MobileScope{OrdinaryOnly: true, Text: true}
	leg := func() rendezvous.SDPPayload {
		return rendezvous.SDPPayload{SDP: "test", ControlMode: "desktop", Caps: full.Caps(), VideoV2: (*rendezvous.VideoSDPV2)(r.VideoV2)}
	}
	if s, err := mobileAnswer(h, r, leg()); err != nil || s != full {
		t.Fatal(s, err)
	}
	for k := range full.Caps() {
		for i := range 2 {
			pair := [2]rendezvous.SDPPayload{leg(), leg()}
			delete(pair[i].Caps, k)
			s, err := rendezvous.IntersectMobileScope(h, r, pair[0], pair[1])
			if k == rendezvous.CapTextInput || k == rendezvous.CapTextTarget {
				if err != nil || s.Text || !s.OrdinaryOnly || len(s.Caps()) != 4 {
					t.Fatal(k, i)
				}
			} else if err == nil {
				t.Fatal("downgrade", k, i)
			}
		}
	}
	h.FrameGeometryV1 = false
	if _, err := mobileAnswer(h, r, leg()); err == nil {
		t.Fatal("missing geometry")
	}
	h = mobileHello()
	h.VideoV2.Formats[0].FrameProof = false
	if _, err := mobileAnswer(h, r, leg()); err == nil {
		t.Fatal("no proof")
	}
}
func TestMobileContractRejectsMalformedSecurityMembers(t *testing.T) {
	for _, dst := range []any{new(rendezvous.VideoHello), new(rendezvous.VideoReady), new(rendezvous.SDPPayload)} {
		for _, bad := range []string{`{"desktop_scope":null}`, `{"desktop_scope":false}`, `{"mobile_foreground_v1":"true"}`, `{"text_target_v1":0}`, `{"frame_geometry_v1":true,"frame_geometry_v1":true}`, `{"source_lease_v1":null}`, `{"caps":null}`, `{"caps":{"text_input_v1":null}}`, `{"caps":{"source_lease_v1":true,"source_lease_v1":false}}`, `{"control_mode":"desktop","CONTROL_MODE":""}`, `{"video_v2":null}`} {
			if rendezvous.DecodeVideoLeg([]byte(bad), dst) == nil {
				t.Errorf("%T accepted %s", dst, bad)
			}
		}
		if err := rendezvous.DecodeVideoLeg([]byte(`{"future":{"ignored":true}}`), dst); err != nil {
			t.Fatal(err)
		}
	}
}
func TestMobileContractLegacyBytesUnchanged(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true}}, `{"video":true}`},
		{rendezvous.VideoReady{VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop"}}, `{"control_mode":"desktop"}`},
		{rendezvous.SDPPayload{SDP: "s", ControlMode: "desktop", Caps: rendezvous.MobileScope{}.Caps()}, `{"sdp":"s","control_mode":"desktop"}`},
	} {
		b, err := json.Marshal(c.v)
		if err != nil || string(b) != c.want {
			t.Fatal(string(b), err)
		}
	}
}
