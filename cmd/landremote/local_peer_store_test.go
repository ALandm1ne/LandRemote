package main

import (
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestLocalPeerStoreReadersWaitForPublication(t *testing.T) {
	dir := t.TempDir()
	writer, reader := openPeerStore(dir), openPeerStore(dir)
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	rec := rendezvous.PeerRecord{DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), Role: rendezvous.RoleController}
	if err := writer.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	release, err := policyWriter(writer.path)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan bool, 3)
	starts := make(chan struct{}, 3)
	go func() {
		starts <- struct{}{}
		r, err := reader.Get(id.DeviceID)
		results <- err == nil && r.IsRevoked()
	}()
	go func() {
		starts <- struct{}{}
		rows, err := reader.List()
		results <- err == nil && len(rows) == 1 && rows[0].IsRevoked()
	}()
	go func() {
		starts <- struct{}{}
		_, _, err := reader.CheckAllowed(id.DeviceID)
		results <- errors.Is(err, rendezvous.ErrPeerRevoked)
	}()
	for range 3 {
		<-starts
	}
	select {
	case <-results:
		release()
		t.Fatal("reader raced the writer before publication")
	case <-time.After(25 * time.Millisecond):
	}
	_, err = writer.raw.SetRevoked(id.DeviceID, true, rec.RevokedEpoch+1)
	release()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if !<-results {
			t.Fatal("reader missed published revocation")
		}
	}
}

func TestLocalPeerStoreMergesWritersAndChecksHintBinding(t *testing.T) {
	dir := t.TempDir()
	cli, resident := openPeerStore(dir), openPeerStore(dir)
	host, _ := rendezvous.NewEphemeralIdentity()
	controller, _ := rendezvous.NewEphemeralIdentity()
	pair := func(id *rendezvous.Identity, role string) rendezvous.PeerRecord {
		t.Helper()
		if err := cli.Upsert(rendezvous.PeerRecord{DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), Role: role, PairedAt: time.Now().Unix()}); err != nil {
			t.Fatal(err)
		}
		rec, err := cli.Get(id.DeviceID)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	first, second := pair(host, rendezvous.RoleHost), pair(controller, rendezvous.RoleController)
	ip := testPrivateAddr(host, controller).String()

	// An older verifier cannot overwrite intervening policy. Hold the same
	// lease as the CLI, perform its mutation, then let the address writer run.
	release, err := policyWriter(cli.path)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		finished <- resident.updateHint(first, ip)
	}()
	<-started
	select {
	case err := <-finished:
		release()
		t.Fatal("hint writer ran while the peer policy writer owned the file", err)
	case <-time.After(25 * time.Millisecond):
	}
	_, err = cli.raw.SetRevoked(first.DeviceID, true, first.RevokedEpoch+1)
	release()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, rendezvous.ErrPeerRevoked) {
		t.Fatal("stale address update reached revoked peer", err)
	}
	if err := resident.updateHint(second, ip); err != nil {
		t.Fatal(err)
	}
	current, err := cli.Get(first.DeviceID)
	if err != nil || !current.IsRevoked() || current.LastLANIP != "" || current.RevokedEpoch != first.RevokedEpoch+1 {
		t.Fatal("unrelated hint changed revocation")
	}

	if _, err := cli.SetRevoked(first.DeviceID, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := resident.updateHint(first, ip); err == nil {
		t.Fatal("accepted address from pre-revocation binding")
	}
	swapped := pair(host, rendezvous.RoleController)
	wrongRole := swapped
	wrongRole.Role = rendezvous.RoleHost
	if err := resident.updateHint(wrongRole, ip); err == nil {
		t.Fatal("accepted address from wrong role")
	}
	if _, err := cli.Remove(host.DeviceID); err != nil {
		t.Fatal(err)
	}
	readded := pair(host, rendezvous.RoleController)
	if samePair(swapped, readded) || resident.updateHint(swapped, ip) == nil {
		t.Fatal("re-pair reused the removed binding")
	}
	current, err = cli.Get(second.DeviceID)
	if err != nil || current.IsRevoked() || current.LastLANIP != ip || !samePair(second, current) {
		t.Fatal("peer edit modified unrelated record")
	}
}
