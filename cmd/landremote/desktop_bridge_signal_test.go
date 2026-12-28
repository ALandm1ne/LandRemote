package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func signalCommand(t *testing.T, b *desktopBridge, req signalRequest) desktopReply {
	t.Helper()
	req.Version = 1
	raw, _ := json.Marshal(req)
	q, ok := parseDesktopRequest(raw)
	if !ok {
		t.Fatal("rejected", req.Op)
	}
	reply := b.handle(t.Context(), q)
	wire, _ := json.Marshal(reply)
	for _, secret := range []string{"fixture-secret", "token_refs", "tokenRef", "signal-token.txt", "signal-secrets"} {
		if strings.Contains(string(wire), secret) {
			t.Fatal("leaked secret in", req.Op)
		}
	}
	return reply
}

func TestDesktopSignalConfig(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	defer b.Close()
	path := filepath.Join(b.dir, "signal-token.txt")
	if err := os.WriteFile(path, []byte("fixture-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := rendezvous.SaveSignalConfig(b.dir, rendezvous.SignalConfig{URL: "wss://legacy.invalid", TokenFile: path}); err != nil {
		t.Fatal(err)
	}
	get := signalRequest{Op: "get-signal-config"}
	r := signalCommand(t, &b, get)
	if !r.OK || r.Signal.Source != "legacy" || !r.SignalConfig.Profiles[0].HasToken || !r.SignalConfig.Profiles[0].Legacy {
		t.Fatal("legacy")
	}
	export := signalRequest{Op: "export-signal-config"}
	data := signalCommand(t, &b, export).SignalExport
	preview := signalCommand(t, &b, signalRequest{Op: "preview-signal-import", Text: data})
	if !preview.OK || len(preview.SignalPreview.Missing) != 1 {
		t.Fatal("preview")
	}
	file := filepath.Join(b.dir, "signal-profiles.json")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("preview saved")
	}
	save := signalRequest{Op: "set-signal-config", Revision: r.Signal.Revision, Bundle: []byte(data)}
	r = signalCommand(t, &b, save)
	if !r.OK || r.Signal.Source != "profiles" || !r.SignalConfig.Profiles[0].HasToken {
		t.Fatal("migration", r.Message)
	}
	if _, _, tok, err := resolveSignalSettings(b.dir, "", "", ""); err != nil || tok != "fixture-secret" {
		t.Fatal("lost token")
	}
	before, _ := os.ReadFile(file)
	if strings.Contains(string(before), "fixture-secret") || !strings.Contains(string(before), "token_refs") {
		t.Fatal("unsafe persistence")
	}
	if signalCommand(t, &b, save).OK {
		t.Fatal("accepted stale revision")
	}
	save.Revision = r.Signal.Revision
	save.Bundle = []byte(`{"version":1,"profiles":[],"token":"fixture-secret"}`)
	if signalCommand(t, &b, save).OK {
		t.Fatal("accepted secret in public profile")
	}
	save.Bundle = []byte(data)
	b.residentActive = func() sessionActivity { return sessionUnknown }
	if signalCommand(t, &b, save).OK || !signalCommand(t, &b, export).OK {
		t.Fatal("read-only policy")
	}
	after, _ := os.ReadFile(file)
	if string(before) != string(after) {
		t.Fatal("failed transaction mutated state")
	}
}

func TestSignalAsyncDraft(t *testing.T) {
	server := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "fixture-secret"})
	defer server.CloseAll()
	ts := httptest.NewTLSServer(server.Handler())
	defer ts.Close()
	p := testSignalConfig().Profiles[0]
	p.URL = "wss" + strings.TrimPrefix(ts.URL, "https") + "/v1/ws"
	p.TLSPolicy = "pinned_cert"
	p.CertPinSHA256 = rendezvous.CertFingerprint(ts.Certificate())
	b := desktopBridge{dir: t.TempDir(), residentActive: func() sessionActivity { return sessionUnknown }}
	defer b.Close()
	data, _ := json.Marshal(p)
	r := signalCommand(t, &b, signalRequest{Op: "probe-signal", Draft: data, Token: "fixture-secret"})
	if !r.OK || !r.Signal.Probe.Running {
		t.Fatal("not asynchronous")
	}
	deadline := time.Now().Add(4 * time.Second)
	for b.signal.snapshot().Running && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := b.signal.snapshot(); !got.Authenticated || !got.OK {
		t.Fatal(got.Code)
	}
	if entries, _ := os.ReadDir(b.dir); len(entries) != 0 {
		t.Fatal("draft persisted")
	}
	// Install the same destination as a saved profile, then test as a
	// service-controlled reader, both by ID and via an unsaved draft.
	ref, err := storeSignalToken(b.dir, p, "fixture-secret")
	if err != nil {
		t.Fatal(err)
	}
	p.TokenRef = ref
	cfg := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}
	if err := rendezvous.NewProfileStore(b.dir).Save(cfg); err != nil {
		t.Fatal(err)
	}
	b.worker = &workbenchBackend{}
	defer func() { b.worker = nil }()
	get := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
	if !get.Signal.Editable || get.Signal.Scope != "service-managed" {
		t.Fatal("service owner")
	}
	cfg.Profiles[0].TokenRef = ""
	bundle, _ := json.Marshal(cfg)
	if !signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: get.Signal.Revision, Bundle: bundle}).OK {
		t.Fatal("service write")
	}
	if !signalCommand(t, &b, signalRequest{Op: "export-signal-config"}).OK {
		t.Fatal("service export")
	}
	for _, req := range []signalRequest{{Op: "probe-signal", ProfileID: p.ID}, {Op: "probe-signal", Draft: data}} {
		if !signalCommand(t, &b, req).Signal.Probe.Running {
			t.Fatal("service probe")
		}
		deadline = time.Now().Add(4 * time.Second)
		for b.signal.snapshot().Running && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := b.signal.snapshot(); !got.Authenticated || !got.OK {
			t.Fatal("saved credential unavailable", got.Code)
		}
	}
	other := httptest.NewTLSServer(server.Handler())
	defer other.Close()
	p.URL = "wss" + strings.TrimPrefix(other.URL, "https") + "/v1/ws"
	p.TokenRequired = true
	changed, _ := json.Marshal(p)
	signalCommand(t, &b, signalRequest{Op: "probe-signal", Draft: changed})
	deadline = time.Now().Add(4 * time.Second)
	for b.signal.snapshot().Running && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := b.signal.snapshot(); got.Code != "missing_token" || got.Authenticated {
		t.Fatal("credential forwarded to different URL", got.Code)
	}
	release := make(chan struct{})
	stalled := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer stalled.Close()
	defer close(release)
	p.URL = "wss" + strings.TrimPrefix(stalled.URL, "https")
	p.CertPinSHA256 = rendezvous.CertFingerprint(stalled.Certificate())
	data, _ = json.Marshal(p)
	if !signalCommand(t, &b, signalRequest{Op: "probe-signal", Draft: data}).Signal.Probe.Running {
		t.Fatal("start")
	}
	got := signalCommand(t, &b, signalRequest{Op: "cancel-signal-probe"}).Signal.Probe
	if got.Running || !got.Cancelled || got.Code != "canceled" {
		t.Fatal("cancel")
	}
}

func TestSignalUnsafeLegacyAndOversizeImport(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	if err := rendezvous.SaveSignalConfig(b.dir, rendezvous.SignalConfig{URL: "wss://fixture-secret@bad.invalid"}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"get-signal-config", "export-signal-config"} {
		if signalCommand(t, &b, signalRequest{Op: op}).OK {
			t.Fatal("unsafe legacy URL")
		}
	}
	raw, _ := json.Marshal(signalRequest{Version: 1, Op: "preview-signal-import", Text: strings.Repeat(" ", (48<<10)+1)})
	if _, valid := parseDesktopRequest(raw); valid {
		t.Fatal("oversize import")
	}
}

func TestSignalRestartNotice(t *testing.T) {
	b := desktopBridge{dir: t.TempDir(), model: &trayModel{}}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	before := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
	data, _ := json.Marshal(testSignalConfig())
	saved := signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: before.Signal.Revision, Bundle: data})
	if !saved.OK || !saved.Signal.Restart || saved.SignalConfig.Notice == "" {
		t.Fatal("missing restart notice")
	}
}

func TestSignalServiceReload(t *testing.T) {
	for _, scenario := range []string{"idle", "active", "busy", "unreachable", "startup-error"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cfg := testSignalConfig()
			if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
				t.Fatal(err)
			}
			var reloads atomic.Int32
			id, err := rendezvous.LoadOrCreateIdentity(dir)
			if err != nil {
				t.Fatal(err)
			}
			w := &workbenchBackend{dial: testWorkerDial(func(op string) workbenchReply {
				switch op {
				case "reload-worker":
					if reloads.Add(1) == 1 && scenario == "busy" {
						return workbenchReply{Code: "busy"}
					}
				case "snapshot":
				default:
					t.Errorf("unexpected op %s", op)
				}
				return workbenchReply{Code: "ok", workbenchSnapshot: workbenchSnapshot{DeviceID: id.DeviceID, Host: "ready", Peers: []PeerStatus{}}}
			})}
			b := desktopBridge{dir: dir, worker: w, model: initTrayModel(t.Context(), residentOptions{dir: dir}, id, w)}
			defer b.Close()
			if scenario == "active" {
				b.model.pairing = true
			}
			if scenario == "unreachable" {
				w.dial = nil
			}
			r := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
			if scenario == "startup-error" {
				writeWorkerStartupError(dir, errDirectListen)
			} else {
				cfg.DefaultProfileID = "work"
			}
			raw, _ := json.Marshal(cfg)
			r = signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: r.Signal.Revision, Bundle: raw})
			if !r.OK || !r.Signal.Editable || r.RestartBridge {
				t.Fatal(r.Code)
			}
			if _, failed := readWorkerStartupError(dir); failed {
				t.Fatal("startup failure not cleared")
			}
			switch scenario {
			case "unreachable":
				if r.SignalConfig.Notice != signalReloading {
					t.Fatal(r.SignalConfig.Notice)
				}
				return
			case "active", "busy":
				if !r.Signal.Restart || r.SignalConfig.Notice != signalReloadPending || scenario == "active" && reloads.Load() != 0 {
					t.Fatal(r.SignalConfig.Notice)
				}
				b.model.pairing = false
				r = b.handle(t.Context(), desktopRequest{Op: "snapshot"})
			default:
				if r.SignalConfig.Notice != signalReloaded {
					t.Fatal(r.SignalConfig.Notice)
				}
			}
			if r.Signal.Restart || b.signal.pendingReload || reloads.Load() == 0 {
				t.Fatal("reload was not acknowledged")
			}
		})
	}
}
