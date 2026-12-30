package devicegroup

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
)

func TestVaultChangePassphrase(t *testing.T) {
	_, root, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(root)
	secret, err := NewSecretKey()
	if err != nil {
		t.Fatal(err)
	}
	oldPass, newPass := []byte("old\x00password"), []byte("new password")
	v, err := sealRoot(root, oldPass, secret)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var imported VaultBlob
	if err := json.Unmarshal(raw, &imported); err != nil {
		t.Fatal(err)
	}
	next, err := imported.ChangePassphrase(oldPass, newPass, secret)
	if err != nil {
		t.Fatal(err)
	}
	if next.GroupID != v.GroupID || bytes.Equal(next.Salt, v.Salt) ||
		bytes.Equal(next.Nonce, v.Nonce) || bytes.Equal(next.WrapNonce, v.WrapNonce) ||
		bytes.Equal(next.WrappedKey, v.WrappedKey) || bytes.Equal(next.Ciphertext, v.Ciphertext) {
		t.Fatal("rewrap changed the group or reused encryption material")
	}
	stop := errors.New("recovery operation stopped")
	var borrowed ed25519.PrivateKey
	err = next.withRoot(newPass, secret, func(k ed25519.PrivateKey) error {
		if !root.Equal(k) {
			t.Fatal("rewrap replaced the signing key")
		}
		borrowed = k
		return stop
	})
	if err != stop || !bytes.Equal(borrowed, make([]byte, ed25519.PrivateKeySize)) {
		t.Fatal("callback error lost or root key left in memory")
	}
	if _, err := next.ChangePassphrase(oldPass, newPass, secret); !errors.Is(err, ErrInvalidVault) {
		t.Fatalf("new export accepted old passphrase: %v", err)
	}
}

func TestVaultRejectsInvalidInputs(t *testing.T) {
	_, root, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(root)
	secret, err := NewSecretKey()
	if err != nil {
		t.Fatal(err)
	}
	pass := []byte("test passphrase")
	if _, err := sealRoot(root, nil, secret); !errors.Is(err, ErrInvalidVault) {
		t.Fatalf("empty passphrase: %v", err)
	}
	if _, err := sealRoot(root, pass, SecretKey{}); !errors.Is(err, ErrInvalidVault) {
		t.Fatalf("missing secret key: %v", err)
	}
	v, err := sealRoot(root, pass, secret)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(t *testing.T, blob VaultBlob, factor SecretKey) {
		t.Helper()
		err := blob.withRoot(pass, factor, func(ed25519.PrivateKey) error {
			t.Fatal("unauthenticated root released")
			return nil
		})
		if !errors.Is(err, ErrInvalidVault) {
			t.Fatalf("expected invalid vault, got %v", err)
		}
	}
	wrong := secret
	wrong[0] ^= 1
	reject(t, v, wrong)
	for name, mutate := range map[string]func(*VaultBlob){
		"version":     func(v *VaultBlob) { v.Version++ },
		"nonce":       func(v *VaultBlob) { v.Nonce = v.Nonce[:1] },
		"wrap nonce":  func(v *VaultBlob) { v.WrapNonce = nil },
		"salt":        func(v *VaultBlob) { v.Salt = nil },
		"ciphertext":  func(v *VaultBlob) { v.Ciphertext = nil },
		"wrapped key": func(v *VaultBlob) { v.WrappedKey = nil },
		"group": func(v *VaultBlob) {
			first := "0"
			if v.GroupID[0] == '0' {
				first = "1"
			}
			v.GroupID = first + v.GroupID[1:]
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := v
			mutate(&bad)
			reject(t, bad, secret)
		})
	}
	v.WrappedKey[0] ^= 1
	reject(t, v, secret)
	v.WrappedKey[0] ^= 1
	v.Ciphertext[0] ^= 1
	reject(t, v, secret)
}
