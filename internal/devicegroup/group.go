// Package devicegroup implements offline-root device groups. Devices are
// identified exclusively by their existing rendezvous public keys.
package devicegroup

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"landremote/internal/rendezvous"
)

var (
	ErrInvalidState         = errors.New("devicegroup: invalid signed state")
	ErrUnauthorized         = errors.New("devicegroup: missing or insufficient authority")
	ErrInvalidMember        = errors.New("devicegroup: invalid membership change")
	ErrStaleRevision        = errors.New("devicegroup: revision did not advance")
	ErrEquivocationConflict = errors.New("devicegroup: conflicting signed histories")
)

type Permission string

const (
	MemberAdd    Permission = "member.add"
	MemberRemove Permission = "member.remove"
	MemberChange Permission = "member.change"
	AdminManage  Permission = "admin.manage"
	GroupRecover Permission = "group.recover"
)

// Header is included in each signature. RosterRevision is the global sequence
// number, including changes to authority. A grant keeps its issuance header.
type Header struct {
	Version           uint32 `json:"version"`
	GroupID           string `json:"group_id"`
	RootPolicyVersion uint64 `json:"root_policy_version"`
	AdminRevision     uint64 `json:"admin_revision"`
	RosterRevision    uint64 `json:"roster_revision"`
}

type Capabilities struct {
	CanHost       bool `json:"can_host"`
	CanController bool `json:"can_controller"`
}

type Member struct {
	DeviceID       string            `json:"device_id"`
	DevicePub      ed25519.PublicKey `json:"device_pub"`
	Name           string            `json:"name"`
	Capabilities   Capabilities      `json:"capabilities"`
	MembershipID   string            `json:"membership_id"`
	AddedAt        int64             `json:"added_at"`
	ExpiresAt      int64             `json:"expires_at,omitempty"` // Unix seconds, zero for indefinite access
	MemberRevision uint64            `json:"member_revision"`
}

func (m Member) valid() bool {
	return validPublic(m.DevicePub, m.DeviceID) && validID(m.MembershipID) &&
		m.AddedAt > 0 && (m.ExpiresAt == 0 || m.ExpiresAt > m.AddedAt) && m.MemberRevision > 0 &&
		utf8.ValidString(m.Name) && len(m.Name) <= 256 && strings.IndexFunc(m.Name, unicode.IsControl) < 0
}

type AdminGrant struct {
	Header
	DeviceID    string            `json:"device_id"`
	AdminPub    ed25519.PublicKey `json:"admin_pub"`
	Permissions []Permission      `json:"permissions"`
	Signature   []byte            `json:"signature"`
}

// Allows reports the signed scope. AdminManage and GroupRecover never
// substitute for a root signature on an authority change.
func (g AdminGrant) Allows(p Permission) bool { return slices.Contains(g.Permissions, p) }

type GroupRoster struct {
	Header
	Members   []Member `json:"members"`
	Signature []byte   `json:"signature"`
}

// MemberEdit retains just the replaced member, not a copy of the group.
// Replaying backwards proves each edit's scope even on a first sync. Root
// operations checkpoint the current roster and discard the old edit log.
type MemberEdit struct {
	SignerID  string  `json:"signer_id"`
	DeviceID  string  `json:"device_id"`
	Before    *Member `json:"before,omitempty"`
	Signature []byte  `json:"signature"`
}

type GroupState struct {
	Header
	RootPub    ed25519.PublicKey `json:"root_pub"`
	Admins     []AdminGrant      `json:"admins"`
	Checkpoint []byte            `json:"checkpoint"`
	Edits      []MemberEdit      `json:"edits,omitempty"`
	Roster     GroupRoster       `json:"roster"`
	Signature  []byte            `json:"signature"`
}

func (s GroupState) Member(deviceID string) (Member, bool) {
	i, ok := slices.BinarySearchFunc(s.Roster.Members, deviceID, func(m Member, id string) int {
		return strings.Compare(m.DeviceID, id)
	})
	if !ok {
		return Member{}, false
	}
	return s.Roster.Members[i], true
}

func (s GroupState) Admin(deviceID string) (AdminGrant, bool) {
	for _, g := range s.Admins {
		if g.DeviceID == deviceID {
			return g, true
		}
	}
	return AdminGrant{}, false
}

// AdminKey is local to one admin device. Only its public key is sent to
// the offline root for appointment. JSON exports must never contain the seed.
type AdminKey struct {
	GroupID  string
	DeviceID string
	private  ed25519.PrivateKey
}

func NewAdminKey(groupID string, device *rendezvous.Identity) (*AdminKey, error) {
	if !validID(groupID) || device == nil || !validPublic(device.Public, device.DeviceID) {
		return nil, ErrUnauthorized
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &AdminKey{groupID, device.DeviceID, private}, nil
}

func (k *AdminKey) Public() ed25519.PublicKey {
	if k == nil || len(k.private) != ed25519.PrivateKeySize {
		return nil
	}
	return k.private.Public().(ed25519.PublicKey)
}

func (k *AdminKey) Destroy() {
	clear(k.private)
	k.private = nil
}

func (s GroupState) authorized(k *AdminKey) bool {
	if k == nil || k.GroupID != s.GroupID {
		return false
	}
	g, ok := s.Admin(k.DeviceID)
	return ok && g.AdminPub.Equal(k.Public())
}

// Creation returns separate artifacts. Store only State and the local admin
// key on the device. Export Vault and SecretKey to separate offline locations.
type Creation struct {
	State     GroupState
	AdminKey  *AdminKey `json:"-"`
	Vault     VaultBlob `json:"-"`
	SecretKey SecretKey `json:"-"`
}

func fullPermissions() []Permission {
	return []Permission{AdminManage, GroupRecover, MemberAdd, MemberChange, MemberRemove}
}

func CreateGroup(creator *rendezvous.Identity, name string, caps Capabilities, passphrase []byte, now time.Time) (*Creation, error) {
	pub, root, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	defer clear(root)
	groupID := rendezvous.DeviceIDFromPublic(pub)
	admin, err := NewAdminKey(groupID, creator)
	if err != nil {
		return nil, err
	}
	c := &Creation{AdminKey: admin}
	s := &c.State
	s.Header = Header{Version: 1, GroupID: groupID, RootPolicyVersion: 1, AdminRevision: 1, RosterRevision: 1}
	s.RootPub = pub
	s.Roster.Members = []Member{s.enroll(creator.Public, name, caps, 0, now)}
	s.appoint(root, creator.DeviceID, admin.Public(), fullPermissions())
	s.signCheckpoint(root)
	if err = s.Verify(groupID); err == nil {
		c.SecretKey, err = NewSecretKey()
	}
	if err == nil {
		c.Vault, err = sealRoot(root, passphrase, c.SecretKey)
	}
	if err != nil {
		admin.Destroy()
		return nil, err
	}
	return c, nil
}

func (s *GroupState) appoint(root ed25519.PrivateKey, id string, pub ed25519.PublicKey, permissions []Permission) {
	grant := AdminGrant{Header: s.Header, DeviceID: id, AdminPub: slices.Clone(pub), Permissions: slices.Clone(permissions)}
	slices.Sort(grant.Permissions)
	grant.Signature = ed25519.Sign(root, grant.canonical())
	s.Admins = append(s.Admins, grant)
	slices.SortFunc(s.Admins, func(a, b AdminGrant) int { return strings.Compare(a.DeviceID, b.DeviceID) })
}

// Recovery borrows credentials for one root operation. Never persist it.
type Recovery struct {
	Vault      VaultBlob `json:"-"`
	Passphrase []byte    `json:"-"`
	SecretKey  SecretKey `json:"-"`
}

func (s *GroupState) rootUpdate(r Recovery, update func(*GroupState, ed25519.PrivateKey) error) error {
	if err := s.Verify(r.Vault.GroupID); err != nil {
		return err
	}
	return r.Vault.withRoot(r.Passphrase, r.SecretKey, func(root ed25519.PrivateKey) error {
		next := *s
		next.AdminRevision++
		next.RosterRevision++
		next.Admins = slices.Clone(s.Admins)
		next.Roster.Members = slices.Clone(s.Roster.Members)
		if update != nil {
			if err := update(&next, root); err != nil {
				return err
			}
		}
		next.signCheckpoint(root)
		if err := next.Verify(s.GroupID); err != nil {
			return err
		}
		*s = next
		return nil
	})
}

// RenewCheckpoint ratifies the selected roster with the offline root and
// advances both revisions without changing any grant or enrollment. This
// compacts the edit history for relay or explicit conflict resolution.
func (s *GroupState) RenewCheckpoint(r Recovery) error {
	return s.rootUpdate(r, nil)
}

// GrantAdmin appoints or replaces the key of an existing permanent member.
func (s *GroupState) GrantAdmin(r Recovery, id string, pub ed25519.PublicKey, permissions []Permission) error {
	return s.rootUpdate(r, func(next *GroupState, root ed25519.PrivateKey) error {
		m, ok := next.Member(id)
		if !ok || m.ExpiresAt != 0 {
			return ErrInvalidMember
		}
		next.dropGrant(id)
		next.appoint(root, id, pub, permissions)
		return nil
	})
}

func (s *GroupState) dropGrant(id string) {
	s.Admins = slices.DeleteFunc(s.Admins, func(g AdminGrant) bool { return g.DeviceID == id })
}

// RevokeAdmin removes only this grant. The device's membership is independent.
func (s *GroupState) RevokeAdmin(r Recovery, id string) error {
	if _, ok := s.Admin(id); !ok {
		return ErrUnauthorized
	}
	return s.rootUpdate(r, func(next *GroupState, root ed25519.PrivateKey) error {
		next.dropGrant(id)
		return nil
	})
}

// RecoverAdmin can enroll a replacement device even after the last grant
// was revoked. Generate its admin key on the replacement device.
func (s *GroupState) RecoverAdmin(r Recovery, devicePub, adminPub ed25519.PublicKey, name string, caps Capabilities, now time.Time) error {
	return s.rootUpdate(r, func(next *GroupState, root ed25519.PrivateKey) error {
		m := next.enroll(devicePub, name, caps, 0, now)
		next.dropGrant(m.DeviceID)
		next.setMember(m.DeviceID, &m)
		next.appoint(root, m.DeviceID, adminPub, fullPermissions())
		return nil
	})
}
