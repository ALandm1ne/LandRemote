package rendezvous

import (
	"encoding/json"
	"testing"
)

func TestVideoAudioCapability(t *testing.T) {
	for _, tc := range []struct {
		wire    string
		payload any
	}{
		{`{"video":true}`, &VideoHelloPayload{}}, {`{}`, &VideoReadyPayload{}},
		{`{"video":true,"audio":true}`, &VideoHelloPayload{}}, {`{"audio":true}`, &VideoReadyPayload{}},
	} {
		if err := json.Unmarshal([]byte(tc.wire), tc.payload); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(tc.payload)
		if err != nil || string(got) != tc.wire {
			t.Fatalf("%s round trip: %s, %v", tc.wire, got, err)
		}
	}
}
