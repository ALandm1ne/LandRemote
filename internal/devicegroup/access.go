package devicegroup

import (
	"crypto/ed25519"
	"time"

	"landremote/internal/rendezvous"
)

type AccessSource string

const (
	Pairwise AccessSource = "pairwise"
	Group    AccessSource = "group"
	Assist   AccessSource = "assist"
)

// PeerRole names the requested direction, never RoleBoth. The caller selects
// a single authorization path for a session, with no automatic fallbacks.
type AccessRequest struct {
	Source    AccessSource
	DeviceID  string
	PeerRole  string
	SessionID string
	Now       time.Time
}

// AccessBinding is comparable. Re-resolve on policy changes and terminate if
// no longer allowed or if the binding changes. Names and roster counters are
// deliberately omitted so renaming alone never invalidates a session.
type AccessBinding struct {
	Source            AccessSource
	DeviceID          string
	PeerRole          string
	SessionID         string
	RevokedEpoch      uint64
	GroupID           string
	MembershipID      string
	LocalMembershipID string
}

type AccessDecision struct {
	Allowed bool
	PeerPub ed25519.PublicKey
	Binding AccessBinding
}

// PeerSource is implemented by the standalone and managed peer stores.
type PeerSource interface {
	CheckAllowed(string) (rendezvous.PeerRecord, ed25519.PublicKey, error)
}

// AccessResolver delegates one-time assist consent to the session owner.
// A configured group store supplies the host-local veto for every source.
// Verify the peer's signature with PeerPub before admitting the connection.
type AccessResolver struct {
	Group    *Store
	Pairwise PeerSource
	Assist   func(AccessRequest) (ed25519.PublicKey, error)
}

func (r AccessResolver) Resolve(req AccessRequest) (AccessDecision, error) {
	if !validID(req.DeviceID) || (req.PeerRole != rendezvous.RoleHost && req.PeerRole != rendezvous.RoleController) {
		return AccessDecision{}, ErrUnauthorized
	}
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	if r.Group != nil && req.DeviceID == r.Group.localID {
		return AccessDecision{}, ErrUnauthorized
	}
	binding := AccessBinding{Source: req.Source, DeviceID: req.DeviceID, PeerRole: req.PeerRole, SessionID: req.SessionID}
	var pub ed25519.PublicKey
	switch req.Source {
	case Pairwise:
		if r.Pairwise == nil {
			return AccessDecision{}, ErrUnauthorized
		}
		peer, key, err := r.Pairwise.CheckAllowed(req.DeviceID)
		if err != nil {
			return AccessDecision{}, err
		}
		if peer.DeviceID != req.DeviceID || peer.IsRevoked() || (peer.Role != req.PeerRole && peer.Role != rendezvous.RoleBoth) {
			return AccessDecision{}, ErrUnauthorized
		}
		pub = key
		binding.RevokedEpoch = peer.RevokedEpoch
	case Group:
		if r.Group == nil {
			return AccessDecision{}, ErrUnauthorized
		}
		snap, err := r.Group.accessSnapshot(req.DeviceID)
		if err != nil {
			return AccessDecision{}, err
		}
		if snap.Conflict {
			return AccessDecision{}, ErrEquivocationConflict
		}
		local, lok := snap.Group.Member(r.Group.localID)
		peer, pok := snap.Group.Member(req.DeviceID)
		if !lok || !pok || !local.active(req.Now) || !peer.active(req.Now) {
			return AccessDecision{}, ErrUnauthorized
		}
		host, ctrl := local, peer
		if req.PeerRole == rendezvous.RoleHost {
			host, ctrl = peer, local
		}
		if !host.Capabilities.CanHost || !ctrl.Capabilities.CanController {
			return AccessDecision{}, ErrUnauthorized
		}
		pub = peer.DevicePub
		binding.GroupID = snap.Group.GroupID
		binding.MembershipID = peer.MembershipID
		binding.LocalMembershipID = local.MembershipID
	case Assist:
		if r.Assist == nil || req.SessionID == "" {
			return AccessDecision{}, ErrUnauthorized
		}
		key, err := r.Assist(req)
		if err != nil {
			return AccessDecision{}, err
		}
		pub = key
	default:
		return AccessDecision{}, ErrUnauthorized
	}
	if !validPublic(pub, req.DeviceID) {
		return AccessDecision{}, ErrUnauthorized
	}
	if r.Group != nil && req.Source != Group {
		// Pairwise and assist callbacks may have blocked for consent.
		// Consult current policy only after they have returned.
		d, err := r.Group.Denylist()
		if err != nil {
			return AccessDecision{}, err
		}
		if d.Denied(req.DeviceID) {
			return AccessDecision{}, ErrUnauthorized
		}
	}
	return AccessDecision{Allowed: true, PeerPub: pub, Binding: binding}, nil
}

// Membership and the local veto must describe a single point in time.
func (s *Store) accessSnapshot(deviceID string) (Snapshot, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	d, err := s.denylist()
	if err != nil {
		return Snapshot{}, err
	}
	if d.Denied(deviceID) {
		return Snapshot{}, ErrUnauthorized
	}
	return s.load()
}

func (m Member) active(now time.Time) bool {
	return m.AddedAt <= now.Unix() && (m.ExpiresAt == 0 || now.Unix() < m.ExpiresAt)
}
