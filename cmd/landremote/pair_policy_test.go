package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func tempPolicy(t *testing.T) pairPolicy {
	t.Helper()
	return pairPolicy(filepath.Join(t.TempDir(), ".local", "pairing-policy.json"))
}
func TestInputPolicyBeforeBootstrap(t *testing.T) {
	p := tempPolicy(t)
	status := func(want string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		if e := peerPolicyCommand(p, args, &out); e != nil || out.String() != "paired controller policy: "+want+"\nunattended login policy: "+want+"\n" {
			t.Fatal("redacted policy status", e)
		}
	}
	status("allowed")
	if _, e := os.Stat(filepath.Dir(string(p))); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("read created store")
	}
	status("revoked", "--revoke")
	status("revoked", "--status")
	for i := 0; i < 2; i++ {
		for _, mode := range []string{"--control", "--control-sim"} { // Invalid local IP is a sentinel: the test must never even reach adapter/SSH setup.
			if cliWithPolicy(context.Background(), []string{"stream", mode, "--local-ip", "not-an-IP"}, p) != errRevoked {
				t.Fatal("revoked connection advanced to bootstrap")
			}
		}
	}
	status("allowed", "--allow")
	status("allowed", "--status")
	if err := peerPolicyCommand(p, []string{"--allow", "--revoke"}, new(bytes.Buffer)); err == nil {
		t.Fatal("conflicting policy requests")
	}
	for _, args := range [][]string{{"--control", "--control-sim"}, {"--source", "pattern", "--control"}, {"--source", "pattern", "--control-sim"}} {
		args = append([]string{"stream"}, args...)
		args = append(args, "--local-ip", "not-an-IP")
		err := cliWithPolicy(context.Background(), args, p)
		if err == nil || (err.Error() != "choose either --control or --control-sim" && !errors.Is(err, errControlSource)) {
			t.Fatal("CLI did not reject invalid control flags before bootstrap")
		}
	}
	for _, s := range []string{"null", "{}", "{", `{"different":{"revoked":false}}`, `{"` + controllerPolicyKey + `":{"revoked":null}}`} {
		if err := os.WriteFile(string(p), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if p.check() != errPolicy {
			t.Fatal("bad store permitted control")
		}
	}
}

func TestPairedStreamModesBeforeBootstrap(t *testing.T) {
	p := tempPolicy(t)
	if err := p.set(true); err != nil {
		t.Fatal(err)
	}
	const ipError = "candidate: expected a private IPv4 address"
	for _, tc := range []struct{ flags, mode, failure string }{
		{"", "desktop", ""}, {"--control", "desktop", ""}, {"--control-sim", "sim", ""},
		{"--source picker", "desktop", ""}, {"--source picker --control-sim", "sim", ""},
		{"--source pattern", "", ""}, {"--read-only", "", ""}, {"--source picker --read-only", "", ""},
		{"--read-only --control", "", "choose either --read-only or a control mode"},
		{"--read-only --control-sim", "", "choose either --read-only or a control mode"},
		{"--control --control-sim", "", "choose either --control or --control-sim"},
		{"--control=false --control-sim", "", "choose either --control or --control-sim"},
		{"--source pattern --control", "", errControlSource.Error()},
		{"--source pattern --control-sim=false", "", errControlSource.Error()},
		{"--source unknown", "", errVideoSource.Error()},
	} {
		t.Run(tc.flags, func(t *testing.T) {
			args := strings.Fields(tc.flags)
			f := flag.NewFlagSet("source", flag.ContinueOnError)
			src := f.String("source", "desktop", "")
			ro := f.Bool("read-only", false, "")
			sim := f.Bool("control-sim", false, "")
			f.Bool("control", false, "")
			if err := f.Parse(args); err != nil {
				t.Fatal(err)
			}
			mode, err := pairedStreamMode(f, *src, *ro, *sim)
			if mode != tc.mode || (err == nil) != (tc.failure == "") {
				t.Fatalf("mode=%q err=%v", mode, err)
			}
			err = pairedStreamCommand(context.Background(), append(args, "--local-ip", "not-an-IP"), p, new(bytes.Buffer))
			want := tc.failure
			if want == "" && tc.mode != "" {
				if !errors.Is(err, errRevoked) {
					t.Fatalf("expected local revocation, got %v", err)
				}
				return
			}
			if want == "" {
				want = ipError
			}
			if err == nil || err.Error() != want {
				t.Fatalf("want %q, got %v", want, err)
			}
		})
	}
}

func TestPolicySnapshotRemembersDenialBetweenChecks(t *testing.T) {
	p := tempPolicy(t)
	if gen, e := p.snapshot(); gen != "" || e != nil {
		t.Fatal("missing policy did not use the legacy default")
	}
	if err := os.MkdirAll(filepath.Dir(string(p)), 0700); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []struct {
		flag string
		want error
	}{{"true", errRevoked}, {"false", nil}} {
		if err := os.WriteFile(string(p), []byte(`{"`+controllerPolicyKey+`":{"revoked":`+legacy.flag+`}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if gen, e := p.snapshot(); gen != "" || !errors.Is(e, legacy.want) || p.loginAllowed() != (legacy.want == nil) {
			t.Fatal("legacy policy unreadable")
		}
	}
	var previous string
	for range 2 {
		if err := p.set(true); err != nil {
			t.Fatal(err)
		}
		gen, err := p.snapshot()
		if gen == "" || gen == previous || !errors.Is(err, errRevoked) {
			t.Fatal("revocation did not advance history")
		}
		if err := p.set(false); err != nil {
			t.Fatal(err)
		}
		now, e := p.snapshot()
		if e != nil || now == "" || now == gen {
			t.Fatal("allow did not advance policy generation")
		}
		if err := p.set(false); err != nil {
			t.Fatal(err)
		}
		if same, e := p.snapshot(); e != nil || same != now {
			t.Fatal("redundant allow advanced generation")
		}
		previous = now
	}
}

func TestFullControlPolicyAndLegacyLoginOverride(t *testing.T) {
	p := tempPolicy(t)
	var gen string
	for _, tc := range []struct {
		flags                    []string
		ordinary, login, changed bool
	}{
		{nil, true, true, false},
		{[]string{"--allow"}, true, true, false},
		{[]string{"--allow-login"}, true, true, false},
		{[]string{"--revoke"}, false, false, true},
		{[]string{"--allow-login"}, false, false, false},
		{[]string{"--allow"}, true, true, true},
		{[]string{"--allow-login"}, true, true, false},
		{[]string{"--revoke-login"}, true, false, true},
		{[]string{"--status"}, true, false, false},
		{[]string{"--allow"}, true, true, true},
	} {
		var out bytes.Buffer
		if err := peerPolicyCommand(p, tc.flags, &out); err != nil {
			t.Fatal(err)
		}
		rows, err := p.read()
		row := rows[controllerPolicyKey]
		if err != nil || row.revoked() == tc.ordinary || row.loginAllowed() != tc.login || (row.LastRevocation != gen) != tc.changed {
			t.Fatal(tc.flags, "incorrect policy or revision", err)
		}
		loginStatus := "revoked"
		if tc.login {
			loginStatus = "allowed"
		}
		if !strings.Contains(out.String(), "unattended login policy: "+loginStatus+"\n") {
			t.Fatal(out.String())
		}
		gen = row.LastRevocation
	}
	for _, flags := range [][]string{{"--allow-login", "--revoke-login"}, {"--status", "--allow-login"}} {
		if peerPolicyCommand(p, flags, new(bytes.Buffer)) == nil {
			t.Fatal("conflict", flags)
		}
	}
}

func TestPolicySnapshotReaderDuringPublication(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows open-file replacement semantics")
	}
	p := tempPolicy(t)
	if err := p.set(false); err != nil {
		t.Fatal(err)
	}
	// Hold a typical gate reader open across the first publication attempt.
	old, err := os.Open(string(p))
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		close(started)
		written <- p.set(true)
	}()
	<-started
	select {
	case err := <-written:
		old.Close()
		t.Fatal("writer failed to wait for a conflicting handle", err)
	case <-time.After(25 * time.Millisecond):
	}
	old.Close()
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if gen, err := p.snapshot(); gen == "" || !errors.Is(err, errRevoked) {
		t.Fatal("authorizer missed revocation", err)
	}
}

func TestPeersCLIRevocationEpoch(t *testing.T) {
	dir := t.TempDir()
	store := rendezvous.NewPeerStore(dir)
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Upsert(rendezvous.PeerRecord{DeviceID: peer.DeviceID, PubKey: base64.StdEncoding.EncodeToString(peer.Public), Role: rendezvous.RoleController}); err != nil {
		t.Fatal(err)
	}
	command := func(action string) error {
		return peersCommand([]string{"--state-dir", dir, action, peer.DeviceID}, new(bytes.Buffer))
	}
	record := func() rendezvous.PeerRecord {
		t.Helper()
		r, err := store.Get(peer.DeviceID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for i := uint64(1); i <= 2; i++ {
		if err := command("--revoke"); err != nil {
			t.Fatal(err)
		}
		if r := record(); !r.IsRevoked() || r.RevokedEpoch != i {
			t.Fatal("missing peer revocation generation")
		}
		if err := command("--allow"); err != nil {
			t.Fatal(err)
		}
		if r := record(); r.IsRevoked() || r.RevokedEpoch != i {
			t.Fatal("peer re-allow lost generation")
		}
	}
	if _, err := store.SetRevoked(peer.DeviceID, true, ^uint64(0)); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"--allow", "--revoke"} {
		if command(action) == nil {
			t.Fatal("permitted exhausted peer epoch")
		}
		if r := record(); !r.IsRevoked() || r.RevokedEpoch != ^uint64(0) {
			t.Fatal("recycled peer epoch")
		}
	}
}
