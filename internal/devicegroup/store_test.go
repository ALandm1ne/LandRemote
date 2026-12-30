package devicegroup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func testStore(t *testing.T, id *rendezvous.Identity, initial GroupState) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir(), id)
	groupTestOK(t, err)
	groupTestOK(t, store.Initialize(initial.GroupID, initial))
	return store
}

func mustLoad(t *testing.T, store *Store) Snapshot {
	t.Helper()
	snap, err := store.Load()
	groupTestOK(t, err)
	return snap
}

func TestStoreAuthorityAndSecrets(t *testing.T) {
	c, creator, r := groupTestCreate(t)
	host := groupTestDevice(t)
	state := c.State
	groupTestOK(t, state.AddMember(c.AdminKey, host.Public, "host", Capabilities{CanHost: true}, 0, time.Unix(120, 0)))
	admin := testStore(t, creator, state)
	groupTestOK(t, admin.SaveAdminKey(c.AdminKey))
	loaded, err := admin.LoadAdminKey()
	groupTestOK(t, err)
	defer loaded.Destroy()
	if !state.authorized(loaded) {
		t.Fatal("admin key lost")
	}
	member := testStore(t, host, state)
	if member.SaveAdminKey(loaded) == nil {
		t.Fatal("ordinary member persisted admin seed")
	}
	if err := member.Initialize(state.GroupID, state); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	for _, dir := range []string{admin.dir, member.dir} {
		data, err := os.ReadFile(filepath.Join(dir, stateFile))
		groupTestOK(t, err)
		for _, secret := range [][]byte{loaded.private.Seed(), creator.Private.Seed(), r.SecretKey[:], r.Vault.Ciphertext} {
			if bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(secret))) {
				t.Fatal("secret in public state")
			}
		}
	}
	if _, err := os.Stat(filepath.Join(member.dir, keyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("admin key file on member")
	}
	// Even with a higher roster revision a revoked key cannot roll back
	// the last root-signed authority set.
	stale := state
	seedFile, err := readPrivate(filepath.Join(admin.dir, keyFile), 4096)
	groupTestOK(t, err)
	defer clear(seedFile)
	groupTestOK(t, state.RevokeAdmin(r, creator.DeviceID))
	groupTestOK(t, admin.Apply(state))
	for _, name := range []string{"old", "older"} {
		groupTestOK(t, stale.ChangeMember(loaded, host.DeviceID, name, Capabilities{CanHost: true}, 0))
		if err := admin.Apply(stale); !errors.Is(err, ErrStaleRevision) {
			t.Fatal(err)
		}
	}
	if _, err := admin.LoadAdminKey(); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked key not removed", err)
	}
	if err := admin.SaveAdminKey(loaded); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	// Simulate a crash after the state rename but before seed removal.
	groupTestOK(t, writePrivate(filepath.Join(admin.dir, keyFile), seedFile))
	if _, err := admin.LoadAdminKey(); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("stale seed was usable", err)
	}
	if mustLoad(t, admin).Conflict {
		t.Fatal("revoked signer froze the group")
	}
	if _, err := os.Stat(filepath.Join(admin.dir, keyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("orphaned seed retained")
	}
}

func TestStoreVerifiedForkAndRecovery(t *testing.T) {
	c, creator, r := groupTestCreate(t)
	a, b := c.State, c.State
	store := testStore(t, creator, c.State)
	groupTestOK(t, a.ChangeMember(c.AdminKey, creator.DeviceID, "A", Capabilities{CanHost: true}, 0))
	groupTestOK(t, b.ChangeMember(c.AdminKey, creator.DeviceID, "B", Capabilities{CanController: true}, 0))
	groupTestOK(t, store.Apply(a))
	for _, old := range []GroupState{a, c.State} {
		if err := store.Apply(old); !errors.Is(err, ErrStaleRevision) {
			t.Fatal(err)
		}
	}
	invalid := b
	invalid.Signature = nil
	if store.Apply(invalid) == nil || mustLoad(t, store).Conflict {
		t.Fatal("invalid message froze the group")
	}
	if err := store.Apply(b); !errors.Is(err, ErrEquivocationConflict) {
		t.Fatal(err)
	}
	reopened, err := NewStore(store.dir, creator)
	groupTestOK(t, err)
	snap := mustLoad(t, reopened)
	if !snap.Conflict || snap.Group.Digest() != a.Digest() {
		t.Fatal("lost conflict flag or accepted fork")
	}
	groupTestOK(t, a.ChangeMember(c.AdminKey, creator.DeviceID, "A2", Capabilities{CanHost: true}, 0))
	if !errors.Is(reopened.Apply(a), ErrEquivocationConflict) || reopened.ResolveConflict(a) == nil {
		t.Fatal("auto-expansion resumed")
	}
	groupTestOK(t, a.RenewCheckpoint(r))
	if len(a.Edits) != 0 || !a.authorized(c.AdminKey) {
		t.Fatal("root checkpoint lost authority or retained edit history")
	}
	groupTestOK(t, reopened.ResolveConflict(a))
	if mustLoad(t, store).Conflict {
		t.Fatal("root recovery failed")
	}

	another := testStore(t, creator, b)
	other := snap.Group
	groupTestOK(t, other.ChangeMember(c.AdminKey, creator.DeviceID, "A3", Capabilities{}, 0))
	if !errors.Is(another.Apply(other), ErrEquivocationConflict) {
		t.Fatal("accepted longer divergent chain")
	}
}

func TestGroupSyncReceiptsAndLocalVeto(t *testing.T) {
	c, creator, _ := groupTestCreate(t)
	host := groupTestDevice(t)
	state := c.State
	caps := Capabilities{CanHost: true}
	at := time.Unix(150, 0)
	groupTestOK(t, state.AddMember(c.AdminKey, host.Public, "Host", caps, 0, at))
	sender, receiver := testStore(t, creator, state), testStore(t, host, state)
	groupTestOK(t, receiver.SetDenied(creator.DeviceID, true))
	before, err := os.ReadFile(filepath.Join(receiver.dir, denyFile))
	groupTestOK(t, err)
	ack, err := state.SyncPayload(rendezvous.GroupSyncAck)
	groupTestOK(t, err)
	status := func() PeerSyncStatus { return mustLoad(t, sender).Peers[host.DeviceID] }
	if status().State != Pending {
		t.Fatal(status())
	}
	groupTestOK(t, sender.Confirm(host.DeviceID, ack, at))
	if p := status(); p.State != Synced || p.ConfirmedAt != at.Unix() || p.AppliedRevision != 2 {
		t.Fatal(p)
	}
	groupTestOK(t, sender.SetOffline(host.DeviceID, true))
	if status().State != Offline {
		t.Fatal(status())
	}
	groupTestOK(t, state.ChangeMember(c.AdminKey, host.DeviceID, "one", caps, 0))
	groupTestOK(t, state.ChangeMember(c.AdminKey, host.DeviceID, "two", caps, 0))
	groupTestOK(t, sender.Apply(state))
	groupTestOK(t, sender.SetOffline(host.DeviceID, false))
	if p := status(); p.State != Pending || p.AppliedRevision != 2 {
		t.Fatal(p)
	}
	if !errors.Is(sender.Confirm(host.DeviceID, ack, at), ErrStaleRevision) {
		t.Fatal("ack rollback")
	}
	payload, err := state.SyncPayload(rendezvous.GroupSyncState)
	groupTestOK(t, err)
	bad := payload
	bad.Revision++
	if receiver.ApplyRemote(bad) == nil {
		t.Fatal("revision mismatch accepted")
	}
	bad = payload
	bad.StateJSON = append(json.RawMessage(`{"local_deny":[],`), bad.StateJSON[1:]...)
	if receiver.ApplyRemote(bad) == nil {
		t.Fatal("local policy injection accepted")
	}
	groupTestOK(t, receiver.ApplyRemote(payload))
	if mustLoad(t, receiver).Group.Digest() != state.Digest() {
		t.Fatal("missed edits")
	}
	after, err := os.ReadFile(filepath.Join(receiver.dir, denyFile))
	groupTestOK(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("veto overwritten")
	}
	ack, err = state.SyncPayload(rendezvous.GroupSyncAck)
	groupTestOK(t, err)
	wrong := ack
	wrong.Digest = hashHex([]byte("different"))
	if !errors.Is(sender.Confirm(host.DeviceID, wrong, at), ErrEquivocationConflict) ||
		status().State != Conflict || mustLoad(t, sender).Conflict {
		t.Fatal("wrong conflict scope")
	}
	groupTestOK(t, sender.Confirm(host.DeviceID, ack, at))
	if p := status(); p.State != Synced || p.AppliedRevision != 4 {
		t.Fatal(p)
	}
}

func TestConcurrentStoresPreserveVetoes(t *testing.T) {
	c, creator, _ := groupTestCreate(t)
	store := testStore(t, creator, c.State)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			handle, err := NewStore(store.dir, creator)
			if err != nil {
				t.Error(err)
				return
			}
			if err := handle.SetDenied(hashHex([]byte{byte(i)}), true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	d, err := store.Denylist()
	groupTestOK(t, err)
	if len(d.DeviceIDs) != 12 {
		t.Fatal("lost concurrent writes")
	}
}
