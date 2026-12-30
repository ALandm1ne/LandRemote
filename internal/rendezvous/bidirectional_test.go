package rendezvous

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPeerDirectionsAndLANKeys(t *testing.T) {
	store := NewPeerStore(t.TempDir())
	service := NewLANDiscoveryService(pairTestID(t), store.List)
	cache := make(map[string][]byte)
	for _, tc := range []struct {
		role             string
		host, controller bool
	}{
		{RoleHost, true, false},
		{RoleController, false, true},
		{RoleBoth, true, true},
		{"Both", false, false},
		{"", false, false},
	} {
		peer := lanRecord(pairTestID(t), tc.role, false)
		valid := tc.host || tc.controller
		if peer.CanControlHost() != tc.host || peer.CanBeControlledBy() != tc.controller || ValidPeerRole(tc.role) != valid {
			t.Fatalf("wrong directions for role %q", tc.role)
		}
		if err := store.Upsert(peer); (err == nil) != valid {
			t.Fatalf("upsert %q: %v", tc.role, err)
		}
		if !valid {
			continue
		}
		got, err := store.Get(peer.DeviceID)
		if err != nil || got.Role != tc.role {
			t.Fatalf("role %q changed on round trip: %q, %v", tc.role, got.Role, err)
		}
		_, host := service.keys(PeerRecord.CanControlHost, cache)[peer.DeviceID]
		_, controller := service.keys(PeerRecord.CanBeControlledBy, cache)[peer.DeviceID]
		if host != tc.host || controller != tc.controller {
			t.Fatalf("wrong LAN directions for %q", tc.role)
		}
		if _, err := store.SetRevoked(peer.DeviceID, true, 1); err != nil {
			t.Fatal(err)
		}
		if len(service.keys(PeerRecord.CanControlHost, cache))+len(service.keys(PeerRecord.CanBeControlledBy, cache)) != 0 {
			t.Fatal("revoked peer retained LAN access")
		}
	}
}

func TestPairRoleAuthenticated(t *testing.T) {
	id := pairTestID(t)
	code, _ := GeneratePairCode()
	now := time.Now()
	if _, err := SignPairMessage(code, id, "unknown", "", now); err == nil {
		t.Fatal("signed invalid role")
	}
	msg, err := SignPairMessage(code, id, RoleBoth, "", now)
	if err != nil {
		t.Fatal(err)
	}
	roles, _ := rolesForPair(true, RoleBoth)
	if _, err := verifyPairReply(id, roles, code, WireMessage{PairMsg: &msg}); err == nil {
		t.Fatal("accepted reflected message")
	}
	msg.Role = RoleController
	if _, err := VerifyPairMessage(code, msg, RoleController, now); err == nil {
		t.Fatal("verified altered role")
	}
}

func TestRelayPairRequiresMutualBoth(t *testing.T) {
	for _, tc := range []struct {
		name, opener, joiner string
		live                 bool
	}{
		{"both", RoleBoth, RoleBoth, false},
		{"both-live", RoleBoth, RoleBoth, true},
		{"legacy-opener", "", RoleBoth, false},
		{"legacy-joiner", RoleBoth, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, pin, stop := startTestTLSServer(t, ServerConfig{})
			defer stop()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			attempt := func(id *Identity) func(context.Context, PairOptions) (PairResult, error) {
				cfg := ClientConfig{URL: url, CertPin: pin, Identity: id}
				if !tc.live {
					return func(ctx context.Context, opts PairOptions) (PairResult, error) {
						return Pair(ctx, cfg, opts)
					}
				}
				client, err := StartClient(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(client.Close)
				if err := client.WaitConnected(ctx); err != nil {
					t.Fatal(err)
				}
				return client.Pair
			}
			host, ctrl := pairTestID(t), pairTestID(t)
			open, join := attempt(host), attempt(ctrl)
			code, _ := GeneratePairCode()
			wait := make(chan struct{})
			done := make(chan slotOutcome, 1)
			go func() {
				res, err := open(ctx, PairOptions{Code: code, Open: true, Role: tc.opener, OnWait: func() { close(wait) }})
				done <- slotOutcome{res, err}
			}()
			select {
			case <-wait:
			case out := <-done:
				t.Fatal(out.err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			got, err := join(ctx, PairOptions{Code: code, Role: tc.joiner})
			other := awaitSlot(t, done)
			if tc.opener != tc.joiner {
				if err == nil || other.err == nil || got.Peer.DeviceID != "" || other.result.Peer.DeviceID != "" {
					t.Fatal("accepted mismatched declarations")
				}
				return
			}
			if err != nil || other.err != nil || other.result.Peer.Role != RoleBoth || got.Peer.Role != RoleBoth ||
				got.SAS != other.result.SAS || got.SAS != PairSAS(host.Public, ctrl.Public, code) {
				t.Fatal("bidirectional pair mismatch", err, other.err)
			}
		})
	}
}

func TestGroupSyncWireRelay(t *testing.T) {
	from, to := pairTestID(t), pairTestID(t)
	now := time.Now()
	for _, kind := range []string{GroupSyncState, GroupSyncAck, GroupSyncRequest} {
		p := GroupSyncPayload{GroupID: strings.Repeat("a", 64), Kind: kind, Revision: 5, AdminRevision: 3}
		if kind == GroupSyncState {
			p.StateJSON = json.RawMessage(`{"revision":5}`)
		}
		if kind != GroupSyncRequest {
			p.Digest = strings.Repeat("b", 64)
		}
		env, err := SignEnvelope(from, to.DeviceID, KindGroupSync, p.GroupID, p.Revision, 0, p, now)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := marshalWire(WireMessage{Type: WireRelay, To: to.DeviceID, Envelope: &env})
		var wire WireMessage
		if err != nil || json.Unmarshal(raw, &wire) != nil || wire.Envelope == nil || wire.Envelope.Kind != "group_sync" {
			t.Fatal("invalid group relay", err)
		}
		if err := VerifyEnvelope(*wire.Envelope, from.Public, from.DeviceID, to.DeviceID, now); err != nil {
			t.Fatal(err)
		}
		var got GroupSyncPayload
		if err := json.Unmarshal(wire.Envelope.Payload, &got); err != nil || got.GroupID != p.GroupID ||
			got.Kind != kind || got.Revision != p.Revision || got.AdminRevision != p.AdminRevision ||
			got.Digest != p.Digest || !bytes.Equal(got.StateJSON, p.StateJSON) {
			t.Fatal("group payload changed", kind, err)
		}
	}
}
