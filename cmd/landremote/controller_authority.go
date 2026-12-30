package main

import (
	"strconv"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

// A device ID is insufficient to identify a specific pairing after re-pair.
// Callers hold an immutable, validated generation from ReadCommitted.
func matchesController(s managedstate.Snapshot, target manageipc.PeerTarget) bool {
	return rendezvous.CanBeControlledBy(target.Role) && matchesPairing(s, target)
}

func matchesPairing(s managedstate.Snapshot, target manageipc.PeerTarget) bool {
	p, present := s.Peers.Peers[target.DeviceID]
	h, recorded := s.History.History[target.DeviceID]
	return present && recorded && !h.Deleted &&
		target.DeviceID == p.DeviceID && h.DeviceID == p.DeviceID &&
		rendezvous.ValidPeerRole(p.Role) && p.Role == target.Role &&
		p.PubKey == target.PublicKey && strconv.FormatInt(p.PairedAt, 10) == target.PairedAt &&
		target.RevokedEpoch != nil && *target.RevokedEpoch == p.RevokedEpoch && h.RevokedEpoch == p.RevokedEpoch
}

// The role in peers.revoke selects the grant being withdrawn. A "both"
// pairing can lose just its controller grant. Once narrowed, the remaining
// host grant can be removed using the exact record shown by peers.list.
// Do not apply these rules to grants or to pairing approvals.
func matchesRevocation(s managedstate.Snapshot, d *denyJournal, target manageipc.PeerTarget) bool {
	if s.Peers.Peers[target.DeviceID].Role == rendezvous.RoleBoth {
		switch target.Role {
		case rendezvous.RoleController:
			target.Role = rendezvous.RoleBoth
		case rendezvous.RoleHost:
			if d.BlockedControllers[target.DeviceID] {
				target.Role = rendezvous.RoleBoth
			}
		}
	}
	return matchesPairing(s, target)
}

// Only the verified machine writer can narrow these ceilings. A positive
// policy alone cannot authorize a live desktop action or issue a lease.
func controllerCeiling(s managedstate.Snapshot, peer string) (paired, control, login bool) {
	p, ok := s.Peers.Peers[peer]
	h, found := s.History.History[peer]
	row, known := s.Policy.Policies[managedstate.ControllerPolicy]
	paired = peer != "" && ok && found && p.DeviceID == peer && h.DeviceID == peer &&
		rendezvous.CanBeControlledBy(p.Role) && !h.Deleted && !h.ReviewRequired &&
		!p.Revoked && p.RevokedEpoch == h.RevokedEpoch
	control = paired && known && !row.Revoked && !s.Receipt.Policy.NeedsReview
	return paired, control, control && row.UnattendedLogin
}
