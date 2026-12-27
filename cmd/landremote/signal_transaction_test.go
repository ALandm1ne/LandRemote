package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func signalTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := createPrivateUpdateDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func signalTestWrite(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}
func signalTestRead(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func signalFixture(t *testing.T, dir, id string, credentials bool) ([]byte, signalCommit) {
	t.Helper()
	raw := migrationFixture(t, id)
	if credentials {
		cfg, err := rendezvous.DecodeProfileV1(raw)
		if err != nil {
			t.Fatal(err)
		}
		p := &cfg.Profiles[0]
		p.TokenRef, err = storeSignalToken(dir, *p, "synthetic-enrollment")
		if err != nil {
			t.Fatal(err)
		}
		for j, s := range p.ICEServers {
			if s.TURN() {
				p.ICEServers[j].CredentialRef, err = storeBoundSecret(dir, iceBinding(p.ID, s), "synthetic-turn")
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		raw, err = rendezvous.EncodeProfileV1(cfg)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, '\n')
	}
	signalTestWrite(t, dir, signalCurrent, raw)
	m, err := MigrateSignalV1(raw, nil, MigrationOptions{})
	if err != nil || len(m.Differences) > 0 {
		t.Fatal("unsafe migration", err, m.Differences)
	}
	return raw, signalCommit{Revision: signalDigest(raw), Config: m.Local.ProfileConfigV2}
}

func mustSaveSignal(t *testing.T, s signalStore, req signalCommit) signalDisk {
	t.Helper()
	d, err := s.saveV2(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestMigrationLoadAuthority(t *testing.T) {
	dir := signalTestDir(t)
	t.Run("explicit_first_target", func(t *testing.T) {
		t.Setenv("LANDREMOTE_SIGNAL_URL", "")
		t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "synthetic-process-token")
		t.Setenv("LANDREMOTE_SIGNAL_PIN", "")
		const target = "wss://192.0.2.5"
		if url, _, token, err := resolveSignalSettings(dir, target, "", ""); err != nil || url != target || token != "synthetic-process-token" {
			t.Fatal("first CLI target lost its process credential", err)
		}
		t.Setenv("LANDREMOTE_SIGNAL_URL", "wss://203.0.113.6")
		if _, _, token, err := resolveSignalSettings(dir, target, "", ""); err != nil || token != "" {
			t.Fatal("changed target inherited an environment credential", err)
		}
	})
	if err := rendezvous.SaveSignalConfig(dir, rendezvous.SignalConfig{URL: "wss://192.0.2.2"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "wss://192.0.2.3")
	t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "")
	if url, _, _, err := resolveSignalSettings(dir, "", "", ""); err != nil || url != "wss://192.0.2.2" {
		t.Fatal("absent", err)
	}
	t.Run("unresolved_journal", func(t *testing.T) {
		signalTestWrite(t, dir, signalJournal, []byte(`{}`))
		if url, _, _, err := resolveSignalSettings(dir, "", "", ""); err == nil || url != "" {
			t.Fatal("unresolved transaction fell back to legacy settings")
		}
		if err := os.Remove(filepath.Join(dir, signalJournal)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("RT-T04", func(t *testing.T) {
		local, err := rendezvous.DecodeLocalProfileV2(migrationFixture(t, "RT-T04"))
		if err != nil {
			t.Fatal(err)
		}
		// Remove the independent media restriction so only the explicit
		// outbound denial prevents the single-server adapter from dialing.
		local.Profiles[0].MediaEgress = rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
		data, err := rendezvous.EncodeLocalProfileV2(local)
		if err != nil {
			t.Fatal(err)
		}
		signalTestWrite(t, dir, signalCurrent, data)
		opts := residentOptions{dir: dir, signal: local.Profiles[0].URL}
		peer := migrationPeer("a", rendezvous.RoleHost)
		client, err := startPairedSignal(opts, nil, nil, peer.DeviceID, netip.Addr{})
		if client != nil || !errors.Is(err, errMissingSignal) {
			t.Fatal("explicit URL bypassed denial", err)
		}
	})
	t.Run("RT-T05", func(t *testing.T) {
		signalTestWrite(t, dir, signalCurrent, migrationFixture(t, "RT-T05"))
		if url, _, _, err := resolveSignalSettings(dir, "wss://192.0.2.4", "", ""); url != "" || !errors.Is(err, errMissingSignal) {
			t.Fatal("disabled re-enabled", err)
		}
		if err := signalConfigCommand([]string{"--state-dir", dir, "--url", "wss://192.0.2.5"}, io.Discard); err == nil {
			t.Fatal("legacy write succeeded")
		}
	})
	t.Run("RT-T06", func(t *testing.T) {
		for _, invalid := range [][]byte{migrationFixture(t, "RT-T06"), {}, []byte("{"), []byte(`{"version":2,"profiles":[],"owner_subject":null}`)} {
			signalTestWrite(t, dir, signalCurrent, invalid)
			if url, _, _, err := resolveSignalSettings(dir, "", "", ""); err == nil || url != "" {
				t.Fatal("invalid fell back")
			}
		}
		signalTestWrite(t, dir, signalCurrent, migrationFixture(t, "RT-T09"))
		if url, _, _, err := resolveSignalSettings(dir, "", "", ""); err != nil || url != "wss://192.0.2.1" {
			t.Fatal("configured", err)
		}
	})
}

func TestSignalTransactionV1TurnReconnect(t *testing.T) {
	dir := signalTestDir(t)
	signalFixture(t, dir, "RT-T07", true)
	before, err := loadSignalSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := before.cfg.Profiles[0]
	server := p.ICEServers[0]
	bundle, err := rendezvous.NewProfileStore(dir).ExportRedacted()
	if err != nil {
		t.Fatal(err)
	}
	bridge := desktopBridge{dir: dir}
	next, err := bridge.saveSignal(signalRequest{
		Revision: before.revision, Bundle: bundle,
		ICECredentials: map[string]map[int]iceCredentialEdit{p.ID: {0: {Credential: "synthetic-replacement"}}},
	})
	if err != nil || next.cfg.Profiles[0].ICEServers[0].CredentialRef == server.CredentialRef {
		t.Fatal("TURN reference did not rotate", err)
	}
	if got, err := readBoundSecret(dir, server.CredentialRef, iceBinding(p.ID, server)); err != nil || got != "synthetic-turn" {
		t.Fatal("running V1 worker lost TURN credential", err)
	}
}

func TestCredentialBindingRawAndCanonical(t *testing.T) {
	t.Run("RT-T07", func(t *testing.T) {
		dir := signalTestDir(t)
		s := standaloneSignalStore(dir)
		raw, req := signalFixture(t, dir, "RT-T07", true)
		cfg, _ := rendezvous.DecodeProfileV1(raw)
		p := cfg.Profiles[0]
		a := mustSaveSignal(t, s, req)
		edit := signalCommit{Revision: a.revision, Config: a.V2.ProfileConfigV2}
		edit.Config.Profiles[0].CertPinSHA256 = strings.Repeat("B", 64)
		slices.Reverse(edit.Config.Profiles[0].ICEServers[0].URLs)
		b := mustSaveSignal(t, s, edit)
		q := b.V2.Profiles[0]
		if q.TokenRef != p.TokenRef || q.TokenBindingVer != rendezvous.BindingVersionV1Raw || q.CertPinSHA256 != p.CertPinSHA256 ||
			q.ICEServers[0].CredentialRef != p.ICEServers[0].CredentialRef || q.ICEServers[0].CredentialBindingVer != rendezvous.BindingVersionV1Raw ||
			!slices.Equal(q.ICEServers[0].URLs, p.ICEServers[0].URLs) {
			t.Fatal("raw binding changed")
		}
		edit.Revision = b.revision
		edit.Tokens = map[string]signalTokenEdit{"primary": {Token: "synthetic-rotated"}}
		edit.ICECredentials = map[string]map[int]iceCredentialEdit{"primary": {0: {Credential: "synthetic-rotated-turn"}}}
		c := mustSaveSignal(t, s, edit)
		q = c.V2.Profiles[0]
		if q.TokenRef == p.TokenRef || q.TokenBindingVer != rendezvous.BindingVersionV2Canonical || q.ICEServers[0].CredentialBindingVer != rendezvous.BindingVersionV2Canonical {
			t.Fatal("missing canonical rotation")
		}
		renamed := signalCommit{Revision: c.revision, Config: c.V2.ProfileConfigV2}
		renamed.Config.Profiles[0].URL += "/"
		renamed.Config.Profiles[0].CertPinSHA256 = p.CertPinSHA256
		slices.Reverse(renamed.Config.Profiles[0].ICEServers[0].URLs)
		d := mustSaveSignal(t, s, renamed)
		if d.V2.Profiles[0].TokenRef != q.TokenRef || d.V2.Profiles[0].ICEServers[0].CredentialRef != q.ICEServers[0].CredentialRef {
			t.Fatal("equivalent edit dropped canonical refs")
		}
		public, err := rendezvous.NewProfileStore(dir).ExportRedacted()
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{dir, q.TokenRef, q.ICEServers[0].CredentialRef, "owner_subject", "binding_version", "synthetic-rotated"} {
			if bytes.Contains(public, []byte(secret)) {
				t.Fatal("private field in export")
			}
		}
		d.V2.Profiles[0].URL = "wss://203.0.113.9"
		forged, err := rendezvous.EncodeLocalProfileV2(d.V2)
		if err != nil {
			t.Fatal(err)
		}
		signalTestWrite(t, dir, signalCurrent, forged)
		if _, err = s.runtimeSnapshot(t.Context(), false); err == nil {
			t.Fatal("replayed secret at another destination")
		}
	})
}

func TestCredentialBindingPrincipal(t *testing.T) {
	t.Run("RT-T09", func(t *testing.T) {
		dir := signalTestDir(t)
		s := standaloneSignalStore(dir)
		_, req := signalFixture(t, dir, "RT-T09", false)
		req.Tokens = map[string]signalTokenEdit{"primary": {Token: "synthetic-user-secret"}}
		d := mustSaveSignal(t, s, req)
		if bytes.Contains(d.raw, []byte("synthetic-user-secret")) {
			t.Fatal("plaintext in profile")
		}
		if url, _, token, err := resolveSignalSettings(dir, "", "", ""); err != nil || url != "wss://192.0.2.1" || token != "synthetic-user-secret" {
			t.Fatal("own credential unavailable", err)
		}
		if _, _, token, err := resolveSignalSettings(dir, "wss://203.0.113.4", "", ""); err != nil || token != "" {
			t.Fatal("cross-destination disclosure")
		}
		other := s
		other.subject = func() (string, error) { return signalDigest([]byte("synthetic-other-subject")), nil }
		if _, err := other.runtimeSnapshot(t.Context(), false); !errors.Is(err, errSignalSecret) {
			t.Fatal("other principal opened profile", err)
		}
		d.V2.OwnerSubject, _ = other.subject()
		forged, err := rendezvous.EncodeLocalProfileV2(d.V2)
		if err != nil {
			t.Fatal(err)
		}
		signalTestWrite(t, dir, signalCurrent, forged)
		if _, err = other.runtimeSnapshot(t.Context(), false); !errors.Is(err, errSignalSecret) {
			t.Fatal("owner field bypassed binding", err)
		}
		second := signalTestDir(t)
		signalTestWrite(t, second, signalCurrent, d.raw)
		if _, err := standaloneSignalStore(second).runtimeSnapshot(t.Context(), false); !errors.Is(err, errSignalSecret) {
			t.Fatal("cross-state credential replay")
		}
	})
}

func TestSignalTransactionDowngrade(t *testing.T) {
	for _, id := range []string{"RT-T10", "RT-T11"} {
		t.Run(id, func(t *testing.T) {
			dir := signalTestDir(t)
			s := standaloneSignalStore(dir)
			raw, req := signalFixture(t, dir, id, true)
			a := mustSaveSignal(t, s, req)
			previous := a
			for _, name := range []string{"B", "C"} {
				req.Revision = previous.revision
				req.Config.Profiles[0].Name = name
				req.Tokens = map[string]signalTokenEdit{"primary": {Token: "synthetic-" + name}}
				current := mustSaveSignal(t, s, req)
				if !bytes.Equal(signalTestRead(t, dir, signalDowngrade), raw) || !bytes.Equal(signalTestRead(t, dir, signalPrevious), previous.raw) {
					t.Fatal("backup changed")
				}
				if _, e := os.Stat(filepath.Join(dir, signalJournal)); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("journal not closed")
				}
				previous = current
			}
			sentinel := []byte(`{"synthetic":"revoked","revoked_epoch":2}`)
			for _, file := range []string{"paired-peers.json", "hostaccess.json"} {
				signalTestWrite(t, dir, file, sentinel)
			}
			if e := s.restoreV1(t.Context(), a.revision); !errors.Is(e, errSignalConflict) {
				t.Fatal("stale restore")
			}
			if e := s.restoreV1(t.Context(), previous.revision); e != nil {
				t.Fatal(e)
			}
			if !bytes.Equal(signalTestRead(t, dir, signalCurrent), raw) {
				t.Fatal("not exact V1 bytes")
			}
			if _, _, tok, e := resolveSignalSettings(dir, "", "", ""); e != nil || tok != "synthetic-enrollment" {
				t.Fatal("V1 secret unavailable", e)
			}
			for _, file := range []string{"paired-peers.json", "hostaccess.json"} {
				if !bytes.Equal(signalTestRead(t, dir, file), sentinel) {
					t.Fatal("restored revoked access")
				}
			}
		})
	}
}

func TestSignalTransactionIdentity(t *testing.T) {
	t.Run("RT-T12", func(t *testing.T) {
		dir := signalTestDir(t)
		s := standaloneSignalStore(dir)
		raw, req := signalFixture(t, dir, "RT-T12", false)
		base := filepath.Join(dir, signalCurrent)
		if e := os.Link(base, filepath.Join(dir, "alias")); e != nil {
			t.Fatal(e)
		}
		if _, e := s.saveV2(t.Context(), req); e == nil || !bytes.Equal(signalTestRead(t, dir, signalCurrent), raw) {
			t.Fatal("accepted multiple links")
		}
	})
}

func TestSignalTransactionContention(t *testing.T) {
	t.Run("RT-T13", func(t *testing.T) {
		dir := signalTestDir(t)
		s := standaloneSignalStore(dir)
		_, req := signalFixture(t, dir, "RT-T13", false)
		f, _, err := s.lock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		wait, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		_, e := s.saveV2(wait, req)
		f.Close()
		if !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal("wait ignored deadline", e)
		}
		var wg sync.WaitGroup
		ready := make(chan struct{})
		results := make(chan error, 3)
		for range 3 {
			wg.Go(func() { <-ready; _, e := s.saveV2(t.Context(), req); results <- e })
		}
		close(ready)
		wg.Wait()
		close(results)
		commits := 0
		for err := range results {
			if err == nil {
				commits++
			} else if !errors.Is(err, errSignalConflict) {
				t.Fatal("expected revision conflict", err)
			}
		}
		if commits != 1 {
			t.Fatal("winners", commits)
		}
	})
}

// Shift the clock passed to GC instead of loosening the production age
// threshold or relying on filesystem timestamp granularity.
func testSignalGC(t *testing.T, s signalStore, j *signalTxRecord, now time.Time) {
	t.Helper()
	f, owner, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := readSignalDisk(f, signalCurrent, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = collectSignalSecrets(f, owner, d, j, now); err != nil {
		t.Fatal(err)
	}
}

func TestSignalTransactionLiveSnapshots(t *testing.T) {
	t.Run("RT-T14", func(t *testing.T) {
		dir := signalTestDir(t)
		s := standaloneSignalStore(dir)
		raw, req := signalFixture(t, dir, "RT-T14", true)
		legacy, _ := rendezvous.DecodeProfileV1(raw)
		var refs []string
		var active signalRuntimeSnapshot
		for _, name := range []string{"A", "B", "C"} {
			req.ICECredentials = map[string]map[int]iceCredentialEdit{"primary": {0: {Credential: "synthetic-turn-" + name}}}
			req.Tokens = map[string]signalTokenEdit{"primary": {Token: "synthetic-" + name}}
			d := mustSaveSignal(t, s, req)
			refs = append(refs, d.V2.Profiles[0].ICEServers[0].CredentialRef)
			req.Revision = d.revision
			if name == "A" {
				var err error
				active, err = s.runtimeSnapshot(t.Context(), true)
				if err != nil {
					t.Fatal(err)
				}
				defer active.release()
			}
		}
		future := time.Now().Add(6 * time.Minute)
		testSignalGC(t, s, nil, future)
		f, owner, err := s.lock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		p := active.V2.Profiles[0]
		value, e := decryptSignalCredential(f, refs[0], iceBindingV2(owner, p, p.ICEServers[0]))
		f.Close()
		if e != nil || string(value) != "synthetic-turn-A" {
			t.Fatal("live TURN rebuild failed", e)
		}
		clear(value)
		active.release()
		testSignalGC(t, s, nil, time.Now())
		exists := func(ref string) bool {
			path, _ := signalSecretPath(dir, ref)
			_, e := os.Stat(path)
			return e == nil
		}
		if !exists(refs[0]) {
			t.Fatal("collected younger than five minutes")
		}
		testSignalGC(t, s, &signalTxRecord{Refs: refs[:1]}, future)
		if !exists(refs[0]) {
			t.Fatal("uncommitted journal lost its reference")
		}
		testSignalGC(t, s, nil, future)
		if exists(refs[0]) {
			t.Fatal("orphan leaked")
		}
		for _, ref := range []string{refs[1], refs[2], legacy.Profiles[0].ICEServers[0].CredentialRef, legacy.Profiles[0].TokenRef} {
			if !exists(ref) {
				t.Fatal("collected live rollback or current credential")
			}
		}
	})
}

type signalFault struct {
	signalFiles
	stop      string
	published bool
}

func (f *signalFault) Publish(name string, data []byte, replace bool) error {
	if f.stop == name {
		return io.ErrUnexpectedEOF
	}
	err := f.signalFiles.Publish(name, data, replace)
	if name == signalCurrent && err == nil {
		f.published = true
	}
	return err
}

func (f *signalFault) ReadSecret(ref string, limit int) ([]byte, error) {
	if f.published && f.stop == "decrypt" {
		return nil, errSignalSecret
	}
	return f.signalFiles.ReadSecret(ref, limit)
}

func TestSignalTransactionRecovery(t *testing.T) {
	for _, stop := range []string{signalDowngrade, signalJournal, signalPrevious, signalCurrent, "decrypt"} {
		t.Run(stop, func(t *testing.T) {
			dir := signalTestDir(t)
			raw, req := signalFixture(t, dir, "RT-T10", true)
			s := standaloneSignalStore(dir)
			broken := s
			broken.open = func(ctx context.Context) (signalFiles, error) {
				f, err := s.open(ctx)
				return &signalFault{signalFiles: f, stop: stop}, err
			}
			if _, e := broken.saveV2(t.Context(), req); e == nil {
				t.Fatal("unverified commit acknowledged")
			}
			if stop != "decrypt" && !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
				t.Fatal("old config lost")
			}
			if stop == "decrypt" || stop == signalCurrent || stop == signalPrevious {
				journal := signalTestRead(t, dir, signalJournal)
				if bytes.Contains(journal, []byte("synthetic-enrollment")) {
					t.Fatal("secret in journal")
				}
			}
			r, e := s.runtimeSnapshot(t.Context(), true)
			if e != nil {
				t.Fatal("recovery", e)
			}
			r.release()
			if (r.V2.Version == 2) != (stop == "decrypt") {
				t.Fatal("wrong recovery generation")
			}
			if _, e = os.Stat(filepath.Join(dir, signalJournal)); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("journal retained after recovery")
			}
		})
	}
}

func TestSignalTransactionRejectsChangedMigration(t *testing.T) {
	dir := signalTestDir(t)
	raw, req := signalFixture(t, dir, "RT-T10", false)
	req.Config.Profiles[0].URL = "wss://203.0.113.5"
	s := standaloneSignalStore(dir)
	if _, e := s.saveV2(t.Context(), req); !errors.Is(e, errSignalMigration) {
		t.Fatal("changed authority without confirmation", e)
	}
	if !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
		t.Fatal("gate rewrote V1")
	}
}

func TestSignalTransactionCLI(t *testing.T) {
	dir := signalTestDir(t)
	legacy := rendezvous.SignalConfig{URL: "wss://192.0.2.1", CertPin: strings.Repeat("a", 64), TokenFile: "synthetic"}
	if err := rendezvous.SaveSignalConfig(dir, legacy); err != nil {
		t.Fatal(err)
	}
	args := []string{"--state-dir", dir}
	if err := signalConfigCommand(append(args, "--url", "wss://203.0.113.1"), io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err := rendezvous.LoadSignalConfig(dir)
	if err != nil || got.TokenFile != "" || got.CertPin != "" {
		t.Fatal("stale destination credentials", err)
	}
	raw, _ := signalFixture(t, dir, "RT-T10", true)
	var out bytes.Buffer
	if err := signalConfigCommand(append(args, "--migrate-v2"), &out); err != nil {
		t.Fatal(err)
	}
	var plan struct{ Revision string }
	if json.Unmarshal(out.Bytes(), &plan) != nil || plan.Revision == "" || !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
		t.Fatal("preview mutated state")
	}
	out.Reset()
	if err := signalConfigCommand(append(args, "--migrate-v2", "--if-revision", plan.Revision), &out); err != nil {
		t.Fatal(err)
	}
	if err := signalConfigCommand(append(args, "--restore-v1", "--if-revision", strings.TrimSpace(out.String())), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
		t.Fatal("lost V1 snapshot")
	}
}
