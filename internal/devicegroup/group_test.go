package devicegroup

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func groupTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func groupTestDevice(t *testing.T) *rendezvous.Identity {
	t.Helper()
	device, err := rendezvous.NewEphemeralIdentity()
	groupTestOK(t, err)
	return device
}

func groupTestCreate(t *testing.T) (*Creation, *rendezvous.Identity, Recovery) {
	t.Helper()
	owner := groupTestDevice(t)
	pass := []byte("offline recovery")
	c, err := CreateGroup(owner, "owner", Capabilities{CanController: true}, pass, time.Unix(100, 0))
	groupTestOK(t, err)
	t.Cleanup(c.AdminKey.Destroy)
	return c, owner, Recovery{Vault: c.Vault, Passphrase: pass, SecretKey: c.SecretKey}
}

func TestGroupCreationAndSignatureDomains(t *testing.T) {
	c, owner, _ := groupTestCreate(t)
	s := c.State
	id := rendezvous.DeviceIDFromPublic(s.RootPub)
	groupTestOK(t, s.Verify(id))
	if s.Verify(owner.DeviceID) == nil || s.GroupID != c.Vault.GroupID || c.AdminKey.GroupID != id {
		t.Fatal("group pin mismatch")
	}
	m, ok := s.Member(owner.DeviceID)
	if !ok || !m.DevicePub.Equal(owner.Public) || m.AddedAt != 100 || m.ExpiresAt != 0 || m.MemberRevision != 1 {
		t.Fatal("creator enrollment does not match device")
	}
	g, ok := s.Admin(owner.DeviceID)
	if !ok || !g.AdminPub.Equal(c.AdminKey.Public()) || g.AdminPub.Equal(owner.Public) || g.AdminPub.Equal(s.RootPub) ||
		!slices.Equal(g.Permissions, []Permission{AdminManage, GroupRecover, MemberAdd, MemberChange, MemberRemove}) {
		t.Fatal("invalid founder grant")
	}
	// Pin v1 domains and exact big-endian version, ID length and initial revisions.
	const one = "\x00\x00\x00\x00\x00\x00\x00\x01"
	header := "\x00\x00\x00\x01\x00\x00\x00\x40" + id + one + one + one
	for _, tc := range []struct {
		domain    string
		data, sig []byte
	}{
		{"admin-grant", g.canonical(), g.Signature},
		{"roster", s.Roster.canonical(), s.Roster.Signature},
		{"state", s.canonical(), s.Signature},
		{"checkpoint", s.checkpointBytes(s.Header, s.Roster.Members), s.Checkpoint},
	} {
		if !bytes.HasPrefix(tc.data, []byte("landremote-group-"+tc.domain+"\x00"+header)) ||
			!ed25519.Verify(s.RootPub, tc.data, tc.sig) {
			t.Fatalf("wrong domain, header or signature for %s", tc.domain)
		}
	}
}

func TestGroupMembershipLifecycle(t *testing.T) {
	c, _, _ := groupTestCreate(t)
	s, k := &c.State, c.AdminKey
	host := groupTestDevice(t)
	caps := Capabilities{CanHost: true}
	add := func() error { return s.AddMember(k, host.Public, "host", caps, 0, time.Unix(200, 0)) }
	groupTestOK(t, add())
	first, ok := s.Member(host.DeviceID)
	if !ok || first.ExpiresAt != 0 || first.Capabilities != caps || !errors.Is(add(), ErrInvalidMember) {
		t.Fatal("host enrollment or duplicate check failed")
	}
	groupTestOK(t, s.ChangeMember(k, host.DeviceID, "renamed", caps, 0))
	renamed, _ := s.Member(host.DeviceID)
	if renamed.MembershipID != first.MembershipID || renamed.AddedAt != first.AddedAt ||
		renamed.MemberRevision != first.MemberRevision+1 || renamed.Name != "renamed" {
		t.Fatal("rename changed the enrollment or failed to advance the member revision")
	}
	groupTestOK(t, s.RemoveMember(k, host.DeviceID))
	groupTestOK(t, add())
	rejoined, _ := s.Member(host.DeviceID)
	if rejoined.MembershipID == first.MembershipID || rejoined.MemberRevision != 1 ||
		s.RosterRevision != 5 || s.AdminRevision != 1 {
		t.Fatal("re-enrollment retained session identity or lost revision history")
	}
	groupTestOK(t, s.Verify(s.GroupID))
}

func TestGroupScopedEditsAndRecovery(t *testing.T) {
	c, owner, recovery := groupTestCreate(t)
	s := &c.State
	peer := groupTestDevice(t)
	k, err := NewAdminKey(s.GroupID, peer)
	groupTestOK(t, err)
	defer k.Destroy()
	caps := Capabilities{CanController: true}
	groupTestOK(t, s.AddMember(c.AdminKey, peer.Public, "peer", caps, 0, time.Unix(110, 0)))
	if s.authorized(k) || s.GrantAdmin(recovery, peer.DeviceID, peer.Public, []Permission{MemberAdd}) == nil {
		t.Fatal("ordinary device key accepted as admin")
	}
	groupTestOK(t, s.GrantAdmin(recovery, peer.DeviceID, k.Public(), []Permission{MemberAdd}))
	grant, _ := s.Admin(peer.DeviceID)
	guest := groupTestDevice(t)
	groupTestOK(t, s.AddMember(k, guest.Public, "guest", caps, 500, time.Unix(120, 0)))
	if !errors.Is(s.RemoveMember(k, guest.DeviceID), ErrUnauthorized) ||
		!errors.Is(s.ChangeMember(k, guest.DeviceID, "guest", caps, 0), ErrUnauthorized) ||
		!errors.Is(s.RemoveMember(c.AdminKey, peer.DeviceID), ErrUnauthorized) {
		t.Fatal("unauthorized local edit accepted")
	}
	// A recipient must also check scopes on a fully signed snapshot. Re-sign
	// a valid removal with the add-only key, including its entire edit link.
	forged := *s
	groupTestOK(t, forged.RemoveMember(c.AdminKey, guest.DeviceID))
	i := len(forged.Edits) - 1
	edit := &forged.Edits[i]
	edit.SignerID = peer.DeviceID
	edit.Signature = ed25519.Sign(k.private, edit.canonical(forged.Header, forged.link(i), nil))
	forged.sign(k.private)
	if err := forged.Verify(s.GroupID); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("signed out-of-scope removal: %v", err)
	}

	before := s.Digest()
	pass := []byte("new offline recovery")
	vault, err := recovery.Vault.ChangePassphrase(recovery.Passphrase, pass, recovery.SecretKey)
	groupTestOK(t, err)
	recovery.Vault, recovery.Passphrase = vault, pass
	if s.Digest() != before || s.Verify(vault.GroupID) != nil {
		t.Fatal("rewrap invalidated existing signatures")
	}
	groupTestOK(t, s.RevokeAdmin(recovery, owner.DeviceID))
	retained, ok := s.Admin(peer.DeviceID)
	if !ok || !bytes.Equal(retained.Signature, grant.Signature) || !s.authorized(k) || s.authorized(c.AdminKey) ||
		s.AdminRevision != 3 || s.RosterRevision != 5 {
		t.Fatal("revocation affected an unrelated admin or retained the revoked key")
	}
	if err := s.RemoveMember(c.AdminKey, guest.DeviceID); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked grant: %v", err)
	}
	groupTestOK(t, s.AddMember(k, groupTestDevice(t).Public, "new", caps, 0, time.Unix(125, 0)))
	groupTestOK(t, s.RevokeAdmin(recovery, peer.DeviceID))
	if len(s.Admins) != 0 || s.authorized(k) {
		t.Fatal("revoked grant remains active")
	}
	replacement := groupTestDevice(t)
	fresh, err := NewAdminKey(s.GroupID, replacement)
	groupTestOK(t, err)
	defer fresh.Destroy()
	groupTestOK(t, s.RecoverAdmin(recovery, replacement.Public, fresh.Public(), "replacement", caps, time.Unix(130, 0)))
	if !s.authorized(fresh) || s.AdminRevision != 5 || s.RosterRevision != 8 || len(s.Admins) != 1 {
		t.Fatal("failed to recover from loss of all admins")
	}
	groupTestOK(t, s.RemoveMember(fresh, guest.DeviceID))
	groupTestOK(t, s.Verify(vault.GroupID))
}

func TestGroupSignedFieldTampering(t *testing.T) {
	c, owner, _ := groupTestCreate(t)
	s := &c.State
	groupTestOK(t, s.ChangeMember(c.AdminKey, owner.DeviceID, "new", Capabilities{CanHost: true}, 0))
	raw, err := json.MarshalIndent(s, "", "  ")
	groupTestOK(t, err)
	for name, change := range map[string]func(*GroupState){
		"policy":           func(v *GroupState) { v.RootPolicyVersion++ },
		"root":             func(v *GroupState) { v.RootPub[0] ^= 1 },
		"grant":            func(v *GroupState) { v.Admins[0].Permissions = v.Admins[0].Permissions[1:] },
		"grant signature":  func(v *GroupState) { v.Admins[0].Signature[0] ^= 1 },
		"checkpoint":       func(v *GroupState) { v.Checkpoint[0] ^= 1 },
		"edit":             func(v *GroupState) { v.Edits[0].Before.Name = "hidden" },
		"edit signature":   func(v *GroupState) { v.Edits[0].Signature[0] ^= 1 },
		"identity":         func(v *GroupState) { v.Roster.Members[0].DevicePub[0] ^= 1 },
		"capability":       func(v *GroupState) { v.Roster.Members[0].Capabilities.CanController = true },
		"roster signature": func(v *GroupState) { v.Roster.Signature[0] ^= 1 },
		"state signature":  func(v *GroupState) { v.Signature[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			var v GroupState
			groupTestOK(t, json.Unmarshal(raw, &v))
			groupTestOK(t, v.Verify(s.GroupID))
			if v.Digest() != s.Digest() {
				t.Fatal("digest changed across a JSON round trip")
			}
			change(&v)
			if v.Verify(s.GroupID) == nil {
				t.Fatal("tampered state verified")
			}
		})
	}
}
