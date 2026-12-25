package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagCLI(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "export.zip")
	log := filepath.Join(dir, "custom.log")
	if err := os.WriteFile(log, []byte("custom token=hidden"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return diagCommand(t.Context(), append(args, "--state-dir", dir), &out)
	}
	if err := run("export", "--out", dest, "--host-log", log); err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	f, err := z.Open("host-service.log")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Contains(data, []byte("custom")) || bytes.Contains(data, []byte("hidden")) || !json.Valid(out.Bytes()) {
		t.Fatal("wrong custom log or output")
	}
	if err = run("upload"); err == nil {
		t.Fatal("no default upload allowed")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-value" {
			t.Error("missing auth")
		}
		io.WriteString(w, `{"reference":"ref-123"}`)
	}))
	defer srv.Close()
	tokenPath := filepath.Join(dir, "secret")
	if err = os.WriteFile(tokenPath, []byte("fixture-value\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "keep.zip")
	if err = run("upload", "--url", srv.URL, "--token-file", tokenPath, "--host-log", tokenPath); err == nil {
		t.Fatal("token file accepted as log")
	}
	if err = run("upload", "--url", srv.URL, "--token-file", tokenPath, "--keep", kept); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(kept); err != nil || !strings.Contains(out.String(), "ref-123") || strings.Contains(out.String(), "fixture-value") {
		t.Fatal("missing receipt or archive")
	}
	if err = run("upload", "--url", "http://remote.invalid"); err == nil {
		t.Fatal("unsafe remote accepted")
	}
}
