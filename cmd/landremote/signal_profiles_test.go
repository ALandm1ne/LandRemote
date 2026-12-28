package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func testSignalConfig() rendezvous.ProfileConfig {
	return rendezvous.ProfileConfig{Version: 1, DefaultProfileID: "home", Profiles: []rendezvous.SignalProfile{
		{ID: "work", Name: "Work", Mode: "signal_server", URL: "wss://work.invalid", TLSPolicy: "system_ca"},
		{ID: "home", Name: "Home", Mode: "signal_server", URL: "wss://home.invalid", TLSPolicy: "system_ca"},
	}}
}

func TestTrayStartSignalErrors(t *testing.T) {
	setBuiltinSignalForTest(t, "", "", "")
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	m := initTrayModel(t.Context(), residentOptions{dir: dir}, nil, nil)
	defer m.close()
	m.start()
	if m.startFailed || m.msg != "尚未配置信令服务器，请打开「设置 → 网络与信令」完成配置" {
		t.Fatal(m.msg)
	}
	cfg := testSignalConfig()
	cfg.Profiles[1].TokenRequired = true
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}
	m.start()
	if !m.startFailed || m.msg != "无法读取信令令牌，请打开「设置 → 网络与信令」重新输入" {
		t.Fatal(m.msg)
	}
	if err := os.WriteFile(filepath.Join(dir, "signal-profiles.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	m.start()
	if !m.startFailed || m.msg != "信令配置无效或无法读取，请打开「设置 → 网络与信令」检查" {
		t.Fatal(m.msg)
	}
}

func TestSignalProfileResolution(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "signal-token.txt")
	if err := os.WriteFile(file, []byte("from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "wss://env.invalid")
	t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "from-env")
	t.Setenv("LANDREMOTE_SIGNAL_PIN", "env-pin")
	check := func(url, pin, f, wantURL, wantPin, wantToken string) {
		t.Helper()
		got, p, tok, err := resolveSignalSettings(dir, url, pin, f)
		if err != nil || got != wantURL || p != wantPin || tok != wantToken {
			t.Fatal("resolution mismatch", err)
		}
	}
	check("", "", "", "wss://env.invalid", "env-pin", "from-env")
	if err := rendezvous.SaveSignalConfig(dir, rendezvous.SignalConfig{URL: "wss://legacy.invalid", TokenFile: file}); err != nil {
		t.Fatal(err)
	}
	store := rendezvous.NewProfileStore(dir)
	if err := store.Save(rendezvous.ProfileConfig{}); err != nil {
		t.Fatal(err)
	}
	check("", "", "", "wss://legacy.invalid", "env-pin", "from-file")
	check("wss://other.invalid", "", "", "wss://other.invalid", "env-pin", "")
	cfg := testSignalConfig()
	ref, err := storeSignalToken(dir, cfg.Profiles[1], "protected-token")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles[1].TokenRef = ref
	if err = store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	check("", "", "", "wss://home.invalid", "", "protected-token")
	check("wss://other.invalid", "", "", "wss://other.invalid", "", "")
	check("", "new-pin", "", "wss://home.invalid", "new-pin", "")
	check("wss://other.invalid", "new-pin", file, "wss://other.invalid", "new-pin", "from-file")
	if err := os.WriteFile(filepath.Join(dir, "signal-profiles.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveSignalSettings(dir, "wss://other.invalid", "", ""); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatal("corruption was ignored or path exposed")
	}
}

func TestSignalCredentialRotation(t *testing.T) {
	for _, kind := range []string{"url", "tls", "clear", "keep"} {
		t.Run(kind, func(t *testing.T) {
			b := desktopBridge{dir: t.TempDir()}
			cfg := testSignalConfig()
			data, _ := json.Marshal(cfg)
			old, _ := loadSignalSettings(b.dir)
			s, err := b.saveSignal(signalRequest{Revision: old.revision, Bundle: data, Tokens: map[string]signalTokenEdit{"home": {Token: "rotate-secret"}}})
			if err != nil {
				t.Fatal(err)
			}
			if s.cfg.Profiles[1].TokenRef == "" {
				t.Fatal("missing reference")
			}
			req := signalRequest{Revision: s.revision}
			p := &cfg.Profiles[1]
			switch kind {
			case "url":
				p.URL = "wss://other.invalid"
			case "tls":
				p.TLSPolicy = "pinned_cert"
				p.CertPinSHA256 = strings.Repeat("ab", 32)
			case "clear":
				req.Tokens = map[string]signalTokenEdit{"home": {Clear: true}}
			case "keep":
				p.Name = "Renamed"
			}
			req.Bundle, _ = json.Marshal(cfg)
			next, err := b.saveSignal(req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = readSignalToken(b.dir, s.cfg.Profiles[1]); (err == nil) != (kind == "keep") || (next.cfg.Profiles[1].TokenRef != "") != (kind == "keep") {
				t.Fatal("credential reuse policy")
			}
		})
	}
}

func TestSignalOwnerMatchesDirectory(t *testing.T) {
	b := desktopBridge{dir: t.TempDir(), running: true}
	if scope, _ := b.signalOwnership(); scope != "user" {
		t.Fatal(scope)
	}
	b.residentActive = func() sessionActivity { return sessionUnknown }
	if scope, _ := b.signalOwnership(); scope != "external-resident" {
		t.Fatal(scope)
	}
	b.worker = &workbenchBackend{}
	if scope, notice := b.signalOwnership(); scope != "service-managed" || !strings.Contains(notice, "LandRemoteService") {
		t.Fatal(scope)
	}
}
