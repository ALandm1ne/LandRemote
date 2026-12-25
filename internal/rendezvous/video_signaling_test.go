package rendezvous

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestSignedClipboardLazyFiles(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	now := time.Now()
	for _, enabled := range []bool{false, true} {
		for _, kind := range []string{KindHello, KindReady} {
			var old, extended any
			var decoded struct {
				Lazy bool `json:"clipboard_lazy_files"`
			}
			if kind == KindHello {
				h := VideoHelloPayload{Video: true, Clipboard: true, ClipboardVersion: 2, FileTransfer: true}
				old, extended = h, VideoHello{VideoHelloPayload: h, ClipboardLazyFiles: enabled}
			} else {
				r := VideoReadyPayload{Clipboard: true, ClipboardVersion: 2, FileTransfer: true}
				old, extended = r, VideoReady{VideoReadyPayload: r, ClipboardLazyFiles: enabled}
			}
			env, err := SignEnvelope(from, to.DeviceID, kind, "session", 1, 0, extended, now)
			if err != nil || VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) != nil {
				t.Fatal("unsigned capabilities", err)
			}
			legacy, _ := json.Marshal(old)
			if err := json.Unmarshal(env.Payload, &decoded); err != nil || decoded.Lazy != enabled {
				t.Fatal("bad capability", string(env.Payload))
			}
			if !enabled && !bytes.Equal(legacy, env.Payload) {
				t.Fatal("changed legacy wire payload", string(env.Payload))
			}
			if enabled {
				env.Payload = legacy
				if VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) == nil {
					t.Fatal("unsigned lazy downgrade")
				}
			}
		}
	}
}
