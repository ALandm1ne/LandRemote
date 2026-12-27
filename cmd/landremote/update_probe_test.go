package main

import (
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/releasesig"
)

func probeUpdater(t *testing.T) *appUpdater {
	t.Helper()
	oldRepo, oldMirror, oldPublic, oldKey := defaultUpdateRepo, defaultUpdateMirror, defaultUpdateRepoPublic, defaultUpdatePublicKey
	t.Cleanup(func() {
		defaultUpdateRepo, defaultUpdateMirror, defaultUpdateRepoPublic, defaultUpdatePublicKey = oldRepo, oldMirror, oldPublic, oldKey
	})
	defaultUpdateRepo, defaultUpdateMirror, defaultUpdateRepoPublic = "org/project", "https://mirror.example/latest.json", false
	defaultUpdatePublicKey = releasesig.FormatPublicKey(make(ed25519.PublicKey, ed25519.PublicKeySize))
	u := testUpdater(t)
	u.resetLocked(updateConfig{Source: "auto", Token: rangeToken, Repo: "ignored/other", MirrorURL: "https://other.invalid/latest.json"})
	u.probes.watching = true // drive the OS notification callback explicitly
	return u
}

func probeTarget() *verifiedRelease {
	return &verifiedRelease{Tag: "v1.2.3", Version: "1.2.3", ReleaseID: strings.Repeat("a", 64), PublicAllowed: true, Installer: releaseAsset{Name: setupName}}
}

func TestUpdateProbeRoundAndTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := probeUpdater(t)
		target := probeTarget()
		u.stable.Release = target
		u.status.State = "ready"
		gen := u.generation
		var mirror, github atomic.Int32
		u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			checkMirrorHeaders(t, r)
			if r.URL.String() != defaultUpdateMirror {
				t.Error("saved custom mirror used in auto")
			}
			mirror.Add(1)
			time.Sleep(900 * time.Millisecond)
			return rangeResponse(200, `{"tag_name":"v1.2.3"}`), nil
		})
		u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "HEAD" || r.URL.String() != publicAssetURL(target.Tag, setupName) || len(r.Header.Values("Authorization")) != 0 || r.Referer() != "" || r.Header.Get("Range") != "" {
				t.Error("unexpected GitHub probe")
			}
			github.Add(1)
			time.Sleep(300 * time.Millisecond)
			return rangeResponse(200, ""), nil
		})
		start := time.Now()
		initial, err := u.startProbe(false)
		if err != nil || initial.MirrorProbe.State != "probing" || initial.GitHubProbe.State != "probing" || initial.MirrorProbe.LatencyMs != -1 {
			t.Fatal(err, initial)
		}
		u.workers.Wait()
		got := u.Snapshot()
		if time.Since(start) != 900*time.Millisecond || got.MirrorProbe.Quality != "slow" || got.MirrorProbe.LatencyMs != 900 ||
			got.GitHubProbe.LatencyMs != 300 || got.GitHubProbe.Quality != "fast" || got.State != "ready" || u.generation != gen ||
			u.stable.Release != target || !u.preferGitHubLocked(target) {
			t.Fatal("probe did not run concurrently or altered primary state", got)
		}
		if _, err := time.Parse(time.RFC3339, got.GitHubProbe.CheckedAt); err != nil {
			t.Fatal(err)
		}
		time.Sleep(59 * time.Second)
		cached, err := u.startProbe(false)
		if err != nil || got != cached {
			t.Fatal("cache miss", err, cached)
		}
		time.Sleep(time.Second)
		if u.Snapshot().MirrorProbe.State != "unknown" || u.preferGitHubLocked(target) {
			t.Error("used expired result")
		}
		for _, manual := range []bool{false, true} {
			if _, err := u.startProbe(manual); err != nil {
				t.Fatal(err)
			}
			u.workers.Wait()
		}
		if mirror.Load() != 3 || github.Load() != 3 {
			t.Fatal("wrong request totals", mirror.Load(), github.Load())
		}
		next := probeTarget()
		next.Version = "1.2.4"
		u.stable.Release = next
		if u.Snapshot().GitHubProbe.State != "unknown" || u.preferGitHubLocked(next) {
			t.Fatal("used another target")
		}
		u.invalidateProbes()
		if u.Snapshot().MirrorProbe.State != "unknown" {
			t.Fatal("OS or resume invalidation ignored")
		}
	})
}

func TestUpdateProbeSelection(t *testing.T) {
	u := probeUpdater(t)
	target := probeTarget()
	u.stable.Release = target
	p := &u.probes
	p.targets = u.probeTargetsLocked()
	p.expires = time.Now().Add(probeTTL)
	for _, tc := range []struct {
		m, g   string
		ms, gs int64
		want   bool
	}{
		{"ok", "ok", 300, 201, false}, {"ok", "ok", 300, 200, true}, {"ok", "ok", 50, 700, false},
		{"failed", "ok", -1, 900, true}, {"ok", "failed", 100, -1, false}, {"unknown", "ok", -1, 100, false}, {"failed", "unsupported", -1, -1, false},
	} {
		p.mirror, p.github = probeState(tc.m), probeState(tc.g)
		p.mirror.LatencyMs, p.github.LatencyMs = tc.ms, tc.gs
		if u.preferGitHubLocked(target) != tc.want {
			t.Error(tc)
		}
	}
	for ms, want := range map[int64]string{-1: "unknown", 0: "fast", 300: "fast", 301: "normal", 800: "normal", 801: "slow", 5000: "slow"} {
		if got := probeQuality(ms); got != want {
			t.Error(ms, got, want)
		}
	}
}

func TestUpdateProbeNoEXEAndNoRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := probeUpdater(t)
		u.stable.Release = probeTarget()
		var mirror, github atomic.Int32
		u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			mirror.Add(1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		for _, status := range []int{405, 501} {
			u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				github.Add(1)
				if r.Method != "HEAD" {
					t.Error("probe attempted to download an installer")
				}
				return rangeResponse(status, ""), nil
			})
			start := time.Now()
			if _, err := u.startProbe(true); err != nil {
				t.Fatal(err)
			}
			u.workers.Wait()
			got := u.Snapshot()
			if time.Since(start) != sourceProbeTimeout || got.MirrorProbe.State != "failed" || got.MirrorProbe.Quality != "unavailable" ||
				got.GitHubProbe.State != "unsupported" || got.GitHubProbe.LatencyMs != -1 {
				t.Fatal(got)
			}
		}
		if mirror.Load() != 2 || github.Load() != 2 {
			t.Error("probe retried")
		}
	})
}

func TestUpdateProbePublicGate(t *testing.T) {
	u := probeUpdater(t)
	var requests atomic.Int32
	u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		return rangeResponse(200, "not json"), nil
	})
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		want := publicAssetURL("v"+strings.TrimPrefix(currentAppVersion(), "v"), updateInstallerName(currentAppVersion()))
		if r.Method != "HEAD" || r.URL.String() != want {
			t.Error("wrong installed version target")
		}
		return rangeResponse(200, ""), nil
	})
	for i := range 4 {
		switch i {
		case 1:
			defaultUpdateRepoPublic = true
		case 2:
			u.probes.publicDisabled = true
		case 3:
			u.probes.publicDisabled = false
			u.stable.Release = probeTarget()
			u.stable.Release.PublicAllowed = false
		}
		if _, err := u.startProbe(true); err != nil {
			t.Fatal(err)
		}
		u.workers.Wait()
		got := u.Snapshot()
		if got.MirrorProbe.State != "failed" || (got.GitHubProbe.State == "ok") != (i == 1) {
			t.Fatal(i, got)
		}
	}
	if requests.Load() != 1 {
		t.Fatal("guessed public repository", requests.Load())
	}
}

func TestUpdateProbeFreshTLS(t *testing.T) {
	u := probeUpdater(t)
	addrs := make(chan string, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkMirrorHeaders(t, r)
		addrs <- r.RemoteAddr
		io.WriteString(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer srv.Close()
	defaultUpdateMirror = srv.URL + "/latest.json"
	u.mirrorClient = srv.Client()
	for range 2 {
		if _, err := u.startProbe(true); err != nil {
			t.Fatal(err)
		}
		u.workers.Wait()
		if got := u.Snapshot().MirrorProbe; got.State != "ok" {
			t.Fatal(got)
		}
	}
	if <-addrs == <-addrs {
		t.Error("reused a previous TLS connection")
	}
}

func TestUpdateProbeMayDisableButNotAuthorizePublicAsset(t *testing.T) {
	u := probeUpdater(t)
	target := probeTarget()
	u.stable.Release = target
	var calls atomic.Int32
	var advertised atomic.Bool
	u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if advertised.Load() {
			return rangeResponse(200, `{"tag_name":"v1.2.3","repo_public":true}`), nil
		}
		return rangeResponse(200, `{"tag_name":"v1.2.3","repo_public":false}`), nil
	})
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return rangeResponse(200, ""), nil
	})
	for range 2 {
		if _, err := u.startProbe(true); err != nil {
			t.Fatal(err)
		}
		u.workers.Wait()
		if got := u.Snapshot(); got.GitHubProbe.State != "unknown" || got.MirrorProbe.State != "ok" || !u.probes.publicDisabled || !target.PublicAllowed || u.stable.Release != target || calls.Load() != 1 {
			t.Fatal("probe changed stable evidence or reopened public route", got, calls.Load())
		}
		advertised.Store(true)
	}
}

func TestUpdateProbeChangeCancelsStaleRound(t *testing.T) {
	u := probeUpdater(t)
	entered := make(chan struct{})
	u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, context.Canceled
	})
	if _, err := u.startProbe(true); err != nil {
		t.Fatal(err)
	}
	<-entered
	u.mu.Lock()
	u.resetLocked(updateConfig{Source: "github", Repo: "different/repo"})
	u.mu.Unlock()
	u.workers.Wait()
	if got := u.Snapshot(); got.MirrorProbe.State != "unknown" || got.GitHubProbe.State != "unknown" {
		t.Fatal("stale writeback", got)
	}
}
