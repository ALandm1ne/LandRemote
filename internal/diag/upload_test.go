package diag

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateUploadURL(t *testing.T) {
	for _, url := range []string{"https://example.com:9443/upload", "https://[2001:db8::1]/upload", "http://localhost", "http://127.0.0.1:1234/logs"} {
		if _, err := ValidateUploadURL(url); err != nil {
			t.Errorf("rejected %s", url)
		}
	}
	for _, url := range []string{"", "http://remote.invalid", "http://127.0.0.2", "http://localhost.example", "http://[::1]", "https://alice@example.com", "https://user:pass@host", "//server", "file:///tmp", "data:text/plain,abc", "ftp://host", "https://", "https://:443", "https://bad..host", "https://[bad]", "https://999.99.2.3", "https://remote:65536", "https://remote?token=secret", "https://localhost#fragment"} {
		if _, err := ValidateUploadURL(url); err == nil {
			t.Errorf("accepted %s", url)
		}
	}
}

func TestUpload(t *testing.T) {
	data := []byte("PK fixture")
	path := filepath.Join(t.TempDir(), "diagnostics.zip")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(data))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer private-value" || r.Header.Get("X-LandRemote-Version") != "0.1.17" || r.Header.Get("X-LandRemote-SHA256") != sha {
			t.Error("wrong headers")
		}
		f, part, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		body, _ := io.ReadAll(f)
		if part.Filename != "diagnostics.zip" || part.Header.Get("Content-Type") != "application/zip" || r.FormValue("version") != "0.1.17" || string(body) != string(data) {
			t.Error("bad multipart")
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"id":"ticket-\u0007X","message":"private-value 10.1.2.3"}`)
	}))
	defer srv.Close()
	cfg := UploadConfig{URL: srv.URL, Client: srv.Client(), Token: "private-value", AppVersion: "0.1.17"}
	res, err := UploadBundle(t.Context(), path, cfg)
	if err != nil || res.Reference != "ticket-X" || res.StatusCode != 201 || res.SHA256 != sha || res.BytesSent != int64(len(data)) || strings.Contains(res.BodyPreview, "private-value") || strings.Contains(res.BodyPreview, "10.1") {
		t.Fatal(res, err)
	}
}

func TestUploadFailuresAndPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "small.zip")
	if err := os.WriteFile(path, []byte("PK"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected auth")
		}
		switch r.URL.Path {
		case "/denied":
			w.WriteHeader(403)
		case "/error":
			w.WriteHeader(503)
		case "/redirect":
			http.Redirect(w, r, "/never", 302)
		case "/wait":
			time.Sleep(100 * time.Millisecond)
		case "/never":
			t.Error("followed redirect")
		case "/ref":
			io.WriteString(w, `{"reference":123}`)
			return
		case "/url":
			io.WriteString(w, `{"url":"https://logs.example.com/ticket/17"}`)
			return
		}
		io.WriteString(w, "\x00ghp_PRIVATE\n"+strings.Repeat("好", 20000))
	}))
	defer srv.Close()
	for _, suffix := range []string{"", "/denied", "/error", "/redirect", "/ref", "/url"} {
		res, err := UploadBundle(t.Context(), path, UploadConfig{URL: srv.URL + suffix})
		if (err != nil) != (res.StatusCode >= 300) || res.StatusCode == 0 || len([]rune(res.BodyPreview)) > 240 || strings.ContainsAny(res.BodyPreview, "\x00\n") || strings.Contains(res.BodyPreview, "PRIVATE") {
			t.Error(suffix, res, err)
		}
		if suffix == "/ref" && res.Reference != "123" || suffix == "/url" && !strings.HasSuffix(res.Reference, "/17") {
			t.Error(res)
		}
	}
	if _, err := UploadBundle(t.Context(), path, UploadConfig{URL: srv.URL + "/wait", Timeout: 10 * time.Millisecond}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxBundle+1); err != nil {
		t.Fatal(err)
	}
	if _, err := UploadBundle(t.Context(), path, UploadConfig{URL: srv.URL + "/never"}); err == nil {
		t.Fatal("oversize accepted")
	}
}
