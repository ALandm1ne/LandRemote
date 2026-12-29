package controller

import (
	"encoding/json"
	"testing"

	"landremote/internal/clientcore"
)

type captureAudioEvents struct {
	configs []string
	packets [][]byte
}

func (a *captureAudioEvents) OnAudioConfig(cfg string) { a.configs = append(a.configs, cfg) }
func (a *captureAudioEvents) OnAudioPacket(pkt []byte) {
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	a.packets = append(a.packets, cp)
}

func TestClientSetAudioRequestAndEventsHook(t *testing.T) {
	live := &livePorts{prefs: newMediaPrefs()}
	c := newClient(mediaTestEvents{}, clientcore.Ports{})
	c.ports = live
	defer c.Close()

	ae := &captureAudioEvents{}
	c.SetAudioEvents(ae)
	if live.getAudioEvents() != ae {
		t.Fatal("SetAudioEvents did not bind to livePorts")
	}

	raw := c.Request(`{"command":"set_audio","enabled":true,"muted":false}`)
	var resp struct {
		OK      bool `json:"ok"`
		Enabled bool `json:"enabled"`
		Muted   bool `json:"muted"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil || !resp.OK || !resp.Enabled || resp.Muted {
		t.Fatalf("unexpected set_audio response: %s (%v)", raw, err)
	}
	if live.audioMuted.Load() {
		t.Fatal("expected unmuted")
	}

	// Mute live without changing enabled flag.
	raw = c.Request(`{"command":"set_audio","muted":true}`)
	if err := json.Unmarshal([]byte(raw), &resp); err != nil || !resp.OK || !resp.Enabled || !resp.Muted {
		t.Fatalf("unexpected mute response: %s (%v)", raw, err)
	}
	if !live.audioMuted.Load() {
		t.Fatal("expected livePorts.audioMuted=true")
	}

	// Reflects in stats snapshot.
	var st sessionStatsResponse
	if err := json.Unmarshal([]byte(c.Request(`{"command":"stats"}`)), &st); err != nil {
		t.Fatal(err)
	}
	if !st.AudioEnabled || !st.AudioMuted || st.AudioActive {
		t.Fatalf("unexpected stats audio state: %+v", st)
	}

	// Invalid payloads rejected.
	for _, bad := range []string{
		`{"command":"set_audio"}`,
		`{"command":"set_audio","enabled":"yes"}`,
		`{"command":"set_audio","extra":true}`,
	} {
		if got := c.Request(bad); got != invalid {
			t.Fatalf("expected invalid for %s, got %s", bad, got)
		}
	}
}
