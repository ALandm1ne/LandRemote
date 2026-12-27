package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUpdateInstallerFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		err         error
		kind, stage string
		fallback    bool
	}{
		{errInstallerHash, "integrity", "installer", true},
		{errRangeInvalid, "invalid", "range", true},
		{errUpdateWrite, "cache", "installer", false},
		{context.Canceled, "cancelled", "installer", false},
		{context.DeadlineExceeded, "timeout", "installer", true},
		{errUpdateRedirect, "redirect", "installer", false},
	} {
		err := installerFailure(tc.err, "mirror")
		var f *updateFailure
		if !errors.As(err, &f) || f.Kind != tc.kind || f.Source != "mirror" || f.Stage != tc.stage || shouldFallback(err) != tc.fallback {
			t.Fatalf("incorrect transfer classification for %v: %+v", tc.err, f)
		}
	}
}

func TestUpdateFailureCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := testUpdater(t)
		const base = "https://mirror.example"
		cfg := updateConfig{Source: "mirror", MirrorURL: base + "/latest.json", Token: rangeToken}
		req := mirrorRequest(cfg, base+"/releases/installer", "application/octet-stream", true)
		req.byteRange = "bytes=1-2"
		req.stage = "range"
		calls := 0
		start := time.Now()
		u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			checkMirrorHeaders(t, r)
			if calls == 1 {
				res := rangeResponse(429, rangeToken)
				res.Header.Set("Retry-After", start.Add(7*time.Second).UTC().Format(http.TimeFormat))
				return res, nil
			}
			if time.Since(start) != 7*time.Second {
				t.Error("worker ignored endpoint cooldown", time.Since(start))
			}
			return rangeResponse(200, "{}"), nil
		})
		res, _, err := u.requestOnce(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		f := res.failure
		if f == nil || f.Source != "mirror" || f.Stage != "range" || f.HTTPStatus != 429 || f.Kind != "rate-limit" || !f.Fallback || !f.Retryable ||
			f.RetryAt.Sub(start) != 7*time.Second || res.Header.Get("Retry-After") == "" || strings.Contains(f.Error(), rangeToken) {
			t.Fatalf("missing or unsafe failure %+v", f)
		}
		// Different paths, worker contexts and request types share one clock.
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_, err = u.fetch(ctx, mirrorRequest(cfg, cfg.MirrorURL, "application/json", false))
		if !errors.As(err, &f) || f.Kind != "timeout" || calls != 1 {
			t.Fatal(err, calls)
		}
		res, _, err = u.requestOnce(t.Context(), req)
		if err != nil || calls != 2 {
			t.Fatal(err, calls)
		}
		res.Body.Close()
	})
}

func TestUpdateFailureCooldownPrecedesBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := new(updateCooldowns)
		v, _ := url.Parse("https://api.github.com/example")
		reader, writer := io.Pipe()
		defer reader.Close()
		res := rangeResponse(429, "")
		res.Header.Set("Retry-After", "8")
		res.Body = reader
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.httpFailure(updateRequest{route: routeGitHubAPI}, v, res)
		}()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := c.wait(ctx, v)
		writer.Close()
		<-done
		if err == nil {
			t.Fatal("another worker bypassed the limit while the error body was stalled")
		}
	})
}

func TestUpdateFailurePrimaryAndSecondaryLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := testUpdater(t)
		n := 0
		u.client.Transport = updateRoundTrip(func(*http.Request) (*http.Response, error) {
			n++
			if n == 1 {
				res := rangeResponse(403, "")
				res.Header.Set("X-RateLimit-Remaining", "0")
				res.Header.Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Unix()+9))
				res.Header.Set("Retry-After", "3")
				return res, nil
			}
			res := rangeResponse(403, "secondary rate limit "+rangeToken)
			res.Header.Set("Retry-After", "1")
			return res, nil
		})
		start := time.Now()
		for i, want := range []time.Duration{9 * time.Second, time.Minute, 2 * time.Minute} {
			_, err := u.get(t.Context(), u.apiBase+"/metadata", "application/json", rangeToken)
			var failure *updateFailure
			if !errors.As(err, &failure) || failure.Kind != "rate-limit" || failure.Source != "github" || failure.Stage != "metadata" ||
				failure.HTTPStatus != 403 || !failure.Retryable || failure.RetryAt.Sub(start) != want ||
				time.Now() != start || n != i+1 || strings.Contains(failure.Error(), rangeToken) {
				t.Fatalf("round %d, got %+v, at %v", i, failure, time.Now())
			}
			start = failure.RetryAt
		}
	})
}

func TestUpdatePublicAssetRedirectAudit(t *testing.T) {
	old := defaultUpdateRepo
	defaultUpdateRepo = "org/project"
	t.Cleanup(func() { defaultUpdateRepo = old })
	good := "https://release-assets.githubusercontent.com/part?sig=redacted"
	for _, location := range []string{good, "https://api.github.com/repos/org/project/releases/latest", "https://github.com/other", "https://objects.githubusercontent.com.evil.test/file",
		"http://objects.githubusercontent.com/file", "https://user@objects.githubusercontent.com/file", "https://objects.githubusercontent.com/a/../file", "https://objects.githubusercontent.com/%2e%2e/file",
		"https://objects.githubusercontent.com/%252e%252e/file", "https://objects.githubusercontent.com/f%5cile", "https://objects.githubusercontent.com/f\\ile"} {
		t.Run(location, func(t *testing.T) {
			u := testUpdater(t)
			req := publicAssetRequest(publicAssetURL("v1.2.3", setupName))
			u.client.Jar, _ = cookiejar.New(nil)
			initial, _ := url.Parse(req.raw)
			u.client.Jar.SetCookies(initial, []*http.Cookie{{Name: "credential", Value: "synthetic", Path: "/"}})
			calls := 0
			u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				for _, header := range []string{"Authorization", "Referer", "Cookie", "X-GitHub-Api-Version"} {
					if len(r.Header.Values(header)) != 0 {
						t.Errorf("public asset received %s", header)
					}
				}
				if calls == 1 {
					return rangeRedirect(location), nil
				}
				if r.URL.String() != good {
					t.Error("unsafe redirect reached transport")
				}
				return rangeResponse(200, setupBody), nil
			})
			res, err := u.fetch(t.Context(), req)
			if res != nil {
				res.Body.Close()
			}
			if location == good {
				if err != nil || calls != 2 {
					t.Fatal(err, calls)
				}
			} else if !errors.Is(err, errUpdateRedirect) || calls != 1 {
				t.Fatal("not rejected at first hop", err, calls)
			}
		})
	}
}

func TestUpdateRouteChecksBeforeDial(t *testing.T) {
	old := defaultUpdateRepo
	defaultUpdateRepo = "org/project"
	t.Cleanup(func() { defaultUpdateRepo = old })
	u := testUpdater(t)
	valid := publicAssetURL("v1.2.3", setupName)
	u.client.Transport = updateRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("invalid request reached network")
		return nil, errors.New("unexpected")
	})
	for _, r := range []updateRequest{
		publicAssetRequest("https://objects.githubusercontent.com/file"),
		publicAssetRequest("https://github.com/org/project/releases/latest/download/" + setupName),
		publicAssetRequest(valid + "?token=x"),
		{route: routeGitHubPublicAsset, method: http.MethodPost, raw: valid},
		{route: routeGitHubPublicAsset, method: http.MethodGet, raw: valid, token: rangeToken},
		{route: routeGitHubAPI, method: http.MethodGet, raw: valid},
		{method: http.MethodGet, raw: u.apiBase},
		u.assetRequest(updateConfig{Source: "unknown"}, releaseAsset{ID: 42}),
	} {
		if _, _, err := u.requestOnce(t.Context(), r); err == nil {
			t.Error("invalid route accepted")
		}
	}
}

func TestUpdateRedirectDropsSameOriginAuth(t *testing.T) {
	u := testUpdater(t)
	calls := 0
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if r.Header.Get("Authorization") == "" {
				t.Error("missing first API token")
			}
			return rangeRedirect("/same"), nil
		}
		if r.Header.Get("Authorization") != "" || r.Referer() != "" {
			t.Error("redirect preserved credentials")
		}
		return rangeRedirect("/same"), nil
	})
	_, err := u.get(t.Context(), u.apiBase, "application/json", rangeToken)
	if !errors.Is(err, errUpdateRedirect) || calls != 2 {
		t.Fatal(err, calls)
	}
}

func TestUpdateNoPostCloseBackgroundDial(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		u := testUpdater(t)
		u.capabilities.automation = true
		ctx, stop := context.WithCancel(t.Context())
		work, release, err := u.admitAutomation(ctx, false)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		var attempts atomic.Int32
		var detached context.Context
		dial := guardUpdateDial(func(context.Context, string, string) (net.Conn, error) {
			attempts.Add(1)
			return nil, errors.New("unexpected dial")
		})
		u.mirrorClient.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			// The transport is permitted to defer a dial beyond request cancellation.
			detached = context.WithoutCancel(r.Context())
			return rangeResponse(200, "{}"), nil
		})
		cfg := updateConfig{Source: "mirror", MirrorURL: "https://mirror.example/latest.json"}
		res, err := u.fetch(work, mirrorRequest(cfg, cfg.MirrorURL, "application/json", false))
		if err != nil {
			stop()
			release()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			<-work.Done()
			res.Body.Close()
			release()
		}()
		if shutdown {
			u.Close()
		} else {
			stop()
		}
		<-done
		_, err = dial(detached, "tcp", "mirror.example:443")
		stop()
		if !errors.Is(err, context.Canceled) || attempts.Load() != 0 {
			t.Fatal("late background dial", err, attempts.Load())
		}
	}
}

func TestUpdateOfficialMirrorEffectivePort(t *testing.T) {
	old := defaultUpdateMirror
	t.Cleanup(func() { defaultUpdateMirror = old })
	defaultUpdateMirror = "https://mirror.example/Stable/latest.json"
	cfg := updateConfig{Source: "mirror", MirrorURL: "https://MIRROR.example:443/Stable/latest.json"}
	v, _ := url.Parse("https://mirror.example/releases/v1.2.3/" + setupName)
	if !mirrorRequest(cfg, v.String(), "application/octet-stream", true).approved(v, nil) {
		t.Fatal("rejected equivalent official mirror port")
	}
	v.Host += ":444"
	if mirrorRequest(cfg, v.String(), "application/octet-stream", true).approved(v, nil) {
		t.Fatal("accepted changed mirror asset port")
	}
}
