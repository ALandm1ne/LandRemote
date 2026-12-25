package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memoryLogin string

func (m *memoryLogin) read() (string, error) { return string(*m), nil }
func (m *memoryLogin) write(v string) error  { *m = memoryLogin(v); return nil }
func (m *memoryLogin) remove() error         { *m = ""; return nil }
func TestLoginCommandAndStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "space in path")
	exe := filepath.Join(dir, "app.exe")
	for _, gui := range []bool{false, true} {
		cmd, e := autoCommand(exe, dir, gui)
		if e != nil {
			t.Fatal(e)
		}
		sub := " app"
		if gui {
			sub = ""
		}
		want := "\"" + exe + "\"" + sub + " --background --state-dir \"" + dir + "\""
		if cmd != want {
			t.Fatalf("command %q", cmd)
		}
		var store memoryLogin
		if e := setAuto(&store, cmd, true); e != nil {
			t.Fatal(e)
		}
		on, e := autoEnabled(&store, cmd)
		if !on || e != nil {
			t.Fatal("not enabled")
		}
		if e := setAuto(&store, cmd, false); e != nil || store != "" {
			t.Fatal("not removed")
		}
	}
	if _, e := autoCommand("relative", dir, true); e == nil {
		t.Fatal("accepted relative executable")
	}
}

func TestResidentStateDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ProgramData", filepath.Join(root, "programdata"))
	bin := filepath.Join(root, "bin")
	cwd := filepath.Join(root, "cwd")
	fallback := filepath.Join(root, "user")
	discover := func(writable bool) string {
		v, e := discoverStateDir(cwd, bin, fallback, func(string) bool { return writable })
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	if discover(true) != filepath.Join(bin, ".local") || discover(false) != filepath.Join(fallback, "LandRemote") {
		t.Fatal("bad fallback")
	}
	for _, d := range []string{root, bin, cwd} {
		local := filepath.Join(d, ".local")
		if e := os.MkdirAll(local, 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(local, "device-key.json"), nil, 0600); e != nil {
			t.Fatal(e)
		}
		if discover(false) != local {
			t.Fatal("wrong precedence")
		}
	}
	explicit, e := resolveDefaultStateDir("isolated-state")
	if e != nil || !filepath.IsAbs(explicit) || !strings.HasSuffix(explicit, "isolated-state") {
		t.Fatal("not absolute")
	}
	if policyForStateDir("") != defaultPolicy || string(policyForStateDir(bin)) != filepath.Join(bin, "pairing-policy.json") {
		t.Fatal("wrong policy path")
	}
	if e := peerPolicyCommand("", []string{"--allow", "--state-dir", cwd}, os.Stdout); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(string(policyForStateDir(cwd))); e != nil {
		t.Fatal(e)
	}
}
