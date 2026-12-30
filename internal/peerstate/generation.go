// Package peerstate shares pairing write semantics across controller and desktop processes.
package peerstate

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"

	"landremote/internal/rendezvous"
)

var ErrEpochExhausted = errors.New("peer revocation revision exhausted; peer remains revoked")

// UpsertLocked replaces the role and rotates the generation even for a
// same-second re-pair.
// Caller must hold the platform store lock across this read-modify-write.
func UpsertLocked(store *rendezvous.PeerStore, r rendezvous.PeerRecord) error {
	return upsertLocked(store, r, false)
}

// UpsertMergedLocked explicitly retains an active pin's existing direction
// after a successful re-pair. Revoked pins contribute no permissions.
// The caller must hold the same lock as for UpsertLocked.
func UpsertMergedLocked(store *rendezvous.PeerStore, r rendezvous.PeerRecord) error {
	return upsertLocked(store, r, true)
}

func upsertLocked(store *rendezvous.PeerStore, r rendezvous.PeerRecord, merge bool) error {
	if !rendezvous.ValidPeerRole(r.Role) {
		return errors.New("peerstate: invalid role")
	}
	old, err := store.Get(r.DeviceID)
	switch {
	case errors.Is(err, rendezvous.ErrPeerUnknown):
		var seed [8]byte
		rand.Read(seed[:])
		r.RevokedEpoch = binary.LittleEndian.Uint64(seed[:])>>1 | 1
	case err != nil:
		return err
	case old.DeviceID != r.DeviceID || old.PubKey != r.PubKey:
		return errors.New("peerstate: re-pair does not match pinned peer")
	case old.RevokedEpoch >= math.MaxUint64-1:
		// The terminal generation is reserved for denial, as in managed state.
		if _, err := store.SetRevoked(old.DeviceID, true, math.MaxUint64); err != nil {
			return err
		}
		return ErrEpochExhausted
	default:
		if merge && !old.IsRevoked() && (r.Revoked == nil || !*r.Revoked) && old.Role != r.Role {
			r.Role = rendezvous.RoleBoth
		}
		r.RevokedEpoch = old.RevokedEpoch + 1
	}
	return store.Upsert(r)
}
