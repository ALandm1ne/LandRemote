package rendezvous

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSignedTransferCapabilities(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	for _, flags := range [][2]bool{{}, {true, false}, {false, true}, {true, true}} {
		for _, kind := range []string{KindHello, KindReady} {
			var payload any = &VideoReadyPayload{Clipboard: flags[0], FileTransfer: flags[1]}
			if kind == KindHello {
				payload = &VideoHelloPayload{Video: true, Clipboard: flags[0], FileTransfer: flags[1]}
			}
			now := time.Now()
			env, err := SignEnvelope(from, to.DeviceID, kind, "session", 1, 0, payload, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now); err != nil {
				t.Fatal(err)
			}
			for n, field := range []string{"clipboard", "file_transfer"} {
				if bytes.Contains(env.Payload, []byte(field)) != flags[n] {
					t.Fatal(string(env.Payload))
				}
			}
			var decoded any = &VideoReadyPayload{}
			if kind == KindHello {
				decoded = &VideoHelloPayload{}
			}
			if err = json.Unmarshal(env.Payload, decoded); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(decoded)
			if err != nil || !bytes.Equal(raw, env.Payload) {
				t.Fatal(string(raw), err)
			}
		}
	}
}

func TestSignedClipboardVersion(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	now := time.Now()
	for _, version := range []uint8{0, 1, 2} {
		for _, kind := range []string{KindHello, KindReady} {
			var p any = VideoReadyPayload{Clipboard: true, ClipboardVersion: version}
			if kind == KindHello {
				p = VideoHelloPayload{Clipboard: true, ClipboardVersion: version, Video: true}
			}
			env, err := SignEnvelope(from, to.DeviceID, kind, "session", 1, 0, p, now)
			if err != nil {
				t.Fatal(err)
			}
			verify := func() error { return VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) }
			if err := verify(); err != nil {
				t.Fatal(err)
			}
			var legacy struct {
				Clipboard bool `json:"clipboard"`
			}
			if json.Unmarshal(env.Payload, &legacy) != nil || !legacy.Clipboard || bytes.Contains(env.Payload, []byte("clipboard_version")) != (version != 0) {
				t.Fatal(string(env.Payload))
			}
			var hello VideoHelloPayload
			var ready VideoReadyPayload
			if json.Unmarshal(env.Payload, &hello) != nil || json.Unmarshal(env.Payload, &ready) != nil || hello.ClipboardVersion != version || ready.ClipboardVersion != version {
				t.Fatal(string(env.Payload))
			}
			if version == 2 {
				env.Payload = bytes.Replace(env.Payload, []byte(`"clipboard_version":2`), []byte(`"clipboard_version":1`), 1)
				if !errors.Is(verify(), ErrBadSignature) {
					t.Fatal("unsigned version downgrade")
				}
			}
		}
	}
}
