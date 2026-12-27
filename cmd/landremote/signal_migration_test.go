package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func hasMigrationWarning(warnings []MigrationWarning, code string) bool {
	return slices.ContainsFunc(warnings, func(w MigrationWarning) bool { return w.Code == code })
}

func previewMigration(t *testing.T, id string, peers []rendezvous.PeerRecord, opt MigrationOptions) SignalMigration {
	t.Helper()
	raw := migrationFixture(t, id)
	original := bytes.Clone(raw)
	m, err := MigrateSignalV1(raw, peers, opt)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, original) || len(m.Differences) != 0 {
		t.Fatalf("unexpected migration differences %v", m.Differences)
	}
	return m
}

func TestMigrationEffectiveState(t *testing.T) {
	controller := migrationPeer("a", rendezvous.RoleController)
	peers := []rendezvous.PeerRecord{controller}
	t.Run("RT-T01", func(t *testing.T) {
		m := previewMigration(t, "RT-T01", peers, MigrationOptions{})
		active := m.After.Listeners
		if len(active) != 1 || active[0].ProfileID != "implicit" || active[0].Listener.Port != 4443 || active[0].Listener.Bind != rendezvous.LegacyWildcardBind ||
			active[0].Listener.Transport != rendezvous.TransportTCPTLS || active[0].Listener.TLSIdentity == "" {
			t.Fatal("lost implicit TLS listener")
		}
		accepts := m.After.Policies[controller.DeviceID].AcceptEntries
		if len(accepts) != 1 || accepts[0].ProfileID != "implicit" || !slices.Equal(accepts[0].ListenerIDs, []string{active[0].Listener.ID}) {
			t.Fatal("wrong direct inbound authorization")
		}
		revoked := controller
		revoked.Revoked = new(true)
		if n := previewMigration(t, "RT-T01", []rendezvous.PeerRecord{revoked}, MigrationOptions{}); len(n.After.Listeners) != 0 {
			t.Fatal("revoked peer activated listener")
		}
		if n := previewMigration(t, "RT-T01", nil, MigrationOptions{}); len(n.After.Listeners) != 0 {
			t.Fatal("historical binding activated listener")
		}
	})
	t.Run("RT-T02", func(t *testing.T) {
		m := previewMigration(t, "RT-T02", peers, MigrationOptions{})
		if len(m.After.Listeners) != 1 || m.After.Listeners[0].Listener.Port != 4445 || len(m.After.WSS) != 1 || m.After.WSS["secondary"] == "" {
			t.Fatal("dormant listener or WSS activated")
		}
		if !hasMigrationWarning(m.Warnings, "dormant_listener_preserved_disabled") || !hasMigrationWarning(m.Warnings, "dormant_path_ignored") {
			t.Fatal("missing dormant-field warning")
		}
		spare := m.Local.Profiles[1].Listeners
		if len(spare) != 1 || spare[0].Enabled || spare[0].Port != 4447 {
			t.Fatal("inactive port lost or enabled")
		}
		plan := m.After.Policies[controller.DeviceID]
		if len(plan.Routes) != 2 || plan.Routes[0].Kind != rendezvous.PathDirectLAN || plan.Routes[0].DialTimeoutMS != 4000 ||
			plan.Routes[1].ProfileID != "secondary" || !plan.AllowFallback {
			t.Fatal("expanded path preferences or lost active secondary")
		}
		n := previewMigration(t, "RT-T02", peers, MigrationOptions{OutboundOnly: true, UnavailableWSS: map[string]bool{"secondary": true}})
		if len(n.After.Listeners) != 0 || len(n.After.WSS) != 0 || len(n.After.Policies[controller.DeviceID].Routes) != 1 {
			t.Fatal("inactive secondary or outbound-only listener activated")
		}
	})
	t.Run("RT-T03", func(t *testing.T) {
		m := previewMigration(t, "RT-T03", peers, MigrationOptions{})
		p := m.After.Policies[controller.DeviceID]
		if len(p.Routes) != 1 || p.Routes[0].ProfileID != "primary" || !hasMigrationWarning(m.Warnings, "dangling_bound_profile_resolved") {
			t.Fatal("dangling binding did not select effective default")
		}
	})
	t.Run("RT-T04", func(t *testing.T) {
		local, err := rendezvous.DecodeLocalProfileV2(migrationFixture(t, "RT-T04"))
		if err != nil {
			t.Fatal(err)
		}
		p := &local.Profiles[0]
		p.TLSPolicy, p.CertPinSHA256 = rendezvous.TLSPinnedCert, strings.Repeat("b", 64)
		p.TokenRef, p.TokenBindingVer, p.TokenRequired = strings.Repeat("c", 64), rendezvous.BindingVersionV1Raw, true
		for _, url := range []string{p.URL, "wss://203.0.113.10"} {
			cfg, err := overrideSignalV2(local.ProfileConfigV2, url, "", false)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := rendezvous.ResolveRoutePlan(cfg, controller.DeviceID)
			if err != nil || plan.Routes == nil || len(plan.Routes) != 0 {
				t.Fatal("CLI override bypassed explicit denial")
			}
			q := cfg.Profiles[0]
			if !reflect.DeepEqual(q.MediaEgress, p.MediaEgress) {
				t.Fatal("lost network constraints")
			}
			if url == p.URL {
				if q.TokenRef == "" || q.CertPinSHA256 == "" {
					t.Fatal("same URL lost target binding")
				}
			} else if q.TokenRef != "" || q.CertPinSHA256 != "" || q.TokenRequired || q.TokenBindingVer != "" {
				t.Fatal("target inherited credentials")
			}
		}
	})
}

func TestMigrationDiffGate(t *testing.T) {
	peer := migrationPeer("a", rendezvous.RoleController)
	peers := []rendezvous.PeerRecord{peer}
	for _, tc := range []struct {
		name, code string
		edit       func(*rendezvous.ProfileConfigV2)
	}{
		{"enable_spare", "listener_added_or_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[1].Listeners[0].Enabled = true }},
		{"remove_only_listener", "listener_removed_or_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[0].Listeners[0].Enabled = false }},
		{"change_port", "listener_added_or_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[0].Listeners[0].Port++ }},
		{"expand_bind", "listener_added_or_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[0].Listeners[0].Bind = rendezvous.LegacyWildcardBind }},
		{"new_server", "wss_connection_changed", func(c *rendezvous.ProfileConfigV2) { c.DefaultProfileID = "historical" }},
		{"same_id_new_server", "wss_connection_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[2].URL = "wss://203.0.113.20" }},
		{"same_id_new_endpoint", "destination_or_policy_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[0].Endpoints[0].Host = "192.0.2.20" }},
		{"media_restriction", "destination_or_policy_changed", func(c *rendezvous.ProfileConfigV2) { c.Profiles[0].MediaEgress.DenyCIDRs = []string{"192.0.2.0/24"} }},
		{"only_outbound", "outbound_routes_changed", func(c *rendezvous.ProfileConfigV2) {
			c.PeerPolicies[peer.DeviceID] = rendezvous.PeerPolicyV2{Routes: []rendezvous.RouteSpecV2{}}
		}},
		{"inbound", "inbound_accept_changed", func(c *rendezvous.ProfileConfigV2) {
			p := c.PeerPolicies[peer.DeviceID]
			p.AcceptEntries = nil
			c.PeerPolicies[peer.DeviceID] = p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := previewMigration(t, "RT-T02", peers, MigrationOptions{DirectListen: "192.0.2.2:4445"})
			cfg := m.Local.ProfileConfigV2
			tc.edit(&cfg)
			after, err := ComputeEffectiveV2(cfg, peers)
			if err != nil {
				t.Fatal(err)
			}
			changes := MigrationDiffGate(m.Before, after)
			if !hasMigrationWarning(changes, tc.code) || changes[0].ReviewDigest == "" {
				t.Errorf("expected %s, got %v", tc.code, changes)
			}
			if !slices.Equal(changes, MigrationDiffGate(m.Before, after)) {
				t.Fatal("unstable review order")
			}
			if tc.name == "same_id_new_server" {
				cfg.Profiles[2].URL = "wss://203.0.113.21"
				other, err := ComputeEffectiveV2(cfg, peers)
				if err != nil || slices.Equal(changes, MigrationDiffGate(m.Before, other)) {
					t.Fatal("a different URL could reuse approval")
				}
			}
		})
	}
}

func TestMigrationRawBinding(t *testing.T) {
	cfg, err := rendezvous.DecodeProfileV1(migrationFixture(t, "RT-T07"))
	if err != nil {
		t.Fatal(err)
	}
	p := &cfg.Profiles[0]
	p.TokenRef = strings.Repeat("c", 64)
	p.ICEServers[0].CredentialRef = strings.Repeat("d", 64)
	raw, err := rendezvous.EncodeProfileV1(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m, err := MigrateSignalV1(raw, nil, MigrationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	token, turn := m.Local.TokenRefs[p.ID], m.Local.ICECredentialRefs[p.ID]["0"]
	if token.Ref != p.TokenRef || turn.Ref != p.ICEServers[0].CredentialRef || token.BindingVersion != "v1-raw" || turn.BindingVersion != "v1-raw" {
		t.Fatal("original ciphertext bindings lost")
	}
	q := m.Local.Profiles[0]
	if q.CertPinSHA256 != p.CertPinSHA256 || !slices.Equal(q.ICEServers[0].URLs, p.ICEServers[0].URLs) {
		t.Fatal("binding input canonicalized during migration")
	}
	report, err := json.Marshal(m)
	if err != nil || bytes.Contains(report, []byte(token.Ref)) || bytes.Contains(report, []byte(turn.Ref)) {
		t.Fatal("migration report includes credentials")
	}
	m.Local.Profiles[0].CertPinSHA256 = strings.Repeat("B", 64)
	slices.Reverse(q.ICEServers[0].URLs)
	after, err := ComputeEffectiveV2(m.Local.ProfileConfigV2, nil)
	if err != nil || len(MigrationDiffGate(m.Before, after)) != 0 {
		t.Fatal("formatting change altered effective permissions")
	}
}

func TestMigrationExternalHint(t *testing.T) {
	cfg, err := rendezvous.DecodeProfileV1(migrationFixture(t, "RT-T02"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles[0].Endpoints[0].ExternalHint = "203.0.113.19:5500"
	raw, err := rendezvous.EncodeProfileV1(cfg)
	if err != nil {
		t.Fatal(err)
	}
	peers := []rendezvous.PeerRecord{migrationPeer("a", rendezvous.RoleController)}
	a := MigrationAdapter{GUID: "{11111111-1111-1111-1111-111111111111}", Candidate: rendezvous.Candidate{Interface: "LAN", Physical: true, IP: netip.MustParseAddr("192.0.2.20")}}
	b := MigrationAdapter{GUID: "{22222222-2222-2222-2222-222222222222}", Candidate: rendezvous.Candidate{Interface: "LAN2", Physical: true, IP: netip.MustParseAddr("192.0.2.21")}}
	for _, adapters := range [][]MigrationAdapter{nil, {a}, {a, b}} {
		m, err := MigrateSignalV1(raw, peers, MigrationOptions{Adapters: adapters})
		if err != nil {
			t.Fatal(err)
		}
		rules := m.Local.Profiles[0].MediaPublish
		if len(adapters) == 1 {
			if len(rules) != 1 || rules[0].LocalPort != 5500 || rules[0].ExternalPort != 5500 || rules[0].AdapterGUID != a.GUID || !hasMigrationWarning(m.Warnings, "adapter_guid_needs_confirmation") {
				t.Fatal("unique host mapping not preserved")
			}
		} else if len(rules) != 0 || !hasMigrationWarning(m.Warnings, "external_hint_disabled") {
			t.Fatal("unverified or ambiguous mapping activated")
		}
	}
}
func TestMigrationCLIListener(t *testing.T) {
	peer := migrationPeer("a", rendezvous.RoleController)
	peers := []rendezvous.PeerRecord{peer}
	for _, tc := range []struct{ address, bind string }{
		{":4455", rendezvous.LegacyWildcardBind},
		{"0.0.0.0:4455", rendezvous.LegacyWildcardBindV4},
		{"[::]:4455", rendezvous.LegacyWildcardBindV6},
		{"[2001:db8::4]:4455", "2001:db8::4"},
	} {
		m := previewMigration(t, "RT-T03", peers, MigrationOptions{DirectListen: tc.address, DirectTLS: true, OutboundOnly: true})
		if len(m.After.Listeners) != 1 {
			t.Fatal("CLI listener lost")
		}
		l := m.After.Listeners[0].Listener
		if !l.Enabled || l.Bind != tc.bind || l.Port != 4455 || l.Transport != rendezvous.TransportTCPTLS || l.TLSIdentity != "cli-direct" {
			t.Fatal("incorrect CLI listener scope")
		}
		if p := m.Local.Profiles[1]; len(p.Endpoints) != 0 || p.Mode != rendezvous.ModeDirectEndpoint {
			t.Fatal("CLI listener became an outbound endpoint")
		}
	}
}

func TestMigrationControllerOrder(t *testing.T) {
	cfg, err := rendezvous.DecodeProfileV1(migrationFixture(t, "RT-T01"))
	if err != nil {
		t.Fatal(err)
	}
	peerA, peerB := migrationPeer("a", rendezvous.RoleController), migrationPeer("b", rendezvous.RoleController)
	p := cfg.Profiles[1]
	p.ID = "second"
	p.Endpoints = []rendezvous.DirectEndpointSpec{{Host: "192.0.2.10", Transport: rendezvous.TransportTCP, Port: 4455}}
	cfg.Profiles = append(cfg.Profiles, p)
	cfg.PeerPolicies[peerB.DeviceID] = rendezvous.PeerConnectPolicy{BoundProfileID: p.ID}
	raw, err := rendezvous.EncodeProfileV1(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, peers := range [][]rendezvous.PeerRecord{{peerA, peerB}, {peerB, peerA}} {
		m, err := MigrateSignalV1(raw, peers, MigrationOptions{})
		if err != nil || len(m.After.Listeners) != 1 || m.After.Listeners[0].Listener.Port != 4443 {
			t.Fatal("controller order differs from PeerStore.List")
		}
		if accepts := m.After.Policies[peerB.DeviceID].AcceptEntries; len(accepts) != 1 || accepts[0].ProfileID != "implicit" {
			t.Fatal("second controller lost actual shared V1 listener")
		}
	}
	peerA.Revoked = new(true)
	m, err := MigrateSignalV1(raw, []rendezvous.PeerRecord{peerA, peerB}, MigrationOptions{})
	if err != nil || len(m.After.Listeners) != 1 || m.After.Listeners[0].Listener.Port != 4455 {
		t.Fatal("revoked controller source retained")
	}
}
func TestMigrationStalePeerKeepsOnlyActiveSubscription(t *testing.T) {
	peer := migrationPeer("a", rendezvous.RoleController)
	peer.Revoked = new(true)
	m := previewMigration(t, "RT-T02", []rendezvous.PeerRecord{peer}, MigrationOptions{})
	policy := m.After.Policies[peer.DeviceID]
	if policy.Routes == nil || len(policy.Routes) > 0 || policy.AllowFallback {
		t.Fatal("inactive peer acquired an outbound route")
	}
	if len(m.After.WSS) != 1 || m.After.WSS["secondary"] == "" {
		t.Fatal("lost runtimeProfiles subscription")
	}
	for _, a := range policy.AcceptEntries {
		if len(a.ListenerIDs) != 0 {
			t.Fatal("inactive peer acquired a direct listener")
		}
	}
}

func TestMigrationConfirmationBindsReviewedCandidate(t *testing.T) {
	dir := signalTestDir(t)
	raw, req := signalFixture(t, dir, "RT-T10", false)
	before, err := ComputeEffectiveV1(raw, nil, MigrationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const reviewed = "wss://203.0.113.11"
	req.Config.Profiles[0].URL = reviewed
	after, err := ComputeEffectiveV2(req.Config, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmed = MigrationDiffGate(before, after)
	if len(req.Confirmed) == 0 {
		t.Fatal("server replacement did not require review")
	}
	store := standaloneSignalStore(dir)
	req.Config.Profiles[0].URL = "wss://203.0.113.12"
	if _, err := store.saveV2(t.Context(), req); !errors.Is(err, errSignalMigration) {
		t.Fatalf("unexpected result from unreviewed edit %v", err)
	}
	if !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
		t.Fatal("review rejection changed the active configuration")
	}
	req.Config.Profiles[0].URL = reviewed
	saved := mustSaveSignal(t, store, req)
	if saved.V2.Profiles[0].URL != reviewed || !bytes.Equal(raw, signalTestRead(t, dir, signalDowngrade)) {
		t.Fatal("commit does not match the reviewed change")
	}
}

func TestMigrationEgressRestrictions(t *testing.T) {
	cfg, err := rendezvous.DecodeProfileV1(migrationFixture(t, "RT-T02"))
	if err != nil {
		t.Fatal(err)
	}
	p := &cfg.Profiles[0]
	p.Mode = rendezvous.ModeVirtualMesh
	p.AllowedInterfaces = []string{"Synthetic Mesh*"}
	p.AllowedCIDRs = []string{"192.0.2.0/24"}
	peer := migrationPeer("a", rendezvous.RoleHost)
	run := func() (SignalMigration, error) {
		raw, err := rendezvous.EncodeProfileV1(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return MigrateSignalV1(raw, []rendezvous.PeerRecord{peer}, MigrationOptions{})
	}
	m, err := run()
	if err != nil || len(m.Differences) > 0 {
		t.Fatal("bounded mesh migration", err)
	}
	target := m.Local.Profiles[0]
	for _, egress := range []rendezvous.EgressPolicyV2{target.SignalEgress, target.MediaEgress} {
		if egress.Class != rendezvous.EgressMesh || !slices.Equal(egress.InterfaceGlobs, p.AllowedInterfaces) ||
			!slices.Equal(egress.LocalCIDRs, p.AllowedCIDRs) || !slices.Equal(egress.RemoteCIDRs, p.AllowedCIDRs) {
			t.Fatal("mesh boundaries changed")
		}
	}
	if m.After.Policies[peer.DeviceID].Routes[0].Kind != rendezvous.PathVirtualMesh {
		t.Fatal("lost mesh route")
	}
	p.AllowProxyTUN = true
	m, err = run()
	if err != nil || !hasMigrationWarning(m.Warnings, "proxy_adapter_needs_confirmation") || !hasMigrationWarning(m.Differences, "destination_or_policy_changed") {
		t.Fatal("unscoped proxy authorization did not trigger review")
	}
	if m.Local.Profiles[0].MediaEgress.AllowProxyTUN || m.Local.Profiles[0].SignalEgress.AllowProxyTUN {
		t.Fatal("unscoped proxy authorization survived migration")
	}
	p.AllowedCIDRs = nil
	if _, err := run(); err == nil {
		t.Fatal("a glob alone authorized a mesh")
	}
}
