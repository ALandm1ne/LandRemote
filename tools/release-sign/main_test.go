package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"landremote/internal/releasesig"
)

func TestReleaseSignRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "test key.pem")
	pubFile := filepath.Join(dir, "test key.pub")
	sums := filepath.Join(dir, "SHA256SUMS.txt")
	sig := filepath.Join(dir, "SHA256SUMS.txt.sig")

	keygenOutput := runReleaseSign(t, "keygen", "-out", key, "-pub-out", pubFile)
	priv, err := readPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public().(ed25519.PublicKey)
	pubText := releasesig.FormatPublicKey(pub)
	keyID := releasesig.KeyID(pub)
	if want := "key_id=" + keyID + "\npublic_key=" + pubText + "\n"; keygenOutput != want {
		t.Fatal("keygen must print only the key ID and public key")
	}
	if got := readTestFile(t, pubFile); got != pubText+"\n" {
		t.Fatalf("public key file = %q, want %q", got, pubText+"\n")
	}
	if got := runReleaseSign(t, "pubkey", "-key", key); got != pubText+"\n" {
		t.Fatalf("pubkey output = %q, want %q", got, pubText+"\n")
	}

	writeTestFile(t, sums, "0123  LandRemote.exe\r\n")
	if got := runReleaseSign(t, "sign", "-key", key, "-version", "v0.1.16", "-sums", sums, "-out", sig); got != "" {
		t.Fatalf("sign output = %q, want empty", got)
	}
	oldKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	oldPub := releasesig.FormatPublicKey(oldKey.Public().(ed25519.PublicKey))
	if got, want := runReleaseSign(t, "verify", "-pub", oldPub+","+pubText, "-version", "0.1.16", "-sums", sums, "-sig", sig),
		"verified key_id="+keyID+" version=0.1.16 format=landremote-release-sig-v1 security_critical=false\n"; got != want {
		t.Fatalf("verify output = %q, want %q", got, want)
	}
	if err := run([]string{"verify", "-pub", oldPub, "-version", "0.1.16", "-sums", sums, "-sig", sig}, io.Discard); err == nil {
		t.Fatal("verify accepted an unrelated key")
	}
	if err := run([]string{"verify", "-pub", pubText, "-version", "0.1.17", "-sums", sums, "-sig", sig}, io.Discard); err == nil {
		t.Fatal("verify accepted the wrong release version")
	}
	for _, format := range []string{"v1", "bad"} {
		if err := run([]string{"sign", "-format", format, "-security-critical", "-key", key, "-version", "0.1.16", "-sums", sums, "-out", sig}, io.Discard); err == nil {
			t.Fatal("accepted incompatible format", format)
		}
	}
	runReleaseSign(t, "sign", "-format", "v2", "-security-critical", "-key", key, "-version", "0.1.16", "-sums", sums, "-out", sig)
	if got := runReleaseSign(t, "verify", "-pub", pubText, "-version", "0.1.16", "-sums", sums, "-sig", sig); got != "verified key_id="+keyID+" version=0.1.16 format=landremote-release-sig-v2 security_critical=true\n" {
		t.Fatal(got)
	}
	writeTestFile(t, sums, "0123  LandRemote.exe\n")
	if err := run([]string{"verify", "-pub", pubText, "-version", "0.1.16", "-sums", sums, "-sig", sig}, io.Discard); err == nil {
		t.Fatal("verify accepted a modified checksum manifest")
	}
}

func TestReleaseSignKeygenRefusesOverwrite(t *testing.T) {
	t.Run("private key", func(t *testing.T) {
		dir := t.TempDir()
		key := filepath.Join(dir, "key.pem")
		pub := filepath.Join(dir, "key.pub")
		writeTestFile(t, key, "existing key file")
		if err := run([]string{"keygen", "-out", key, "-pub-out", pub}, io.Discard); !errors.Is(err, os.ErrExist) {
			t.Fatalf("keygen error = %v, want an existing-file error", err)
		}
		if got := readTestFile(t, key); got != "existing key file" {
			t.Fatal("keygen replaced the existing key file")
		}
		if _, err := os.Stat(pub); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("public key file should be absent, stat error = %v", err)
		}
	})

	t.Run("public key", func(t *testing.T) {
		dir := t.TempDir()
		key := filepath.Join(dir, "key.pem")
		pub := filepath.Join(dir, "key.pub")
		writeTestFile(t, pub, "existing public key file")
		if err := run([]string{"keygen", "-out", key, "-pub-out", pub}, io.Discard); !errors.Is(err, os.ErrExist) {
			t.Fatalf("keygen error = %v, want an existing-file error", err)
		}
		if got := readTestFile(t, pub); got != "existing public key file" {
			t.Fatal("keygen replaced the existing public key file")
		}
		if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("private key file should be absent, stat error = %v", err)
		}
	})
}

func TestReleaseSignMissingArguments(t *testing.T) {
	for _, command := range []string{"keygen", "pubkey", "sign", "verify"} {
		t.Run(command, func(t *testing.T) {
			if err := run([]string{command}, io.Discard); err == nil {
				t.Fatalf("%s accepted missing flags", command)
			}
		})
	}
}

func TestB2SignAndVerify(t *testing.T) {
	for _, format := range []string{"v1", "v2"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			version := "v0.2.2"
			key := filepath.Join(dir, "test.pem")
			runReleaseSign(t, "keygen", "-out", key)
			pub := runReleaseSign(t, "pubkey", "-key", key)
			installer := filepath.Join(dir, releasesig.B2InstallerName(version))
			descriptor := filepath.Join(dir, releasesig.B2DescriptorName(version))
			sums := filepath.Join(dir, "SHA256SUMS.txt")
			signature := sums + ".sig"
			writeTestFile(t, installer, "first-hop setup")
			sign := []string{"sign", "-format", format, "-key", key, "-version", version, "-sums", sums, "-out", signature, "-b2-installer", installer}
			verify := []string{"verify", "-pub", pub, "-version", version, "-sums", sums, "-sig", signature, "-b2-installer", installer}
			runReleaseSign(t, sign...)
			runReleaseSign(t, verify...)
			if err := run(sign, io.Discard); err == nil {
				t.Fatal("overwrote existing release files")
			}
			for _, path := range []string{descriptor, installer, sums, signature} {
				old := readTestFile(t, path)
				writeTestFile(t, path, old+"!")
				if err := run(verify, io.Discard); err == nil {
					t.Fatalf("accepted changed %s", filepath.Base(path))
				}
				writeTestFile(t, path, old)
			}
			runReleaseSign(t, verify...)
		})
	}
}

func runReleaseSign(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(args, &out); err != nil {
		t.Fatalf("%s: %v", args[0], err)
	}
	return out.String()
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
