package managedstate

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "legacy", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fakeID(n int) string { return fmt.Sprintf("%032x", n) }

func testAlias() *AliasProof {
	return &AliasProof{"v0.1.x", "synthetic-historical-controller", "paired-controller", digest([]byte("test only"))}
}

func testSource(t *testing.T, dir string) LegacySource {
	t.Helper()
	ids := make([]*rendezvous.Identity, 3)
	for i := range ids {
		id, err := rendezvous.NewEphemeralIdentity()
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	replace := strings.NewReplacer("@DEVICE_ID@", ids[0].DeviceID,
		"@SYNTHETIC_SEED@", base64.StdEncoding.EncodeToString(ids[0].Private.Seed()),
		"@HOST_ID@", ids[1].DeviceID, "@HOST_PUBLIC@", base64.StdEncoding.EncodeToString(ids[1].Public),
		"@CONTROLLER_ID@", ids[2].DeviceID, "@CONTROLLER_PUBLIC@", base64.StdEncoding.EncodeToString(ids[2].Public))
	src := LegacySource{Release: map[string]string{"v01x": "v0.1.x", "v020": "v0.2.0", "v021": "v0.2.1"}[dir],
		Files: make(map[string]SourceFile), TrustedGrants: true}
	if dir == "v01x" {
		src.Alias = testAlias()
	}
	for i, name := range []string{deviceKey, pairedPeers, pairingPolicy} {
		raw := fixture(t, dir+"/"+name)
		src.Files[name] = SourceFile{Identity: FileIdentity{42, fakeID(i + 1)}, Data: []byte(replace.Replace(string(raw)))}
	}
	return src
}

func TestLegacyIdentityNoCreate(t *testing.T) {
	empty := t.TempDir()
	t.Chdir(empty)
	src := LegacySource{Release: "v0.2.0", Files: map[string]SourceFile{}}
	for _, raw := range [][]byte{nil, {}, []byte("broken"), []byte(`{"version":1,"seed":"invalid"}`)} {
		if raw != nil {
			src.Files[deviceKey] = SourceFile{Identity: FileIdentity{1, fakeID(1)}, Data: raw}
		}
		if _, err := ImportLegacy(src); err == nil {
			t.Fatal("accepted missing or corrupt identity")
		}
	}
	entries, err := os.ReadDir(empty)
	if err != nil || len(entries) != 0 {
		t.Fatal("migration touched disk", err)
	}
}

func TestLegacyPolicyTruthTable(t *testing.T) {
	var want struct {
		Key   string `json:"canonical_key"`
		Cases []struct {
			Name, Release, File, Error               string
			Proof, Control, Login, Review, Inherited bool
		}
	}
	raw, err := os.ReadFile("../../testdata/migration-corpus/b2/expected.json")
	if err != nil || json.Unmarshal(raw, &want) != nil || len(want.Cases) < 16 {
		t.Fatal("bad corpus", err)
	}
	for _, tc := range want.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			var input []byte
			if tc.File != "" {
				input = fixture(t, tc.File)
			}
			var proof *AliasProof
			if tc.Proof {
				proof = testAlias()
			}
			p, r, err := ImportPolicy(input, tc.Release, proof)
			if tc.Error != "" {
				if err == nil || err.Error() != tc.Error || !p.Policies[want.Key].Revoked {
					t.Fatal("expected closed", tc.Error, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			row, ok := p.Policies[want.Key]
			if !ok || len(p.Policies) != 1 || row.Revoked == tc.Control || row.UnattendedLogin != tc.Login ||
				r.NeedsReview != tc.Review || r.Inherited != tc.Inherited || p.Revision != 1 ||
				(tc.Name == "missing" && !r.LegacyDefaultAllow) || (tc.Name == "null" && !r.LoginWasNull) ||
				(tc.Name == "contradiction" && !r.Contradiction) {
				t.Fatal(row, r)
			}
			b, err := encode(p)
			if err != nil || bytes.Count(b, []byte(`"paired-controller"`)) != 1 || bytes.Contains(b, []byte("synthetic-historical")) {
				t.Fatal(string(b), err)
			}
			if _, err := DecodePolicy(b); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, s := range []string{"", `{}`, `{"revoked":null}`, `{"revoked":"false"}`, `{"revoked":false,"unattended_login":1}`, `{"revoked":false,"other":true}`} {
		b := []byte(`{"version":1,"policies":{"paired-controller":` + s + `}}`)
		if _, _, err := ImportPolicy(b, "v0.2.1", nil); err == nil {
			t.Fatal(s)
		}
	}
}

func TestMigrationPreservesRevocationFloor(t *testing.T) {
	for _, dir := range []string{"v01x", "v020", "v021"} {
		src := testSource(t, dir)
		s, err := ImportLegacy(src)
		if err != nil {
			t.Fatal(dir, err)
		}
		id, _ := rendezvous.DecodeStoredIdentity(src.Files[deviceKey].Data)
		original, _ := rendezvous.DecodePeerSnapshot(src.Files[pairedPeers].Data)
		if id.DeviceID != s.DeviceID || len(original) != len(s.Peers.Peers) {
			t.Fatal("lost identity or peers")
		}
		for k, p := range original {
			v := s.Peers.Peers[k]
			if p.PairedAt != v.PairedAt || p.PubKey != v.PubKey || p.Role != v.Role || p.IsRevoked() != v.Revoked ||
				p.RevokedEpoch != v.RevokedEpoch || s.History.History[k].RevokedEpoch != p.RevokedEpoch {
				t.Fatal("changed peer")
			}
			raw, _ := encode(v)
			if !bytes.Contains(raw, []byte(fmt.Sprintf(`"revoked_epoch":"%d"`, p.RevokedEpoch))) {
				t.Fatal("inexact uint64")
			}
			altered, _ := ImportLegacy(src)
			delete(altered.History.History, k)
			if !errors.Is(altered.CheckFloor(s), ErrFloor) {
				t.Fatal("lost tombstone")
			}
			if v.RevokedEpoch > 0 {
				h := s.History.History[k]
				h.RevokedEpoch--
				altered.History.History[k] = h
				if !errors.Is(altered.CheckFloor(s), ErrFloor) {
					t.Fatal("epoch rollback")
				}
			}
		}
		src.TrustedGrants = false
		suspended, err := ImportLegacy(src)
		if err != nil || !suspended.Policy.Policies[ControllerPolicy].Revoked {
			t.Fatal("untrusted grants", err)
		}
		for _, h := range suspended.History.History {
			if !h.ReviewRequired {
				t.Fatal("untrusted peer")
			}
		}
	}
	p := policy(PolicyRow{UnattendedLogin: true})
	yes, no := true, false
	deny, err := p.Change(1, &no, nil, "revocation-2")
	if err != nil || deny.Policies[ControllerPolicy].UnattendedLogin {
		t.Fatal(err)
	}
	allow, err := deny.Change(2, &yes, nil, "")
	if err != nil || allow.Policies[ControllerPolicy].UnattendedLogin || allow.Policies[ControllerPolicy].LastRevocation != "revocation-2" {
		t.Fatal(err)
	}
	if _, err = allow.Change(2, &no, nil, "r"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale CAS")
	}
	if _, err = allow.Change(3, &no, &yes, "r"); err == nil {
		t.Fatal("contradiction")
	}
	allow.Revision = math.MaxUint64
	if _, err = allow.Change(math.MaxUint64, &no, nil, "r"); !errors.Is(err, ErrExhausted) {
		t.Fatal("wrap")
	}
}

func TestBidirectionalMigrationFloor(t *testing.T) {
	src := testSource(t, "v021")
	original, err := ImportLegacy(src)
	if err != nil {
		t.Fatal(err)
	}
	f := src.Files[pairedPeers]
	f.Data = bytes.Replace(f.Data, []byte(`"controller"`), []byte(`"both"`), 1)
	src.Files[pairedPeers] = f
	merged, err := ImportLegacy(src)
	if err != nil {
		t.Fatal(err)
	}
	for id, p := range original.Peers.Peers {
		if p.Role != rendezvous.RoleController {
			t.Fatal("legacy pin was upgraded")
		}
		p.Role = rendezvous.RoleBoth
		if merged.Peers.Peers[id] != p || merged.History.History[id] != original.History.History[id] ||
			merged.History.DenyRevision != original.History.DenyRevision {
			t.Fatal("bidirectional import changed peer history")
		}
	}
	if !errors.Is(merged.CheckFloor(original), ErrFloor) {
		t.Fatal("rollback candidate expanded an existing pin")
	}
	f.Data = bytes.Replace(f.Data, []byte(`"both"`), []byte(`"other"`), 1)
	src.Files[pairedPeers] = f
	if _, err := ImportLegacy(src); err == nil {
		t.Fatal("accepted unknown role")
	}
}

func TestMigrationLimitsAndPinnedAssets(t *testing.T) {
	for name, limit := range map[string]int{
		deviceKey: 65536, pairedPeers: 16 << 20, pairingPolicy: 262144, "sas-policy-journal.json": 16384,
		"display-restore-journal.json": 262144, "super-screen-restore-journal.json": 1 << 20,
		"signal-config.json": 262144, signalProfiles: 1 << 20, "direct.crt": 1 << 20, "direct.key": 1 << 20,
		"prefs.json": 8 << 20, "legacy-consent": 1 << 20, "credential-ref": 65536,
	} {
		n := uint64(limit)
		if ValidateBatch([]AssetSize{{name, n, 0}}) != nil || !errors.Is(ValidateBatch([]AssetSize{{name, n + 1, 0}}), ErrSize) ||
			!errors.Is(ValidateBatch([]AssetSize{{name, n, n - 1}}), ErrSize) {
			t.Fatal(name)
		}
	}
	sizes := []AssetSize{}
	for range 4 {
		sizes = append(sizes, AssetSize{pairedPeers, 16 << 20, 0})
	}
	if ValidateBatch(sizes) != nil || !errors.Is(ValidateBatch(append(sizes, AssetSize{deviceKey, 1, 0})), ErrSize) {
		t.Fatal("batch")
	}
	for _, name := range []string{"../device-key.json", "update-config.json", "program.exe", "log", "device-key.json:payload"} {
		if !errors.Is(ValidateBatch([]AssetSize{{name, 1, 0}}), ErrUnknownAsset) {
			t.Fatal(name)
		}
	}
	src := testSource(t, "v020")
	for _, name := range []string{"sas-policy-journal.json", "display-restore-journal.json", "super-screen-restore-journal.json"} {
		src.Files[name] = SourceFile{Identity: FileIdentity{1, fakeID(8)}, Data: []byte("{}")}
		if _, err := ImportLegacy(src); !errors.Is(err, ErrJournal) {
			t.Fatal(name, err)
		}
		delete(src.Files, name)
	}
	src.Files["signal-config.json"] = SourceFile{Identity: FileIdentity{1, fakeID(9)}, Data: fixture(t, "v020/signal-config.json")}
	if s, err := ImportLegacy(src); err != nil || len(s.Signal) == 0 {
		t.Fatal("legacy signal", err)
	}
	src.Files["signal-config.json"] = SourceFile{Identity: FileIdentity{1, fakeID(9)}, Data: []byte(`{"url":"wss://example.invalid","token_file":"arbitrary"}`)}
	if _, err := ImportLegacy(src); !errors.Is(err, ErrCredential) {
		t.Fatal(err)
	}
}

func TestSchemaV2(t *testing.T) {
	raw, _ := encode(policy(PolicyRow{Revoked: true}))
	for _, bad := range []string{`"01"`, `"\u0031"`, `"+1"`, `" 1"`, `"-1"`, `"18446744073709551616"`, `1`, `1.0`, `null`} {
		if _, err := DecodePolicy(bytes.Replace(raw, []byte(`"1"`), []byte(bad), 1)); err == nil {
			t.Fatal(bad)
		}
	}
	for _, bad := range []string{`"revoked":null`, `"revoked":true,"revoked":false`, `"ignored":false`} {
		if _, err := DecodePolicy(bytes.Replace(raw, []byte(`"revoked":true`), []byte(bad), 1)); err == nil {
			t.Fatal(bad)
		}
	}
	root := RootMetadata{2, 2, fakeID(1), 2, 123, "legacy-import", FileIdentity{55, fakeID(5)}}
	b, _ := encode(root)
	if r, err := DecodeRoot(b, fakeID(1), root.RootIdentity); err != nil || r != root {
		t.Fatal(err)
	}
	root.MinimumReader++
	b, _ = encode(root)
	if _, err := DecodeRoot(b, fakeID(1), root.RootIdentity); !errors.Is(err, ErrUpgrade) {
		t.Fatal(err)
	}
}
