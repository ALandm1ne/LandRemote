package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMachineStateDirectory(t *testing.T) {
	root := t.TempDir()
	bin, cwd := filepath.Join(root, "app", "bin"), filepath.Join(root, "cwd")
	data, user := filepath.Join(root, "machine"), filepath.Join(root, "user")
	shared, portable, local := filepath.Join(data, "LandRemote"), filepath.Join(bin, ".local"), filepath.Join(user, "LandRemote")
	check := func(want string, writable ...string) {
		t.Helper()
		got, err := discoverMachineStateDir(cwd, bin, user, data, func(path string) bool {
			for _, v := range writable {
				if v == path {
					return true
				}
			}
			return false
		})
		if err != nil || got != want {
			t.Fatalf("got %q, %v, want %q", got, err, want)
		}
	}
	check(local, shared)
	check(portable, portable)
	if _, err := discoverMachineStateDir(cwd, bin, "", "", func(string) bool { return false }); err == nil {
		t.Fatal("missing fallback")
	}
	if err := os.MkdirAll(shared, 0700); err != nil {
		t.Fatal(err)
	}
	check(local)
	check(shared, shared)
	check(portable, shared, portable)
	if err := os.Mkdir(filepath.Join(shared, "device-key.json"), 0700); err != nil {
		t.Fatal(err)
	}
	check(portable, portable)
	for i, dir := range []string{shared, filepath.Join(bin, "..", ".local"), portable, filepath.Join(cwd, ".local")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		name := []string{"signal-config.json", "device-key.json"}[i%2]
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		check(dir, portable)
		check(dir)
	}
}

func TestStateProgramDataEnvironment(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	dir := filepath.Join(root, "LandRemote")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := discoverStateDir(root, filepath.Join(root, "missing"), "", dirWritable)
	if err != nil || got != dir {
		t.Fatal(got, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}

func TestProfileMarkerPreservesIdentityPrecedence(t *testing.T) {
	root := t.TempDir()
	user := filepath.Join(root, "cwd", ".local")
	bin := filepath.Join(root, "app")
	machine := filepath.Join(root, "LandRemote")
	for _, dir := range []string{user, machine} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct{ dir, name string }{{user, "signal-profiles.json"}, {machine, "signal-config.json"}, {machine, "device-key.json"}} {
		if err := os.WriteFile(filepath.Join(step.dir, step.name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := discoverMachineStateDir(filepath.Dir(user), bin, "", root, func(string) bool { return false })
		if err != nil || got != step.dir {
			t.Fatal(got, err)
		}
	}
}
