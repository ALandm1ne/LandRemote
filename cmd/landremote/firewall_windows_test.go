package main

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

type fakeFirewall struct {
	blockAll                       int32
	blockErr                       error
	rules                          []firewallRule
	active, disabled, defaultAllow int32
	listErr                        error
	removed                        []string
	stuck                          bool
}

func (s *fakeFirewall) CurrentProfileTypes() (int32, error)   { return s.active, nil }
func (s *fakeFirewall) FirewallEnabled(p int32) (bool, error) { return s.disabled&p == 0, nil }
func (s *fakeFirewall) BlockAllInboundTraffic(p int32) (bool, error) {
	return s.blockAll&p != 0, s.blockErr
}
func (s *fakeFirewall) DefaultInboundAction(p int32) (int32, error) {
	if s.defaultAllow&p != 0 {
		return fwActionAllow, nil
	}
	return fwActionBlock, nil
}
func (s *fakeFirewall) ListRules() ([]firewallRule, error) { return slices.Clone(s.rules), s.listErr }
func (s *fakeFirewall) AddRule(r firewallRule) error       { s.rules = append(s.rules, r); return nil }
func (s *fakeFirewall) RemoveRuleByName(name string) error {
	s.removed = append(s.removed, name)
	for i, r := range s.rules {
		if strings.EqualFold(r.Name, name) {
			if !s.stuck {
				s.rules = slices.Delete(s.rules, i, i+1)
			}
			return nil
		}
	}
	return errors.New("not found")
}

func testQueryRule(dir string) firewallRule {
	return firewallRule{Name: "LandRemote.exe", Description: "landremote.exe", ApplicationName: filepath.Join(dir, "landremote.exe"), Enabled: true, Profiles: fwProfileAll, Protocol: fwProtoTCP, Direction: fwDirIn, Action: fwActionBlock}
}

func TestFirewallQueryMatcher(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LR_TEST_APP", dir)
	r := testQueryRule(dir)
	r.ApplicationName = `  %LR_TEST_APP%\sub\..\LANDREMOTE.EXE `
	if !isAutoQueryUserRule(r, dir) {
		t.Fatal("expanded exact path")
	}
	for _, change := range []func(*firewallRule){
		func(r *firewallRule) { r.Grouping = "admin" },
		func(r *firewallRule) { r.Direction = 2 },
		func(r *firewallRule) { r.ApplicationName = filepath.Join(dir, "other", "landremote.exe") },
		func(r *firewallRule) { r.ApplicationName += ".other" },
		func(r *firewallRule) { r.Description = "admin" },
		func(r *firewallRule) { r.Action = fwActionAllow },
		func(r *firewallRule) { r.Name = "admin"; r.Description = r.Name },
	} {
		bad := r
		change(&bad)
		if isAutoQueryUserRule(bad, dir) {
			t.Fatal("unsafe match", bad)
		}
	}
	r.ApplicationName = filepath.Join(dir, "landremote-qt.exe")
	r.Action, r.EdgeTraversalOptions = fwActionAllow, fwEdgeDeferToUser
	if !isAutoQueryUserRule(r, dir) {
		t.Fatal("orphan allow")
	}
}

func TestFirewallSymmetricLifecycle(t *testing.T) {
	dir := t.TempDir()
	block := testQueryRule(dir)
	copyRule := block
	copyRule.Protocol = fwProtoUDP
	orphan := block
	orphan.Name, orphan.Action, orphan.EdgeTraversalOptions = "query", fwActionAllow, fwEdgeDeferToUser
	admin := block
	admin.Name, admin.Grouping = "policy", "IT"
	s := &fakeFirewall{rules: []firewallRule{admin, block, copyRule, orphan}}
	for range 2 {
		if err := setupFirewallWithStore(s, dir); err != nil {
			t.Fatal(err)
		}
		if len(s.rules) != 3 || s.rules[0] != admin {
			t.Fatal(s.rules)
		}
		for i, r := range s.rules[1:] {
			if !r.Enabled || r.Profiles != 7 || r.Direction != 1 || r.Action != 1 || r.Protocol != []int32{6, 17}[i] || r.Grouping != "LandRemote" || r.ApplicationName != block.ApplicationName {
				t.Fatal(r)
			}
		}
	}
	s.rules = append(s.rules, orphan)
	for range 2 {
		if err := cleanupFirewallWithStore(s, dir); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.rules, []firewallRule{admin}) {
			t.Fatal(s.rules)
		}
	}
}

func TestFirewallFailClosed(t *testing.T) {
	dir := t.TempDir()
	block := testQueryRule(dir)
	admin := block
	admin.Name, admin.Grouping, admin.Enabled = strings.ToUpper(block.Name), "custom", false
	reserved := admin
	reserved.Name = fwRuleNameTCP
	s := &fakeFirewall{rules: []firewallRule{block, admin, reserved}}
	if err := setupFirewallWithStore(s, dir); err == nil || len(s.removed) != 0 || len(s.rules) != 4 {
		t.Fatal(err, s)
	}
	if err := cleanupFirewallWithStore(s, dir); err == nil || !slices.Equal(s.rules, []firewallRule{block, admin, reserved}) {
		t.Fatal(err, s)
	}
	s = &fakeFirewall{rules: []firewallRule{block}, listErr: errors.New("partial")}
	if setupFirewallWithStore(s, dir) == nil || len(s.removed) > 0 || len(s.rules) != 1 {
		t.Fatal(s)
	}
	s.listErr, s.stuck = nil, true
	if cleanupFirewallWithStore(s, dir) == nil || len(s.removed) != 8 {
		t.Fatal(s)
	}
}

func TestFirewallHealth(t *testing.T) {
	dir := t.TempDir()
	block := testQueryRule(dir)
	exe := block.ApplicationName
	s := &fakeFirewall{active: fwProfilePrivate | fwProfilePublic}
	check := func(status string) {
		t.Helper()
		got := inspectFirewallHealthWithStore(s, exe)
		if got.Status != status || got.OK != (status == "ok" || status == "unknown") || got.Repairable != (status == "blocked_auto" || status == "missing_allow") || got.Summary == "" {
			t.Fatalf("want %s got %+v", status, got)
		}
		if status != "unknown" && !slices.Equal(got.ActiveProfiles, []string{"private", "public"}) {
			t.Fatal(got)
		}
		if len(s.removed) > 0 {
			t.Fatal("health inspection mutated rules")
		}
	}
	check("missing_allow")
	s.rules = managedFirewallRules(dir)
	check("ok")
	s.rules[1].Profiles = fwProfilePrivate
	check("missing_allow")
	s.defaultAllow = fwProfilePublic
	check("ok")
	s.defaultAllow = 0
	s.rules = s.rules[:1]
	s.rules[0].Protocol = fwProtoAny
	check("ok")
	s.rules = append(s.rules, block)
	check("blocked_auto")
	block.Name = "custom"
	block.Profiles = fwProfilePublic
	s.rules = append(s.rules, block)
	check("blocked_custom")
	s.disabled = fwProfilePublic
	check("blocked_auto")
	s.rules[1].Enabled = false
	check("ok")
	s.rules[0].ApplicationName = "*"
	check("missing_allow")
	s.listErr = errors.New("unavailable")
	check("unknown")
	s.disabled = fwProfileAll
	check("ok")
}

// Read-only ABI smoke test. Never add or remove a rule on the test host.
func TestFirewallCOMReadOnly(t *testing.T) {
	if unsafe.Sizeof(fwVariant{}) != 8+2*unsafe.Sizeof(uintptr(0)) {
		t.Fatal("VARIANT layout")
	}
	dir := t.TempDir()
	entered := false
	err := withFirewallStore(func(store firewallStore) error {
		entered = true
		if _, err := store.CurrentProfileTypes(); err != nil {
			return err
		}
		if _, err := store.ListRules(); err != nil {
			return err
		}
		// Exercise setters only on a detached COM object. It is never
		// submitted to the firewall rules collection.
		rule, err := newFWObject(fwRuleClass, fwRuleIID)
		if err != nil {
			return err
		}
		defer rule.release()
		want := managedFirewallRules(dir)[1]
		if err = configureFirewallRule(rule, want); err != nil {
			return err
		}
		if got, err := rule.str(fwNameSlot); err != nil || got != want.Name {
			return errors.New("COM rule name did not round-trip")
		}
		if got, err := rule.number(fwProtocolSlot); err != nil || got != want.Protocol {
			return errors.New("COM protocol did not round-trip")
		}
		return nil
	})
	if !entered {
		t.Skipf("COM unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestFirewallBlockAllInboundTraffic(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "landremote.exe")
	for _, rules := range [][]firewallRule{nil, managedFirewallRules(dir)} {
		s := &fakeFirewall{active: 6, blockAll: 4, rules: rules}
		h := inspectFirewallHealthWithStore(s, exe)
		if h.OK || h.Repairable || h.Status != "blocked_custom" || !strings.Contains(h.Summary, "阻止所有传入连接") {
			t.Fatal(h)
		}
		s.disabled = 4
		if h := inspectFirewallHealthWithStore(s, exe); h.Status == "blocked_custom" {
			t.Fatal(h)
		}
		s.blockErr = errors.New("policy query failed")
		if h := inspectFirewallHealthWithStore(s, exe); h.Status != "unknown" {
			t.Fatal(h)
		}
	}
}
