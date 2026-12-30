package devicegroup

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"

	"landremote/internal/rendezvous"
)

// The JSON representation is transport only. Arrays have a count and a
// prescribed order. Every variable-width field gets a byte-length prefix.
type canonical []byte

func (b *canonical) u32(n uint32)   { *b = binary.BigEndian.AppendUint32(*b, n) }
func (b *canonical) u64(n uint64)   { *b = binary.BigEndian.AppendUint64(*b, n) }
func (b *canonical) bytes(v []byte) { b.u32(uint32(len(v))); *b = append(*b, v...) }
func (b *canonical) text(v string)  { b.bytes([]byte(v)) }
func (b *canonical) flag(v bool) {
	if v {
		*b = append(*b, 1)
	} else {
		*b = append(*b, 0)
	}
}

func (h Header) prefix(domain string) canonical {
	b := canonical("landremote-group-" + domain + "\x00")
	b.u32(h.Version)
	b.text(h.GroupID)
	b.u64(h.RootPolicyVersion)
	b.u64(h.AdminRevision)
	b.u64(h.RosterRevision)
	return b
}

func (g AdminGrant) canonical() canonical {
	b := g.Header.prefix("admin-grant")
	b.text(g.DeviceID)
	b.bytes(g.AdminPub)
	b.u32(uint32(len(g.Permissions)))
	for _, p := range g.Permissions {
		b.text(string(p))
	}
	return b
}

func (b *canonical) member(m Member) {
	b.text(m.DeviceID)
	b.bytes(m.DevicePub)
	b.text(m.Name)
	b.flag(m.Capabilities.CanHost)
	b.flag(m.Capabilities.CanController)
	b.text(m.MembershipID)
	b.u64(uint64(m.AddedAt))
	b.u64(uint64(m.ExpiresAt))
	b.u64(m.MemberRevision)
}

func (b *canonical) members(members []Member) {
	b.u32(uint32(len(members)))
	for _, m := range members {
		b.member(m)
	}
}

func (r GroupRoster) canonical() canonical {
	b := r.Header.prefix("roster")
	b.members(r.Members)
	return b
}

func (s GroupState) checkpointBytes(base Header, members []Member) canonical {
	b := base.prefix("checkpoint")
	b.bytes(s.RootPub)
	b.u32(uint32(len(s.Admins)))
	for _, g := range s.Admins {
		b.bytes(g.canonical())
		b.bytes(g.Signature)
	}
	b.members(members)
	return b
}

func (e MemberEdit) canonical(h Header, prev []byte, after *Member) canonical {
	b := h.prefix("member-edit")
	b.bytes(prev)
	b.text(e.SignerID)
	b.text(e.DeviceID)
	for _, m := range []*Member{e.Before, after} {
		b.flag(m != nil)
		if m != nil {
			b.member(*m)
		}
	}
	return b
}

func (s GroupState) link(n int) []byte {
	if n == 0 {
		return s.Checkpoint
	}
	return s.Edits[n-1].Signature
}

// The last link commits to the entire chain, starting with the root-signed
// admin set and its starting roster. The roster also has its own signature.
func (s GroupState) canonical() canonical {
	b := s.Header.prefix("state")
	b.bytes(s.RootPub)
	b.bytes(s.Checkpoint)
	b.u32(uint32(len(s.Edits)))
	b.bytes(s.link(len(s.Edits)))
	b.bytes(s.Roster.canonical())
	b.bytes(s.Roster.Signature)
	return b
}

func hashHex(b []byte) string {
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:])
}

// Digest identifies a verified state independent of wire formatting.
func (s GroupState) Digest() string {
	b := s.canonical()
	b.bytes(s.Signature)
	return hashHex(b)
}

func (s *GroupState) signCheckpoint(root ed25519.PrivateKey) {
	s.Edits = nil
	s.Checkpoint = ed25519.Sign(root, s.checkpointBytes(s.Header, s.Roster.Members))
	s.sign(root)
}

func (s *GroupState) sign(key ed25519.PrivateKey) {
	s.Roster.Header = s.Header
	s.Roster.Signature = ed25519.Sign(key, s.Roster.canonical())
	s.Signature = ed25519.Sign(key, s.canonical())
}

func validID(id string) bool {
	if len(id) != sha256.Size*2 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validPublic(pub ed25519.PublicKey, id string) bool {
	return len(pub) == ed25519.PublicKeySize && rendezvous.DeviceIDFromPublic(pub) == id
}

func (g AdminGrant) valid(base Header, root ed25519.PublicKey) bool {
	if g.Version != base.Version || g.GroupID != base.GroupID || g.RootPolicyVersion != base.RootPolicyVersion ||
		g.AdminRevision == 0 || g.AdminRevision > base.AdminRevision ||
		g.RosterRevision < g.AdminRevision || g.RosterRevision > base.RosterRevision ||
		len(g.AdminPub) != ed25519.PublicKeySize || len(g.Permissions) == 0 {
		return false
	}
	for i, p := range g.Permissions {
		if (i > 0 && p <= g.Permissions[i-1]) || !slices.Contains(fullPermissions(), p) {
			return false
		}
	}
	return ed25519.Verify(root, g.canonical(), g.Signature)
}

// Verify requires an independently pinned group ID. A self-declared root from
// an incoming message must never be used to establish trust in a new group.
func (s GroupState) Verify(expectedGroupID string) error {
	if s.Version != 1 || s.RootPolicyVersion != 1 || s.GroupID != expectedGroupID ||
		!validPublic(s.RootPub, s.GroupID) || s.Roster.Header != s.Header ||
		s.AdminRevision == 0 || s.AdminRevision > s.RosterRevision ||
		uint64(len(s.Edits)) > s.RosterRevision-s.AdminRevision {
		return ErrInvalidState
	}
	base := s.Header
	base.RosterRevision -= uint64(len(s.Edits))
	members := make(map[string]Member, len(s.Roster.Members))
	for i, m := range s.Roster.Members {
		if !m.valid() || (i > 0 && s.Roster.Members[i-1].DeviceID >= m.DeviceID) {
			return ErrInvalidState
		}
		members[m.DeviceID] = m
	}
	admins := make(map[string]AdminGrant, len(s.Admins))
	keys := map[string]bool{s.GroupID: true}
	for i, g := range s.Admins {
		m, ok := members[g.DeviceID]
		if !ok || m.ExpiresAt != 0 || (i > 0 && s.Admins[i-1].DeviceID >= g.DeviceID) ||
			!g.valid(base, s.RootPub) {
			return ErrInvalidState
		}
		keyID := rendezvous.DeviceIDFromPublic(g.AdminPub)
		if _, deviceKey := members[keyID]; deviceKey || keys[keyID] {
			return ErrInvalidState
		}
		keys[keyID] = true
		admins[g.DeviceID] = g
	}
	signer := s.RootPub
	if n := len(s.Edits); n > 0 {
		signer = admins[s.Edits[n-1].SignerID].AdminPub
	}
	if len(signer) != ed25519.PublicKeySize || !ed25519.Verify(signer, s.canonical(), s.Signature) ||
		!ed25519.Verify(signer, s.Roster.canonical(), s.Roster.Signature) {
		return ErrInvalidState
	}

	// Undo each authenticated change to reconstruct exactly what the root
	// approved. A restricted signer cannot smuggle extra changes into a snapshot.
	h := s.Header
	for i := len(s.Edits) - 1; i >= 0; i-- {
		e := s.Edits[i]
		grant, ok := admins[e.SignerID]
		var after *Member
		if m, found := members[e.DeviceID]; found {
			after = &m
		}
		if !ok || keys[e.DeviceID] || !ed25519.Verify(grant.AdminPub, e.canonical(h, s.link(i), after), e.Signature) {
			return ErrInvalidState
		}
		_, isAdmin := admins[e.DeviceID]
		if err := e.check(h, after, grant, isAdmin); err != nil {
			return err
		}
		if e.Before == nil {
			delete(members, e.DeviceID)
		} else {
			members[e.DeviceID] = *e.Before
		}
		h.RosterRevision--
	}
	initial := make([]Member, 0, len(members))
	for _, m := range members {
		if keys[m.DeviceID] {
			return ErrInvalidState
		}
		initial = append(initial, m)
	}
	sortMembers(initial)
	if !ed25519.Verify(s.RootPub, s.checkpointBytes(base, initial), s.Checkpoint) {
		return ErrInvalidState
	}
	return nil
}
