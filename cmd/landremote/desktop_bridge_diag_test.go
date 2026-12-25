package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestDiagStrictRequests(t *testing.T) {
	for _, line := range []string{
		`{"v":1,"op":"get-diag-config","token":""}`,
		`{"v":1,"op":"upload-diag","token":"secret"}`,
		`{"v":1,"op":"upload-diag","uploadUrl":null}`,
		`{"v":1,"op":"upload-diag","uploadUrl":"","uploadUrl":"https://example.com"}`,
		`{"v":1,"op":"set-diag-config","token":"bad"}`,
		`{"v":1,"op":"set-diag-config","uploadUrl":"https://host","token":"x","clearToken":true}`,
		`{"v":1,"op":"export-diag","path":"relative.zip"}`,
		`{"v":1,"op":"reveal-path","path":"not.exe"}`,
		`{"v":2,"op":"get-diag-config"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(line)); ok {
			t.Errorf("accepted %s", line)
		}
	}
}

func TestDiagSessionExport(t *testing.T) {
	dir := t.TempDir()
	b := desktopBridge{dir: dir}
	path := filepath.Join(dir, "diagnostics.zip")
	raw, _ := json.Marshal(map[string]any{"v": 1, "op": "export-diag", "path": path})
	req, ok := parseDesktopRequest(raw)
	if !ok {
		t.Fatal("export rejected")
	}
	result := b.handle(t.Context(), req)
	if !result.OK || result.DiagExport.Path != path || !b.lastDiag.matches(path) || b.lastDiag.matches(filepath.Join(dir, "other.zip")) {
		t.Fatal(result)
	}
	if (diagExport{}).matches(path) {
		t.Fatal("another session could reveal file")
	}
	// Replace a second export before the first reveal. On Windows a lazy
	// lookup of the original file ID would accept the new occupant.
	path = filepath.Join(dir, "second.zip")
	if !b.handleDiag(t.Context(), diagRequest{Op: "export-diag", Path: path}).OK {
		t.Fatal("second export failed")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if b.lastDiag.matches(path) || b.handleDiag(t.Context(), diagRequest{Op: "reveal-path", Path: path}).OK {
		t.Fatal("replacement allowed")
	}
}

func TestDiagConfigUpload(t *testing.T) {
	dir := t.TempDir()
	tmp := t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMPDIR", tmp)
	b := desktopBridge{dir: dir}
	call := func(a diagRequest) desktopReply {
		a.Version = 1
		return b.handle(t.Context(), desktopRequest{Diag: &a})
	}
	got := call(diagRequest{Op: "get-diag-config"})
	if !got.OK || got.DiagConfig.URL != "" || got.DiagConfig.HasToken || got.DiagConfig.DefaultDir == "" {
		t.Fatal(got)
	}
	if call(diagRequest{Op: "set-diag-config", URL: "http://remote.invalid"}).OK || call(diagRequest{Op: "upload-diag"}).OK {
		t.Fatal("unsafe destination")
	}
	var token string
	if runtime.GOOS == "windows" {
		token = "diagnostic-secret"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := ""
		if token != "" {
			expected = "Bearer " + token
		}
		if r.URL.Path == "/override" {
			expected = ""
		}
		if r.Header.Get("Authorization") != expected {
			t.Error("token not bound to server")
		}
		w.Write([]byte(`{"id":"LR-42"}`))
	}))
	defer srv.Close()
	got = call(diagRequest{Op: "set-diag-config", URL: srv.URL, Token: token})
	if !got.OK || got.DiagConfig.HasToken != (token != "") {
		t.Fatal("save config failed", got.Message)
	}
	name, _ := diagConfigPath(dir)
	raw, e := os.ReadFile(name)
	reply, _ := json.Marshal(got)
	if e != nil || bytes.Contains(raw, []byte("diagnostic-secret")) || bytes.Contains(reply, []byte("diagnostic-secret")) || bytes.Contains(reply, []byte("protectedToken")) {
		t.Fatal("token disclosure")
	}
	for _, url := range []string{"", srv.URL + "/override"} {
		got = call(diagRequest{Op: "upload-diag", URL: url})
		if !got.OK || got.DiagUpload.Reference != "LR-42" {
			t.Fatal(got.Message)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(tmp, "landremote-diag-*")); len(leftovers) != 0 {
		t.Fatal("temporary archive not removed")
	}
	got = call(diagRequest{Op: "set-diag-config", URL: srv.URL, Clear: true})
	if !got.OK || got.DiagConfig.HasToken {
		t.Fatal("failed to clear token")
	}
}

func TestDiagPerUserConfig(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows per-user directory")
	}
	shared, local := t.TempDir(), t.TempDir()
	t.Setenv("ProgramData", shared)
	t.Setenv("LOCALAPPDATA", local)
	p, err := diagConfigPath(filepath.Join(shared, "LandRemote"))
	if err != nil || p != filepath.Join(local, "LandRemote", "diag-config.json") {
		t.Fatal(p, err)
	}
}

func TestDiagBackgroundUpload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"reference":"ticket-9"}`))
	}))
	defer srv.Close()
	b := desktopBridge{dir: t.TempDir()}
	defer b.Close()
	line, _ := json.Marshal(map[string]any{"v": 1, "op": "upload-diag", "uploadUrl": srv.URL, "background": true})
	q, ok := parseDesktopRequest(line)
	if !ok || !b.handle(t.Context(), q).DiagPending {
		t.Fatal("upload did not start")
	}
	if b.handle(t.Context(), q).OK {
		t.Fatal("concurrent upload")
	}
	if !b.handleDiag(t.Context(), diagRequest{Op: "get-diag-config"}).OK {
		t.Fatal("bridge unavailable")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var reply desktopReply
		b.takeDiagResult(&reply)
		if reply.DiagUploadError != "" {
			t.Fatal(reply.DiagUploadError)
		}
		if reply.DiagUpload != nil {
			if reply.DiagUpload.Reference != "ticket-9" || b.diagJob != nil {
				t.Fatal("wrong receipt or job still active")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("missing upload result")
}
