package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestSignalDPAPI(t *testing.T) {
	dir := t.TempDir()
	const token = "dpapi-fixture-12345"
	p := testSignalConfig().Profiles[0]
	ref, err := storeSignalToken(dir, p, token)
	p.TokenRef = ref
	if err != nil {
		t.Fatal(err)
	}
	path, err := signalSecretPath(dir, ref)
	data, e := os.ReadFile(path)
	if err != nil || e != nil || len(data) == 0 || bytes.Contains(data, []byte(token)) {
		t.Fatal("plaintext credential")
	}
	if got, err := readSignalToken(dir, p); err != nil || got != token {
		t.Fatal("round trip")
	}
	other := p
	other.URL = "wss://other.invalid"
	if _, err := readSignalToken(dir, other); err == nil {
		t.Fatal("redirected protected token")
	}
	removeSignalToken(dir, ref)
	if _, err := readSignalToken(dir, p); err == nil || strings.Contains(err.Error(), ref) || strings.Contains(err.Error(), dir) {
		t.Fatal("unsafe error after deletion")
	}
	p.TokenRef = "../signal-token.txt"
	if _, err := readSignalToken(dir, p); err == nil {
		t.Fatal("accepted path reference")
	}
}
