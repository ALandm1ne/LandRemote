package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testReleaseKey(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(label))
	return ed25519.NewKeyFromSeed(seed[:])
}

func TestReleaseSigKeyFormats(t *testing.T) {
	priv := testReleaseKey("release signing fixture")
	pub := priv.Public().(ed25519.PublicKey)
	otherPub := testReleaseKey("old release signing fixture").Public().(ed25519.PublicKey)
	encoded := FormatPublicKey(pub)
	parsed, err := ParsePublicKey(" \t" + encoded + "\r\n")
	if err != nil || !pub.Equal(parsed) {
		t.Fatalf("ParsePublicKey round trip failed: %v", err)
	}
	pubs, err := ParsePublicKeys(FormatPublicKey(otherPub) + ", " + encoded)
	if err != nil || len(pubs) != 2 || !otherPub.Equal(pubs[0]) || !pub.Equal(pubs[1]) {
		t.Fatalf("ParsePublicKeys rotation list failed: %v", err)
	}
	pubHash := sha256.Sum256(pub)
	if want := hex.EncodeToString(pubHash[:])[:16]; KeyID(pub) != want {
		t.Fatalf("KeyID = %q, want %q", KeyID(pub), want)
	}

	for _, raw := range []string{"", "   ", encoded + ",", "," + encoded, encoded + ",," + encoded, encoded + ",!!!", "YQ==", encoded[:4] + "\n" + encoded[4:]} {
		if _, err := ParsePublicKeys(raw); err == nil {
			t.Errorf("ParsePublicKeys accepted %q", raw)
		}
	}
	nonCanonical := strings.Repeat("A", 42) + "B="
	if _, err := ParsePublicKey(nonCanonical); err == nil {
		t.Error("ParsePublicKey accepted nonzero base64 padding bits")
	}

	pemBytes, err := MarshalPrivateKeyPEM(priv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pemBytes, []byte("-----BEGIN PRIVATE KEY-----\n")) {
		t.Fatal("MarshalPrivateKeyPEM did not use PKCS#8 PEM")
	}
	parsedPriv, err := ParsePrivateKeyPEM(pemBytes)
	if err != nil || !priv.Equal(parsedPriv) {
		t.Fatalf("ParsePrivateKeyPEM round trip failed: %v", err)
	}
	if _, err := MarshalPrivateKeyPEM(priv[:31]); err == nil {
		t.Error("MarshalPrivateKeyPEM accepted a truncated private key")
	}
	if _, err := ParsePrivateKeyPEM(bytes.ReplaceAll(pemBytes, []byte("PRIVATE KEY"), []byte("PUBLIC KEY"))); err == nil {
		t.Error("ParsePrivateKeyPEM accepted a PUBLIC KEY block")
	}
}

func TestReleaseSigSignAndVerify(t *testing.T) {
	priv := testReleaseKey("release signing fixture")
	pub := priv.Public().(ed25519.PublicKey)
	oldPub := testReleaseKey("old release signing fixture").Public().(ed25519.PublicKey)
	sums := []byte("fixture checksum manifest\r\n")
	now := time.Date(2026, 12, 21, 17, 4, 5, 987, time.FixedZone("UTC+8", 8*60*60))
	data, env, err := SignSums(priv, " v0.1.16 ", sums, now)
	if err != nil {
		t.Fatal(err)
	}
	wantSums := sha256.Sum256(sums)
	if env.Format != FormatV1 || env.Algorithm != AlgorithmEd25519 || env.Version != "0.1.16" ||
		env.KeyID != KeyID(pub) || env.SignedAt != "2026-12-21T09:04:05Z" || env.SumsSHA256 != hex.EncodeToString(wantSums[:]) {
		t.Fatalf("unexpected signature envelope %+v", env)
	}
	if !bytes.HasPrefix(data, []byte("{\n  ")) || !bytes.HasSuffix(data, []byte("}\n")) {
		t.Fatal("SignSums did not indent and terminate the JSON")
	}

	rawSig, err := base64.StdEncoding.DecodeString(env.Signature)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("landremote-release-sig-v1\n0.1.16\n2026-12-21T09:04:05Z\n" + env.SumsSHA256 + "\n")
	if !ed25519.Verify(pub, payload, rawSig) {
		t.Fatal("SignSums did not sign the specified payload")
	}
	verified, err := VerifySums([]ed25519.PublicKey{oldPub, pub}, " v0.1.16 \n", sums, data)
	if err != nil || verified != env {
		t.Fatalf("VerifySums did not accept the rotated key: %v", err)
	}
}

func TestReleaseSigRejectsInvalidInputs(t *testing.T) {
	priv := testReleaseKey("release signing fixture")
	pubs := []ed25519.PublicKey{priv.Public().(ed25519.PublicKey)}
	wrongPubs := []ed25519.PublicKey{testReleaseKey("untrusted fixture").Public().(ed25519.PublicKey)}
	sums := []byte("fixture checksum manifest\r\n")
	now := time.Date(2026, 12, 21, 9, 4, 5, 0, time.UTC)
	data, env, err := SignSums(priv, "v0.1.16", sums, now)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		priv ed25519.PrivateKey
		tag  string
		sums []byte
	}{
		{"short private key", priv[:31], "v0.1.16", sums},
		{"empty version", priv, " v ", sums},
		{"empty manifest", priv, "v0.1.16", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := SignSums(tc.priv, tc.tag, tc.sums, now); err == nil {
				t.Fatal("SignSums accepted invalid input")
			}
		})
	}

	for _, tc := range []struct {
		name string
		pubs []ed25519.PublicKey
		tag  string
		sums []byte
		sig  []byte
	}{
		{"missing keys", nil, "v0.1.16", sums, data},
		{"wrong key", wrongPubs, "v0.1.16", sums, data},
		{"empty expected version", pubs, "", sums, data},
		{"wrong version", pubs, "v0.1.17", sums, data},
		{"missing manifest", pubs, "v0.1.16", nil, data},
		{"changed manifest newlines", pubs, "v0.1.16", []byte("fixture checksum manifest\n"), data},
		{"missing signature", pubs, "v0.1.16", sums, nil},
		{"oversized signature", pubs, "v0.1.16", sums, make([]byte, MaxSignatureFileSize+1)},
		{"unknown JSON field", pubs, "v0.1.16", sums, []byte(strings.Replace(string(data), "{", "{\"unknown\":1,", 1))},
		{"trailing JSON", pubs, "v0.1.16", sums, []byte(string(data) + "{}")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := VerifySums(tc.pubs, tc.tag, tc.sums, tc.sig); err == nil {
				t.Fatal("VerifySums accepted invalid input")
			}
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*Envelope)
	}{
		{"unknown format", func(e *Envelope) { e.Format = "landremote-release-sig-v2" }},
		{"unknown algorithm", func(e *Envelope) { e.Algorithm = "other" }},
		{"prefixed envelope version", func(e *Envelope) { e.Version = "v" + e.Version }},
		{"malformed timestamp", func(e *Envelope) { e.SignedAt = "yesterday" }},
		{"noncanonical timestamp", func(e *Envelope) { e.SignedAt = "2026-12-21T09:04:05+00:00" }},
		{"changed signed timestamp", func(e *Envelope) { e.SignedAt = "2026-12-21T09:04:06Z" }},
		{"uppercase key ID", func(e *Envelope) { e.KeyID = strings.ToUpper(e.KeyID) }},
		{"short key ID", func(e *Envelope) { e.KeyID = e.KeyID[:8] }},
		{"nonhex key ID", func(e *Envelope) { e.KeyID = "z" + e.KeyID[1:] }},
		{"uppercase checksum", func(e *Envelope) { e.SumsSHA256 = strings.ToUpper(e.SumsSHA256) }},
		{"signature with newlines", func(e *Envelope) { e.Signature = e.Signature[:4] + "\n" + e.Signature[4:] }},
		{"short signature", func(e *Envelope) { e.Signature = "YQ==" }},
		{"changed signature", func(e *Envelope) {
			e.Signature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modified := env
			tc.change(&modified)
			raw, err := json.Marshal(modified)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := VerifySums(pubs, "v0.1.16", sums, raw); err == nil {
				t.Fatal("VerifySums accepted a modified envelope")
			}
		})
	}
}
