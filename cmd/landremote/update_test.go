package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"landremote/internal/releasesig"
)

func TestCompareSemver(t *testing.T) {
	versions := []string{"0.1.0-dev", "v0.1.0", "1.0.0-2", "1.0.0-10", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.10.0", "20.0.0"}
	for i, a := range versions {
		for j, b := range versions {
			n, err := compareSemver(a, b)
			if err != nil || (n < 0) != (i < j) || (n > 0) != (i > j) {
				t.Errorf("%s vs %s = %d, %v", a, b, n, err)
			}
		}
	}
	if n, err := compareSemver("v2.3.4+abc", "2.3.4"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	for _, s := range []string{"01.2.3", "1.2", "1.2.3-", "1.2.3-01", "v1.2.3-alpha..b", "1.2.3/../x"} {
		if _, err := compareSemver(s, "1.0.0"); err == nil {
			t.Error(s)
		}
	}
}

func init() {
	openUpdaterCache = func(dir string) (*updateCache, error) {
		// Other desktop tests may use dir as a mock home or a file listing.
		// Only dedicated updater fixtures opt in to an isolated cache.
		root := filepath.Join(dir, "updates")
		if _, err := os.Lstat(root); err != nil {
			return nil, err
		}
		return newUpdateCache(root)
	}
}

func testUpdater(t *testing.T) *appUpdater {
	t.Helper()
	dir := t.TempDir()
	if err := createPrivateUpdateDir(filepath.Join(dir, "updates")); err != nil {
		t.Fatal(err)
	}
	u := newAppUpdater(context.Background(), dir)
	if u.cache == nil {
		t.Fatal("unable to initialize isolated update cache")
	}
	u.launch = func(string) error { t.Error("unexpected launch"); return errors.New("blocked") }
	t.Cleanup(u.Close)
	return u
}

func checkUpdate(t *testing.T, u *appUpdater) error {
	t.Helper()
	if err := u.StartCheck(); err != nil {
		return err
	}
	s := waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State != "checking" && !s.CheckingInBackground })
	if s.State == "error" {
		return errors.New(s.Message)
	}
	return nil
}

func TestUpdateConfig(t *testing.T) {
	orig := defaultUpdateRepo
	defer func() { defaultUpdateRepo = orig }()
	defaultUpdateRepo = ""
	u := testUpdater(t)
	if checkUpdate(t, u) == nil || u.Snapshot().Message != "请先在设置中配置镜像地址" {
		t.Fatal(u.Snapshot())
	}
	for _, repo := range []string{"a", "a/b/c", "https://github.com/a/b", "a/..", "a/.", "a/b..x", "a/b?x", "a/b\n", "a/b\x00", strings.Repeat("a", 101) + "/b", "a/" + strings.Repeat("b", 101)} {
		if u.SetConfig(repo, "", false) == nil {
			t.Error(repo)
		}
	}
	token := rand.Text()
	if err := u.SetConfig("a.b/Repo_2-x", token, false); err != nil {
		t.Fatal(err)
	}
	if err := u.SetConfig("", "", false); err != nil {
		t.Fatal(err)
	}
	defaultUpdateRepo = "default/repo"
	v := newAppUpdater(t.Context(), filepath.Dir(u.path))
	defer v.Close()
	s := v.Snapshot()
	if !s.HasToken || s.Repo != defaultUpdateRepo || v.config.Token != token {
		t.Fatal("config roundtrip")
	}
	if info, err := os.Stat(u.path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	if err := v.SetConfig("a/b", "", true); err != nil || v.Snapshot().HasToken {
		t.Fatal("clear token")
	}
	if b, err := os.ReadFile(u.path); err != nil || strings.Contains(string(b), token) {
		t.Fatal("token persisted after clear")
	}
	if err := os.WriteFile(u.path, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	bad := newAppUpdater(t.Context(), filepath.Dir(u.path))
	defer bad.Close()
	if bad.Snapshot().State != "error" || strings.Contains(bad.Snapshot().Message, token) {
		t.Fatal("corrupt config")
	}
}

func TestUpdateMirrorConfigUpgrade(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows DPAPI fixture")
	}
	originalRepo, originalMirror := defaultUpdateRepo, defaultUpdateMirror
	t.Cleanup(func() { defaultUpdateRepo, defaultUpdateMirror = originalRepo, originalMirror })
	const bakedMirror = "https://updates.example.com/latest.json"
	defaultUpdateRepo, defaultUpdateMirror = " org/project ", " "+bakedMirror+" "
	for _, tc := range []struct{ name, repo, wantSource, wantRepo, token string }{
		{"default repo", "Org/Project", "mirror", "Org/Project", rand.Text()},
		{"empty repo", "", "mirror", "org/project", rand.Text()},
		{"custom repo", "another/project", "github", "another/project", rand.Text()},
		{"legacy token matching part of default URL", "another/project", "github", "another/project", "latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := tc.token
			blob, err := protectUpdateToken(token)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			file := filepath.Join(dir, updateConfigName)
			if err := writePreferenceJSON(file, ".fixture-*", map[string]any{
				"schema_version": 2, "repo": tc.repo, "protected_token": blob,
			}); err != nil {
				t.Fatal(err)
			}
			u := newAppUpdater(t.Context(), dir)
			defer u.Close()
			s := u.Snapshot()
			if s.State != "idle" || s.Source != tc.wantSource || s.MirrorURL != bakedMirror || s.DefaultMirrorURL != bakedMirror ||
				s.Repo != tc.wantRepo || !s.HasToken || u.config.Token != token || u.config.Source != map[string]string{"mirror": "auto", "github": "github"}[tc.wantSource] {
				t.Fatalf("unexpected v2 settings: %+v", s)
			}
			mirror, customURL := "mirror", "https://updates.example.com/nightly/windows.json"
			if err := u.setConfig(updateConfigChange{Source: &mirror, MirrorURL: &customURL}); err != nil {
				t.Fatal(err)
			}
			if s := u.Snapshot(); s.Source != mirror || s.MirrorURL != customURL || s.Repo != tc.wantRepo || !s.HasToken || u.config.Token != token {
				t.Fatalf("unexpected mirror settings: %+v", s)
			}
			github := "github"
			if err := u.setConfig(updateConfigChange{Source: &github}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(file)
			var disk storedUpdateConfig
			if err != nil || strings.Contains(string(data), token) ||
				decodeSettings(data, &disk, "schema_version", "source", "mirror_url", "repo", "protected_token") != nil ||
				disk.Version != 4 || !disk.AutoCheck || !disk.AutoDownload || disk.Source != github || disk.MirrorURL != customURL || disk.Repo != tc.repo || disk.ProtectedToken == "" {
				t.Fatal("expected v4 settings with a protected GitHub token")
			}
			v := newAppUpdater(t.Context(), dir)
			defer v.Close()
			if s := v.Snapshot(); s.State != "idle" || s.Source != github || s.MirrorURL != customURL || s.Repo != tc.wantRepo || !s.HasToken || v.config.Token != token {
				t.Fatalf("unexpected reloaded GitHub settings: %+v", s)
			}
			if err := v.setConfig(updateConfigChange{Source: &mirror, ClearToken: true}); err != nil {
				t.Fatal(err)
			}
			if s := v.Snapshot(); s.Source != mirror || s.HasToken || s.Repo != tc.wantRepo || s.MirrorURL != customURL || v.config.Token != "" {
				t.Fatalf("unexpected settings after clearing GitHub token: %+v", s)
			}
		})
	}
}

func TestUpdateMirrorConfigSharedMigration(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows DPAPI fixture")
	}
	originalRepo, originalMirror := defaultUpdateRepo, defaultUpdateMirror
	t.Cleanup(func() { defaultUpdateRepo, defaultUpdateMirror = originalRepo, originalMirror })
	defaultUpdateRepo, defaultUpdateMirror = "trusted/project", "https://updates.example.com/latest.json"
	shared := t.TempDir()
	privateFile := filepath.Join(t.TempDir(), updateConfigName)
	legacyFile := filepath.Join(shared, updateConfigName)
	token := rand.Text()
	if err := writePreferenceJSON(legacyFile, ".fixture-*", map[string]string{
		"repo": "other/project", "token": token,
		"source": "github", "mirror_url": "https://other.example/latest.json",
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadUpdateConfig(privateFile, shared)
	if err != nil || cfg.effectiveSource() != "mirror" || cfg.effectiveMirrorURL() != defaultUpdateMirror ||
		cfg.Source != "auto" || cfg.MirrorURL != "" || cfg.Repo != defaultUpdateRepo || cfg.Token != token {
		t.Fatal("shared migration imported a source override or lost the token")
	}
	for _, file := range []string{privateFile, legacyFile} {
		data, err := os.ReadFile(file)
		if err != nil || strings.Contains(string(data), token) {
			t.Fatal("shared migration failed to scrub the plaintext token")
		}
	}
}

func TestUpdateMirrorURLValidation(t *testing.T) {
	for _, raw := range []string{"", "https://updates.example.com/latest.json", "https://updates.example.com:443/stable/windows.json"} {
		if !validMirrorURL(raw) {
			t.Errorf("rejected mirror URL %q", raw)
		}
	}
	for _, raw := range []string{
		"http://updates.example.com/latest.json", "https:/latest.json", "https://updates.example.com/", "https://updates.example.com/latest.txt",
		"https://user@updates.example.com/latest.json", "https://updates.example.com/latest.json?ref=1", "https://updates.example.com/latest.json?",
		"https://updates.example.com/latest.json#fragment", "https://updates.example.com/latest.json#",
		"https://updates.example.com/stable/../latest.json", "https://updates.example.com/stable/%2e%2e/latest.json",
		"https://updates.example.com/stable//latest.json", "https://updates.example.com/stable\\latest.json",
		"https://updates.example.com/stable%5clatest.json", "https://updates.example.com/" + strings.Repeat("a", 512) + ".json",
	} {
		if validMirrorURL(raw) {
			t.Errorf("accepted invalid mirror URL %q", raw)
		}
	}
	cfg := updateConfig{Source: "mirror", MirrorURL: "https://updates.example.com/private-test-token/latest.json", Token: "private-test-token"}
	if cfg.valid() {
		t.Fatal("accepted a mirror URL containing the GitHub token")
	}
}

const setupName = "LandRemote-Setup-1.2.3-x64.exe"
const setupBody = "synthetic installer bytes"

func TestUpdateCheck(t *testing.T) {
	for _, tc := range []struct{ tag, installer, sums, state, contains string }{
		{"0.0.1", "", "", "up_to_date", "当前已是最新版本"},
		{"v1.2.3", setupName, "SHA256SUMS.txt", "available", "发现新版本"},
		{"v1.2.3", setupName, "SHA256SUMS.txt.bak", "error", "SHA256SUMS.txt"},
		{"v1.2.3", "LandRemote-Setup-arm64.exe", "SHA256SUMS.txt", "error", "x64"},
		{"v1.2.3", "LandRemote-Setup-../test.exe", "SHA256SUMS.txt", "error", "x64"},
		{"../../1.0.0", setupName, "SHA256SUMS.txt", "error", "版本号"},
	} {
		t.Run(tc.state+tc.contains, func(t *testing.T) {
			u := testUpdater(t)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("unexpected auth")
				}
				json.NewEncoder(w).Encode(githubRelease{Tag: tc.tag, Name: "test", URL: "https://github.com/org/project/releases/tag/v1.2.3", Body: strings.Repeat("测", 9000), Assets: []releaseAsset{{Name: tc.installer, Size: 123}, {Name: tc.sums}}})
			}))
			defer srv.Close()
			u.apiBase, u.client = srv.URL, srv.Client()
			if err := u.SetConfig("org/project", "", false); err != nil {
				t.Fatal(err)
			}
			err := checkUpdate(t, u)
			s := u.Snapshot()
			if (err != nil) != (tc.state == "error") || s.State != tc.state || !strings.Contains(s.Message, tc.contains) || s.CheckedAt == "" {
				t.Fatal(err, s.State, s.Message)
			}
			if tc.state == "available" && (s.AssetSize != 123 || s.LatestVersion != tc.tag || s.ReleaseURL == "" || s.ReleaseName != "test" || len(s.ReleaseNotes) != 16383 || !utf8.ValidString(s.ReleaseNotes)) {
				t.Fatal("release metadata")
			}
		})
	}
}

func TestUpdateHTTPSAndRedaction(t *testing.T) {
	u := testUpdater(t)
	token := rand.Text()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "http://example.invalid/"+token, 302)
		case "/forbidden":
			http.Error(w, token, 403)
		default:
			json.NewEncoder(w).Encode(githubRelease{Tag: "v1.0.0", Body: token})
		}
	}))
	defer srv.Close()
	u.apiBase, u.client = srv.URL, srv.Client()
	for _, raw := range []string{"http://example.invalid", "https://example.invalid/" + token, srv.URL + "/redirect", srv.URL + "/forbidden"} {
		if _, err := u.get(t.Context(), raw, "application/json", token); err == nil || strings.Contains(err.Error(), token) {
			t.Fatal("unsafe request or error")
		}
	}
	if err := u.SetConfig("org/project", token, false); err != nil {
		t.Fatal(err)
	}
	if err := checkUpdate(t, u); err == nil || strings.Contains(err.Error(), token) {
		t.Fatal("reflected token")
	}
	b, _ := json.Marshal(u.Snapshot())
	if strings.Contains(string(b), token) {
		t.Fatal("snapshot leaked token")
	}
}

func TestUpdateChecksums(t *testing.T) {
	hash := sha256.Sum256([]byte(setupBody))
	line := fmt.Sprintf("%X *%s", hash, setupName)
	if got, err := parseUpdateChecksum([]byte(line+"\r\n"), setupName); err != nil || got != hash {
		t.Fatal(err)
	}
	for _, s := range []string{"", line + ".bak", line + "\n" + line, "z" + line[1:], line[1:], strings.Replace(line, " *", " ", 1)} {
		if _, err := parseUpdateChecksum([]byte(s), setupName); err == nil {
			t.Error("invalid sum accepted")
		}
	}
	if _, err := readUpdateData(strings.NewReader(strings.Repeat("a", (256<<10)+1)), 256<<10); err == nil {
		t.Error("oversized checksums accepted")
	}
}

func serveUpdateFixture(t *testing.T, u *appUpdater, token string, body func(http.ResponseWriter, *http.Request)) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	u.apiBase, u.client = srv.URL, srv.Client()
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Error("redirect leaked credentials")
		}
		body(w, r)
	}))
	t.Cleanup(cdn.Close)
	// Route the approved CDN hostname to our second isolated TLS server.
	transport := u.client.Transport
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "release-assets.githubusercontent.com" {
			r = r.Clone(r.Context())
			dest, _ := url.Parse(cdn.URL)
			r.URL.Host = dest.Host
		}
		return transport.RoundTrip(r)
	})
	check := func(r *http.Request, accept string) {
		t.Helper()
		auth := ""
		if token != "" {
			auth = "Bearer " + token
		}
		if r.Header.Get("Authorization") != auth || r.Header.Get("Accept") != accept || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.Header.Get("User-Agent") != "LandRemote/"+currentAppVersion() {
			t.Error("wrong GitHub headers")
		}
	}
	mux.HandleFunc("/repos/org/project/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		check(r, "application/vnd.github+json")
		json.NewEncoder(w).Encode(githubRelease{Tag: "v1.2.3", Assets: []releaseAsset{
			{Name: setupName, Size: int64(len(setupBody)), URL: srv.URL + "/api/setup", BrowserURL: srv.URL + "/public/setup"},
			{Name: "SHA256SUMS.txt", URL: srv.URL + "/api/sums", BrowserURL: srv.URL + "/public/sums"},
		}})
	})
	prefix := "/public/"
	if token != "" {
		prefix = "/api/"
	}
	mux.HandleFunc(prefix+"sums", func(w http.ResponseWriter, r *http.Request) {
		check(r, "application/octet-stream")
		fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)
	})
	mux.HandleFunc(prefix+"setup", func(w http.ResponseWriter, r *http.Request) {
		check(r, "application/octet-stream")
		if token == "" {
			body(w, r) // public fixture serves the installer directly
			return
		}
		http.Redirect(w, r, "https://release-assets.githubusercontent.com/file", 302)
	})
}

func waitUpdate(t *testing.T, u *appUpdater, predicate func(desktopUpdateStatus) bool) desktopUpdateStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := u.Snapshot()
		if predicate(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s %s", s.State, s.Message)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUpdateDownloadApply(t *testing.T) {
	for _, mode := range []string{"private", "public", "mismatch", "tamper", "cancel", "missing"} {
		t.Run(mode, func(t *testing.T) {
			u := testUpdater(t)
			token := rand.Text()
			if mode == "public" {
				token = ""
			}
			resume := make(chan struct{})
			serveUpdateFixture(t, u, token, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, setupBody[:5])
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-resume:
				}
				if mode == "mismatch" {
					fmt.Fprint(w, strings.Repeat("x", len(setupBody)-5))
				} else {
					fmt.Fprint(w, setupBody[5:])
				}
			})
			defer u.Close()
			if u.Apply() == nil || u.StartDownload() == nil {
				t.Fatal("not ready")
			}
			if u.SetConfig("org/project", token, false) != nil || checkUpdate(t, u) != nil || u.Snapshot().AssetName != setupName || u.StartDownload() != nil {
				t.Fatal(u.Snapshot().Message)
			}
			waitUpdate(t, u, func(s desktopUpdateStatus) bool {
				return s.State == "downloading" && s.DownloadedBytes == 5 && s.Progress > 0 && s.Progress < 100
			})
			if checkUpdate(t, u) == nil || u.StartDownload() == nil || u.SetConfig("", "", true) == nil || u.Apply() == nil {
				t.Fatal("concurrent mutation")
			}
			if mode == "cancel" {
				u.Close()
			}
			close(resume)
			s := waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State != "downloading" })
			path := u.verifiedPath
			if err := filepath.WalkDir(u.tempDir, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if strings.Contains(d.Name(), ".part-") || !d.IsDir() && p != path {
					t.Errorf("unexpected staging file: %s", d.Name())
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "mismatch" || mode == "cancel" {
				if s.State != "error" || mode == "mismatch" && s.Message != hashFailure {
					t.Fatal(s)
				}
				if path != "" {
					t.Fatal("published bad file")
				}
				return
			}
			if s.State != "ready" || s.Progress != 100 || s.DownloadedBytes != int64(len(setupBody)) {
				t.Fatal(s)
			}
			if err := checkUpdate(t, u); err != nil {
				t.Fatal(err)
			}
			if after := u.Snapshot(); after.State != "ready" || after.DownloadID != s.DownloadID ||
				after.DownloadSource != s.DownloadSource || u.verifiedPath != path || u.stable.transient == nil {
				t.Fatal("lost the verified manual installer on recheck", after)
			}
			if mode == "public" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := checkUpdate(t, u); err != nil || u.Snapshot().State != "available" {
					t.Fatal("missing manual installer still ready", err)
				}
				if after := runRangeDownload(t, u); after.State != "ready" || after.DownloadID == s.DownloadID {
					t.Fatal("failed to recover manual installer", after)
				}
				path = u.verifiedPath
			}
			if mode == "tamper" || mode == "missing" {
				var err error
				if mode == "tamper" {
					err = os.WriteFile(path, []byte("changed"), 0600)
				} else {
					err = os.Remove(path)
				}
				if err != nil || u.Apply() == nil || u.Snapshot().State != "error" {
					t.Fatal("accepted changed file", err)
				}
				return
			}
			called := false
			u.launch = func(p string) error { called = p == path; return nil }
			if u.Apply() != nil || !called || u.Snapshot().State != "applying" || u.Apply() == nil {
				t.Fatal("apply")
			}
		})
	}
}

func TestUpdateFullRequestsRejectPartial(t *testing.T) {
	u := testUpdater(t)
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "" {
			t.Error("unexpected range request")
		}
		return &http.Response{StatusCode: http.StatusPartialContent, Body: http.NoBody}, nil
	})
	cfg := updateConfig{Repo: "org/project"}
	if _, err := u.latest(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "206") {
		t.Fatal("partial metadata accepted", err)
	}
	if _, err := u.asset(t.Context(), cfg, releaseAsset{ID: 1, Name: "SHA256SUMS.txt"}); err == nil || !strings.Contains(err.Error(), "206") {
		t.Fatal("partial checksum file accepted", err)
	}
}

func TestUpdateMirrorRejectsUnsafeAssetRequests(t *testing.T) {
	u := testUpdater(t)
	failOnRequest := &http.Client{Transport: updateRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("unsafe target reached the transport")
		return nil, errors.New("unexpected request")
	})}
	u.client, u.mirrorClient = failOnRequest, failOnRequest
	cfg := updateConfig{Source: "mirror", MirrorURL: "https://updates.example.com/latest.json", Token: rangeToken}
	for _, asset := range []releaseAsset{
		{ID: 42, BrowserURL: "https://evil.example/releases/installer.exe"},
		{URL: "https://github.com/releases/installer.exe"},
		{BrowserURL: "https://updates.example.com:443/releases/installer.exe"},
		{URL: "http://updates.example.com/releases/installer.exe"},
		{BrowserURL: "https://user@updates.example.com/releases/installer.exe"},
		{BrowserURL: "https://updates.example.com/release/installer.exe"},
		{BrowserURL: "https://updates.example.com/releases/../installer.exe"},
		{BrowserURL: "https://updates.example.com/releases/%2e%2e/installer.exe"},
		{BrowserURL: "https://updates.example.com/releases/path%5cinstaller.exe"},
		{BrowserURL: "https://updates.example.com/releases/" + rangeToken + "/installer.exe"},
		{BrowserURL: "https://updates.example.com/releases/private%2dtest-token/installer.exe"},
	} {
		res, err := u.asset(t.Context(), cfg, asset)
		if res != nil {
			res.Body.Close()
		}
		if err == nil || strings.Contains(err.Error(), cfg.Token) {
			t.Error("accepted an invalid URL or exposed the GitHub token")
		}
	}
	res, transient, err := u.requestOnce(t.Context(), updateRequest{
		raw: "https://updates.example.com/latest.json", accept: "application/json",
		token: cfg.Token, mirrorHost: "updates.example.com",
	})
	if res != nil {
		res.Body.Close()
	}
	if err == nil || transient || strings.Contains(err.Error(), cfg.Token) {
		t.Fatal("mirror request accepted or exposed a GitHub credential")
	}
}

func TestUpdateMirrorHTTPErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := testUpdater(t)
		cfg := updateConfig{Source: "mirror", MirrorURL: "https://updates.example.com/latest.json", Token: rangeToken}
		for _, tc := range []struct {
			code int
			want string
		}{
			{http.StatusUnauthorized, "镜像更新源请求失败（HTTP 401）"},
			{http.StatusForbidden, "镜像更新源请求失败（HTTP 403）"},
			{http.StatusTooManyRequests, "镜像更新源请求受限（HTTP 429），请在 3 秒后重试"},
			{http.StatusBadGateway, "镜像更新源暂不可用（HTTP 502），请稍后重试"},
			{http.StatusServiceUnavailable, "镜像更新源暂不可用（HTTP 503），请稍后重试"},
		} {
			u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				checkMirrorHeaders(t, r)
				res := rangeResponse(tc.code, cfg.Token)
				if tc.code == http.StatusTooManyRequests {
					res.Header.Set("Retry-After", "3")
				}
				return res, nil
			})
			_, metadataErr := u.latest(t.Context(), cfg)
			_, assetErr := u.asset(t.Context(), cfg, releaseAsset{BrowserURL: "https://updates.example.com/releases/v1.2.3/SHA256SUMS.txt"})
			if metadataErr == nil || metadataErr.Error() != tc.want || assetErr == nil || assetErr.Error() != tc.want {
				t.Errorf("HTTP %d: metadata error %v, asset error %v, want %q", tc.code, metadataErr, assetErr, tc.want)
			}
		}
	})
}

func TestUpdateRedirectLimit(t *testing.T) {
	u := testUpdater(t)
	calls := 0
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/loop"}}, Body: http.NoBody}, nil
	})
	if _, err := u.get(t.Context(), "https://user:secret@api.github.com", "", ""); err == nil || calls != 0 {
		t.Fatal("accepted embedded credentials")
	}
	if _, err := u.get(t.Context(), u.apiBase, "", ""); !errors.Is(err, errUpdateRedirect) || calls != 2 {
		t.Fatal("redirect loop", calls, err)
	}
}

type updateRoundTrip func(*http.Request) (*http.Response, error)

func (f updateRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpdateReleaseBinding(t *testing.T) {
	for _, tc := range []struct {
		tag, name string
		extra     string
		state     string
	}{
		{"v1.2.3", setupName, "", "up_to_date"},
		{"1.2.3+other", setupName, "", "up_to_date"},
		{"1.1.9", setupName, "", "up_to_date"},
		{"v2.0.0", setupName, "", "error"},
		{"v2.0.0", "LandRemote-Setup-v2.0.0-x64.exe", "", "error"},
		{"v2.0.0", "LandRemote-Setup-2.0.0-x64.exe", "SHA256SUMS.txt", "error"},
		{"v2.0.0", "LandRemote-Setup-2.0.0-x64.exe", "LandRemote-Setup-2.0.0-x64.exe", "error"},
		{"v2.0.0+build.2", "LandRemote-Setup-2.0.0+build.2-x64.exe", "", "available"},
	} {
		s := desktopUpdateStatus{CurrentVersion: "1.2.3+build", Repo: "org/project"}
		r := githubRelease{Tag: tc.tag, Name: strings.Repeat("名", 200), URL: "https://github.com/org/project/../other", Assets: []releaseAsset{{Name: tc.name, Size: 1}, {Name: "SHA256SUMS.txt"}}}
		if tc.extra != "" {
			r.Assets = append(r.Assets, releaseAsset{Name: tc.extra})
		}
		_, _, _, err := describeRelease(&s, r, false)
		if err != nil {
			s.State = "error"
		}
		if s.State != tc.state || s.ReleaseURL != "" || len(s.ReleaseName) > 256 || !utf8.ValidString(s.ReleaseName) {
			t.Error(tc, s.State)
		}
	}
}

func TestUpdateReleaseSignaturePolicy(t *testing.T) {
	const officialMirror = "https://updates.example.com/latest.json"
	for _, tc := range []struct {
		name, key, repo, mirror string
		cfg                     updateConfig
		want                    bool
	}{
		{"unkeyed official fails closed", "  ", "org/project", officialMirror, updateConfig{}, true},
		{"default source", "key", "org/project", officialMirror, updateConfig{}, true},
		{"default mirror", "key", "", " " + officialMirror, updateConfig{Source: "mirror", MirrorURL: "https://UPDATES.EXAMPLE.COM/latest.json"}, true},
		{"different path", "key", "", officialMirror, updateConfig{Source: "mirror", MirrorURL: "https://updates.example.com/Latest.json"}, false},
		{"third-party mirror", "key", "", officialMirror, updateConfig{Source: "mirror", MirrorURL: "https://other.example/latest.json"}, false},
		{"no baked mirror", "key", "", " ", updateConfig{Source: "mirror", MirrorURL: officialMirror}, true},
		{"default GitHub", "key", " org/project ", officialMirror, updateConfig{Source: "github", Repo: "Org/Project"}, true},
		{"third-party GitHub", "key", "org/project", officialMirror, updateConfig{Repo: "fork/project"}, false},
		{"no baked repo", "key", " ", "", updateConfig{Source: "github", Repo: "org/project"}, true},
		{"unknown source", "key", "", "", updateConfig{Source: "other"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, repo, mirror := defaultUpdatePublicKey, defaultUpdateRepo, defaultUpdateMirror
			t.Cleanup(func() { defaultUpdatePublicKey, defaultUpdateRepo, defaultUpdateMirror = key, repo, mirror })
			defaultUpdatePublicKey, defaultUpdateRepo, defaultUpdateMirror = tc.key, tc.repo, tc.mirror
			if got := tc.cfg.requiresReleaseSignature(); got != tc.want {
				t.Fatalf("requiresReleaseSignature() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdateReleaseSignatureMetadata(t *testing.T) {
	key := defaultUpdatePublicKey
	t.Cleanup(func() { defaultUpdatePublicKey = key })
	validKey := releasesig.FormatPublicKey(make(ed25519.PublicKey, ed25519.PublicKeySize))
	for _, tc := range []struct {
		name, key string
		sigs      []releaseAsset
		wantErr   string
	}{
		{"invalid key", "malformed", nil, "内置发布公钥无效，已中止更新"},
		{"missing", validKey, nil, "新版本缺少 SHA256SUMS.txt.sig 发布签名，已中止更新"},
		{"wrong case", validKey, []releaseAsset{{Name: "SHA256SUMS.TXT.SIG"}}, "SHA256SUMS.txt.sig"},
		{"duplicate", validKey, []releaseAsset{{Name: "SHA256SUMS.txt.sig"}, {Name: "SHA256SUMS.txt.sig"}}, "SHA256SUMS.txt.sig"},
		{"negative size", validKey, []releaseAsset{{Name: "SHA256SUMS.txt.sig", Size: -1}}, "SHA256SUMS.txt.sig"},
		{"oversize", validKey, []releaseAsset{{Name: "SHA256SUMS.txt.sig", Size: releasesig.MaxSignatureFileSize + 1}}, "SHA256SUMS.txt.sig"},
		{"valid", validKey, []releaseAsset{{Name: "SHA256SUMS.txt.sig", Size: releasesig.MaxSignatureFileSize}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultUpdatePublicKey = tc.key
			status := desktopUpdateStatus{CurrentVersion: "1.0.0"}
			assets := append([]releaseAsset{{Name: setupName, Size: 1}, {Name: "SHA256SUMS.txt"}}, tc.sigs...)
			_, _, sig, err := describeRelease(&status, githubRelease{Tag: "v1.2.3", Assets: assets}, true)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || sig != tc.sigs[0] || status.State != "available" {
				t.Fatalf("signature asset = %+v, state = %q, error = %v", sig, status.State, err)
			}
		})
	}
}

func TestUpdateSignedReleaseDownload(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, mirror := defaultUpdatePublicKey, defaultUpdateMirror
	t.Cleanup(func() { defaultUpdatePublicKey, defaultUpdateMirror = key, mirror })
	const host = "https://updates.example.com"
	const metadataPath = "/latest.json"
	const sumsPath = "/releases/v1.2.3/SHA256SUMS.txt"
	const sigPath = sumsPath + ".sig"
	const installerPath = "/releases/v1.2.3/" + setupName
	defaultUpdatePublicKey = releasesig.FormatPublicKey(pub)
	defaultUpdateMirror = host + metadataPath
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)
	now := time.Date(2026, time.December, 21, 0, 0, 0, 0, time.UTC)
	goodSig, _, err := releasesig.SignSums(priv, "1.2.3", []byte(sums), now)
	if err != nil {
		t.Fatal(err)
	}
	otherSig, _, err := releasesig.SignSums(priv, "1.2.4", []byte(sums), now)
	if err != nil {
		t.Fatal(err)
	}
	const failed = "发布签名校验失败，已中止更新"
	for _, tc := range []struct {
		name, sums, sig, installer string
		sigStatus                  int
		wantInstaller              bool
		wantErr                    string
	}{
		{"valid", sums, string(goodSig), setupBody, http.StatusOK, true, ""},
		{"tampered manifest", "invalid checksum", string(goodSig), setupBody, http.StatusOK, false, failed},
		{"wrong version", sums, string(otherSig), setupBody, http.StatusOK, false, failed},
		{"malformed signature", sums, "{}", setupBody, http.StatusOK, false, failed},
		{"oversize signature body", sums, strings.Repeat(" ", releasesig.MaxSignatureFileSize+1), setupBody, http.StatusOK, false, failed},
		{"missing signature body", sums, "", setupBody, http.StatusNotFound, false, failed},
		{"tampered installer", sums, string(goodSig), strings.Repeat("x", len(setupBody)), http.StatusOK, true, hashFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := testUpdater(t)
			u.resetLocked(updateConfig{Source: "mirror"})
			metadata, err := json.Marshal(githubRelease{Tag: "v1.2.3", Assets: []releaseAsset{
				{Name: setupName, Size: int64(len(setupBody)), BrowserURL: host + installerPath},
				{Name: "SHA256SUMS.txt", BrowserURL: host + sumsPath},
				{Name: "SHA256SUMS.txt.sig", Size: int64(len(goodSig)), BrowserURL: host + sigPath},
			}})
			if err != nil {
				t.Fatal(err)
			}
			var requests []string
			u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				p := r.URL.Path
				requests = append(requests, p)
				switch p {
				case metadataPath:
					return rangeResponse(http.StatusOK, string(metadata)), nil
				case sumsPath:
					return rangeResponse(http.StatusOK, tc.sums), nil
				case sigPath:
					return rangeResponse(tc.sigStatus, tc.sig), nil
				case installerPath:
					return rangeResponse(http.StatusOK, tc.installer), nil
				}
				return nil, fmt.Errorf("unexpected request to %s", p)
			})
			checkErr := checkUpdate(t, u)
			if tc.wantInstaller {
				if checkErr != nil || !u.Snapshot().SignatureVerified || u.StartDownload() != nil {
					t.Fatal("expected verified release at check", checkErr, u.Snapshot())
				}
			} else if checkErr == nil || u.StartDownload() == nil {
				t.Fatal("invalid manifest passed check")
			}
			status := waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State != "downloading" })
			if tc.wantErr == "" {
				if status.State != "ready" || !status.SignatureVerified || status.SecurityCritical {
					t.Fatalf("signed release failed: %+v", status)
				}
			} else if status.State != "error" || status.Message != tc.wantErr || u.Apply() == nil {
				t.Fatalf("expected update to refuse installation with %q, got %+v", tc.wantErr, status)
			}
			want := []string{metadataPath, sumsPath, sigPath}
			if tc.wantInstaller {
				want = append(want, installerPath)
			}
			if !slices.Equal(requests, want) {
				t.Fatalf("requested %v, want %v", requests, want)
			}
		})
	}
}

func TestUpdateHTTPClient(t *testing.T) {
	defaults := http.DefaultTransport.(*http.Transport)
	tls, header := defaults.TLSHandshakeTimeout, defaults.ResponseHeaderTimeout
	u := testUpdater(t)
	transport := u.client.Transport.(*http.Transport)
	if u.client == http.DefaultClient || transport == defaults || defaults.TLSHandshakeTimeout != tls ||
		defaults.ResponseHeaderTimeout != header || transport.TLSHandshakeTimeout != 15*time.Second ||
		transport.ResponseHeaderTimeout != 20*time.Second || transport.Proxy == nil {
		t.Fatal("unexpected updater transport or changed HTTP defaults")
	}
}

func TestUpdateNetworkRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cause        error
		wantAttempts int
	}{
		{"timeout", os.ErrDeadlineExceeded, 2},
		{"wrapped timeout", fmt.Errorf("proxy: %w", os.ErrDeadlineExceeded), 2},
		{"deadline with live parent", context.DeadlineExceeded, 2},
		{"reset", syscall.ECONNRESET, 2},
		{"Windows reset", syscall.Errno(10054), 2},
		{"unexpected EOF", io.ErrUnexpectedEOF, 2},
		{"cancelled", context.Canceled, 1},
		{"redirect", errUpdateRedirect, 1},
		{"permanent", errors.New("private proxy details"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				u := testUpdater(t)
				attempts := 0
				u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
					attempts++
					if attempts == 1 {
						return nil, tc.cause
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})
				start := time.Now()
				res, err := u.get(t.Context(), u.apiBase, "application/json", "")
				if res != nil {
					res.Body.Close()
				}
				if attempts != tc.wantAttempts || (err == nil) != (tc.wantAttempts == 2) ||
					time.Since(start) != time.Duration(tc.wantAttempts-1)*250*time.Millisecond {
					t.Fatalf("attempts = %d, elapsed = %v, err = %v", attempts, time.Since(start), err)
				}
				if err != nil && strings.Contains(err.Error(), "private proxy details") {
					t.Fatal("raw network error exposed")
				}
			})
		})
	}
}

func TestUpdateCheckDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := testUpdater(t)
		u.config.Repo = "org/project"
		u.config.Source = "github"
		attempts := 0
		u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			attempts++
			<-r.Context().Done()
			return nil, io.ErrUnexpectedEOF
		})
		start := time.Now()
		if err := u.StartCheck(); err != nil {
			t.Fatal(err)
		}
		u.workers.Wait()
		if time.Since(start) != 30*time.Second || attempts != 1 || !strings.Contains(u.Snapshot().Message, "超时") {
			t.Fatalf("elapsed = %v, attempts = %d, message = %s", time.Since(start), attempts, u.Snapshot().Message)
		}
	})
}

func TestUpdateHTTPErrors(t *testing.T) {
	synctest.Test(t, testUpdateHTTPErrors)
}

func testUpdateHTTPErrors(t *testing.T) {
	token := rand.Text()
	for _, tc := range []struct {
		code                 int
		header, value, match string
		attempts             int
	}{
		{401, "", "", "过期", 1}, {403, "", "", "权限", 1}, {403, "X-RateLimit-Remaining", "0", "受限", 1},
		{404, "", "", "未找到", 1}, {429, "Retry-After", "12", "12 秒", 1},
		{500, "", "", "500", 3}, {502, "", "", "502", 3}, {503, "", "", "503", 3}, {200, "", "", "解析", 1},
	} {
		u := testUpdater(t)
		n := 0
		u.client = &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			n++
			h := http.Header{}
			if tc.header != "" {
				h.Set(tc.header, tc.value)
			}
			return &http.Response{StatusCode: tc.code, Header: h, Body: io.NopCloser(strings.NewReader(token))}, nil
		})}
		_, err := u.latest(t.Context(), updateConfig{Repo: "org/project", Token: token})
		if n != tc.attempts || err == nil || !strings.Contains(err.Error(), tc.match) || strings.Contains(err.Error(), token) {
			t.Errorf("HTTP %d attempts %d or unsafe response", tc.code, n)
		}
	}
	for cause, match := range map[error]string{context.DeadlineExceeded: "超时", syscall.ECONNRESET: "重置", errors.New(token): "连接"} {
		u := testUpdater(t)
		u.client = &http.Client{Transport: updateRoundTrip(func(*http.Request) (*http.Response, error) { return nil, cause })}
		start := time.Now()
		_, err := u.get(t.Context(), u.apiBase+"/asset?sig="+token, "", token)
		if cause == syscall.ECONNRESET && time.Since(start) != 750*time.Millisecond {
			t.Error("expected two retries after 250 ms and 500 ms")
		}
		if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), match) {
			t.Error("unsafe network error")
		}
	}
}

func TestUpdateAssetRedirectChain(t *testing.T) {
	token := rand.Text()
	for _, target := range []string{"", "https://api.github.com.evil.test", "https://sub.api.github.com", "http://github.com", "https://github.com:123", "https://user@github.com"} {
		u := testUpdater(t)
		hops := []string{"https://api.github.com/repos/org/project/releases/assets/42"}
		if target == "" {
			hops = append(hops, "https://github.com/asset", "https://release-assets.githubusercontent.com/file?sig="+token, "https://objects.githubusercontent.com/file", "https://api.github.com/final")
		} else {
			hops = append(hops, target)
		}
		i := 0
		u.client = &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			if i >= len(hops) || r.URL.String() != hops[i] || r.Referer() != "" || (r.Header.Get("Authorization") != "") != (i == 0) {
				t.Fatal("unsafe redirect or asset URL")
			}
			i++
			res := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
			if i < len(hops) {
				res.StatusCode = 302
				res.Header.Set("Location", hops[i])
			}
			return res, nil
		})}
		res, err := u.asset(t.Context(), updateConfig{Repo: "org/project", Token: token}, releaseAsset{ID: 42, URL: "https://evil.test"})
		if res != nil {
			res.Body.Close()
		}
		if target == "" && (err != nil || i != len(hops)) || target != "" && (err == nil || i != 1 || strings.Contains(err.Error(), token)) {
			t.Error("unexpected redirect outcome", i)
		}
	}
}

func TestUpdaterConcurrentClose(t *testing.T) {
	u := testUpdater(t)
	if err := u.SetConfig("org/project", "", false); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	u.client = &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	if err := u.StartCheck(); err != nil {
		t.Fatal(err)
	}
	<-entered
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if u.StartCheck() == nil || u.StartDownload() == nil || u.SetConfig("x/y", "", true) == nil || u.Apply() == nil {
				t.Error("mutation while busy or closed")
			}
			u.Snapshot()
		})
		wg.Go(u.Close)
	}
	wg.Wait()
	if u.Snapshot().State != "error" {
		t.Fatal("stale worker result")
	}
}

func TestApplyCancelRetry(t *testing.T) {
	u := testUpdater(t)
	u.status.State = "ready"
	u.verifiedPath = filepath.Join(u.tempDir, setupName)
	u.expected = sha256.Sum256([]byte(setupBody))
	if err := os.WriteFile(u.verifiedPath, []byte(setupBody), 0600); err != nil {
		t.Fatal(err)
	}
	u.launch = func(string) error {
		if u.Snapshot().State != "applying" || u.Apply() == nil || u.StartCheck() == nil || u.StartDownload() == nil || u.SetConfig("", "", true) == nil {
			t.Fatal("apply not serialized")
		}
		return errInstallCancelled
	}
	if !errors.Is(u.Apply(), errInstallCancelled) || u.Snapshot().State != "ready" {
		t.Fatal("cancel lost artifact")
	}
	u.launch = func(string) error { return nil }
	if err := u.Apply(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateMirrorLatestContractFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/mirror-latest-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	// Decode the producer's extra fields separately from the updater's view.
	var metadata struct {
		RepoPublic    *bool  `json:"repo_public"`
		SHA256        string `json:"sha256"`
		InstallerName string `json:"installer_name"`
		InstallerSize int64  `json:"installer_size"`
		PublishedAt   string `json:"published_at"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.RepoPublic == nil || *metadata.RepoPublic || len(metadata.SHA256) != 64 ||
		metadata.InstallerName != "LandRemote-Setup-0.1.16-x64.exe" || metadata.InstallerSize <= 0 || metadata.PublishedAt == "" {
		t.Fatalf("unexpected mirror metadata: %+v", metadata)
	}
	var release githubRelease
	if err := json.Unmarshal(data, &release); err != nil {
		t.Fatal(err)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mirror, key, version := defaultUpdateMirror, defaultUpdatePublicKey, appVersion
	t.Cleanup(func() { defaultUpdateMirror, defaultUpdatePublicKey, appVersion = mirror, key, version })
	defaultUpdateMirror = "https://mirror.example.invalid/latest.json"
	defaultUpdatePublicKey = releasesig.FormatPublicKey(pub)
	appVersion = "0.1.15"
	manifest := fmt.Sprintf("%s  %s\n", metadata.SHA256, metadata.InstallerName)
	signature, _, err := releasesig.SignSums(priv, release.Tag, []byte(manifest), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	u := testUpdater(t)
	u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			switch r.URL.String() {
			case release.Assets[1].URL:
				return rangeResponse(200, manifest), nil
			case release.Assets[2].URL:
				return rangeResponse(200, string(signature)), nil
			}
		}
		if r.Method != http.MethodGet || r.URL.String() != defaultUpdateMirror {
			return nil, fmt.Errorf("unexpected mirror request: %s %s", r.Method, r.URL)
		}
		return rangeResponse(http.StatusOK, string(data)), nil
	})
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	s := u.Snapshot()
	// LatestVersion preserves the producer's tag, including its leading v.
	if s.Source != "mirror" || s.State != "available" || s.LatestVersion != "v0.1.16" ||
		strings.TrimPrefix(s.LatestVersion, "v") != "0.1.16" || s.ReleaseURL != "" || s.AssetSize != metadata.InstallerSize {
		t.Fatalf("unexpected mirror update: %+v", s)
	}

	status := desktopUpdateStatus{CurrentVersion: appVersion, Source: "mirror"}
	installer, sums, sig, err := describeRelease(&status, release, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(release.Assets) != 3 || installer.Name != metadata.InstallerName ||
		sums.Name != "SHA256SUMS.txt" || sig.Name != "SHA256SUMS.txt.sig" {
		t.Fatalf("unexpected mirror assets: %+v, %+v, %+v", installer, sums, sig)
	}
	release.Assets = slices.DeleteFunc(release.Assets, func(a releaseAsset) bool { return a.Name == sig.Name })
	if _, _, _, err := describeRelease(&status, release, u.config.requiresReleaseSignature()); !errors.Is(err, errUpdateMissingSignature) {
		t.Fatalf("unsigned mirror release: got %v, want %v", err, errUpdateMissingSignature)
	}
}

// Supply only signed mirror fixtures. The controller must retain its own
// evidence when transport state changes between checks.
func serveVerifiedMirror(u *appUpdater, r *verifiedRelease, installer func(*http.Request) *http.Response) {
	u.mirrorClient.Transport = updateRoundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case defaultUpdateMirror:
			metadata := githubRelease{Tag: r.Tag, Assets: []releaseAsset{
				r.Installer, {Name: "SHA256SUMS.txt"}, {Name: "SHA256SUMS.txt.sig"},
			}}
			for i, a := range metadata.Assets {
				metadata.Assets[i].BrowserURL = "https://" + req.Host + "/releases/" + r.Tag + "/" + a.Name
			}
			data, err := json.Marshal(metadata)
			return rangeResponse(200, string(data)), err
		default:
			switch filepath.Base(req.URL.Path) {
			case r.Installer.Name:
				return installer(req), nil
			case "SHA256SUMS.txt":
				return rangeResponse(200, string(r.Sums)), nil
			case "SHA256SUMS.txt.sig":
				return rangeResponse(200, string(r.Signature)), nil
			}
		}
		return nil, errors.New("unexpected mirror request")
	})
}

func TestUpdateStableRecheckAndRestore(t *testing.T) {
	f := signedTestCache(t)
	u := testUpdater(t)
	r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
	serveVerifiedMirror(u, r, func(*http.Request) *http.Response { return rangeResponse(200, setupBody) })
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	if s := runRangeDownload(t, u); s.State != "ready" || !s.SecurityCritical || s.ReleaseID != r.ReleaseID {
		t.Fatal(s)
	}
	initialPath := u.verifiedPath
	// Stall approval to observe the revalidation guard deterministically.
	unlock, err := u.cache.tryLock(0, true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start, err := u.startCheck()
	if err != nil || start.State != "ready" || !start.CheckingInBackground || start.ReleaseID != r.ReleaseID {
		t.Fatal(start, err)
	}
	waitUpdate(t, u, func(s DesktopUpdateStatus) bool { return s.Revalidating })
	if _, _, _, ok := u.PreparedInstaller(); ok || u.Apply() == nil {
		t.Fatal("install allowed during revalidation")
	}
	unlock()
	u.workers.Wait()
	if s := u.Snapshot(); s.State != "ready" || s.CheckingInBackground || s.Revalidating || u.verifiedPath != initialPath || u.stable.Cache == nil {
		t.Fatal(s)
	}
	u.mirrorClient.Transport = updateRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	if path, _, _, ok := u.PreparedInstaller(); !ok || path != initialPath {
		t.Fatal("lost valid cache on failed check")
	}
	lower := f.release(t, f.mirror, "v1.2.2", setupBody, true)
	u.mu.Lock()
	u.probes.publicDisabled = true
	u.mu.Unlock()
	serveVerifiedMirror(u, lower, nil)
	if err := checkUpdate(t, u); err != nil || u.Snapshot().ReleaseID != r.ReleaseID || u.Snapshot().State != "ready" || !u.probes.publicDisabled {
		t.Fatal("downgrade", err, u.Snapshot())
	}
	dir := filepath.Dir(u.path)
	u.Close()
	reopened := newAppUpdater(t.Context(), dir)
	defer reopened.Close()
	if s := reopened.Snapshot(); s.State != "idle" || s.Revalidating || s.AutoCheckEffective || s.AutoDownloadEffective {
		t.Fatal("unnegotiated updater activated", s)
	}
	bridge := desktopBridge{updater: reopened, updateNegotiated: true}
	bridge.startUpdateScheduler()
	reopened.workers.Wait()
	if s := reopened.Snapshot(); s.State != "ready" || !s.SecurityCritical || s.ReleaseID != r.ReleaseID || s.OperationOrigin != "recovery" || !s.SignatureVerified || s.DownloadSource != "" || s.DownloadID != "" {
		t.Fatal("offline restore", s)
	}
	conflict := f.release(t, f.mirror, r.Tag, "different bytes", true)
	serveVerifiedMirror(reopened, conflict, nil)
	if checkUpdate(t, reopened) == nil || !reopened.stable.frozen || reopened.Snapshot().ReleaseID != r.ReleaseID {
		t.Fatal("conflict not frozen", reopened.Snapshot())
	}
	if _, _, _, ok := reopened.PreparedInstaller(); ok || reopened.Apply() == nil {
		t.Fatal("submitted conflicting installer")
	}
}

func TestUpdateStaleDownloadCannotReplaceNewReady(t *testing.T) {
	f := signedTestCache(t)
	u := testUpdater(t)
	r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
	entered, leave := make(chan struct{}), make(chan struct{})
	releaseOld := sync.OnceFunc(func() { close(leave) })
	defer releaseOld()
	var first sync.Once
	serveVerifiedMirror(u, r, func(req *http.Request) *http.Response {
		isOld := false
		first.Do(func() { isOld = true })
		if isOld {
			close(entered)
			<-req.Context().Done()
			<-leave
		}
		return rangeResponse(200, setupBody)
	})
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	one, err := u.startDownload(r.ReleaseID, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no installer request")
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = u.cancelDownload(one.DownloadID) }()
	waitUpdate(t, u, func(s DesktopUpdateStatus) bool { return s.State == "available" })
	two, err := u.startDownload(r.ReleaseID, true)
	if err != nil || one.DownloadID == two.DownloadID {
		t.Fatal(two, err)
	}
	if _, err := u.cancelDownload(one.DownloadID); err == nil {
		t.Fatal("accepted stale cancellation")
	}
	s := waitUpdate(t, u, func(s DesktopUpdateStatus) bool { return s.State != "downloading" })
	if s.State != "ready" || s.DownloadID != two.DownloadID {
		t.Fatal(s)
	}
	releaseOld()
	<-done
	u.workers.Wait()
	if u.Snapshot() != s {
		t.Fatal("old worker overwrote the new result")
	}
	if _, _, _, ok := u.PreparedInstaller(); !ok {
		t.Fatal("published release was removed")
	}
	if contents, err := os.ReadDir(u.tempDir); err != nil || len(contents) != 0 {
		t.Fatal("staging not cleaned", err)
	}
}

func TestUpdateLogRedactionAndRotation(t *testing.T) {
	u := testUpdater(t)
	path := filepath.Join(u.cache.root, "update.log")
	for range 2 {
		if err := os.WriteFile(path, []byte(strings.Repeat("{}\n", maxUpdateLog/3)), 0600); err != nil {
			t.Fatal(err)
		}
		op := &updateOperation{Origin: originManual, Kind: "check", started: time.Now(), ID: rangeToken}
		u.mu.Lock()
		u.logUpdate(op, rangeToken, "check", &updateFailure{Kind: "rate-limit", Stage: "metadata", Source: rangeToken, HTTPStatus: 429, RetryAt: time.Now().Add(time.Minute), cause: errors.New("https://example.test/" + rangeToken)})
		u.mu.Unlock()
		u.workers.Wait()
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > maxUpdateLog || strings.Contains(string(raw), rangeToken) || !strings.HasSuffix(string(raw), "\n") {
			t.Fatal("unsafe log", err)
		}
		fields, err := qtFields(raw, "utc", "operation", "origin", "source", "stage", "failureKind", "httpStatus", "retryDelaySeconds", "durationMs")
		if err != nil || len(fields) != 9 || string(fields["httpStatus"]) != "429" {
			t.Fatal("wrong log schema", err, string(raw))
		}
		info, err := os.Stat(path + ".1")
		if err != nil || info.Size() > maxUpdateLog {
			t.Fatal("missing bounded rotation", err)
		}
	}
}

func TestUpdateOperationGuard(t *testing.T) {
	signedSourceFixture(t)
	u := testUpdater(t)
	u.capabilities.automation, u.capabilities.download = true, true
	u.mu.Lock()
	defer u.mu.Unlock()
	op := u.beginLocked("download", originAutomatic, time.Minute)
	defer u.finish(op)
	defer u.detachLocked()
	if !u.currentLocked(op) {
		t.Fatal("missing initial admission")
	}
	for _, mutate := range []func(*updateOperation){
		func(c *updateOperation) { c.SourceRev++ },
		func(c *updateOperation) { c.Generation++ },
		func(c *updateOperation) { c.AutoRev++ },
	} {
		copy := *op
		mutate(&copy)
		u.current = &copy
		if u.currentLocked(&copy) {
			t.Fatal("accepted stale worker")
		}
	}
	u.current = op
	other := *op
	if u.currentLocked(&other) {
		t.Fatal("accepted a different worker with the same generation")
	}
	u.config.AutoDownload = false
	u.config.revision = "off"
	u.snapshotLocked()
	u.config.AutoDownload = true
	u.config.revision = "on"
	if u.currentLocked(op) {
		t.Fatal("old admission survived disable and re-enable")
	}
}

func TestUpdateAutoFullFallbackPreservesEvidence(t *testing.T) {
	for _, mode := range []string{"public-hash", "mirror-hash", "oversized-probe"} {
		t.Run(mode, func(t *testing.T) {
			preferPublic := mode == "public-hash"
			f := signedTestCache(t)
			u := testUpdater(t)
			r := f.release(t, f.mirror, "v1.2.3", setupBody, true)
			release := *r
			release.PublicAllowed = true
			release.Installer.BrowserURL = "https://updates.example.invalid/releases/v1.2.3/" + setupName
			if err := u.cache.approve(t.Context(), &release); err != nil {
				t.Fatal(err)
			}
			u.stable.Release = &release
			u.status.State, u.status.ReleaseID, u.status.LatestVersion = "available", r.ReleaseID, r.Tag
			u.status.AssetName, u.status.AssetSize = setupName, r.Installer.Size
			u.status.SignatureVerified, u.status.SecurityCritical = true, true
			if preferPublic {
				u.probes.targets = u.probeTargetsLocked()
				u.probes.expires = time.Now().Add(probeTTL)
				u.probes.github = sourceProbeSnapshot{State: "ok", LatencyMs: 180}
				u.probes.mirror = sourceProbeSnapshot{State: "ok", LatencyMs: 420}
			}
			var calls []string
			var firstDeadline time.Time
			transport := updateRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Host)
				if req.Header.Get("Range") != rangeProbe || req.Header.Get("Authorization") != "" {
					t.Error("unexpected request")
				}
				deadline, ok := req.Context().Deadline()
				if !ok {
					t.Error("missing source deadline")
				}
				if len(calls) == 1 {
					firstDeadline = deadline
					if mode == "oversized-probe" {
						res := rangeResponse(206, "xx")
						res.Header.Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(setupBody)))
						res.ContentLength = -1
						return res, nil
					}
					return rangeResponse(200, strings.Repeat("x", len(setupBody))), nil
				}
				if deadline.Sub(firstDeadline) < 3*time.Minute || u.Snapshot().DownloadedBytes != 0 {
					t.Error("no fresh fallback budget")
				}
				return rangeResponse(200, setupBody), nil
			})
			u.mirrorClient.Transport, u.client.Transport = transport, transport
			s := runRangeDownload(t, u)
			want := []string{"updates.example.invalid", "github.com"}
			if preferPublic {
				slices.Reverse(want)
			}
			if s.State != "ready" || s.ReleaseID != r.ReleaseID || !slices.Equal(calls, want) {
				t.Fatal(s, calls)
			}
		})
	}
}
