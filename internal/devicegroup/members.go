package devicegroup

import (
	"crypto/ed25519"
	"slices"
	"strings"
	"time"

	"landremote/internal/rendezvous"
)

func sortMembers(members []Member) {
	slices.SortFunc(members, func(a, b Member) int { return strings.Compare(a.DeviceID, b.DeviceID) })
}

// A new enrollment at a later revision cannot reuse an old session binding.
func (h Header) membershipID(id string) string {
	b := h.prefix("membership")
	b.text(id)
	return hashHex(b)
}

func (s GroupState) enroll(pub ed25519.PublicKey, name string, caps Capabilities, expiresAt int64, now time.Time) Member {
	if now.IsZero() {
		now = time.Now()
	}
	id := rendezvous.DeviceIDFromPublic(pub)
	return Member{DeviceID: id, DevicePub: slices.Clone(pub), Name: name, Capabilities: caps,
		MembershipID: s.Header.membershipID(id), AddedAt: now.Unix(), ExpiresAt: expiresAt, MemberRevision: 1}
}

func (s *GroupState) setMember(id string, m *Member) {
	members := slices.DeleteFunc(s.Roster.Members, func(v Member) bool { return v.DeviceID == id })
	if m != nil {
		members = append(members, *m)
		sortMembers(members)
	}
	s.Roster.Members = members
}

func (e MemberEdit) check(h Header, after *Member, g AdminGrant, isAdmin bool) error {
	before := e.Before
	if before != nil && (!before.valid() || before.DeviceID != e.DeviceID) ||
		after != nil && (!after.valid() || after.DeviceID != e.DeviceID) {
		return ErrInvalidMember
	}
	// Admin authority is tied to one permanent enrollment. Revocation is
	// explicit and root-signed before a member may be removed or expired.
	if isAdmin && (before == nil || after == nil || before.ExpiresAt != 0 || after.ExpiresAt != 0) {
		return ErrUnauthorized
	}
	var required Permission
	switch {
	case before == nil:
		if after == nil || after.MemberRevision != 1 || after.MembershipID != h.membershipID(e.DeviceID) {
			return ErrInvalidMember
		}
		required = MemberAdd
	case after == nil:
		required = MemberRemove
	default:
		if after.MembershipID != before.MembershipID || after.AddedAt != before.AddedAt ||
			after.MemberRevision != before.MemberRevision+1 {
			return ErrInvalidMember
		}
		required = MemberChange
	}
	if !g.Allows(required) {
		return ErrUnauthorized
	}
	return nil
}

func (s *GroupState) edit(k *AdminKey, id string, after *Member) error {
	if !s.authorized(k) {
		return ErrUnauthorized
	}
	if err := s.Verify(k.GroupID); err != nil {
		return err
	}
	next := *s
	next.RosterRevision++
	e := MemberEdit{SignerID: k.DeviceID, DeviceID: id}
	if before, ok := s.Member(id); ok {
		e.Before = &before
	}
	g, _ := s.Admin(k.DeviceID)
	_, isAdmin := s.Admin(id)
	if err := e.check(next.Header, after, g, isAdmin); err != nil {
		return err
	}
	e.Signature = ed25519.Sign(k.private, e.canonical(next.Header, s.link(len(s.Edits)), after))
	next.Edits = append(slices.Clone(s.Edits), e)
	next.Roster.Members = slices.Clone(s.Roster.Members)
	next.setMember(id, after)
	next.sign(k.private)
	if err := next.Verify(k.GroupID); err != nil {
		return err
	}
	*s = next
	return nil
}

// AddMember enrolls an existing device key. Pass zero for unattended hosts.
func (s *GroupState) AddMember(k *AdminKey, pub ed25519.PublicKey, name string, caps Capabilities, expiresAt int64, now time.Time) error {
	next := *s
	next.RosterRevision++
	m := next.enroll(pub, name, caps, expiresAt, now)
	if _, ok := s.Member(m.DeviceID); ok {
		return ErrInvalidMember
	}
	return s.edit(k, m.DeviceID, &m)
}

// ChangeMember preserves the enrollment identity across name changes.
func (s *GroupState) ChangeMember(k *AdminKey, id, name string, caps Capabilities, expiresAt int64) error {
	m, ok := s.Member(id)
	if !ok {
		return ErrInvalidMember
	}
	m.Name, m.Capabilities, m.ExpiresAt = name, caps, expiresAt
	m.MemberRevision++
	return s.edit(k, id, &m)
}

func (s *GroupState) RemoveMember(k *AdminKey, id string) error {
	return s.edit(k, id, nil)
}
