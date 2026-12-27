package main

import (
	"encoding/json"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func TestSignalPoolIdentityAndPolicy(t *testing.T) {
	id, _ := rendezvous.NewEphemeralIdentity()
	_, policy := egressFixture()
	p := rendezvous.SignalProfileV2{ID: "first", URL: "wss://[2001:db8::1]", TLSPolicy: rendezvous.TLSSystemCA, SignalEgress: policy}
	var pool signalPool
	if err := pool.add(p, id, "", 1); err != nil {
		t.Fatal(err)
	}
	p.URL = "wss://[2001:db8::1]:443/"
	p.ID = "second"
	if err := pool.add(p, id, "", 1); err != nil {
		t.Fatal(err)
	}
	if len(pool.unique) != 1 || pool.byProfile["first"] != pool.byProfile["second"] {
		t.Fatal("duplicated physical connection")
	}
	p.ID = "conflict"
	p.SignalEgress.RemoteCIDRs = nil
	if err := pool.add(p, id, "", 1); err == nil || err.Error() != "server_identity_conflict" {
		t.Fatal("accepted conflicting egress")
	}
	p.SignalEgress = policy
	if err := pool.add(p, id, id.DeviceID, 1); err == nil {
		t.Fatal("accepted conflicting auth binding")
	}
}

func TestInboundDispatchAmbiguousAndUnforgeable(t *testing.T) {
	table := make(InboundDispatchTable)
	key := inboundKey{"wss:shared", strings.Repeat("a", 64), rendezvous.RoleController}
	r := RoutePlan{ProfileID: "first"}
	if err := table.add(key, r); err != nil {
		t.Fatal(err)
	}
	r.ProfileID = "same"
	if err := table.add(key, r); err != nil {
		t.Fatal(err)
	}
	r.ICETransportPolicy = rendezvous.ICEPolicyRelayOnly
	if err := table.add(key, r); err == nil || err.Error() != "inbound_policy_ambiguous" {
		t.Fatal("aliased policies")
	}
	if _, ok := table[inboundKey{key.Entry, key.Peer, rendezvous.RoleHost}]; ok {
		t.Fatal("role confusion")
	}
	var m rendezvous.RelayMessage
	if err := json.Unmarshal([]byte(`{"Inbound":"wss:shared","RouteGen":123,"PresenceToken":{"Seq":123}}`), &m); err != nil || m.Inbound != "" || m.RouteGen != 0 || m.PresenceToken.Seq != 0 {
		t.Fatal("accepted wire provenance", err)
	}
}
