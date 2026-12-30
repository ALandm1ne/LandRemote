package rendezvous

import (
	"encoding/json"
	"testing"
)

func TestRemoteUpdateVideoLeg(t *testing.T) {
	var h VideoHello
	if DecodeVideoLeg([]byte(`{"video":true,"host_update":1}`), &h) != nil || h.HostUpdate != 1 {
		t.Fatal("missing update capability")
	}
	var r VideoReady
	if DecodeVideoLeg([]byte(`{"app_version":"1.2.3","hostVersion":"1.2.3","host_update":1,"remoteUpdateEligible":true,"remoteUpdateVersion":"1.2.4","remoteUpdateSecurityCritical":true}`), &r) != nil ||
		r.HostVersion != r.AppVersion || r.HostVersion != "1.2.3" || r.HostUpdate != 1 || !r.RemoteUpdateEligible || r.RemoteUpdateVersion != "1.2.4" || !r.RemoteUpdateSecurityCritical {
		t.Fatal("lost update advertisement")
	}
	for _, change := range []func(*VideoReady){
		func(v *VideoReady) { v.AppVersion = "1.2.2" },
		func(v *VideoReady) { v.HostVersion = "1.2.2" },
		func(v *VideoReady) { v.HostUpdate = 0 },
		func(v *VideoReady) { v.RemoteUpdateEligible = false },
		func(v *VideoReady) { v.RemoteUpdateVersion = "1.2.5" },
		func(v *VideoReady) { v.RemoteUpdateSecurityCritical = false },
	} {
		other := r
		change(&other)
		if r.SameBaselineSessionScope(other) {
			t.Fatal("baseline changed update scope")
		}
	}
	for _, raw := range []string{`{"host_update":null}`, `{"Host_Update":1}`, `{"host_update":1,"host_update":1}`, `{"remoteUpdateEligible":null}`, `{"RemoteUpdateVersion":"1.2.4"}`, `{"resume_update_id":"invalid"}`} {
		if DecodeVideoLeg([]byte(raw), new(VideoReady)) == nil {
			t.Fatal("invalid READY", raw)
		}
	}
	if DecodeVideoLeg([]byte(`{"remoteUpdateEligible":true}`), new(VideoHello)) == nil || DecodeVideoLeg([]byte(`{"caps":{"Host_Update_V1":true}}`), new(SDPPayload)) == nil {
		t.Fatal("wrong update direction or aliased capability")
	}
	if wire, err := json.Marshal(ByePayload{Reason: ByeLocalClose}); err != nil || string(wire) != `{"reason":"local_close"}` {
		t.Fatal("legacy BYE changed")
	}
}
