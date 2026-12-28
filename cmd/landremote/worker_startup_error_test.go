package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestWorkerStartupError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, workerStartupFile)
	b := newServiceBridge(t.Context(), residentOptions{dir: dir, signal: "wss://example.invalid"}, func(context.Context) (workbenchConn, error) {
		return nil, errWorkbench
	})
	defer b.Close()
	snapshot := func() desktopReply { return b.handle(t.Context(), desktopRequest{Op: "snapshot"}) }
	var record workerStartupError
	for code, cause := range map[string]error{
		"direct-tls": errDirectTLS, "direct-listen": errDirectListen, "signal-secret": errSignalSecret,
		"missing-signal": errMissingSignal, "signal-config": errSignalConfig, "host-start-failed": errors.New("unknown"),
	} {
		writeWorkerStartupError(dir, fmt.Errorf("%s wss://example.invalid 127.0.0.1 fixture-secret: %w", dir, cause))
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &record) != nil || record.Version != 1 || record.Code != code {
			t.Fatalf("bad diagnostic for %s: %v", code, err)
		}
		for _, private := range []string{"TestWorkerStartupError", "example.invalid", "127.0.0.1", "fixture-secret"} {
			if strings.Contains(string(data), private) {
				t.Fatal("raw diagnostic persisted")
			}
		}
		r := snapshot()
		if !r.ServiceStartFailed || r.ControllerAvailable || r.Message != record.Message || !strings.Contains(r.Message, "设置 → 网络与信令") {
			t.Fatalf("unexpected failure for %s: %s", code, r.Message)
		}
	}
	for _, bad := range []workerStartupError{
		{1, record.Code, record.Message, time.Now().Add(-16 * time.Minute)},
		{1, record.Code, record.Message, time.Now().Add(time.Hour)},
		{1, record.Code, "fixture-secret", time.Now()},
		{1, "unknown", record.Message, time.Now()},
		{2, record.Code, record.Message, time.Now()},
	} {
		if err := writePreferenceJSON(path, ".test-*", bad); err != nil {
			t.Fatal(err)
		}
		if r := snapshot(); r.ServiceStartFailed || r.Message != "正在连接后台系统服务…" {
			t.Fatal(r.Message)
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := snapshot(); r.ServiceStartFailed || r.Message != "正在连接后台系统服务…" {
		t.Fatal(r.Message)
	}

	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkerStartupError(dir, errDirectListen)
	b.worker.latest = &workbenchSnapshot{DeviceID: id.DeviceID}
	if b.checkWorkerSnapshot("ok") != "ok" {
		t.Fatal("valid snapshot rejected")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("diagnostic survived worker recovery")
	}
}

func TestHostDaemonRecordsMissingSignal(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	setBuiltinSignalForTest(t, "", "", "")
	dir := t.TempDir()
	for _, name := range []string{"paired-status", "host-daemon"} {
		err := residentCommand(t.Context(), name, []string{"--state-dir", dir}, "", io.Discard)
		if !errors.Is(err, errMissingSignal) {
			t.Fatal(err)
		}
		msg, ok := readWorkerStartupError(dir)
		if ok != (name == "host-daemon") || ok && msg != missingSignalMessage {
			t.Fatal(name, msg)
		}
	}
}
