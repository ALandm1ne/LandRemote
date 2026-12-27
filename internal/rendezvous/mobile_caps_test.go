package rendezvous

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestMobileFourLegs(t *testing.T) {
	controller, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	host, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	hello := VideoHello{
		VideoHelloPayload:  VideoHelloPayload{Video: true, Clipboard: true},
		ClipboardLazyFiles: true, AppVersion: "0.2.0",
	}
	ready := VideoReady{
		VideoReadyPayload:  VideoReadyPayload{ControlMode: "desktop", Clipboard: true},
		ClipboardLazyFiles: true, AppVersion: "0.2.0",
	}
	sdp := SDPPayload{SDP: "sdp", ControlMode: "desktop"}
	legacy := map[string]string{
		KindHello:  `{"clipboard":true,"video":true,"clipboard_lazy_files":true,"app_version":"0.2.0"}`,
		KindReady:  `{"clipboard":true,"control_mode":"desktop","clipboard_lazy_files":true,"app_version":"0.2.0"}`,
		KindOffer:  `{"sdp":"sdp","control_mode":"desktop"}`,
		KindAnswer: `{"sdp":"sdp","control_mode":"desktop"}`,
	}
	for _, kind := range []string{KindHello, KindReady, KindOffer, KindAnswer} {
		t.Run(kind, func(t *testing.T) {
			sender, recipient := controller, host
			if kind == KindReady || kind == KindAnswer {
				sender, recipient = host, controller
			}
			for _, capability := range []string{"", "desktop_scope_ordinary_only", "mobile_foreground_v1", "text_input_v1", "text_target_v1"} {
				h, r, p := hello, ready, sdp
				switch capability {
				case "desktop_scope_ordinary_only":
					h.DesktopScope, r.DesktopScope = "ordinary_only", "ordinary_only"
				case "mobile_foreground_v1":
					h.MobileForegroundV1, r.MobileForegroundV1 = true, true
				case "text_input_v1":
					h.TextInputV1, r.TextInputV1 = true, true
				case "text_target_v1":
					h.TextTargetV1, r.TextTargetV1 = true, true
				}
				if capability != "" {
					p.Caps = map[string]bool{capability: true}
				}
				if r.SameBaselineSessionScope(ready) != (capability == "") || ready.SameBaselineSessionScope(r) != (capability == "") {
					t.Fatal("wrong replacement scope", capability)
				}
				var payload any = p
				switch kind {
				case KindHello:
					payload = h
				case KindReady:
					payload = r
				}
				env, err := SignEnvelope(sender, recipient.DeviceID, kind, "mobile", 1, 0, payload, now)
				if err != nil {
					t.Fatal(err)
				}
				if err := VerifyEnvelope(env, sender.Public, sender.DeviceID, recipient.DeviceID, now); err != nil {
					t.Fatal(err)
				}
				if capability == "" {
					if string(env.Payload) != legacy[kind] {
						t.Fatalf("legacy payload changed: %s", env.Payload)
					}
					continue
				}
				switch kind {
				case KindHello, KindReady:
					field := `"` + capability + `":true`
					if capability == "desktop_scope_ordinary_only" {
						field = `"desktop_scope":"ordinary_only"`
					}
					if !bytes.Contains(env.Payload, []byte(field)) {
						t.Fatal("missing field", field)
					}
				case KindOffer, KindAnswer:
					var got SDPPayload
					if err := json.Unmarshal(env.Payload, &got); err != nil || !got.Caps[capability] {
						t.Fatal("missing echo", capability)
					}
				}
				env.Payload = json.RawMessage(legacy[kind])
				if VerifyEnvelope(env, sender.Public, sender.DeviceID, recipient.DeviceID, now) == nil {
					t.Fatalf("unsigned downgrade: %s", capability)
				}
			}
		})
	}
}
