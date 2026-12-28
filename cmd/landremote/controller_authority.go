package main

import (
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"strconv"
)

// A device ID is insufficient to identify a specific pairing after re-pair.
// Callers hold an immutable, validated generation from ReadCommitted.
func matchesController(s managedstate.Snapshot, target manageipc.PeerTarget) bool {
	return target.Role == rendezvous.RoleController && matchesPairing(s, target)
}

func matchesPairing(s managedstate.Snapshot, target manageipc.PeerTarget) bool {
	p, present := s.Peers.Peers[target.DeviceID]
	h, recorded := s.History.History[target.DeviceID]
	return present && recorded && !h.Deleted &&
		target.DeviceID == p.DeviceID && h.DeviceID == p.DeviceID &&
		(p.Role == rendezvous.RoleController || p.Role == rendezvous.RoleHost) && p.Role == target.Role &&
		p.PubKey == target.PublicKey && strconv.FormatInt(p.PairedAt, 10) == target.PairedAt &&
		target.RevokedEpoch != nil && *target.RevokedEpoch == p.RevokedEpoch && h.RevokedEpoch == p.RevokedEpoch
}

// Only the verified machine writer can narrow these ceilings. A positive
// policy alone cannot authorize a live desktop action or issue a lease.
func controllerCeiling(s managedstate.Snapshot, peer string) (paired, control, login bool) {
	p, ok := s.Peers.Peers[peer]
	h, found := s.History.History[peer]
	row, known := s.Policy.Policies[managedstate.ControllerPolicy]
	paired = peer != "" && ok && found && p.DeviceID == peer && h.DeviceID == peer &&
		p.Role == rendezvous.RoleController && !h.Deleted && !h.ReviewRequired &&
		!p.Revoked && p.RevokedEpoch == h.RevokedEpoch
	control = paired && known && !row.Revoked && !s.Receipt.Policy.NeedsReview
	return paired, control, control && row.UnattendedLogin
}
