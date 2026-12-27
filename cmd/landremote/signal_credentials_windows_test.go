package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"landremote/internal/managedstate"
)

func TestCredentialBindingServiceOwnership(t *testing.T) {
	t.Run("RT-T08", func(t *testing.T) {
		dir := signalTestDir(t)
		raw, req := signalFixture(t, dir, "RT-T08", false)
		probe := processProbe
		defer func() { processProbe = probe }()
		installed := ModeProbe{Role: clientRole, Anchor: present, Service: present, ProtectedAnchor: true, SupportedImage: true, MinimumReader: managedstate.MinimumReader, InstallationID: strings.Repeat("a", 32), ServiceInstallationID: strings.Repeat("a", 32)}
		running := installed
		running.ServiceRunning = true
		for _, p := range []ModeProbe{running, installed, {Role: clientRole, Anchor: present, Service: absent}, {ProbeError: os.ErrPermission}} {
			processProbe = func([]string) (ModeProbe, installationLocator) { return p, installationLocator{} }
			b := desktopBridge{dir: dir}
			if scope, _ := b.signalOwnership(); scope != "service-managed" {
				t.Fatal("ownership changed after service stop")
			}
			if err := signalConfigCommand([]string{"--state-dir", dir, "--url", "wss://192.0.2.2"}, io.Discard); !errors.Is(err, errManagedUnavailable) {
				t.Fatal("legacy write allowed", err)
			}
			if _, err := standaloneSignalStore(dir).saveV2(t.Context(), req); !errors.Is(err, errManagedUnavailable) {
				t.Fatal("standalone acquired service authority", err)
			}
		}
		if !bytes.Equal(raw, signalTestRead(t, dir, signalCurrent)) {
			t.Fatal("ownership check changed state")
		}
		if _, err := os.Stat(filepath.Join(dir, "signal-profiles.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("opened user store while managed")
		}
		if _, err := signalSubject("synthetic", true); !errors.Is(err, errSignalSecret) {
			t.Fatal("non-SYSTEM principal accepted")
		}
	})
}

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
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := readSignalToken(dir, p); err == nil || strings.Contains(err.Error(), ref) || strings.Contains(err.Error(), dir) {
		t.Fatal("unsafe error after deletion")
	}
	p.TokenRef = "../signal-token.txt"
	if _, err := readSignalToken(dir, p); err == nil {
		t.Fatal("accepted path reference")
	}
}
