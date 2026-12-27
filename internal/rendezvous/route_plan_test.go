package rendezvous

import (
	"slices"
	"strings"
	"testing"
)

func TestRoutePlanOrderAndFallback(t *testing.T) {
	cfg := profileV2Fixture()
	peer := strings.Repeat("a", 64)
	planner, err := NewRoutePlanner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PeerPolicies[peer].Routes[0].EndpointIDs[0] = "changed"
	cfg.Profiles[2].Endpoints[0].ID = "changed"
	for range 2 {
		plan, err := planner.Resolve(peer)
		if err != nil {
			t.Fatal(err)
		}
		if !plan.AllowFallback || plan.TotalTimeoutMS != 6000 || len(plan.Routes) != 4 {
			t.Fatal(plan)
		}
		for i, kind := range []PathPriority{PathDirectLAN, PathVirtualMesh, PathTunnelEndpoint, PathSignalServer} {
			route := plan.Routes[i]
			if route.Kind != kind || route.DialTimeoutMS != []uint32{800, 1500, 2000, 0}[i] {
				t.Fatal("reordered routes or lost budgets", route)
			}
		}
		if !slices.Equal(plan.Routes[0].EndpointIDs, []string{"second", "first"}) ||
			!slices.Equal(plan.Routes[1].EndpointIDs, []string{"mesh-ep"}) ||
			!slices.Equal(plan.Routes[2].EndpointIDs, []string{"second"}) {
			t.Fatal("endpoint selection changed")
		}
		if len(plan.AcceptEntries) != 2 || !slices.Equal(plan.AcceptEntries[1].ListenerIDs, []string{"active"}) {
			t.Fatal("dormant listener authorized")
		}
		plan.Routes[0].EndpointIDs[0] = "changed"
		plan.AcceptEntries[1].ListenerIDs[0] = "changed"
	}
	cfg = profileV2Fixture()
	policy := cfg.PeerPolicies[peer]
	policy.AllowFallback = false
	policy.TotalTimeoutMS = 2000
	policy.Routes[0].DialTimeoutMS = 1500
	policy.Routes[0].EndpointIDs = nil
	cfg.PeerPolicies[peer] = policy
	plan, err := ResolveRoutePlan(cfg, peer)
	if err != nil || len(plan.Routes) != 1 || plan.TotalTimeoutMS != 2000 || plan.Routes[0].DialTimeoutMS != 1500 ||
		!slices.Equal(plan.Routes[0].EndpointIDs, []string{"first", "second"}) {
		t.Fatal(plan, err)
	}
	if len(cfg.PeerPolicies[peer].Routes) != 4 || len(cfg.PeerPolicies[peer].Routes[0].EndpointIDs) != 0 {
		t.Fatal("mutated source policy")
	}
}

func TestRoutePlanExplicitDenial(t *testing.T) {
	cfg := profileV2Fixture()
	peer := strings.Repeat("a", 64)
	policy := cfg.PeerPolicies[peer]
	policy.Routes = []RouteSpecV2{}
	cfg.PeerPolicies[peer] = policy
	public, err := EncodeBundleV2(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = DecodeBundleV2(public)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := ResolveRoutePlan(cfg, peer)
	if err != nil || plan.Routes == nil || len(plan.Routes) != 0 || len(plan.AcceptEntries) != 2 {
		t.Fatal("explicit deny did not survive roundtrip", plan, err)
	}
	other := strings.Repeat("b", 64)
	def, err := ResolveRoutePlan(cfg, other)
	if err != nil || len(def.Routes) != 1 || def.Routes[0].ProfileID != "server" || len(def.AcceptEntries) != 0 {
		t.Fatal("default selection", def, err)
	}
	cfg.Profiles[1].Endpoints = nil
	cfg.DefaultProfileID = "direct"
	listening, err := ResolveRoutePlan(cfg, other)
	if err != nil || listening.Routes == nil || len(listening.Routes) != 0 {
		t.Fatal("listening profile synthesized a dial", listening, err)
	}
	disabled, err := ResolveRoutePlan(ProfileConfigV2{Version: 2, Profiles: []SignalProfileV2{}}, other)
	if err != nil || disabled.Routes == nil || len(disabled.Routes) != 0 {
		t.Fatal("disabled profile synthesized a dial", disabled, err)
	}
}

func TestRoutePlanRejectsInvalidPolicies(t *testing.T) {
	peer := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name   string
		change func(*PeerPolicyV2)
	}{
		{"missing routes", func(p *PeerPolicyV2) { p.Routes = nil }},
		{"unknown mode", func(p *PeerPolicyV2) { p.Routes[0].Kind = "random" }},
		{"dangling profile", func(p *PeerPolicyV2) { p.Routes[0].ProfileID = "missing" }},
		{"dangling endpoint", func(p *PeerPolicyV2) { p.Routes[0].EndpointIDs = []string{"mesh-ep"} }},
		{"duplicate endpoint", func(p *PeerPolicyV2) { p.Routes[0].EndpointIDs = []string{"first", "first"} }},
		{"mesh on LAN", func(p *PeerPolicyV2) { p.Routes[1].Kind = PathDirectLAN }},
		{"LAN on mesh", func(p *PeerPolicyV2) { p.Routes[0].Kind = PathVirtualMesh }},
		{"plaintext tunnel", func(p *PeerPolicyV2) { p.Routes[2].EndpointIDs = []string{"first"} }},
		{"plaintext mixed tunnel", func(p *PeerPolicyV2) { p.Routes[2].EndpointIDs = nil }},
		{"server on LAN", func(p *PeerPolicyV2) { p.Routes[3].Kind = PathDirectLAN }},
		{"server endpoints", func(p *PeerPolicyV2) { p.Routes[3].EndpointIDs = []string{"first"} }},
		{"server listener", func(p *PeerPolicyV2) { p.AcceptEntries[0].ListenerIDs = []string{"active"} }},
		{"unspecified direct listener", func(p *PeerPolicyV2) { p.AcceptEntries[1].ListenerIDs = nil }},
		{"dangling direct listener", func(p *PeerPolicyV2) { p.AcceptEntries[1].ListenerIDs = []string{"missing"} }},
		{"duplicate listener", func(p *PeerPolicyV2) { p.AcceptEntries = append(p.AcceptEntries, p.AcceptEntries[1]) }},
		{"dangling accept profile", func(p *PeerPolicyV2) { p.AcceptEntries[0].ProfileID = "missing" }},
		{"short dial", func(p *PeerPolicyV2) { p.Routes[0].DialTimeoutMS = 249 }},
		{"long dial", func(p *PeerPolicyV2) { p.Routes[0].DialTimeoutMS = 10001 }},
		{"short total", func(p *PeerPolicyV2) { p.TotalTimeoutMS = 999 }},
		{"long total", func(p *PeerPolicyV2) { p.TotalTimeoutMS = 30001 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := profileV2Fixture()
			policy := cfg.PeerPolicies[peer]
			policy.AllowFallback = false
			tc.change(&policy)
			cfg.PeerPolicies[peer] = policy
			if _, err := ResolveRoutePlan(cfg, peer); err == nil {
				t.Fatal("invalid route policy accepted")
			}
		})
	}
	cfg := profileV2Fixture()
	cfg.Profiles[1].Endpoints = nil
	if _, err := ResolveRoutePlan(cfg, peer); err == nil {
		t.Fatal("explicit dial for a listener-only profile")
	}
}
