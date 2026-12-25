package rendezvous

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSignedDisplayCapability(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	now := time.Now()
	for _, tc := range []struct {
		kind string
		p    any
		wire string
	}{
		{KindHello, VideoHelloPayload{Video: true}, `{"video":true}`},
		{KindHello, VideoHelloPayload{Video: true, Display: true}, `{"display":true,"video":true}`},
		{KindHello, VideoHelloPayload{Video: true, ReadOnly: true}, `{"read_only":true,"video":true}`},
		{KindReady, VideoReadyPayload{}, `{}`},
		{KindReady, VideoReadyPayload{ControlMode: "desktop", Display: true}, `{"display":true,"control_mode":"desktop"}`},
	} {
		e, err := SignEnvelope(from, to.DeviceID, tc.kind, "session", 1, 0, tc.p, now)
		if err != nil || string(e.Payload) != tc.wire {
			t.Fatalf("%s: %s, %v", tc.kind, e.Payload, err)
		}
		if err = VerifyEnvelope(e, from.Public, from.DeviceID, to.DeviceID, now); err != nil {
			t.Fatal(err)
		}
		e.Payload = json.RawMessage(`{"display":false}`)
		if VerifyEnvelope(e, from.Public, from.DeviceID, to.DeviceID, now) == nil {
			t.Fatal("accepted altered capabilities")
		}
	}
}
