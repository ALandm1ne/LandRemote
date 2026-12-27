package rendezvous

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDecodePinnedIdentityAndPeers(t *testing.T) {
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(storedIdentity{1, id.DeviceID, base64.StdEncoding.EncodeToString(id.Private.Seed())})
	if err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(raw)
	got, err := DecodeStoredIdentity(raw)
	if err != nil || !id.Private.Equal(got.Private) || !bytes.Equal(raw, before) {
		t.Fatal("identity changed", err)
	}
	for _, bad := range [][]byte{
		bytes.Replace(raw, []byte(id.DeviceID), []byte("other"), 1),
		bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":1,"version":1`), 1),
		append(bytes.Clone(raw), '0'), make([]byte, 64<<10+1),
	} {
		if _, err := DecodeStoredIdentity(bad); err == nil {
			t.Fatal("bad identity accepted")
		}
	}
	revoked := true
	peer := PeerRecord{DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), Role: RoleHost, PairedAt: 12, Revoked: &revoked, RevokedEpoch: 1<<63 + 1}
	snapshot, err := json.Marshal(peerStoreFile{1, map[string]PeerRecord{id.DeviceID: peer}})
	if err != nil {
		t.Fatal(err)
	}
	before = bytes.Clone(snapshot)
	peers, err := DecodePeerSnapshot(snapshot)
	if err != nil || !peers[id.DeviceID].IsRevoked() || peers[id.DeviceID].RevokedEpoch != peer.RevokedEpoch || !bytes.Equal(snapshot, before) {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{nil, bytes.Replace(snapshot, []byte(id.DeviceID), []byte("mismatch"), 1),
		bytes.Replace(snapshot, []byte("true"), []byte("null"), 1),
		bytes.Replace(snapshot, []byte("9223372036854775809"), []byte("null"), 1),
		bytes.Replace(snapshot, []byte("host"), []byte("other"), 1),
		bytes.Replace(snapshot, []byte(`"revoked":true`), []byte(`"revoked":true,"revoked":false`), 1)} {
		if _, err := DecodePeerSnapshot(bad); !errors.Is(err, ErrStoreCorrupt) {
			t.Fatal("bad peer accepted", err)
		}
	}
}

func TestLoadExistingIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if _, err := LoadExistingIdentity(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created missing directory")
	}
	want, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := LoadExistingIdentity(dir)
	if err != nil || got.DeviceID != want.DeviceID || !got.Private.Equal(want.Private) {
		t.Fatal("identity mismatch", err)
	}
	path := filepath.Join(dir, "device-key.json")
	if err = os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadExistingIdentity(dir); err == nil {
		t.Fatal("accepted corrupt identity")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "broken" {
		t.Fatal("overwrote corrupt identity")
	}
}
