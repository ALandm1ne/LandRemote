package devicegroup

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestGroupAccessBindings(t *testing.T) {
	c, owner, _ := groupTestCreate(t)
	peer := groupTestDevice(t)
	state := c.State
	caps := Capabilities{CanHost: true}
	at := time.Unix(200, 0)
	groupTestOK(t, state.AddMember(c.AdminKey, peer.Public, "host", caps, 300, at))
	store := testStore(t, owner, state)
	resolver := AccessResolver{Group: store}
	req := AccessRequest{DeviceID: peer.DeviceID, Source: Group, PeerRole: rendezvous.RoleHost, Now: at}
	allowed := func() AccessBinding {
		t.Helper()
		d, err := resolver.Resolve(req)
		if err != nil || !d.Allowed || !d.PeerPub.Equal(peer.Public) {
			t.Fatal(d, err)
		}
		return d.Binding
	}
	denied := func() {
		t.Helper()
		if d, err := resolver.Resolve(req); err == nil || d.Allowed {
			t.Fatal("unexpected grant", d)
		}
	}
	first := allowed()
	req.PeerRole = rendezvous.RoleController
	denied()
	req.PeerRole = rendezvous.RoleHost
	req.Now = time.Unix(199, 0)
	denied()
	req.Now = time.Unix(300, 0)
	denied()
	req.Now = at
	groupTestOK(t, state.ChangeMember(c.AdminKey, peer.DeviceID, "renamed", caps, 300))
	groupTestOK(t, store.Apply(state))
	if b := allowed(); b != first {
		t.Fatal("rename interrupted session")
	}
	ack, err := state.SyncPayload(rendezvous.GroupSyncAck)
	groupTestOK(t, err)
	groupTestOK(t, store.Confirm(peer.DeviceID, ack, at))
	groupTestOK(t, state.RemoveMember(c.AdminKey, peer.DeviceID))
	groupTestOK(t, state.AddMember(c.AdminKey, peer.Public, "host", caps, 0, at))
	groupTestOK(t, store.Apply(state))
	if b := allowed(); b.MembershipID == first.MembershipID {
		t.Fatal("stale session survived re-enrollment")
	}
	if p := mustLoad(t, store).Peers[peer.DeviceID]; p.State != Pending || p.ConfirmedAt != 0 || p.AppliedRevision != 0 {
		t.Fatal("re-enrollment retained receipt", p)
	}
	groupTestOK(t, state.ChangeMember(c.AdminKey, peer.DeviceID, "host", Capabilities{CanController: true}, 0))
	groupTestOK(t, store.Apply(state))
	denied()
}

func TestAccessSourcesRespectLocalVeto(t *testing.T) {
	c, peer, _ := groupTestCreate(t)
	local := groupTestDevice(t)
	now := time.Unix(150, 0)
	groupTestOK(t, c.State.AddMember(c.AdminKey, local.Public, "host", Capabilities{CanHost: true}, 0, now))
	store := testStore(t, local, c.State)
	pairs := rendezvous.NewPeerStore(t.TempDir())
	groupTestOK(t, pairs.Upsert(rendezvous.PeerRecord{DeviceID: peer.DeviceID, PubKey: base64.StdEncoding.EncodeToString(peer.Public),
		Role: rendezvous.RoleBoth, RevokedEpoch: 4}))
	r := AccessResolver{Group: store, Pairwise: pairs, Assist: func(AccessRequest) (ed25519.PublicKey, error) { return peer.Public, nil }}
	req := AccessRequest{DeviceID: peer.DeviceID, PeerRole: rendezvous.RoleController, SessionID: "consented", Now: now}
	check := func(want bool) {
		t.Helper()
		for _, src := range []AccessSource{Pairwise, Group, Assist} {
			req.Source = src
			d, err := r.Resolve(req)
			if d.Allowed != want || (err == nil) != want || want && (d.Binding.Source != src || !d.PeerPub.Equal(peer.Public)) {
				t.Fatal(src, d, err)
			}
			if want && src == Pairwise && d.Binding.RevokedEpoch != 4 {
				t.Fatal("missing revocation binding")
			}
		}
	}
	check(true)
	groupTestOK(t, store.SetDenied(peer.DeviceID, true))
	check(false)
	groupTestOK(t, store.SetDenied(peer.DeviceID, false))
	check(true)
	_, err := pairs.SetRevoked(peer.DeviceID, true, 5)
	groupTestOK(t, err)
	req.Source = Pairwise
	if d, err := r.Resolve(req); d.Allowed || err == nil {
		t.Fatal("revoked pair fell back to group")
	}
	req.Source = Assist
	r.Assist = func(AccessRequest) (ed25519.PublicKey, error) {
		groupTestOK(t, store.SetDenied(peer.DeviceID, true))
		return peer.Public, nil
	}
	if d, err := r.Resolve(req); d.Allowed || err == nil {
		t.Fatal("ignored veto during consent")
	}
	r.Assist = func(AccessRequest) (ed25519.PublicKey, error) { return peer.Public, nil }
	groupTestOK(t, os.Remove(filepath.Join(store.dir, denyFile)))
	check(false)
}
