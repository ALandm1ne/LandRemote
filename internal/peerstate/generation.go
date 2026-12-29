// Package peerstate shares pairing write semantics across controller and desktop processes.
package peerstate

import (
	"crypto/rand"
	"encoding/binary"
	"errors"

	"landremote/internal/rendezvous"
)

var ErrEpochExhausted = errors.New("peer revocation revision exhausted; peer remains revoked")

// UpsertLocked rotates the generation even for a same-second re-pair.
// Caller must hold the platform store lock across this read-modify-write.
func UpsertLocked(store *rendezvous.PeerStore, r rendezvous.PeerRecord) error {
	old, err := store.Get(r.DeviceID)
	switch {
	case errors.Is(err, rendezvous.ErrPeerUnknown):
		var seed [8]byte
		rand.Read(seed[:])
		r.RevokedEpoch = binary.LittleEndian.Uint64(seed[:])>>1 | 1
	case err != nil:
		return err
	case old.RevokedEpoch == ^uint64(0):
		if _, err := store.SetRevoked(old.DeviceID, true, old.RevokedEpoch); err != nil {
			return err
		}
		return ErrEpochExhausted
	default:
		r.RevokedEpoch = old.RevokedEpoch + 1
	}
	return store.Upsert(r)
}
