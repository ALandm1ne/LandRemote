package managedstate

import (
	"errors"
	"math"
)

var ErrExhausted = errors.New("revision-exhausted")

func next(v uint64) (uint64, error) {
	if v == math.MaxUint64 {
		return v, ErrExhausted
	}
	return v + 1, nil
}

// Change returns a detached document. A nil switch preserves that permission.
// Approval and actor verification are the service writer's responsibility.
func (p PolicyDocument) Change(expected uint64, control, login *bool, revocation string) (PolicyDocument, error) {
	if !p.valid() {
		return p, ErrInvalid
	}
	if expected != p.Revision {
		return p, ErrConflict
	}
	old := p.Policies[ControllerPolicy]
	row := old
	if control != nil {
		row.Revoked = !*control
		if row.Revoked {
			row.UnattendedLogin = false
		}
	}
	if login != nil {
		if *login && row.Revoked {
			return p, errors.New("invalid-policy-combination")
		}
		row.UnattendedLogin = *login
	}
	if row == old {
		return p, nil
	}
	if (row.Revoked && !old.Revoked) || (!row.UnattendedLogin && old.UnattendedLogin) {
		if revocation == "" || revocation == old.LastRevocation {
			return p, ErrFloor
		}
		row.LastRevocation = revocation
	}
	revision, err := next(p.Revision)
	if err != nil {
		return p, err
	}
	result := policy(row)
	result.Revision = revision
	return result, nil
}

// CheckFloor is applied to imports and rollback candidates, never used as
// authorization to re-pair, clear a tombstone or revive an explicit denial.
func (s Snapshot) CheckFloor(old Snapshot) error {
	if s.validate() != nil || old.validate() != nil || s.DeviceID != old.DeviceID || s.Policy.Revision < old.Policy.Revision ||
		s.Peers.Revision < old.Peers.Revision || s.History.DenyRevision < old.History.DenyRevision {
		return ErrFloor
	}
	before, after := old.Policy.Policies[ControllerPolicy], s.Policy.Policies[ControllerPolicy]
	if (before.Revoked && !after.Revoked) || (!before.UnattendedLogin && after.UnattendedLogin) ||
		(before.LastRevocation != "" && before.LastRevocation != after.LastRevocation) ||
		(before != after && s.Policy.Revision == old.Policy.Revision) {
		return ErrFloor
	}
	for id, h := range old.History.History {
		v, ok := s.History.History[id]
		before, after := old.Peers.Peers[id], s.Peers.Peers[id]
		if !ok || v.RevokedEpoch < h.RevokedEpoch || v.PairRevision < h.PairRevision ||
			(h.Deleted && !v.Deleted) || (h.ReviewRequired && !v.ReviewRequired) ||
			(!v.Deleted && (before.PubKey != after.PubKey || before.Role != after.Role ||
				before.PairedAt != after.PairedAt || (before.Revoked && !after.Revoked))) {
			return ErrFloor
		}
	}
	for id := range s.Peers.Peers {
		if _, ok := old.Peers.Peers[id]; !ok {
			return ErrFloor
		}
	}
	return nil
}
