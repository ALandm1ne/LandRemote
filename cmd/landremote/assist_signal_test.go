package main

import (
	"encoding/json"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func TestAssistSignalPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "")
	setBuiltinSignalForTest(t, "", "", "")
	if _, err := resolveAssistSignal(dir); err == nil || !strings.Contains(err.Error(), "网络与信令") {
		t.Fatalf("missing server: %v", err)
	}
	check := func(origin, pin string) assistSignal {
		t.Helper()
		s, err := resolveAssistSignal(dir)
		if err != nil || s.origin != origin || s.cfg.URL != origin+"/v1/assist/ws" ||
			s.cfg.CertPin != pin || s.cfg.Policy == nil || s.key == "" {
			t.Fatalf("unexpected assist destination %q, %q, pin=%q, error=%v", s.origin, s.cfg.URL, s.cfg.CertPin, err)
		}
		return s
	}
	pin := "sha256:" + strings.Repeat("a", 64)
	setBuiltinSignalForTest(t, "wss://builtin.example/v1/ws", pin, "unused")
	check("wss://builtin.example:443", pin)
	t.Setenv("LANDREMOTE_SIGNAL_URL", "ws://127.0.0.1:9999/v1/ws")
	if _, err := resolveAssistSignal(dir); err == nil {
		t.Fatal("accepted plaintext WSS override")
	}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "wss://ENV.example:8443/v1/ws")
	a := check("wss://env.example:8443", "")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "invalid")
	if _, err := resolveAssistSignal(dir); err == nil {
		t.Fatal("invalid pin accepted")
	}
	t.Setenv("LANDREMOTE_SIGNAL_PIN", pin)
	if b := check("wss://env.example:8443", pin); b.key == a.key {
		t.Fatal("pin rotation did not invalidate signal")
	}
	legacy := rendezvous.SignalConfig{URL: "wss://legacy.example", TokenFile: "nonexistent"}
	if err := rendezvous.SaveSignalConfig(dir, legacy); err != nil {
		t.Fatal(err)
	}
	check("wss://legacy.example:443", pin)
	store := rendezvous.NewProfileStore(dir)
	cfg := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: "server", Profiles: []rendezvous.SignalProfile{{
		ID: "server", Name: "Default", URL: "wss://saved.example", Mode: rendezvous.ModeSignalServer,
		TLSPolicy: rendezvous.TLSSystemCA, TokenRequired: true, AllowedInterfaces: []string{"Ethernet*"},
		ICEServers: []rendezvous.ICEServerSpec{{URLs: []string{"stun:stun.example"}}},
	}}}
	save := func() assistSignal {
		t.Helper()
		if err := store.Save(cfg); err != nil {
			t.Fatal(err)
		}
		return check("wss://saved.example:443", "")
	}
	saved := save()
	dial := saved.cfg.Policy.(profileDialPolicy)
	if len(dial.profile.AllowedInterfaces) != 1 || dial.profile.AllowedInterfaces[0] != "Ethernet*" || dial.profile.ICEServers != nil {
		t.Fatal("lost egress filter or inherited STUN")
	}
	cfg.Profiles[0].Name = "Renamed"
	if saved.key != save().key {
		t.Fatal("unrelated edit changed signal")
	}
	cfg.Profiles[0].AllowedInterfaces = []string{"LAN"}
	if saved.key == save().key {
		t.Fatal("egress edit did not invalidate signal")
	}
	if err := store.Save(rendezvous.ProfileConfig{Version: 1, Profiles: []rendezvous.SignalProfile{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAssistSignal(dir); err == nil {
		t.Fatal("disabled configuration fell back to legacy or environment")
	}
}

func TestAssistSignalV2Policy(t *testing.T) {
	dir := signalTestDir(t)
	p := rendezvous.SignalProfileV2{
		ID: "server", Name: "Server", URL: "wss://v2.example", Mode: rendezvous.ModeSignalServer, TLSPolicy: rendezvous.TLSSystemCA,
		SignalEgress: rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical, InterfaceGlobs: []string{"LAN*"}},
		MediaEgress:  rendezvous.EgressPolicyV2{Class: rendezvous.EgressMesh, InterfaceIDs: []string{"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}},
	}
	write := func() {
		t.Helper()
		data, err := json.Marshal(rendezvous.ProfileConfigV2{Version: 2, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfileV2{p}})
		if err != nil {
			t.Fatal(err)
		}
		signalTestWrite(t, dir, signalCurrent, data)
	}
	write()
	s, err := resolveAssistSignal(dir)
	if err != nil || s.origin != "wss://v2.example:443" || s.media.Class != rendezvous.EgressMesh {
		t.Fatal("invalid V2 signal", err)
	}
	if policy, ok := s.cfg.Policy.(standaloneSignalPolicy); !ok || policy.policy.InterfaceGlobs[0] != "LAN*" {
		t.Fatal("V2 egress policy lost")
	}
	p.ICETransportPolicy = rendezvous.ICEPolicyRelayOnly
	p.ICEServers = []rendezvous.ICEServerSpec{{URLs: []string{"turn:relay.example"}}}
	write()
	if _, err := resolveAssistSignal(dir); err == nil || !strings.Contains(err.Error(), "直连") {
		t.Fatalf("expected direct-only denial: %v", err)
	}
}
