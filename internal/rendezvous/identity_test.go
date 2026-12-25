package rendezvous

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
