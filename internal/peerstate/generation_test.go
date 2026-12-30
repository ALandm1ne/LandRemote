package peerstate

import (
	"encoding/base64"
	"errors"
	"math"
	"testing"

	"landremote/internal/rendezvous"
)

func TestRePairGeneration(t *testing.T) {
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s := rendezvous.NewPeerStore(t.TempDir())
	record := rendezvous.PeerRecord{DeviceID: id.DeviceID, Role: rendezvous.RoleHost, PubKey: base64.StdEncoding.EncodeToString(id.Public), PairedAt: 1}
	save := func() uint64 {
		t.Helper()
		if err := UpsertLocked(s, record); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(id.DeviceID)
		if err != nil || got.RevokedEpoch == 0 {
			t.Fatal("no pairing generation", err)
		}
		return got.RevokedEpoch
	}
	first := save()
	if save() != first+1 {
		t.Fatal("stale generation")
	}
	if _, err := s.Remove(id.DeviceID); err != nil {
		t.Fatal(err)
	}
	if save() == first {
		t.Fatal("reused pairing generation")
	}
	record.RevokedEpoch = math.MaxUint64
	if err := s.Upsert(record); err != nil {
		t.Fatal(err)
	}
	if err := UpsertLocked(s, record); !errors.Is(err, ErrEpochExhausted) {
		t.Fatal("overflow", err)
	}
	if _, _, err := s.CheckAllowed(id.DeviceID); !errors.Is(err, rendezvous.ErrPeerRevoked) {
		t.Fatal("overflow must deny")
	}
}

func TestExplicitRoleMerge(t *testing.T) {
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	record := rendezvous.PeerRecord{
		DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), PairedAt: 123,
		Role: rendezvous.RoleHost, RevokedEpoch: 51,
	}
	for _, tc := range []struct {
		name              string
		prev, next, want  string
		revoked, denyNext bool
	}{
		{"add-controller", "host", "controller", "both", false, false},
		{"add-host", "controller", "host", "both", false, false},
		{"same-role", "host", "host", "host", false, false},
		{"retain-both", "both", "controller", "both", false, false},
		{"revoked-pin", "host", "controller", "controller", true, false},
		{"revoked-both", "both", "host", "host", true, false},
		{"incoming-denial", "host", "controller", "controller", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := rendezvous.NewPeerStore(t.TempDir())
			prev, next := record, record
			prev.Role, prev.Revoked = tc.prev, &tc.revoked
			next.Role, next.Revoked = tc.next, &tc.denyNext
			next.RevokedEpoch = 0
			if err := s.Upsert(prev); err != nil {
				t.Fatal(err)
			}
			if err := UpsertMergedLocked(s, next); err != nil {
				t.Fatal(err)
			}
			got, err := s.Get(id.DeviceID)
			if err != nil || got.Role != tc.want || got.IsRevoked() != tc.denyNext || got.RevokedEpoch != prev.RevokedEpoch+1 {
				t.Fatal("wrong role or generation", got, err)
			}
		})
	}

	s := rendezvous.NewPeerStore(t.TempDir())
	if err := s.Upsert(record); err != nil {
		t.Fatal(err)
	}
	next := record
	next.Role = rendezvous.RoleController
	for _, mutate := range []func(*rendezvous.PeerRecord){
		func(r *rendezvous.PeerRecord) { r.DeviceID = r.DeviceID[:12] },
		func(r *rendezvous.PeerRecord) { r.PubKey = "invalid" },
		func(r *rendezvous.PeerRecord) { r.Role = "invalid" },
	} {
		bad := next
		mutate(&bad)
		if err := UpsertMergedLocked(s, bad); err == nil {
			t.Fatal("merged invalid record")
		}
	}
	if err := UpsertLocked(s, next); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(id.DeviceID)
	if err != nil || got.Role != next.Role || got.RevokedEpoch != record.RevokedEpoch+1 {
		t.Fatal("unrequested merge or generation change", got, err)
	}
	record.RevokedEpoch = math.MaxUint64 - 1
	if err := s.Upsert(record); err != nil {
		t.Fatal(err)
	}
	if err := UpsertMergedLocked(s, next); !errors.Is(err, ErrEpochExhausted) {
		t.Fatal(err)
	}
	got, err = s.Get(id.DeviceID)
	if err != nil || !got.IsRevoked() || got.RevokedEpoch != math.MaxUint64 || got.Role != record.Role {
		t.Fatal("exhausted generation was not denied", got, err)
	}
}
