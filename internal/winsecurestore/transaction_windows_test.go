package winsecurestore

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSignalFilesTransaction(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	secrets := filepath.Join(dir, "signal-secrets")
	const current = "signal-profiles.json"
	if _, err := ReadSignalFile(dir, current, 100); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("reader created state")
	}
	f, err := OpenSignalFiles(t.Context(), dir, secrets)
	must(t, err)
	defer f.Close()
	must(t, f.Publish(current, []byte("v1"), false))
	must(t, f.Publish(signalSnapshot, []byte("v1"), false))
	for _, replace := range []bool{false, true} {
		if !errors.Is(f.Publish(signalSnapshot, []byte("v2"), replace), fs.ErrExist) {
			t.Fatal("snapshot overwrite")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, signalSnapshot), []byte("overwrite"), 0600); err == nil {
		t.Fatal("snapshot writable")
	}
	must(t, f.Publish(signalJournal, []byte("pending"), false))
	must(t, f.Publish(current, []byte("v2"), true))
	data, err := ReadSignalFile(dir, current, 100)
	must(t, err)
	if string(data) != "v2" {
		t.Fatal("current")
	}
	must(t, f.Remove(signalJournal))
	if err := f.Remove(signalSnapshot); err == nil {
		t.Fatal("snapshot removal")
	}
	ref := strings.Repeat("a", 64)
	must(t, f.CreateSecret(ref, []byte("secret")))
	if err := f.CreateSecret(ref, []byte("overwrite")); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("secret overwrite: %v", err)
	}
	if err := f.RemoveSecret(ref); err == nil {
		t.Fatal("removed unlisted secret")
	}
	items, err := f.Secrets()
	must(t, err)
	if len(items) != 1 || time.Since(items[ref]) > time.Minute {
		t.Fatal("invalid creation time", items)
	}
	must(t, f.RemoveSecret(ref))
	if _, err := f.ReadSecret(ref, 100); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestSignalFilesRuntimeLease(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "signal-secrets")
	f, err := OpenSignalFiles(t.Context(), dir, secrets)
	must(t, err)
	defer f.Close()
	if !f.NoRuntime() {
		t.Fatal("unexpected runtime")
	}
	release, err := f.HoldRuntime()
	must(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := OpenSignalFiles(ctx, dir, secrets); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer lock failed: %v", err)
	}
	must(t, f.Close())
	g, err := OpenSignalFiles(t.Context(), dir, secrets)
	must(t, err)
	defer g.Close()
	if g.NoRuntime() {
		t.Fatal("lost live snapshot")
	}
	release()
	if !g.NoRuntime() {
		t.Fatal("runtime not released")
	}
}

func TestSignalFilesRejectSwap(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "signal-secrets")
	f, err := OpenSignalFiles(t.Context(), dir, secrets)
	must(t, err)
	defer f.Close()
	const current = "signal-profiles.json"
	path := filepath.Join(dir, current)
	must(t, f.Publish(current, []byte("first"), true))
	must(t, os.Rename(path, path+".old"))
	must(t, os.WriteFile(path, []byte("new"), 0600))
	if err := f.Publish(current, []byte("other"), true); !errors.Is(err, ErrUntrusted) {
		t.Fatal("replaced target accepted", err)
	}
	must(t, os.Link(path, path+".link"))
	if _, err := ReadSignalFile(dir, current, 100); !errors.Is(err, ErrUntrusted) {
		t.Fatal("hardlink accepted", err)
	}
	junction := filepath.Join(t.TempDir(), "junction")
	makeJunction(t, junction, dir)
	defer os.Remove(junction)
	if _, err := ReadSignalFile(junction, current, 100); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatal("junction accepted", err)
	}
}

func TestSignalFilesRejectLockAndSecretSwap(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "signal-secrets")
	f, err := OpenSignalFiles(t.Context(), dir, secrets)
	must(t, err)
	defer f.Close()
	ref := strings.Repeat("b", 64)
	must(t, f.CreateSecret(ref, []byte("original")))
	_, err = f.Secrets()
	must(t, err)
	path := filepath.Join(secrets, ref)
	must(t, os.Rename(path, path+".old"))
	must(t, os.WriteFile(path, []byte("replacement"), 0600))
	if err := f.RemoveSecret(ref); !errors.Is(err, ErrUntrusted) {
		t.Fatal("removed an object that was never enumerated", err)
	}
	must(t, f.Close())
	must(t, os.Link(filepath.Join(dir, signalLock), filepath.Join(dir, "lock-alias")))
	if _, err := OpenSignalFiles(t.Context(), dir, secrets); !errors.Is(err, ErrUntrusted) {
		t.Fatal("hardlinked lock accepted", err)
	}
}

func TestSignalFilesMachineBinding(t *testing.T) {
	base, dir := tempPin(t)
	if !windows.GetCurrentProcessToken().IsElevated() {
		// A directory with the right name but a user ACL is never a B2 store.
		s := &Store{pinned: pins{dir}, dirs: map[string]*object{signalRoot: dir}}
		if _, err := s.OpenSignalFiles(t.Context()); !errors.Is(err, ErrUntrusted) {
			t.Fatal("accepted unprotected machine directory", err)
		}
		return
	}
	s, err := bindStore(pins{dir}, Binding{InstallationID: "0123456789abcdef0123456789abcdef", CreatedAtUnix: 1, Origin: "fresh"}, true)
	must(t, err)
	defer s.Close()
	f, err := s.OpenSignalFiles(t.Context())
	must(t, err)
	defer f.Close()
	if !errors.Is(s.Close(), ErrBusy) {
		t.Fatal("store closed during transaction")
	}
	const current = "signal-profiles.json"
	must(t, f.Publish(current, []byte("managed"), true))
	must(t, f.Close())
	data, err := s.ReadSignalFile(current, 100)
	must(t, err)
	if string(data) != "managed" {
		t.Fatal("managed readback")
	}
	_, err = os.Stat(filepath.Join(base, serviceRoot, "signaling", current))
	must(t, err)
}
