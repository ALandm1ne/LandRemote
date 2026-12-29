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
