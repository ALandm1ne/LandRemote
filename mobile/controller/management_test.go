package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestSignalDefaultsImportAndReset(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	oldURL, oldPin, oldToken := defaultSignalURL, defaultSignalCertPin, defaultSignalToken
	t.Cleanup(func() { defaultSignalURL, defaultSignalCertPin, defaultSignalToken = oldURL, oldPin, oldToken })
	token, err := rendezvous.RandomHex(16)
	loopbackCheck(t, err)
	pin := strings.Repeat("a", 64)
	defaultSignalURL, defaultSignalCertPin, defaultSignalToken = "tcp://invalid.test:9", pin, token
	check := func(source, url, pin, wantToken string) {
		t.Helper()
		raw := c.Request(`{"command":"get_signal_config"}`)
		want := fmt.Sprintf(`{"ok":true,"signal":{"source":%q,"url":%q,"cert_pin":%q,"has_token":%t}}`, source, url, pin, wantToken != "")
		if raw != want || strings.Contains(raw, token) {
			t.Fatal("unexpected or sensitive public signal response")
		}
		cfg, actual, err := c.store.signalConfig()
		if err != nil || cfg.URL != url || cfg.CertPin != pin || actual != wantToken {
			t.Fatal("unexpected active signal settings")
		}
	}
	check("none", "", "", "")
	defaultSignalURL = "wss://builtin.example.test/ws"
	check("builtin", defaultSignalURL, pin, token)
	if _, err := os.Stat(filepath.Join(dir, signalFile)); !os.IsNotExist(err) {
		t.Fatal("builtin persisted")
	}
	importConfig := func(bundle []byte, extra string) string {
		raw, err := json.Marshal(string(bundle))
		loopbackCheck(t, err)
		return c.Request(fmt.Sprintf(`{"command":"import_signal_config","bundle":%s%s}`, raw, extra))
	}
	physical := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
	server := rendezvous.SignalProfileV2{ID: "relay", Name: "Relay", Mode: rendezvous.ModeSignalServer,
		URL: "wss://custom.example.test/ws", TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin, SignalEgress: physical, MediaEgress: physical}
	direct := rendezvous.SignalProfileV2{ID: "lan", Name: "LAN", Mode: rendezvous.ModeDirectEndpoint, SignalEgress: physical, MediaEgress: physical,
		Endpoints: []rendezvous.EndpointV2{{ID: "slot", Host: "fd12::1", Port: 443, Transport: rendezvous.TransportTCPTLS, TLSName: "desktop.example.test", TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin}}}
	cfg := rendezvous.ProfileConfigV2{Version: 2, DefaultProfileID: server.ID, Profiles: []rendezvous.SignalProfileV2{direct, server}}
	encode := func() []byte {
		t.Helper()
		b, err := rendezvous.EncodeBundleV2(cfg)
		loopbackCheck(t, err)
		return b
	}
	bundle := encode()
	withToken := fmt.Sprintf(`,"token":%q`, token)
	if importConfig(bundle, withToken) != success {
		t.Fatal("V2 WSS import")
	}
	check("custom", server.URL, pin, token)
	raw, err := os.ReadFile(filepath.Join(dir, signalFile))
	if err != nil || strings.Contains(string(raw), token) || len(secrets.items) != 2 {
		t.Fatal("token storage")
	}
	c.Close()
	c = openStoredClient(t, dir, secrets)
	legacy := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: server.ID, Profiles: []rendezvous.SignalProfile{{
		ID: server.ID, Name: server.Name, Mode: server.Mode, URL: server.URL, TLSPolicy: server.TLSPolicy, CertPinSHA256: pin,
	}}}
	importLegacy := func() {
		t.Helper()
		b, err := json.Marshal(legacy)
		loopbackCheck(t, err)
		if importConfig(b, "") != success {
			t.Fatal("legacy import")
		}
	}
	importLegacy()
	check("custom", server.URL, pin, token)
	legacy.Profiles[0].CertPinSHA256 = strings.Repeat("b", 64)
	importLegacy()
	check("custom", server.URL, legacy.Profiles[0].CertPinSHA256, "")
	if len(secrets.items) != 1 {
		t.Fatal("old token retained on pin change")
	}
	if importConfig(bundle, withToken) != success || importConfig(bundle, `,"token":""`) != success {
		t.Fatal("explicit clear")
	}
	check("custom", server.URL, pin, "")
	if importConfig(bundle, withToken) != success {
		t.Fatal("restore token")
	}
	cfg.DefaultProfileID = direct.ID
	if importConfig(encode(), "") != success {
		t.Fatal("direct TLS import")
	}
	check("custom", "tcp-tls://[fd12::1]:443", pin, "")
	route, err := c.store.route("", "[fd12::1]:443")
	loopbackCheck(t, err)
	pair, err := route.directPairConfig(c.network, route.address(), "")
	if err != nil || pair.TLSConfig == nil || pair.TLSConfig.ServerName != "desktop.example.test" {
		t.Fatal("lost imported endpoint TLS identity")
	}
	if len(secrets.items) != 1 {
		t.Fatal("old token retained on URL change")
	}
	legacy.Profiles[0] = rendezvous.SignalProfile{ID: server.ID, Name: "LAN", Mode: rendezvous.ModeDirectEndpoint, Endpoints: []rendezvous.DirectEndpointSpec{{Host: "lan.example.test", Port: 1234, Transport: rendezvous.TransportTCP}}}
	importLegacy()
	check("custom", "tcp://lan.example.test:1234", "", "")
	for _, bad := range []string{"{", string(bundle) + "{}", strings.Replace(string(bundle), "wss://", "ws://", 1), `{"version":1,"profiles":[]}`} {
		if importConfig([]byte(bad), withToken) != invalid {
			t.Fatal("malformed import accepted")
		}
	}
	for _, bad := range []string{`{"command":"import_signal_config","bundle":null}`, `{"command":"configure_signal"}`, `{"command":"get_signal_config","token":""}`, `{"command":"configure_signal","url":"","token":"x"}`} {
		if c.Request(bad) != invalid {
			t.Fatal("invalid signal request")
		}
	}
	if importConfig(bundle, withToken) != success || c.Request(`{"command":"configure_signal","url":""}`) != success || len(secrets.items) != 1 {
		t.Fatal("reset")
	}
	check("builtin", defaultSignalURL, pin, token)
	defaultSignalURL = ""
	check("none", "", "", "")
}

func TestDirectPairIndependentOfPermanentTLS(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	if c.Request(`{"command":"configure_signal","url":"tcp-tls://lan.example.test:443"}`) != success {
		t.Fatal("permanent TLS route")
	}
	id, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, peer := pairLoopback(t, ctx, c, rendezvous.ClientConfig{Identity: id}, nil)
	if !strings.Contains(c.Request(`{"command":"get_signal_config"}`), "tcp-tls://lan.example.test:443") {
		t.Fatal("one-time pairing replaced permanent route")
	}
	c.Close()
	c = openStoredClient(t, dir, secrets)
	if _, _, err := c.store.CheckAllowed(id.DeviceID); err != nil {
		t.Fatal("confirmation did not persist", err)
	}
	if err := c.store.pairPeer(peer, "001234"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = openStoredClient(t, dir, secrets)
	if !strings.Contains(c.Request(`{"command":"list_peers"}`), `"pending_sas":{"`+id.DeviceID+`":"001234"}`) ||
		c.Request(fmt.Sprintf(`{"command":"connect","peer":%q}`, id.DeviceID)) != `{"ok":false,"error":"sas_unconfirmed"}` {
		t.Fatal("lost pending SAS on restart")
	}
	if c.Request(fmt.Sprintf(`{"command":"revoke_peer","peer_id":%q}`, id.DeviceID)) != success || strings.Contains(c.Request(`{"command":"list_peers"}`), "pending_sas") {
		t.Fatal("revoke retained SAS")
	}
	confirm := func(peer string) string {
		return c.Request(fmt.Sprintf(`{"command":"confirm_pair","peer_id":%q}`, peer))
	}
	if confirm(id.DeviceID) != `{"ok":false,"error":"peer_revoked"}` || confirm(strings.Repeat("0", 64)) != `{"ok":false,"error":"peer_unknown"}` || confirm("bad") != invalid {
		t.Fatal("invalid confirmation")
	}
}

func TestCloseCancelsPair(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	loopbackCheck(t, err)
	defer ln.Close()
	loopbackCheck(t, ln.SetDeadline(time.Now().Add(3*time.Second)))
	code, err := rendezvous.GeneratePairCode()
	loopbackCheck(t, err)
	reply := make(chan string, 1)
	go func() {
		reply <- c.Request(fmt.Sprintf(`{"command":"pair","code":%q,"host_hint":%q}`, code, ln.Addr().String()))
	}()
	conn, err := ln.Accept()
	loopbackCheck(t, err)
	defer conn.Close()
	if !strings.Contains(c.status(), `"state":"managing"`) {
		t.Fatal("in-flight pairing reported idle")
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Close() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close waited for pairing timeout")
	}
	if <-reply != closed || !strings.Contains(c.status(), `"state":"closed"`) {
		t.Fatal("pairing did not drain")
	}
	assertDrained(t, c)
}
