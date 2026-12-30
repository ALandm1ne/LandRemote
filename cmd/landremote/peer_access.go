package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"landremote/internal/assist"
	"landremote/internal/devicegroup"
	"landremote/internal/rendezvous"
)

// Keep the raw pin store separate from runtime projections. In particular,
// clearing pairings must never persist or delete an ephemeral roster record.
func (s *localPeerStore) groupStore() (*devicegroup.Store, error) {
	if s.managed != nil || s.path == "" {
		return nil, s.pathErr
	}
	if g := s.group.Load(); g != nil {
		return g, nil
	}
	dir := filepath.Dir(s.path)
	// Before the first trust ceremony there is no local deny file. Once
	// initialized, a missing or unreadable veto file must fail closed.
	if _, err := os.Lstat(filepath.Join(dir, "group-state.json")); errors.Is(err, os.ErrNotExist) {
		if _, err = os.Lstat(filepath.Join(dir, "group-local-deny.json")); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	id, err := rendezvous.LoadExistingIdentity(dir)
	if err != nil {
		return nil, err
	}
	g, err := devicegroup.NewStore(dir, id)
	if err != nil {
		return nil, err
	}
	s.group.CompareAndSwap(nil, g)
	return s.group.Load(), nil
}

func (s *localPeerStore) hostByID(id string) (rendezvous.PeerRecord, error) {
	if len(id) != 64 {
		p, err := s.Get(id)
		if err != nil {
			return p, err
		}
		id = p.DeviceID
	}
	p, _, err := s.outbound(id)
	return p, err
}

// Assist authenticates an ephemeral certificate with its one-time code.
// Bind only that channel, never convert the certificate into a pairing.
func (a *assistRuntime) authorizeAssist(c *assist.Channel, inbound bool) error {
	pub, role := c.HostPub(), rendezvous.RoleHost
	if inbound {
		pub, role = c.HelperPub(), rendezvous.RoleController
	}
	g, err := openPeerStore(a.dir).groupStore()
	if err != nil {
		return err
	}
	session := c.SessionID()
	resolver := devicegroup.AccessResolver{Group: g, Assist: func(devicegroup.AccessRequest) (ed25519.PublicKey, error) { return pub, nil }}
	_, err = resolver.Resolve(devicegroup.AccessRequest{Source: devicegroup.Assist, DeviceID: rendezvous.DeviceIDFromPublic(pub), PeerRole: role, SessionID: hex.EncodeToString(session[:])})
	return err
}

type outboundPeers struct{ store *localPeerStore }

func (p outboundPeers) CheckAllowed(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	return p.store.outbound(id)
}

func (s *localPeerStore) outbound(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	return s.resolve(id, rendezvous.RoleHost)
}

func (s *localPeerStore) inbound(id string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	return s.resolve(id, rendezvous.RoleController)
}

// Use an existing pin for its explicit direction, otherwise select a roster
// grant. Never fall back from a failed authorization or change a live binding.
func (s *localPeerStore) resolve(id, role string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	rec, _, err := s.CheckAllowed(id)
	if err != nil && !errors.Is(err, rendezvous.ErrPeerUnknown) && !errors.Is(err, rendezvous.ErrPeerRevoked) {
		return rec, nil, err
	}
	g, err := s.groupStore()
	if err != nil {
		return rec, nil, err
	}
	return s.resolveWithPin(g, id, role, rec)
}

func (s *localPeerStore) resolveWithPin(g *devicegroup.Store, id, role string, rec rendezvous.PeerRecord) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	if rec.Role == role || rec.Role == rendezvous.RoleBoth {
		// Enrolling a blocked controller in a group cannot restore access.
		// An unrelated direction may still have its own roster grant.
		if rec.IsRevoked() {
			return rec, nil, rendezvous.ErrPeerRevoked
		}
		// Bind the generation to the requested direction, so revoking only
		// inbound control cannot invalidate an existing outbound session.
		req := devicegroup.AccessRequest{DeviceID: id, PeerRole: role, Source: devicegroup.Pairwise}
		decision, e := (devicegroup.AccessResolver{Pairwise: pinSource{rec}, Group: g}).Resolve(req)
		if e != nil {
			return rec, nil, e
		}
		rec.Role = role
		return rec, decision.PeerPub, nil
	}
	if g == nil {
		return rec, nil, rendezvous.ErrPeerUnknown
	}
	return s.resolveGroup(g, id, role)
}

type pinSource struct{ rec rendezvous.PeerRecord }

func (p pinSource) CheckAllowed(string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	pub, err := p.rec.PublicKey()
	return p.rec, pub, err
}

// Input and video revalidate on every dispatch. Reuse the last verified
// binding only while both atomically replaced files and both leases match.
type groupAccessCache struct {
	record      rendezvous.PeerRecord
	state, deny os.FileInfo
	start, end  int64
}

func (s *localPeerStore) resolveGroup(g *devicegroup.Store, id, role string) (rendezvous.PeerRecord, ed25519.PublicKey, error) {
	var empty rendezvous.PeerRecord
	idx := 0
	if role == rendezvous.RoleController {
		idx = 1
	}
	dir := filepath.Dir(s.path)
	state, err := os.Lstat(filepath.Join(dir, "group-state.json"))
	if err != nil {
		return empty, nil, err
	}
	deny, err := os.Lstat(filepath.Join(dir, "group-local-deny.json"))
	if err != nil {
		return empty, nil, err
	}
	now := time.Now()
	if cached := s.groupAccess[idx].Load(); cached != nil && cached.record.DeviceID == id &&
		now.Unix() >= cached.start && (cached.end == 0 || now.Unix() < cached.end) &&
		sameAccessFile(state, cached.state) && sameAccessFile(deny, cached.deny) {
		rec := cached.record
		rec.Revoked = new(bool)
		pub, err := rec.PublicKey()
		return rec, pub, err
	}
	decision, err := (devicegroup.AccessResolver{Group: g}).Resolve(devicegroup.AccessRequest{
		DeviceID: id, PeerRole: role, Source: devicegroup.Group, Now: now,
	})
	if err != nil {
		return empty, nil, err
	}
	snap, err := g.Load()
	if err != nil {
		return empty, nil, err
	}
	peer, _ := snap.Group.Member(id)
	local, _ := snap.Group.Member(snap.LocalID)
	b := decision.Binding
	if snap.Conflict || b.MembershipID != peer.MembershipID || b.LocalMembershipID != local.MembershipID || b.GroupID != snap.Group.GroupID {
		return empty, nil, devicegroup.ErrUnauthorized
	}
	// A negative timestamp reserves a disjoint, in-memory generation space
	// for group grants. Both membership IDs rotate on leave/rejoin. A
	// rename or an unrelated roster change leaves active sessions intact.
	sum := sha256.Sum256([]byte(b.GroupID + b.LocalMembershipID + b.MembershipID))
	rec := rendezvous.PeerRecord{DeviceID: id, Role: role, Label: peer.Name, PubKey: base64.StdEncoding.EncodeToString(decision.PeerPub),
		PairedAt: -peer.AddedAt, RevokedEpoch: binary.BigEndian.Uint64(sum[:8]), Revoked: new(bool)}
	end := peer.ExpiresAt
	if end == 0 || local.ExpiresAt != 0 && local.ExpiresAt < end {
		end = local.ExpiresAt
	}
	s.groupAccess[idx].Store(&groupAccessCache{rec, state, deny, max(peer.AddedAt, local.AddedAt), end})
	rec.Revoked = new(bool)
	return rec, decision.PeerPub, nil
}

func sameAccessFile(a, b os.FileInfo) bool {
	return a.Mode().IsRegular() && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func accessSource(rec rendezvous.PeerRecord) string {
	if rec.PairedAt < 0 {
		return string(devicegroup.Group)
	}
	return string(devicegroup.Pairwise)
}

// Empty direction requests the union for discovery. The handshake and
// session still require an independent direction-specific resolution.
func (s *localPeerStore) accessList(direction string) ([]rendezvous.PeerRecord, error) {
	pins, err := s.List()
	if err != nil {
		return nil, err
	}
	g, err := s.groupStore()
	if err != nil {
		return nil, err
	}
	// List already validated the entire pin file under its reader lease.
	// Reuse that snapshot while projecting, including revoked directions.
	ids := make(map[string]rendezvous.PeerRecord, len(pins))
	for _, p := range pins {
		ids[p.DeviceID] = p
	}
	if g != nil {
		if snap, err := g.Load(); err == nil && !snap.Conflict {
			for _, member := range snap.Group.Roster.Members {
				if _, pinned := ids[member.DeviceID]; !pinned && member.DeviceID != snap.LocalID {
					ids[member.DeviceID] = rendezvous.PeerRecord{}
				}
			}
		}
	}
	peers := make([]rendezvous.PeerRecord, 0, len(ids))
	for id, pin := range ids {
		var rec rendezvous.PeerRecord
		if direction != rendezvous.RoleController {
			if p, _, err := s.resolveWithPin(g, id, rendezvous.RoleHost, pin); err == nil {
				rec = p
			}
		}
		if direction != rendezvous.RoleHost {
			if p, _, err := s.resolveWithPin(g, id, rendezvous.RoleController, pin); err == nil {
				if rec.DeviceID != "" {
					rec.Role = rendezvous.RoleBoth
				} else {
					rec = p
				}
			}
		}
		if rec.DeviceID != "" {
			peers = append(peers, rec)
		}
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].DeviceID < peers[j].DeviceID })
	return peers, nil
}

func (s *localPeerStore) discoveryPeers() ([]rendezvous.PeerRecord, error) { return s.accessList("") }
