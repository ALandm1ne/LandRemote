package rendezvous

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func profileFixture(peerID string) ProfileConfig {
	return ProfileConfig{
		Version:          1,
		DefaultProfileID: "home",
		Profiles: []SignalProfile{
			{
				ID: "home", Name: "家庭", Mode: "signal_server", URL: "wss://signal.example.test/v1/ws",
				TLSPolicy: "pinned_cert", CertPinSHA256: "sha256:" + strings.Repeat("ab", 32),
				TokenRef: "vault://landremote/home", TokenRequired: true,
			},
			{
				ID: "mesh", Name: "Mesh", Mode: "virtual_mesh",
				Endpoints:         []DirectEndpointSpec{{Host: "studio", Port: 443, Transport: "tcp"}},
				AllowedInterfaces: []string{"Tailscale*", "wg*"}, AllowedCIDRs: []string{"100.64.0.0/10"},
			},
			{
				ID: "forward", Name: "Forward", Mode: "direct_endpoint",
				Endpoints: []DirectEndpointSpec{{
					Host: "::1", Port: 4443, Transport: "tcp-tls", ExternalHint: "forward.example.test:8443",
				}},
			},
		},
		PeerPolicies: map[string]PeerConnectPolicy{
			peerID: {
				Paths:          []PathPriority{"direct_lan", "virtual_mesh", "tunnel_endpoint", "signal_server"},
				BoundProfileID: "mesh", AllowFallback: true,
			},
		},
	}
}

func TestProfileStoreRoundTripAndResolution(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir)
	peer, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if _, _, err := store.ResolvePeer(peer); !errors.Is(err, ErrNoSignalProfile) {
		t.Fatalf("empty store: %v", err)
	}
	want := profileFixture(peer)
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	store = NewProfileStore(dir)
	if got, err := store.Load(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("profile configuration did not survive reopening", err)
	}
	p, policy, err := store.ResolvePeer(peer)
	if err != nil || p.ID != "mesh" || !reflect.DeepEqual(policy, want.PeerPolicies[peer]) {
		t.Fatal("bound profile or path order lost", err)
	}
	if p, _, err = store.ResolvePeer(other); err != nil || p.ID != "home" {
		t.Fatal("unbound peer did not inherit the default", err)
	}
	for _, invalid := range []string{peer[:8], strings.ToUpper(peer), ""} {
		if _, _, err := store.ResolvePeer(invalid); !errors.Is(err, ErrPeerUnknown) {
			t.Fatal("invalid ID bypassed bound profile")
		}
	}
	policy.AllowFallback = false
	want.PeerPolicies[peer] = policy
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	if _, effective, err := store.ResolvePeer(peer); err != nil || !slices.Equal(effective.Paths, []PathPriority{PathDirectLAN}) {
		t.Fatal("fallback disabled but additional paths available", err)
	}
	policy.AllowFallback = true
	policy.BoundProfileID = "removed"
	want.PeerPolicies[peer] = policy
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	if p, _, err = store.ResolvePeer(peer); err != nil || p.ID != "home" {
		t.Fatal("missing binding should use the explicitly enabled fallback", err)
	}
	policy.AllowFallback = false
	want.PeerPolicies[peer] = policy
	if err := store.Save(want); err == nil {
		t.Fatal("accepted missing binding with fallback disabled")
	}
}

func TestProfileConcurrentSnapshots(t *testing.T) {
	store := NewProfileStore(t.TempDir())
	first, second := profileFixture(strings.Repeat("a", 64)), profileFixture(strings.Repeat("b", 64))
	second.DefaultProfileID = "forward"
	second.Profiles[0].TokenRef = "vault://landremote/secondary"
	if err := store.Save(first); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, cfg := range []ProfileConfig{first, second} {
		wg.Go(func() {
			for range 5 {
				if err := store.Save(cfg); err != nil {
					t.Error(err)
					return
				}
				got, err := store.Load()
				if err != nil || !reflect.DeepEqual(first, got) && !reflect.DeepEqual(second, got) {
					t.Error("read a partial profile snapshot", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestProfileStoreLegacyFallback(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir)
	peer := strings.Repeat("c", 64)
	cfg := SignalConfig{URL: "wss://legacy.example.test:8443/v1/ws", TokenFile: filepath.Join(dir, "enrollment")}
	for _, policy := range []string{"system_ca", "pinned_cert"} {
		if policy == "pinned_cert" {
			cfg.CertPin = "sha256:" + strings.Repeat("cd", 32)
		}
		if err := SaveSignalConfig(dir, cfg); err != nil {
			t.Fatal(err)
		}
		got, _, err := store.ResolvePeer(peer)
		if err != nil || got.Mode != "signal_server" || got.URL != cfg.URL || got.TLSPolicy != policy ||
			got.CertPinSHA256 != cfg.CertPin || got.TokenRef != cfg.TokenFile {
			t.Fatal("legacy settings lost", err)
		}
	}
	if err := store.Save(profileFixture(peer)); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadSignalConfig(dir); err != nil || got != cfg {
		t.Fatal("saving profiles changed the legacy configuration", err)
	}
	// A corrupt custom configuration must not silently select another server.
	path := filepath.Join(dir, "signal-profiles.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ResolvePeer(peer); err == nil {
		t.Fatal("corrupt profile store failed open")
	}
}

func TestProfileStoreValidationPreservesSavedConfig(t *testing.T) {
	peer := strings.Repeat("a", 64)
	store := NewProfileStore(t.TempDir())
	want := profileFixture(peer)
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ProfileConfig)
	}{
		{"schema version", func(c *ProfileConfig) { c.Version = 99 }},
		{"duplicate id", func(c *ProfileConfig) { c.Profiles[2].ID = "home" }},
		{"invalid slug", func(c *ProfileConfig) { c.Profiles[1].ID = "../invalid slug" }},
		{"unknown default", func(c *ProfileConfig) { c.DefaultProfileID = "missing" }},
		{"unknown mode", func(c *ProfileConfig) { c.Profiles[0].Mode = "auto" }},
		{"blank name", func(c *ProfileConfig) { c.Profiles[0].Name = "  " }},
		{"private key", func(c *ProfileConfig) { c.Profiles[1].Name = "-----BEGIN PRIVATE KEY-----" }},
		{"embedded token", func(c *ProfileConfig) { c.Profiles[1].Name = "Token=hidden" }},
		{"mixed mode", func(c *ProfileConfig) { c.Profiles[1].URL = c.Profiles[0].URL }},
		{"invalid tls", func(c *ProfileConfig) { c.Profiles[0].TLSPolicy = "insecure" }},
		{"missing pin", func(c *ProfileConfig) { c.Profiles[0].CertPinSHA256 = "" }},
		{"short pin", func(c *ProfileConfig) { c.Profiles[0].CertPinSHA256 = "sha256:aa" }},
		{"nonhex pin", func(c *ProfileConfig) { c.Profiles[0].CertPinSHA256 = strings.Repeat("g", 64) }},
		{"bad separators", func(c *ProfileConfig) { c.Profiles[0].CertPinSHA256 = "::" + strings.Repeat("ab", 32) }},
		{"ignored pin", func(c *ProfileConfig) { c.Profiles[0].TLSPolicy = "system_ca" }},
		{"plaintext", func(c *ProfileConfig) { c.Profiles[0].URL = "ws://localhost/v1/ws" }},
		{"url credentials", func(c *ProfileConfig) { c.Profiles[0].URL = "wss://user:pass@localhost/" }},
		{"url query", func(c *ProfileConfig) { c.Profiles[0].URL += "?token=hidden" }},
		{"encoded query", func(c *ProfileConfig) { c.Profiles[0].URL += "%3Ftoken%3Dhidden" }},
		{"url authority", func(c *ProfileConfig) { c.Profiles[0].URL = "wss://[localhost]/v1/ws" }},
		{"url fragment", func(c *ProfileConfig) { c.Profiles[0].URL += "#hidden" }},
		{"url port", func(c *ProfileConfig) { c.Profiles[0].URL = "wss://localhost:65536/" }},
		{"cidr", func(c *ProfileConfig) { c.Profiles[1].AllowedCIDRs = []string{"100.64.0.0/33"} }},
		{"endpoint required", func(c *ProfileConfig) { c.Profiles[2].Endpoints = nil }},
		{"endpoint host", func(c *ProfileConfig) { c.Profiles[2].Endpoints[0].Host = "tcp://localhost/" }},
		{"endpoint port", func(c *ProfileConfig) { c.Profiles[2].Endpoints[0].Port = 0 }},
		{"endpoint transport", func(c *ProfileConfig) { c.Profiles[2].Endpoints[0].Transport = "udp" }},
		{"external hint", func(c *ProfileConfig) { c.Profiles[2].Endpoints[0].ExternalHint = "localhost:99999" }},
		{"peer prefix", func(c *ProfileConfig) { c.PeerPolicies[peer[:8]] = c.PeerPolicies[peer] }},
		{"unknown path", func(c *ProfileConfig) { c.PeerPolicies[peer].Paths[0] = "relay" }},
		{"duplicate path", func(c *ProfileConfig) { c.PeerPolicies[peer].Paths[0] = "virtual_mesh" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := profileFixture(peer)
			tc.change(&bad)
			if err := store.Save(bad); err == nil {
				t.Fatal("invalid configuration accepted")
			}
			if got, err := store.Load(); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("failed save changed the previous configuration", err)
			}
		})
	}
}

func TestProfileStorePlaintextRequiresLocalTestFlag(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir)
	store.AllowInsecureWSForTests = true
	p := SignalProfile{ID: "test", Name: "Test", Mode: "signal_server", URL: "ws://localhost/v1/ws", TLSPolicy: "system_ca"}
	if err := store.Save(ProfileConfig{DefaultProfileID: p.ID, Profiles: []SignalProfile{p}}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewProfileStore(dir).Load(); err == nil {
		t.Fatal("a test-only setting enabled plaintext for another store")
	}
}

func TestProfileStoreRedactedBundle(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir)
	peer := strings.Repeat("a", 64)
	cfg := profileFixture(peer)
	secret, err := RandomHex(24)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles[0].TokenRef = "vault://" + secret
	cfg.Profiles[0].TokenRequired = false // An existing reference implies a credential is needed.
	cfg.Profiles = append(cfg.Profiles, SignalProfile{
		ID: "backup", Name: "Backup", Mode: "signal_server", URL: "wss://backup.example.test/",
		TLSPolicy: "system_ca", TokenRef: filepath.Join(dir, secret),
	})
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	bundle, err := store.ExportRedacted()
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(cfg.Profiles)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{bundle, public} {
		if bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte("token_ref")) {
			t.Fatal("serialized a local credential or reference")
		}
	}
	if got, err := store.Load(); err != nil || got.Profiles[0].TokenRef != cfg.Profiles[0].TokenRef {
		t.Fatal("export removed a local credential", err)
	}
	dest := NewProfileStore(t.TempDir())
	missing, err := dest.ImportBundle(bundle)
	slices.Sort(missing)
	if err != nil || !slices.Equal(missing, []string{"backup", "home"}) {
		t.Fatal("import did not identify exactly the two missing credentials", err)
	}
	got, err := dest.Load()
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		p.TokenRequired = p.TokenRef != ""
		p.TokenRef = ""
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatal("redacted import did not preserve public settings and missing credential flags")
	}
}

func TestProfileStoreRejectsAmbiguousOrSecretBundle(t *testing.T) {
	store := NewProfileStore(t.TempDir())
	want := profileFixture(strings.Repeat("b", 64))
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	bundle, err := store.ExportRedacted()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"token", "token_ref", "private_key", "seed", "unknown_field", "id", `i\u0064`} {
		t.Run(key, func(t *testing.T) {
			// Insert before the real ID so a last-key-wins parser would silently accept the duplicate.
			injected := []byte(`"` + key + `":"untrusted-credential","id"`)
			bad := bytes.Replace(bundle, []byte(`"id"`), injected, 1)
			if bytes.Equal(bad, bundle) || !json.Valid(bad) {
				t.Fatal("malformed test fixture")
			}
			if _, err := store.ImportBundle(bad); err == nil || strings.Contains(err.Error(), "untrusted-credential") {
				t.Fatal("accepted invalid field or echoed its value")
			}
		})
	}
	if _, err := store.ImportBundle(append(bundle, '{', '}')); err == nil {
		t.Fatal("accepted trailing JSON")
	}
	for _, field := range []string{`"paths":null`, `"PATHS":[]`, `"path\u017f":[]`, `"paths":[]`} {
		bad := bytes.Replace(bundle, []byte(`"paths"`), []byte(field+`,"paths"`), 1)
		if _, err := store.ImportBundle(bad); err == nil {
			t.Fatalf("accepted ambiguous policy %s", field)
		}
	}
	for _, bad := range []string{`{"version":0,"profiles":[]}`, `{"version":1}`,
		`{"version":1,"profiles":null}`, `{"version":1,"profiles":[],"token_refs":{}}`} {
		if _, err := store.ImportBundle([]byte(bad)); err == nil {
			t.Fatal("accepted invalid bundle schema")
		}
	}
	if got, err := store.Load(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("failed import changed the existing profile store", err)
	}
}

func TestDecodeBundlePreview(t *testing.T) {
	s := NewProfileStore(t.TempDir())
	if err := s.Save(profileFixture(strings.Repeat("a", 64))); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(s.path())
	data, _ := s.ExportRedacted()
	cfg, missing, err := DecodeBundle(data)
	if err != nil || !slices.Equal(missing, []string{"home"}) || cfg.Profiles[0].TokenRef != "" {
		t.Fatal("preview", err)
	}
	for _, bad := range []string{`{}`, `{"version":1,"profiles":[],"token_refs":{}}`,
		strings.Replace(string(data), `"home"`, `"missing"`, 1),
		strings.Replace(string(data), `"name"`, `"token":"sensitive","name"`, 1),
		strings.Replace(string(data), `"name"`, `"name":"duplicate","name"`, 1)} {
		if _, _, err := DecodeBundle([]byte(bad)); err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("unsafe preview")
		}
	}
	after, _ := os.ReadFile(s.path())
	if !bytes.Equal(before, after) {
		t.Fatal("preview mutated store")
	}
}

func TestICEServerProfiles(t *testing.T) {
	store := NewProfileStore(t.TempDir())
	cfg := profileFixture(strings.Repeat("a", 64))
	cfg.Profiles[0].TokenRequired = false
	cfg.Profiles[0].TokenRef = ""
	servers := []ICEServerSpec{
		{URLs: []string{"stun:stun.example.test", "stuns:[2001:db8::1]:5349", "stun:example.test:3478?transport=udp"}},
		{URLs: []string{"turn:relay.test:3478?transport=udp", "turns:relay.test:443?transport=tcp"}, Username: "alice", CredentialRef: "local-handle"},
	}
	cfg.Profiles[0].ICEServers = servers
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatal("local round trip", err)
	}
	bundle, err := store.ExportRedacted()
	if err != nil || bytes.Contains(bundle, []byte("local-handle")) || bytes.Contains(bundle, []byte("credential_ref")) {
		t.Fatal("credential exported", err)
	}
	imported, missing, err := DecodeBundle(bundle)
	if err != nil || !slices.Equal(missing, []string{"home"}) || imported.Profiles[0].ICEServers[1].CredentialRef != "" {
		t.Fatal("portable round trip", err)
	}
	for _, key := range []string{"credential", "password", "credential_ref", "ice_credential_refs"} {
		bad := bytes.Replace(bundle, []byte(`"username"`), []byte(`"`+key+`":"secret","username"`), 1)
		if _, _, err := DecodeBundle(bad); err == nil {
			t.Fatal("accepted", key)
		}
	}
	raw, _ := os.ReadFile(store.path())
	if _, _, err := DecodeBundle(raw); err == nil {
		t.Fatal("local file accepted as bundle")
	}
	if _, err := store.ImportBundle(bundle); err != nil {
		t.Fatal(err)
	}
	if got, err = store.Load(); err != nil || !reflect.DeepEqual(got, imported) {
		t.Fatal("reused a local reference")
	}
	for _, url := range []string{"http:relay", "turn://relay", "turn:x:y@host", "stun:relay/", "stun:[::1", "stun:host:0", "turn:host:65536", "stun:999.0.0.1", "stun:host:", "turn: host", "turn:host#fragment", "turn:host?transport=tls", "turn:host?transport=udp&password=x", "stun:host?", "turn:host?transport=tcp/"} {
		if (ICEServerSpec{URLs: []string{url}}).validate() == nil {
			t.Errorf("accepted %q", url)
		}
	}
	for _, spec := range []ICEServerSpec{{}, {URLs: []string{"stun:a"}, Username: "user"}, {URLs: []string{"stun:a"}, CredentialRequired: true}, {URLs: []string{"turn:a", "stun:b"}}, {URLs: []string{"turn:a"}, CredentialRef: "ref"}, {URLs: []string{"stun:a", "stun:b", "stun:c", "stun:d", "stun:e"}}} {
		if spec.validate() == nil {
			t.Fatal("accepted invalid ICE server")
		}
	}
	cfg.Profiles[0].ICEServers = slices.Repeat(servers[:1], 9)
	if store.Save(cfg) == nil {
		t.Fatal("server count not bounded")
	}
}
