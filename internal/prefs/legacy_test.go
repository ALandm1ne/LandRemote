package prefs

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestLegacyAndQtBridge(t *testing.T) {
	const qt = `{"bitrateMbps":80,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":192,"audioJitterMode":"smooth"}`
	o, err := FromLegacyPeerPrefsJSON(
		[]byte(`{"clipboardSync":false,"fileTransfer":true,"unknown":7}`),
		[]byte(qt),
		[]byte(`{"superScreenOnConnect":true,"resolutionMode":"follow_controller","refreshHz":144,"dpiMode":"custom","dpiByResolution":{"1920x1080":150},"restoreOnDisconnect":false}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	p := ResolveForPeer(Defaults(), o)
	if p.Transfer.ClipboardSync || !p.Transfer.FileDropEnabled || !p.Display.SuperScreenOnConnect ||
		p.Display.ResolutionMode != "follow_controller" || p.Display.RefreshHz != 144 || p.Display.DPIMode != "custom" ||
		p.Display.DPIByResolution["1920x1080"] != 150 || p.Display.RestoreOnDisconnect {
		t.Fatalf("lost legacy settings: %+v", p)
	}
	p.Media.Codec, p.Media.Chroma444, p.Media.HDR = "av1", true, true
	wire, err := ToQtBridgeJSON(p)
	if err != nil || string(wire) != qt {
		t.Fatalf("Qt v1 media = %s, %v", wire, err)
	}
	snapshot, err := FromLegacyPeerPrefsJSON([]byte(`{"mediaPrefs":` + qt + `,"fileTransfer":false,"audioVolume":0,"audioMuted":true}`))
	if err != nil {
		t.Fatal(err)
	}
	got := ResolveForPeer(Defaults(), snapshot)
	if !got.Audio.Muted || got.Audio.Volume != 0 || got.Transfer.FileDropEnabled || !got.Transfer.ClipboardSync || got.Audio.OpusBitrateKbps != 192 || got.Media.FPSCap != 30 {
		t.Fatalf("lost snapshot settings: %+v", got)
	}
	empty, err := FromLegacyPeerPrefsJSON([]byte(`{}`))
	if err != nil || !reflect.DeepEqual(empty, PeerOverride{}) {
		t.Fatal("missing values became overrides")
	}
	def := Defaults()
	def.Media.EncoderMode = "hardware"
	wire, err = ToQtBridgeJSON(def)
	if err != nil || string(wire) != `{"bitrateMbps":0,"fpsCap":0,"encoderMode":"auto","audioBitrateKbps":128,"audioJitterMode":"balanced"}` {
		t.Fatalf("Qt v1 defaults = %s, %v", wire, err)
	}
}

func TestRejectDamagedLegacyFiles(t *testing.T) {
	for _, bad := range []string{
		``, `null`, `[]`, `{}{}`, `{"fileTransfer":1}`, `{"bitrateMbps":-1}`,
		`{"fileTransfer":null}`, `{"clipboardSync":null}`,
		`{"bitrateMbps":301}`, `{"fpsCap":14}`, `{"fpsCap":241}`, `{"encoderMode":"hardware"}`,
		`{"audioBitrateKbps":100}`, `{"audioJitterMode":"fast"}`, `{"audioVolume":101}`,
		`{"dpiMode":"custom"}`, `{"resolutionMode":"custom","customHeight":480,"customWidth":639}`,
	} {
		o, err := FromLegacyPeerPrefsJSON([]byte(bad))
		v := ResolveForPeer(Defaults(), o).Transfer
		if err == nil || v.ClipboardSync || v.FileDropEnabled {
			t.Fatalf("%q did not fail closed: %+v, %v", bad, v, err)
		}
	}
}

func FuzzPreferenceJSON(f *testing.F) {
	for _, s := range []string{
		`{}`, `{"viewport":{"edgePanEnabled":2}}`, `{"audio":{"volume":-10},"media":{"fpsCap":500}}`,
		`{"display":{"dpiMode":"custom","dpiByResolution":{"0x-1":-1}}}`, `{"transfer":{"clipboardSync":false}}`,
		`{"viewport":{"scaleMode":"fill","savedWindowRect":{"width":100,"height":1}}}`,
		`{"bitrateMbps":0,"audioBitrateKbps":0}`, `{"fileTransfer":false`, `null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var g Prefs
		var o PeerOverride
		// Even partially populated destinations after a type error must be safe.
		_ = json.Unmarshal(b, &g)
		_ = json.Unmarshal(b, &o)
		p := ResolveForPeer(g, o)
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		again := p
		again.Normalize()
		if !reflect.DeepEqual(again, p) {
			t.Fatal("normalization is not idempotent")
		}
		wire, err := ToQtBridgeJSON(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := FromLegacyPeerPrefsJSON(wire); err != nil {
			t.Fatal(err)
		}
		legacy, err := FromLegacyPeerPrefsJSON(b)
		v := ResolveForPeer(Defaults(), legacy)
		if err != nil && (v.Transfer.ClipboardSync || v.Transfer.FileDropEnabled) {
			t.Fatal("sharing enabled on error")
		}
		if cfg, err := decode(b); err == nil {
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestLegacyOutputDevice(t *testing.T) {
	for _, id := range []*string{nil, new(""), new("音频 {opaque}"), new(strings.Repeat("a", 512))} {
		raw, err := json.Marshal(legacyMedia{AudioOutputDeviceID: id})
		if err != nil {
			t.Fatal(err)
		}
		o, err := FromLegacyPeerPrefsJSON(raw)
		if err != nil || !reflect.DeepEqual(o.Audio.OutputDeviceID, id) {
			t.Fatal(string(raw), o, err)
		}
		a, err := FromLegacyControllerAudioJSON(raw)
		if err != nil || !reflect.DeepEqual(a.OutputDeviceID, id) {
			t.Fatal(string(raw), a, err)
		}
		wire, err := ToQtBridgeJSON(ResolveForPeer(Defaults(), o))
		if err != nil || string(wire) != `{"bitrateMbps":0,"fpsCap":0,"encoderMode":"auto","audioBitrateKbps":128,"audioJitterMode":"balanced"}` {
			t.Fatal(string(wire), err)
		}
	}
	snapshot, err := FromLegacyPeerPrefsJSON([]byte(`{"mediaPrefs":{"fpsCap":60},"audioOutputDeviceId":"headphones"}`))
	if err != nil || !reflect.DeepEqual(snapshot.Audio.OutputDeviceID, new("headphones")) {
		t.Fatal(snapshot, err)
	}
	a, err := FromLegacyControllerAudioJSON([]byte(`{"audioVolume":0,"themeMode":"dark","audioOutputDeviceId":"音频 {opaque}"}`))
	if err != nil || a.Volume == nil || *a.Volume != 0 || a.OutputDeviceID == nil || *a.OutputDeviceID != "音频 {opaque}" {
		t.Fatal(a, err)
	}
	for _, raw := range []string{`{"audioOutputDeviceId":"` + strings.Repeat("音", 171) + `"}`, `{"audioVolume":101}`, `null`} {
		if _, err := FromLegacyControllerAudioJSON([]byte(raw)); err == nil {
			t.Fatal("accepted bad global audio", raw)
		}
		if _, err := FromLegacyPeerPrefsJSON([]byte(raw)); err == nil {
			t.Fatal("accepted bad peer audio", raw)
		}
	}
}

func TestLegacySnapshotAudioOutput(t *testing.T) {
	for _, tc := range []struct {
		nested string
		want   *string
	}{
		{`{}`, new("flat")},
		{`{"audioOutputDeviceId":null}`, nil},
		{`{"audioOutputDeviceId":""}`, new("")},
		{`{"audioOutputDeviceId":"\uD83C\uDFA7"}`, new("🎧")},
		{`{"audioOutputDeviceId":"\\uD800"}`, new(`\uD800`)},
	} {
		raw := `{"audioOutputDeviceId":"flat","mediaPrefs":` + tc.nested + `}`
		o, err := FromLegacyPeerPrefsJSON([]byte(`{"mediaPrefs":{"fpsCap":60}}`), []byte(raw))
		if err != nil || !reflect.DeepEqual(o.Audio.OutputDeviceID, tc.want) || o.Media.FPSCap == nil || *o.Media.FPSCap != 60 {
			t.Fatalf("snapshot %s: %+v, %v", raw, o.Audio, err)
		}
	}
	for _, escaped := range []string{`\ud800`, `\ud800\ud800`, `\udfff\ud800`, `\udfff`, `\ud800x\udfff`} {
		raw := []byte(`{"audioOutputDeviceId":"` + escaped + `"}`)
		if _, err := FromLegacyControllerAudioJSON(raw); err == nil {
			t.Errorf("accepted invalid global endpoint %s", escaped)
		}
		if _, err := FromLegacyPeerPrefsJSON(raw); err == nil {
			t.Errorf("accepted invalid peer endpoint %s", escaped)
		}
	}
}
