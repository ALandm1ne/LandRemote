package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func setBuiltinSignalForTest(t *testing.T, url, pin, token string) {
	t.Helper()
	oldURL, oldPin, oldToken := defaultSignalURL, defaultSignalCertPin, defaultSignalToken
	defaultSignalURL, defaultSignalCertPin, defaultSignalToken = url, pin, token
	t.Cleanup(func() {
		defaultSignalURL, defaultSignalCertPin, defaultSignalToken = oldURL, oldPin, oldToken
	})
}

func TestBuiltinSignalPrecedenceAndNoDPAPI(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "")
	t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "")
	const builtinURL = "wss://builtin.example.invalid:8443/v1/ws"
	const builtinPin = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const builtinTok = "builtin-beta-secret-token"
	setBuiltinSignalForTest(t, builtinURL, "SHA256:"+strings.ToUpper(strings.TrimPrefix(builtinPin, "sha256:")), builtinTok)

	// Invalid built-in URL must fail closed.
	t.Run("invalid-fails-closed", func(t *testing.T) {
		setBuiltinSignalForTest(t, "ws://insecure.invalid/v1/ws", "", "bad")
		if _, _, ok := builtinDefaultSignalProfile(); ok {
			t.Fatal("accepted insecure ws:// built-in URL")
		}
		dir := t.TempDir()
		s, err := loadSignalSettings(dir)
		if err != nil || s.source != "none" {
			t.Fatalf("expected source=none, got %q err=%v", s.source, err)
		}
	})

	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 1. Fresh install falls back to builtin without creating files or DPAPI secrets.
	u, pin, tok, err := resolveSignalSettings(dir, "", "", "")
	if err != nil || u != builtinURL || pin != builtinPin || tok != builtinTok {
		t.Fatalf("builtin resolve mismatch: %q %q err=%v", u, pin, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != "device-key.json" {
		t.Fatalf("unexpected files created: %v", entries)
	}

	// 2. get-signal-config / export-signal-config / pairState expose metadata, never plaintext token.
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, id, nil)
	m.qtViewers = true
	b := &desktopBridge{dir: dir, model: m}
	defer b.Close()
	getReply := signalCommand(t, b, signalRequest{Op: "get-signal-config"})
	if !getReply.OK || getReply.Signal.Source != "builtin" || !getReply.SignalConfig.Profiles[0].HasToken {
		t.Fatalf("bad get-signal-config: %+v", getReply.Signal)
	}
	if !strings.Contains(getReply.SignalConfig.Notice, "内置默认内测信令（公开可用，限流保护）") {
		t.Fatalf("missing builtin notice: %q", getReply.SignalConfig.Notice)
	}
	wire, _ := json.Marshal(getReply)
	if strings.Contains(string(wire), builtinTok) {
		t.Fatal("leaked built-in token in get-signal-config")
	}
	exportReply := signalCommand(t, b, signalRequest{Op: "export-signal-config"})
	if !exportReply.OK || strings.Contains(exportReply.SignalExport, builtinTok) || !strings.Contains(exportReply.SignalExport, builtinURL) {
		t.Fatalf("bad export-signal-config: ok=%v", exportReply.OK)
	}
	snap := b.handle(t.Context(), desktopRequest{Version: 1, Op: "snapshot"})
	if snap.PairState == nil || !snap.PairState.CanPairServer {
		t.Fatalf("expected CanPairServer=true with built-in signaling, got %+v", snap.PairState)
	}

	// 3. builtinTokenFor never forwards token to a different URL or pin.
	bp, _, ok := builtinDefaultSignalProfile()
	if !ok {
		t.Fatal("expected valid builtin profile")
	}
	if got, ok := builtinTokenFor(bp); !ok || got != builtinTok {
		t.Fatal("expected builtinTokenFor match")
	}
	badURL := bp
	badURL.URL = "wss://other.example.invalid:8443/v1/ws"
	if _, ok := builtinTokenFor(badURL); ok {
		t.Fatal("forwarded builtin token to different URL")
	}
	badPin := bp
	badPin.CertPinSHA256 = "sha256:" + strings.Repeat("f", 64)
	if _, ok := builtinTokenFor(badPin); ok {
		t.Fatal("forwarded builtin token with different cert pin")
	}

	// 4. Saving a second profile while keeping builtin-default must NOT write DPAPI TokenRef.
	second := rendezvous.SignalProfile{ID: "custom", Name: "Custom", Mode: rendezvous.ModeSignalServer, URL: "wss://custom.invalid/v1/ws", TLSPolicy: rendezvous.TLSSystemCA}
	savedBundle, _ := json.Marshal(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: bp.ID, Profiles: []rendezvous.SignalProfile{bp, second}})
	saveReply := signalCommand(t, b, signalRequest{Op: "set-signal-config", Revision: getReply.Signal.Revision, Bundle: savedBundle})
	if !saveReply.OK || !saveReply.SignalConfig.Profiles[0].HasToken {
		t.Fatalf("save with builtin failed: %s", saveReply.Message)
	}
	rawProfiles, _ := os.ReadFile(filepath.Join(dir, "signal-profiles.json"))
	if strings.Contains(string(rawProfiles), "token_refs") || strings.Contains(string(rawProfiles), builtinTok) {
		t.Fatal("builtin token should not be persisted to DPAPI or plaintext JSON")
	}
	if _, _, tok, err := resolveSignalSettings(dir, "", "", ""); err != nil || tok != builtinTok {
		t.Fatalf("expected saved builtin profile to keep resolving built-in token, err=%v", err)
	}

	// 5. Legacy signal-config.json takes precedence over built-in.
	legacyDir := t.TempDir()
	if err := rendezvous.SaveSignalConfig(legacyDir, rendezvous.SignalConfig{URL: "wss://legacy.invalid:8443/v1/ws"}); err != nil {
		t.Fatal(err)
	}
	u, pin, tok, err = resolveSignalSettings(legacyDir, "", "", "")
	if err != nil || u != "wss://legacy.invalid:8443/v1/ws" || pin != "" || tok != "" {
		t.Fatalf("legacy did not override builtin: %q %q err=%v", u, pin, err)
	}
	if s, err := loadSignalSettings(legacyDir); err != nil || s.source != "legacy" {
		t.Fatalf("expected source=legacy, got %q err=%v", s.source, err)
	}

	// 6. Env/CLI override takes precedence over built-in.
	t.Setenv("LANDREMOTE_SIGNAL_URL", "wss://env.invalid/v1/ws")
	u, _, _, err = resolveSignalSettings(t.TempDir(), "", "", "")
	if err != nil || u != "wss://env.invalid/v1/ws" {
		t.Fatalf("env did not override builtin: %q err=%v", u, err)
	}
	u, _, _, err = resolveSignalSettings(t.TempDir(), "wss://flag.invalid/v1/ws", "", "")
	if err != nil || u != "wss://flag.invalid/v1/ws" {
		t.Fatalf("flag did not override builtin: %q err=%v", u, err)
	}
}

func TestSavedBuiltinRotation(t *testing.T) {
	b := desktopBridge{dir: t.TempDir()}
	setBuiltinSignalForTest(t, "wss://old.example.invalid", "sha256:"+strings.Repeat("a", 64), "fixture-v1")
	s, err := loadSignalSettings(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &s.cfg.Profiles[0]
	p.AllowProxyTUN = true
	p.Name = "Campus"
	p.AllowedInterfaces = []string{"test*"}
	p.ICEServers = []rendezvous.ICEServerSpec{{URLs: []string{"stun:example.invalid"}}}
	data, _ := json.Marshal(s.cfg)
	writeWorkerStartupError(b.dir, errSignalSecret)
	if _, err := b.saveSignal(signalRequest{Revision: s.revision, Bundle: data}); err != nil {
		t.Fatal(err)
	}
	if _, ok := readWorkerStartupError(b.dir); ok {
		t.Fatal("save left stale failure")
	}

	const url = "wss://new.example.invalid"
	pin := "sha256:" + strings.Repeat("b", 64)
	setBuiltinSignalForTest(t, url, pin, "fixture-v2")
	s, err = loadSignalSettings(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	got := s.cfg.Profiles[0]
	if got.URL != url || got.CertPinSHA256 != pin || !got.TokenRequired || got.TokenRef != "" ||
		!got.AllowProxyTUN || got.Name != "Campus" || len(got.AllowedInterfaces) != 1 || len(got.ICEServers) != 1 {
		t.Fatal("rotation failed or overwrote local rules")
	}
	u, cert, token, err := resolveSignalSettings(b.dir, "", "", "")
	if err != nil || u != url || cert != pin || token != "fixture-v2" {
		t.Fatal("resolution did not rotate", err)
	}
	runtime, err := (residentOptions{dir: b.dir}).resolveRuntime(nil)
	if err != nil || runtime.profiles.Profiles[0].URL != url || runtime.Token != token {
		t.Fatal("stale runtime profile", err)
	}
	export := signalCommand(t, &b, signalRequest{Op: "export-signal-config"})
	if !export.OK || !strings.Contains(export.SignalExport, url) || !strings.Contains(export.SignalExport, pin) || strings.Contains(export.SignalExport, token) {
		t.Fatal("export did not reflect the new public destination")
	}

	// A user-supplied destination with its own token is independent of later builds.
	s.cfg.Profiles[0].URL = "wss://custom.example.invalid"
	data, _ = json.Marshal(s.cfg)
	req := signalRequest{Revision: s.revision, Bundle: data}
	if _, err := b.saveSignal(req); err != errBuiltinDestination {
		t.Fatal("silently accepted an ambiguous destination", err)
	}
	req.Tokens = map[string]signalTokenEdit{builtinSignalProfileID: {Token: "fixture-custom"}}
	if _, err := b.saveSignal(req); err != nil {
		t.Fatal(err)
	}
	setBuiltinSignalForTest(t, "wss://third.example.invalid", "", "")
	u, cert, token, err = resolveSignalSettings(b.dir, "", "", "")
	if err != nil || u != s.cfg.Profiles[0].URL || cert != pin || token != "fixture-custom" {
		t.Fatal("custom override lost", err)
	}
}

func TestSignalHotReloadIdleAndBusy(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	// Idle user-mode bridge triggers automatic RestartBridge.
	dir := t.TempDir()
	b := desktopBridge{dir: dir, model: &trayModel{ctx: t.Context()}}
	before := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
	data, _ := json.Marshal(testSignalConfig())
	saved := signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: before.Signal.Revision, Bundle: data})
	if !saved.OK || !saved.Signal.Restart || !saved.RestartBridge || !strings.Contains(saved.SignalConfig.Notice, "正在自动重连") {
		t.Fatalf("expected automatic hot reload when idle: ok=%v restart=%v bridge=%v notice=%q",
			saved.OK, saved.Signal.Restart, saved.RestartBridge, saved.SignalConfig.Notice)
	}

	// Busy (active viewer) must NOT trigger RestartBridge.
	busyDir := t.TempDir()
	busy := desktopBridge{dir: busyDir, model: &trayModel{ctx: t.Context(), viewer: &localViewer{}}}
	beforeBusy := signalCommand(t, &busy, signalRequest{Op: "get-signal-config"})
	savedBusy := signalCommand(t, &busy, signalRequest{Op: "set-signal-config", Revision: beforeBusy.Signal.Revision, Bundle: data})
	if !savedBusy.OK || !savedBusy.Signal.Restart || savedBusy.RestartBridge || !strings.Contains(savedBusy.SignalConfig.Notice, "重启工作台") {
		t.Fatalf("expected deferred restart when busy: ok=%v restart=%v bridge=%v notice=%q",
			savedBusy.OK, savedBusy.Signal.Restart, savedBusy.RestartBridge, savedBusy.SignalConfig.Notice)
	}
}

func TestBuiltinSignalV2MigrationAndRotation(t *testing.T) {
	dir := signalTestDir(t)
	token, err := rendezvous.RandomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	setBuiltinSignalForTest(t, "wss://initial.example.invalid", "", token)
	p, _, ok := builtinDefaultSignalProfile()
	if !ok {
		t.Fatal("missing built-in profile")
	}
	p.AllowedInterfaces = []string{"test*"}
	p.AllowedCIDRs = []string{"192.0.2.0/24"}
	p.ICEServers = []rendezvous.ICEServerSpec{{URLs: []string{"turn:example.invalid"}, Username: "test"}}
	raw, err := rendezvous.EncodeProfileV1(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}})
	if err != nil {
		t.Fatal(err)
	}
	signalTestWrite(t, dir, signalCurrent, raw)
	migration, err := MigrateSignalV1(raw, nil, MigrationOptions{})
	if err != nil || len(migration.Differences) != 0 {
		t.Fatal("unexpected migration change", err, migration.Differences)
	}
	store := standaloneSignalStore(dir)
	turn, err := rendezvous.RandomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	disk := mustSaveSignal(t, store, signalCommit{Revision: signalDigest(raw), Config: migration.Local.ProfileConfigV2,
		ICECredentials: map[string]map[int]iceCredentialEdit{p.ID: {0: {Credential: turn}}}})
	if disk.V2.Profiles[0].TokenRef != "" || strings.Contains(string(disk.raw), token) {
		t.Fatal("persisted built-in credential")
	}
	next, err := rendezvous.RandomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	url := "wss://rotated.example.invalid"
	pin := "sha256:" + strings.Repeat("a", 64)
	setBuiltinSignalForTest(t, url, pin, next)
	r, err := store.startRuntime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.release()
	q := effectiveSignalV2(r.V2.ProfileConfigV2).Profiles[0]
	got, err := r.token(t.Context(), q)
	if err != nil || got != next || q.URL != url || q.CertPinSHA256 != pin || r.V2.Profiles[0].URL != p.URL ||
		len(q.MediaEgress.InterfaceGlobs) != 1 || len(q.MediaEgress.LocalCIDRs) != 1 || len(q.ICEServers) != 1 {
		t.Fatal("rotation lost the destination, credential or local policy", err)
	}
	ice := q.ICEServers[0]
	if got, err := r.readToken(t.Context(), ice.CredentialRef, true, r.iceBinding(q, ice)); err != nil || got != turn {
		t.Fatal("rotation broke TURN binding", err)
	}
	export := signalCommand(t, &desktopBridge{dir: dir}, signalRequest{Op: "export-signal-config"})
	if !export.OK || !strings.Contains(export.SignalExport, url) || strings.Contains(export.SignalExport, next) ||
		strings.Contains(export.SignalExport, ice.CredentialRef) || strings.Contains(export.SignalExport, turn) {
		t.Fatal("expected rotated, redacted V2 export")
	}
	q.URL = "wss://override.example.invalid"
	if got, err := r.token(t.Context(), q); err == nil || got != "" {
		t.Fatal("override inherited a built-in credential")
	}
}
