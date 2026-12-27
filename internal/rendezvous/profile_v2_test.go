package rendezvous

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

const testAdapterV2 = "{12345678-1234-1234-1234-12345678abcd}"

func profileV2Fixture() ProfileConfigV2 {
	physical := EgressPolicyV2{Class: EgressPhysical}
	mesh := EgressPolicyV2{Class: EgressMesh, InterfaceIDs: []string{testAdapterV2}}
	return ProfileConfigV2{
		Version: 2, DefaultProfileID: "server",
		Profiles: []SignalProfileV2{
			{ID: "server", Name: "Server", Mode: ModeSignalServer, URL: "wss://[2001:db8::2]/ws", TLSPolicy: TLSSystemCA,
				SignalEgress: physical, MediaEgress: physical, ICETransportPolicy: ICEPolicyRelayOnly,
				ICEServers: []ICEServerSpec{{URLs: []string{"turns:relay.example.test?transport=tcp", "turn:relay.example.test?transport=udp"}, Username: "test-user"}}},
			{ID: "direct", Name: "Direct", Mode: ModeDirectEndpoint, SignalEgress: physical, MediaEgress: physical,
				Endpoints: []EndpointV2{
					{ID: "first", Host: "192.0.2.3", Port: 443, Transport: TransportTCP},
					{ID: "second", Host: "203.0.113.7", Port: 443, Transport: TransportTCPTLS, TLSPolicy: TLSSystemCA},
				},
				Listeners: []ListenerV2{
					{ID: "active", Bind: "192.0.2.11", Port: 4443, Transport: TransportTCPTLS, TLSIdentity: "local-cert", Enabled: true},
					{ID: "dormant", Bind: LegacyWildcardBind, Port: 4444, Transport: TransportTCP},
				},
				MediaPublish: []UDPMappingV2{{ID: "udp", AdapterGUID: testAdapterV2, LocalIP: "192.0.2.11", LocalPort: 443, ExternalHost: "203.0.113.12", ExternalPort: 443}}},
			{ID: "mesh", Name: "Mesh", Mode: ModeVirtualMesh, SignalEgress: mesh, MediaEgress: mesh,
				Endpoints: []EndpointV2{{ID: "mesh-ep", Host: "2001:db8::1", Port: 443, Transport: TransportTCP}}},
		},
		PeerPolicies: map[string]PeerPolicyV2{strings.Repeat("a", 64): {
			Routes: []RouteSpecV2{
				{Kind: PathDirectLAN, ProfileID: "direct", EndpointIDs: []string{"second", "first"}},
				{Kind: PathVirtualMesh, ProfileID: "mesh"},
				{Kind: PathTunnelEndpoint, ProfileID: "direct", EndpointIDs: []string{"second"}},
				{Kind: PathSignalServer, ProfileID: "server"},
			},
			AcceptEntries: []InboundAcceptSpec{{ProfileID: "server"}, {ProfileID: "direct", ListenerIDs: []string{"dormant", "active"}}},
			AllowFallback: true,
		}},
	}
}

func TestProfileV2LoadAuthority(t *testing.T) {
	store := NewProfileStore(t.TempDir())
	peer := strings.Repeat("a", 64)
	legacy := SignalConfig{URL: "wss://legacy.example.test/"}
	if err := SaveSignalConfig(store.stateDir, legacy); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := store.LoadSnapshot(); err != nil || snapshot.State != ConfigStateAbsent {
		t.Fatal(snapshot.State, err)
	}
	if p, _, err := store.ResolvePeer(peer); err != nil || p.URL != legacy.URL {
		t.Fatal("absent store did not use legacy", err)
	}
	if err := store.Save(profileFixture(peer)); err != nil {
		t.Fatal(err)
	}
	if s, err := store.LoadSnapshot(); err != nil || s.State != ConfigStateConfigured || s.V1.Version != 1 {
		t.Fatal(s.State, err)
	}
	before, err := os.ReadFile(store.path())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadSnapshot(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(store.path())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("V1 load rewrote configuration", err)
	}
	configured, err := EncodeLocalProfileV2(LocalProfileV2{ProfileConfigV2: profileV2Fixture()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		data  string
		state ConfigState
	}{
		{"disabled", `{"version":2,"profiles":[]}`, ConfigStateDisabled},
		{"empty V1 file", `{"version":1,"profiles":[]}`, ConfigStateDisabled},
		{"configured", string(configured), ConfigStateConfigured},
		{"zero bytes", "", ConfigStateInvalid},
		{"truncated", `{"version":2,`, ConfigStateInvalid},
		{"unknown version", `{"version":3,"profiles":[]}`, ConfigStateInvalid},
		{"missing profiles", `{"version":2}`, ConfigStateInvalid},
		{"null profiles", `{"version":2,"profiles":null}`, ConfigStateInvalid},
		{"dangling default", `{"version":2,"default_profile_id":"gone","profiles":[]}`, ConfigStateInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(store.path(), []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := store.LoadSnapshot()
			if snapshot.State != tc.state || (err != nil) != (tc.state == ConfigStateInvalid) {
				t.Fatal(snapshot.State, err)
			}
			if p, _, err := store.ResolvePeer(peer); err == nil || p.URL == legacy.URL {
				t.Fatal("V1 resolver silently fell back")
			}
		})
	}
}

func TestProfileV2StrictJSON(t *testing.T) {
	raw, err := EncodeBundleV2(profileV2Fixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		`"id":"duplicate"`, `"i\u0064":"duplicate"`, `"ID":"alias"`, `"url":null`,
		`"paths":[]`, `"bound_profile_id":"x"`, `"listen_port":9999`, `"external_hint":"example.test:443"`,
		`"allowed_interfaces":[]`, `"allowed_cidrs":[]`, `"token":"private-data"`, `"token_ref":"private-data"`, `"credential_ref":"private-data"`,
		`"private_key":"private-data"`, `"owner_subject":"private-data"`, `"unknown":0`,
	} {
		injected := bytes.Replace(raw, []byte(`"id":`), []byte(field+`,"id":`), 1)
		if _, err := DecodeBundleV2(injected); err == nil || strings.Contains(err.Error(), "private-data") {
			t.Errorf("accepted or echoed %s", field)
		}
		if _, err := DecodeLocalProfileV2(injected); err == nil {
			t.Errorf("accepted local %s", field)
		}
	}
	for _, v := range [][]byte{
		bytes.Replace(raw, []byte(`"routes":`), []byte(`"fallback":`), 1),
		bytes.Replace(raw, []byte(`"routes":`), []byte(`"route\u017f":`), 1),
		bytes.Replace(raw, []byte("Server"), []byte{0xff}, 1),
		append(slices.Clone(raw), '{', '}'),
		append(slices.Clone(raw), bytes.Repeat([]byte{' '}, maxProfileBytes)...),
	} {
		if _, err := DecodeBundleV2(v); err == nil {
			t.Error("accepted ambiguous or oversized JSON")
		}
	}
	for _, depth := range []int{10, 11} {
		data := strings.Repeat("[", depth) + "1" + strings.Repeat("]", depth)
		if validProfileJSON(json.NewDecoder(strings.NewReader(data)), 0) != (depth == 10) {
			t.Errorf("wrong depth limit, depth %d", depth)
		}
	}
}

func TestProfileV2PublicBundleAndLocalRefs(t *testing.T) {
	cfg := profileV2Fixture()
	p := &cfg.Profiles[0]
	p.TokenRef, p.TokenBindingVer = strings.Repeat("c", 64), BindingVersionV1Raw
	p.ICEServers[0].CredentialRef = strings.Repeat("d", 64)
	p.ICEServers[0].CredentialBindingVer = BindingVersionV2Canonical
	p.SignalEgress = EgressPolicyV2{Class: EgressPhysical, InterfaceIDs: []string{testAdapterV2}, LocalCIDRs: []string{"192.0.2.0/24"}, RemoteCIDRs: []string{"203.0.113.0/24"}, AllowProxyTUN: true}
	p.MediaEgress = p.SignalEgress
	cfg.Profiles[1].Listeners[1].Enabled = true
	local, err := EncodeLocalProfileV2(LocalProfileV2{ProfileConfigV2: cfg, OwnerSubject: "private-owner"})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := DecodeLocalProfileV2(local)
	if err != nil || disk.TokenRefs[p.ID].BindingVersion != BindingVersionV1Raw || disk.Profiles[0].TokenRef != p.TokenRef ||
		disk.ICECredentialRefs[p.ID]["0"].BindingVersion != BindingVersionV2Canonical || disk.Profiles[0].ICEServers[0].CredentialRef != p.ICEServers[0].CredentialRef {
		t.Fatal("lost binding metadata", err)
	}
	if _, err := DecodeBundleV2(local); err == nil {
		t.Fatal("accepted local document as public")
	}
	for _, pair := range [][2]string{
		{p.TokenRef, "../ref"}, {BindingVersionV1Raw, "unsupported"}, {`"0":`, `"00":`}, {`"0":`, `"1":`},
		{`"token_refs": {`, `"token_refs": {"orphan":{"ref":"x","binding_version":"v1-raw"},`},
	} {
		bad := bytes.Replace(local, []byte(pair[0]), []byte(pair[1]), 1)
		if _, err := DecodeLocalProfileV2(bad); err == nil {
			t.Error("accepted bad local ref", pair[1])
		}
	}
	dto, err := json.Marshal(disk.ProfileConfigV2)
	if err != nil {
		t.Fatal(err)
	}
	accidental, err := json.Marshal(disk)
	if err != nil || !bytes.Equal(dto, accidental) {
		t.Fatal("storage metadata leaked through standard JSON encoding", err)
	}
	public, err := EncodeBundleV2(disk.ProfileConfigV2)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{dto, public} {
		for _, s := range []string{p.TokenRef, p.ICEServers[0].CredentialRef, "token_ref", "credential_ref", "binding_version", "private-owner", "owner_subject", BindingVersionV1Raw, BindingVersionV2Canonical} {
			if bytes.Contains(data, []byte(s)) {
				t.Error("local metadata leaked")
			}
		}
	}
	if bytes.Contains(public, []byte("local-cert")) {
		t.Fatal("local TLS identity leaked")
	}
	imported, err := DecodeBundleV2(public)
	if err != nil {
		t.Fatal(err)
	}
	q := imported.Profiles[0]
	if !q.TokenRequired || !q.ICEServers[0].CredentialRequired || q.TokenRef != "" || q.ICEServers[0].CredentialRef != "" ||
		q.SignalEgress.AllowProxyTUN || q.MediaEgress.AllowProxyTUN || imported.Profiles[1].Listeners[1].Enabled {
		t.Fatal("import retained privileges or lost credential requirements")
	}
	if disk.Profiles[0].ICEServers[0].CredentialRequired || disk.Profiles[1].Listeners[0].TLSIdentity != "local-cert" {
		t.Fatal("export mutated local settings")
	}
}

func TestProfileV2EgressAndMedia(t *testing.T) {
	for _, server := range []string{"stun:relay.example.test", "stun:relay.example.test?transport=udp", "turn:relay.example.test?transport=udp", "turn:relay.example.test?transport=tcp", "turns:relay.example.test?transport=udp", "turns:relay.example.test?transport=tcp"} {
		cfg := profileV2Fixture()
		p := &cfg.Profiles[0]
		p.ICETransportPolicy = ICEPolicyAll
		p.ICEServers = []ICEServerSpec{{URLs: []string{server}}}
		if err := ValidateProfileV2(cfg); err != nil {
			t.Error(server, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func([]SignalProfileV2)
	}{
		{"plaintext WebSocket", func(p []SignalProfileV2) { p[0].URL = "ws://server.example.test/" }},
		{"URL credential", func(p []SignalProfileV2) { p[0].URL = "wss://server.example.test/?token=secret" }},
		{"TLS conflict", func(p []SignalProfileV2) { p[0].CertPinSHA256 = strings.Repeat("f", 64) }},
		{"local path", func(p []SignalProfileV2) { p[0].Name = `C:\local\key` }},
		{"local credential", func(p []SignalProfileV2) { p[0].ICEServers[0].Username = "token=private" }},
		{"relay without TURN", func(p []SignalProfileV2) { p[0].ICEServers = nil }},
		{"stuns", func(p []SignalProfileV2) {
			p[0].ICEServers = append(p[0].ICEServers, ICEServerSpec{URLs: []string{"stuns:relay.example.test"}})
		}},
		{"TCP STUN", func(p []SignalProfileV2) {
			p[0].ICEServers = append(p[0].ICEServers, ICEServerSpec{URLs: []string{"stun:relay.example.test?transport=tcp"}})
		}},
		{"invalid ICE", func(p []SignalProfileV2) { p[0].ICETransportPolicy = "host_only" }},
		{"missing egress", func(p []SignalProfileV2) { p[0].SignalEgress.Class = "" }},
		{"unknown adapter", func(p []SignalProfileV2) { p[0].MediaEgress.InterfaceIDs = []string{"alias"} }},
		{"duplicate GUID", func(p []SignalProfileV2) {
			p[0].MediaEgress.InterfaceIDs = []string{testAdapterV2, strings.ToUpper(strings.Trim(testAdapterV2, "{}"))}
		}},
		{"glob-only mesh", func(p []SignalProfileV2) {
			p[2].SignalEgress = EgressPolicyV2{Class: EgressMesh, InterfaceGlobs: []string{"wg*"}}
		}},
		{"CIDR host bits", func(p []SignalProfileV2) { p[0].MediaEgress.DenyCIDRs = []string{"192.0.2.9/24"} }},
		{"unbounded TUN", func(p []SignalProfileV2) { p[2].MediaEgress.AllowProxyTUN = true }},
		{"duplicate profile", func(p []SignalProfileV2) { p[1].ID = p[0].ID }},
		{"duplicate endpoint", func(p []SignalProfileV2) { p[1].Endpoints[1].ID = "first" }},
		{"duplicate listener", func(p []SignalProfileV2) { p[1].Listeners[0].ID = "dormant" }},
		{"implicit wildcard", func(p []SignalProfileV2) { p[1].Listeners[0].Bind = "::" }},
		{"identity path", func(p []SignalProfileV2) { p[1].Listeners[0].TLSIdentity = "../cert" }},
		{"mapping NIC", func(p []SignalProfileV2) { p[1].MediaPublish[0].AdapterGUID = "Ethernet" }},
		{"UDP conflict", func(p []SignalProfileV2) {
			m := p[1].MediaPublish[0]
			m.ID = "dup"
			m.AdapterGUID = strings.ToUpper(m.AdapterGUID)
			p[1].MediaPublish = append(p[1].MediaPublish, m)
		}},
		{"UDP translation", func(p []SignalProfileV2) { p[1].MediaPublish[0].ExternalPort++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := profileV2Fixture()
			tc.change(cfg.Profiles)
			if err := ValidateProfileV2(cfg); err == nil {
				t.Fatal("unsafe profile accepted")
			} else if tc.name == "UDP translation" && err.Error() != "profiles[1]: udp_port_translation_unsupported" {
				t.Fatal(err)
			}
		})
	}
	if _, err := ResolveRoutePlan(profileV2Fixture(), "short"); !errors.Is(err, ErrPeerUnknown) {
		t.Fatal("short ID accepted")
	}
}

func TestProfileV2LegacyWriterAndExport(t *testing.T) {
	for _, cfg := range []ProfileConfigV2{profileV2Fixture(), {Version: 2, Profiles: []SignalProfileV2{}}} {
		store := NewProfileStore(t.TempDir())
		if len(cfg.Profiles) > 0 {
			cfg.Profiles[0].TokenRef = strings.Repeat("e", 64)
			cfg.Profiles[0].TokenBindingVer = BindingVersionV1Raw
		}
		data, err := EncodeLocalProfileV2(LocalProfileV2{ProfileConfigV2: cfg, OwnerSubject: "local"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store.path(), data, 0600); err != nil {
			t.Fatal(err)
		}
		public, err := store.ExportRedacted()
		if err != nil {
			t.Fatal(err)
		}
		if exported, err := DecodeBundleV2(public); err != nil || len(exported.Profiles) != len(cfg.Profiles) {
			t.Fatal("V2 redaction", err)
		}
		if err := store.Save(profileFixture(strings.Repeat("a", 64))); err == nil {
			t.Fatal("V1 writer replaced V2")
		}
		after, err := os.ReadFile(store.path())
		if err != nil || !bytes.Equal(after, data) {
			t.Fatal("modified V2 document", err)
		}
	}
}

func TestProfileV2MigrationOnlyBindings(t *testing.T) {
	previous := profileV2Fixture()
	previous.Profiles[1].Listeners[1].Enabled = true
	if err := ValidateProfileV2Transition(ProfileConfigV2{}, previous); err == nil {
		t.Fatal("new wildcard listener authorized")
	}
	if err := ValidateProfileV2Transition(previous, previous); err != nil {
		t.Fatal("legacy wildcard lost", err)
	}
	proposed := profileV2Fixture()
	proposed.Profiles[1].Listeners[1].Enabled = true
	proposed.Profiles[1].Listeners[1].Port++
	if err := ValidateProfileV2Transition(previous, proposed); err == nil {
		t.Fatal("wildcard moved to a new port")
	}
	previous = profileV2Fixture()
	previous.Profiles[2].SignalEgress = EgressPolicyV2{Class: EgressMesh, InterfaceGlobs: []string{"wg*"}, LocalCIDRs: []string{"192.0.2.0/24"}, RemoteCIDRs: []string{"203.0.113.0/24"}}
	if err := ValidateProfileV2Transition(ProfileConfigV2{}, previous); err == nil {
		t.Fatal("new GUID-less mesh authorized")
	}
	if err := ValidateProfileV2Transition(previous, previous); err != nil {
		t.Fatal("bounded mesh migration rejected", err)
	}
	if err := ValidateProfileV2Transition(previous, profileV2Fixture()); err != nil {
		t.Fatal("explicitly bound migration rejected", err)
	}
}
