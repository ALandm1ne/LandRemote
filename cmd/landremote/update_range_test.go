package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

const (
	rangeToken   = "private-test-token"
	rangeAPIPath = "/repos/org/project/releases/assets/42"
	rangeCDN     = "https://objects.githubusercontent.com/installer?sig=private-signature"
	rangeTag     = `"release-123"`
	rangeProbe   = "bytes=0-0"
)

func rangeResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1,
	}
}

func rangeRedirect(location string) *http.Response {
	res := rangeResponse(302, "")
	res.Header.Set("Location", location)
	return res
}

func rangeBounds(t *testing.T, r *http.Request) (int, int) {
	t.Helper()
	var a, b int
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); err != nil || a < 0 || a > b || b >= len(setupBody) {
		t.Error("invalid or missing range", r.Header.Get("Range"))
		return 0, 0
	}
	return a, b
}

func rangePartial(t *testing.T, r *http.Request) *http.Response {
	t.Helper()
	a, b := rangeBounds(t, r)
	res := rangeResponse(206, setupBody[a:b+1])
	res.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(setupBody)))
	res.Header.Set("ETag", rangeTag)
	return res
}

// Use an injected RoundTripper for deterministic retry and redirect scenarios.
// Real TLS fixtures below also exercise cancellation of blocked socket reads.
func rangeUpdater(t *testing.T, serve func(*http.Request) *http.Response) *appUpdater {
	t.Helper()
	u := testUpdater(t)
	u.resetLocked(updateConfig{Repo: "org/project", Token: rangeToken})
	u.downloadOptions.minParallelBytes, u.downloadOptions.segmentSize = 1, 7
	u.stable.Release = &verifiedRelease{Tag: "v1.2.3", Version: "1.2.3",
		Installer: releaseAsset{ID: 42, Name: setupName, Size: int64(len(setupBody))},
		SumsAsset: releaseAsset{ID: 43, Name: "SHA256SUMS.txt"}}
	u.status.LatestVersion = u.stable.Release.Tag
	u.status.State, u.status.AssetName, u.status.AssetSize = "available", setupName, u.stable.Release.Installer.Size
	u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/octet-stream" || r.Referer() != "" {
			t.Error("unsafe asset request")
		}
		if r.URL.Path == "/repos/org/project/releases/assets/43" {
			if r.Header.Get("Range") != "" || r.Header.Get("Authorization") != "Bearer "+rangeToken {
				t.Error("bad checksum request")
			}
			return rangeResponse(200, fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)), nil
		}
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("installer request must explicitly request identity")
		}
		if r.URL.Path == rangeAPIPath && r.Header.Get("Authorization") != "Bearer "+rangeToken {
			t.Error("missing API credential")
		}
		return serve(r), nil
	})
	return u
}

func runRangeDownload(t *testing.T, u *appUpdater) DesktopUpdateStatus {
	t.Helper()
	if err := u.StartDownload(); err != nil {
		t.Fatal(err)
	}
	u.workers.Wait()
	return u.Snapshot()
}

func checkRangeFiles(t *testing.T, u *appUpdater, ready bool) {
	t.Helper()
	if !ready && u.verifiedPath != "" {
		t.Fatal("published unverified installer")
	}
	if ready {
		data, err := os.ReadFile(u.verifiedPath)
		if err != nil || string(data) != setupBody || u.expected != sha256.Sum256(data) {
			t.Fatal("installer content or hash mismatch", err)
		}
	}
	err := filepath.WalkDir(u.tempDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && path != u.verifiedPath || !ready && strings.HasPrefix(d.Name(), "download-") {
			t.Error("staging artifact left behind", d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRangeFourWorkersOutOfOrder(t *testing.T) {
	u := testUpdater(t)
	u.downloadOptions.minParallelBytes, u.downloadOptions.segmentSize = 1, 7
	var active, peak, probes atomic.Int32
	barrier, first := make(chan struct{}), make(chan struct{})
	serveUpdateFixture(t, u, rangeToken, func(w http.ResponseWriter, r *http.Request) {
		a, b := rangeBounds(t, r)
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("missing identity")
		}
		if b == 0 {
			probes.Add(1)
		} else {
			if r.Header.Get("If-Range") != rangeTag {
				t.Error("missing strong If-Range")
			}
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			if n == 4 {
				close(barrier)
			}
			select {
			case <-r.Context().Done():
				return
			case <-barrier:
			}
			if a == 0 {
				select {
				case <-r.Context().Done():
					return
				case <-first:
				}
			}
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(setupBody)))
		w.Header().Set("ETag", rangeTag)
		w.WriteHeader(206)
		io.WriteString(w, setupBody[a:b+1])
	})
	defer u.Close()
	u.resetLocked(updateConfig{Repo: "org/project", Token: rangeToken})
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	if err := u.StartDownload(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-barrier:
	case <-time.After(5 * time.Second):
		t.Fatal("did not reach four simultaneous requests", u.Snapshot())
	}
	// Segment zero stays blocked until all later segments have been written.
	s := waitUpdate(t, u, func(s desktopUpdateStatus) bool {
		return s.DownloadedBytes == int64(len(setupBody)-7) && s.ActiveWorkers == 1
	})
	if peak.Load() != 4 || probes.Load() != 1 || s.DownloadMode != "parallel" || s.Progress >= 100 {
		t.Fatal("unexpected in-flight status", s)
	}
	close(first)
	u.workers.Wait()
	s = u.Snapshot()
	if s.State != "ready" || s.Progress != 100 || s.DownloadedBytes != int64(len(setupBody)) ||
		s.ActiveWorkers != 0 || s.BytesPerSecond != 0 || s.DownloadMode != "parallel" {
		t.Fatal(s)
	}
	checkRangeFiles(t, u, true)
}

func TestRangePrivateRedirects(t *testing.T) {
	for _, mode := range []string{"cdn", "back-to-api", "unapproved", "credentials", "downgrade"} {
		t.Run(mode, func(t *testing.T) {
			var api, segments atomic.Int32
			u := rangeUpdater(t, func(r *http.Request) *http.Response {
				probe := r.Header.Get("Range") == rangeProbe
				if r.URL.Path == rangeAPIPath {
					api.Add(1)
					if !probe {
						t.Error("worker revisited original API URL")
					}
					return rangeRedirect(rangeCDN)
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("token reattached after redirect")
				}
				switch r.URL.String() {
				case rangeCDN:
					if mode == "back-to-api" {
						if !probe {
							t.Error("worker did not use final target")
						}
						return rangeRedirect("https://api.github.com/final")
					}
					if !probe {
						switch mode {
						case "unapproved":
							return rangeRedirect("https://attacker.invalid/private-signature")
						case "credentials":
							return rangeRedirect("https://user:private-signature@github.com/")
						case "downgrade":
							return rangeRedirect("http://github.com/private-signature")
						}
					}
				case "https://api.github.com/final":
				default:
					t.Error("followed unapproved redirect")
					return rangeResponse(400, "")
				}
				if !probe {
					segments.Add(1)
					if r.Header.Get("If-Range") != rangeTag {
						t.Error("missing If-Range")
					}
				}
				return rangePartial(t, r)
			})
			s := runRangeDownload(t, u)
			data, _ := json.Marshal(s)
			if strings.Contains(string(data), "private-signature") || strings.Contains(string(data), rangeToken) || api.Load() != 1 {
				t.Fatal("sensitive status or repeated API requests")
			}
			success := mode == "cdn" || mode == "back-to-api"
			if success && (s.State != "ready" || segments.Load() != 4) ||
				!success && (s.State != "error" || s.Message != errUpdateRedirect.Error()) {
				t.Fatal(s)
			}
			checkRangeFiles(t, u, success)
		})
	}
}

func checkMirrorHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Method != http.MethodGet || r.UserAgent() != "LandRemote/"+currentAppVersion() ||
		len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-GitHub-Api-Version")) != 0 ||
		r.Referer() != "" {
		t.Error("missing updater headers or leaked credentials on mirror request")
	}
}

func TestUpdateMirrorRangeDownload(t *testing.T) {
	for _, mode := range []string{"parallel", "reflected-etag", "fallback", "metadata-redirect", "checksum-redirect", "probe-redirect", "worker-redirect", "worker-secret-redirect", "worker-error", "fallback-redirect"} {
		t.Run(mode, func(t *testing.T) {
			u := testUpdater(t)
			if u.mirrorClient.Transport.(*http.Transport).Proxy != nil {
				t.Fatal("default mirror client uses a proxy")
			}
			u.client.Transport = updateRoundTrip(func(*http.Request) (*http.Response, error) {
				t.Error("mirror request used the GitHub client")
				return nil, fmt.Errorf("unexpected GitHub transport use")
			})
			u.downloadOptions.minParallelBytes, u.downloadOptions.segmentSize = 1, 7
			var manifest, checksum, probe, segments, full, outside atomic.Int32
			other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				outside.Add(1)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer other.Close()

			const (
				installerPath = "/releases/v1.2.3/" + setupName
				sumsPath      = "/releases/v1.2.3/SHA256SUMS.txt"
				resolvedPath  = "/releases/stable/" + setupName
			)
			tag, ifRange := rangeTag, rangeTag
			if mode == "reflected-etag" {
				tag, ifRange = fmt.Sprintf("%q", rangeToken), ""
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checkMirrorHeaders(t, r)
				if r.URL.Path == "/latest.json" || r.URL.Path == "/stable/windows.json" {
					if r.Header.Get("Accept") != "application/json" {
						t.Error("missing manifest Accept header")
					}
				} else if r.Header.Get("Accept") != "application/octet-stream" {
					t.Error("missing asset Accept header")
				}
				switch r.URL.Path {
				case "/latest.json":
					if mode == "metadata-redirect" {
						http.Redirect(w, r, other.URL+"/latest.json", http.StatusFound)
						return
					}
					http.Redirect(w, r, "/stable/windows.json", http.StatusFound)
				case "/stable/windows.json":
					manifest.Add(1)
					base := "https://" + r.Host
					release := githubRelease{Tag: "v1.2.3", Name: "Mirror release", Body: "Mirror notes", Assets: []releaseAsset{
						{Name: setupName, Size: int64(len(setupBody)), BrowserURL: base + installerPath, URL: other.URL + installerPath},
						{Name: "SHA256SUMS.txt", URL: base + sumsPath},
					}}
					if err := json.NewEncoder(w).Encode(release); err != nil {
						t.Error(err)
					}
				case sumsPath:
					checksum.Add(1)
					if mode == "checksum-redirect" {
						http.Redirect(w, r, other.URL+sumsPath, http.StatusFound)
						return
					}
					fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)
				case installerPath:
					http.Redirect(w, r, resolvedPath, http.StatusFound)
				case resolvedPath:
					if checksum.Load() != 1 {
						t.Error("installer requested before the checksum")
					}
					switch r.Header.Get("Range") {
					case rangeProbe:
						probe.Add(1)
						if mode == "probe-redirect" {
							http.Redirect(w, r, other.URL+resolvedPath, http.StatusFound)
							return
						}
					case "":
						full.Add(1)
						if r.Header.Get("If-Range") != "" {
							t.Error("single stream retained If-Range")
						}
						if mode == "fallback-redirect" {
							http.Redirect(w, r, other.URL+resolvedPath, http.StatusFound)
							return
						}
					default:
						segments.Add(1)
						if r.Header.Get("If-Range") != ifRange {
							t.Error("unexpected mirror installer If-Range")
						}
						if mode == "worker-redirect" {
							http.Redirect(w, r, other.URL+resolvedPath, http.StatusFound)
							return
						}
						if mode == "worker-secret-redirect" {
							http.Redirect(w, r, "/releases/private%2dtest-token/"+setupName, http.StatusFound)
							return
						}
						if mode == "worker-error" {
							http.Error(w, rangeToken, http.StatusForbidden)
							return
						}
						if mode == "fallback" || mode == "fallback-redirect" {
							io.WriteString(w, "unstable segment representation")
							return
						}
					}
					w.Header().Set("ETag", tag)
					http.ServeContent(w, r, setupName, time.Time{}, strings.NewReader(setupBody))
				default:
					t.Errorf("unexpected mirror path %q", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			defer u.Close()
			u.mirrorClient = srv.Client()
			url := srv.URL + "/latest.json"
			u.resetLocked(updateConfig{Source: "mirror", MirrorURL: url, Repo: "private/project", Token: rangeToken})

			err := checkUpdate(t, u)
			if mode == "metadata-redirect" {
				if err == nil || err.Error() != errUpdateRedirect.Error() || manifest.Load() != 0 || outside.Load() != 0 {
					t.Fatalf("unexpected metadata redirect result: %v", err)
				}
				return
			}
			if s := u.Snapshot(); err != nil || s.State != "available" || s.Source != "mirror" || s.MirrorURL != url ||
				!s.HasToken || s.ReleaseURL != "" || s.ReleaseNotes != "Mirror notes" || s.ReleaseName != "Mirror release" || s.AssetName != setupName {
				t.Fatalf("unexpected mirror release: %+v (%v)", s, err)
			}
			s := runRangeDownload(t, u)
			if manifest.Load() != 1 || checksum.Load() != 1 || outside.Load() != 0 {
				t.Fatalf("unexpected metadata/checksum/cross-origin request counts: %d/%d/%d", manifest.Load(), checksum.Load(), outside.Load())
			}
			if mode == "worker-error" {
				if s.State != "error" || !strings.Contains(s.Message, "镜像更新源") || !strings.Contains(s.Message, "403") ||
					strings.Contains(s.Message, "GitHub") || strings.Contains(s.Message, rangeToken) || probe.Load() != 1 {
					t.Fatalf("unexpected mirror worker error: %+v", s)
				}
				checkRangeFiles(t, u, false)
				return
			}
			if strings.HasSuffix(mode, "-redirect") {
				if s.State != "error" || s.Message != errUpdateRedirect.Error() {
					t.Fatalf("unexpected download redirect result: %+v", s)
				}
				checkRangeFiles(t, u, false)
				return
			}
			if s.State != "ready" || s.Progress != 100 || s.DownloadedBytes != int64(len(setupBody)) || probe.Load() != 1 ||
				(mode == "parallel" || mode == "reflected-etag") && (s.DownloadMode != "parallel" || segments.Load() != 4 || full.Load() != 0) ||
				mode == "fallback" && (s.DownloadMode != "single" || segments.Load() == 0 || full.Load() != 1) {
				t.Fatalf("unexpected download: %+v, probes=%d, segments=%d, streams=%d", s, probe.Load(), segments.Load(), full.Load())
			}
			checkRangeFiles(t, u, true)
		})
	}
}

func TestRangeStreamFallback(t *testing.T) {
	for _, mode := range []string{"200", "416", "missing", "unusable", "small", "mid-transfer", "partial-fallback"} {
		t.Run(mode, func(t *testing.T) {
			var probes, plain atomic.Int32
			u := rangeUpdater(t, func(r *http.Request) *http.Response {
				switch r.Header.Get("Range") {
				case rangeProbe:
					probes.Add(1)
					switch mode {
					case "200":
						return rangeResponse(200, setupBody)
					case "416", "partial-fallback":
						return rangeResponse(416, "")
					case "missing":
						return rangeResponse(206, "s")
					case "unusable":
						res := rangeResponse(206, "s")
						res.Header.Set("Content-Range", "bytes 0-0/*")
						return res
					}
				case "":
					plain.Add(1)
					if r.Header.Get("If-Range") != "" {
						t.Error("leaked If-Range")
					}
					if mode == "partial-fallback" {
						return rangeResponse(206, setupBody)
					}
					return rangeResponse(200, setupBody)
				case "bytes=7-13":
					if mode == "mid-transfer" {
						return rangeResponse(200, "must never be written")
					}
				}
				return rangePartial(t, r)
			})
			if mode == "small" {
				u.downloadOptions.minParallelBytes = 8 << 20
			}
			if mode == "200" || mode == "416" {
				u.stable.Release.Installer.Size = 0 // no metadata or Content-Length
			}
			if mode == "mid-transfer" {
				u.downloadOptions.workers = 1 // one complete segment on disk before the 200
			}
			s := runRangeDownload(t, u)
			if probes.Load() != 1 || mode == "200" && plain.Load() != 0 || mode != "200" && plain.Load() != 1 {
				t.Fatal("unexpected download count", probes.Load(), plain.Load())
			}
			if mode == "partial-fallback" {
				if s.State != "error" || !strings.Contains(s.Message, "206") {
					t.Fatal(s)
				}
				checkRangeFiles(t, u, false)
				return
			}
			if s.State != "ready" || s.DownloadMode != "single" || s.DownloadedBytes != int64(len(setupBody)) || s.Progress != 100 {
				t.Fatal(s)
			}
			checkRangeFiles(t, u, true)
		})
	}
}

func TestRangeProbeValidation(t *testing.T) {
	for _, tc := range []struct {
		name, cr, encoding, body string
		status                   int
		match                    string
	}{
		{"zero", "bytes 0-0/0", "", "s", 206, hashFailure},
		{"metadata", "bytes 0-0/26", "", "s", 206, hashFailure},
		{"416 metadata", "bytes */26", "", "", 416, hashFailure},
		{"too large", "bytes 0-0/2147483649", "", "s", 206, hashFailure},
		{"overflow", "bytes 0-0/18446744073709551616", "", "s", 206, hashFailure},
		{"empty", "bytes 0-0/25", "", "", 206, "分段"},
		{"excess", "bytes 0-0/25", "", "sy", 206, "过大"},
		{"compression", "bytes 0-0/25", "gzip", "s", 206, "分段"},
		{"unauthorized", "", "", "", 401, "令牌"},
		{"forbidden", "", "", "", 403, "权限"},
		{"short stream", "", "", setupBody[:20], 200, hashFailure},
		{"long stream", "", "", setupBody + "x", 200, hashFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			u := rangeUpdater(t, func(r *http.Request) *http.Response {
				calls.Add(1)
				res := rangeResponse(tc.status, tc.body)
				res.Header.Set("Content-Range", tc.cr)
				res.Header.Set("Content-Encoding", tc.encoding)
				return res
			})
			if tc.name == "too large" || tc.name == "overflow" {
				u.stable.Release.Installer.Size = 0
			}
			s := runRangeDownload(t, u)
			if s.State != "error" || !strings.Contains(s.Message, tc.match) || calls.Load() != 1 {
				t.Fatal(calls.Load(), s)
			}
			checkRangeFiles(t, u, false)
		})
	}
}

func TestRangeChecksumBeforeProbe(t *testing.T) {
	for _, mode := range []string{"malformed", "partial", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			u := rangeUpdater(t, nil)
			entered := make(chan struct{})
			u.client.Transport = updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/repos/org/project/releases/assets/43" || r.Header.Get("Range") != "" {
					t.Error("installer requested before validating checksum")
					return rangeResponse(400, ""), nil
				}
				close(entered)
				switch mode {
				case "partial":
					return rangeResponse(206, fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)), nil
				case "cancel":
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return rangeResponse(200, "not a checksum"), nil
				}
			})
			if err := u.StartDownload(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("checksum request not started")
			}
			if mode == "cancel" {
				if s := u.CancelDownload(); s.State != "available" || s.Message != "已取消下载" {
					t.Fatal(s)
				}
			} else {
				u.workers.Wait()
				if s := u.Snapshot(); s.State != "error" {
					t.Fatal(s)
				}
			}
			checkRangeFiles(t, u, false)
		})
	}
}

func TestRangeUnexpectedOKStopsOtherWorkers(t *testing.T) {
	var waiting, exited, full atomic.Int32
	barrier := make(chan struct{})
	u := rangeUpdater(t, func(r *http.Request) *http.Response {
		switch r.Header.Get("Range") {
		case rangeProbe:
			return rangePartial(t, r)
		case "":
			if exited.Load() != 3 {
				t.Error("fallback started before other requests exited")
			}
			full.Add(1)
			return rangeResponse(200, setupBody)
		case "bytes=14-20":
			select {
			case <-barrier:
			case <-r.Context().Done():
			}
			return rangeResponse(200, "wrong representation")
		default:
			if waiting.Add(1) == 3 {
				close(barrier)
			}
			<-r.Context().Done()
			exited.Add(1)
			return rangeResponse(503, "")
		}
	})
	if err := u.StartDownload(); err != nil {
		t.Fatal(err)
	}
	s := waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State != "downloading" })
	if full.Load() != 1 || s.State != "ready" || s.DownloadMode != "single" {
		t.Fatal(s)
	}
	checkRangeFiles(t, u, true)
}

func TestRangeInvalidSegment(t *testing.T) {
	for _, mode := range []string{"start", "end", "total", "duplicate", "overlong", "truncated", "encoded", "multipart", "etag", "hash", "api-403"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int32
				u := rangeUpdater(t, func(r *http.Request) *http.Response {
					res := rangePartial(t, r)
					if r.Header.Get("Range") != "bytes=7-13" {
						return res
					}
					attempts.Add(1)
					switch mode {
					case "start":
						res.Header.Set("Content-Range", "bytes 6-13/25")
					case "end":
						res.Header.Set("Content-Range", "bytes 7-14/25")
					case "total":
						res.Header.Set("Content-Range", "bytes 7-13/26")
					case "duplicate":
						res.Header.Add("Content-Range", "bytes 7-13/25")
					case "overlong":
						res.Body = io.NopCloser(strings.NewReader(setupBody[7:15]))
					case "truncated":
						res.Body = io.NopCloser(strings.NewReader(setupBody[7:13]))
					case "encoded":
						res.Header.Set("Content-Encoding", "gzip")
					case "multipart":
						res.Header.Set("Content-Type", "Multipart/ByteRanges; boundary=xxx")
					case "etag":
						res.Header.Set("ETag", `"changed"`)
					case "hash":
						res.Body = io.NopCloser(strings.NewReader("corrupt"))
					case "api-403":
						return rangeResponse(403, "sensitive error")
					}
					return res
				})
				s := runRangeDownload(t, u)
				want := int32(1)
				if mode == "truncated" {
					want = 4
				}
				if s.State != "error" || s.Progress > 99 || s.ActiveWorkers != 0 || attempts.Load() != want ||
					mode == "hash" && (s.Message != hashFailure || s.Progress != 99) ||
					mode == "api-403" && !strings.Contains(s.Message, "权限") {
					t.Fatal(attempts.Load(), s)
				}
				checkRangeFiles(t, u, false)
			})
		})
	}
}

func TestRangeRetryUniqueProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls [4]atomic.Int32
		last := make(chan struct{})
		u := rangeUpdater(t, func(r *http.Request) *http.Response {
			res := rangePartial(t, r)
			res.Header.Set("ETag", "W/"+rangeTag)
			if r.Header.Get("If-Range") != "" {
				t.Error("weak ETag used as If-Range")
			}
			if r.Header.Get("Range") == rangeProbe {
				return res
			}
			a, _ := rangeBounds(t, r)
			attempt := calls[a/7].Add(1)
			if a == 7 && attempt == 1 {
				res.Body = io.NopCloser(io.MultiReader(strings.NewReader(setupBody[7:12]), iotest.ErrReader(syscall.ECONNRESET)))
			}
			if a == 21 {
				select {
				case <-last:
				case <-r.Context().Done():
				}
			}
			return res
		})
		if err := u.StartDownload(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		s := u.Snapshot()
		if s.DownloadedBytes != 21 || s.Progress != 84 || s.ActiveWorkers != 1 || s.BytesPerSecond <= 0 {
			t.Fatal("retried bytes counted twice", s)
		}
		close(last)
		u.workers.Wait()
		s = u.Snapshot()
		if s.State != "ready" || s.DownloadedBytes != 25 || s.Progress != 100 {
			t.Fatal(s)
		}
		for i, want := range []int32{1, 2, 1, 1} {
			if calls[i].Load() != want {
				t.Error("segment attempts", i, calls[i].Load())
			}
		}
		checkRangeFiles(t, u, true)
	})
}

func TestRangeSignedURLRefresh(t *testing.T) {
	for _, mode := range []string{"expires", "always-expired", "refresh-denied", "refresh-stream"} {
		t.Run(mode, func(t *testing.T) {
			var api, expired, fresh atomic.Int32
			barrier := make(chan struct{})
			u := rangeUpdater(t, func(r *http.Request) *http.Response {
				if r.URL.Path == rangeAPIPath {
					n := api.Add(1)
					if r.Header.Get("Range") != rangeProbe {
						t.Error("expected fresh capability probe")
					}
					if n > 1 && mode == "refresh-denied" {
						return rangeResponse(401, "private-signature")
					}
					return rangeRedirect(fmt.Sprintf("%s&revision=%d", rangeCDN, n))
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("CDN received token")
				}
				if r.Header.Get("Range") == rangeProbe {
					if mode == "refresh-stream" && r.URL.Query().Get("revision") == "2" {
						return rangeResponse(200, setupBody)
					}
					return rangePartial(t, r)
				}
				if r.URL.Query().Get("revision") == "1" {
					if expired.Add(1) == 4 {
						close(barrier)
					}
					select {
					case <-barrier:
					case <-r.Context().Done():
					}
					return rangeResponse(403, "private-signature")
				}
				if mode == "always-expired" {
					return rangeResponse(401, "private-signature")
				}
				fresh.Add(1)
				return rangePartial(t, r)
			})
			if err := u.StartDownload(); err != nil {
				t.Fatal(err)
			}
			s := waitUpdate(t, u, func(s desktopUpdateStatus) bool { return s.State != "downloading" })
			want := int32(2)
			if mode == "always-expired" {
				want = 3
			}
			success := mode == "expires" || mode == "refresh-stream"
			if api.Load() != want || expired.Load() != 4 || strings.Contains(s.Message, "private-signature") ||
				mode == "expires" && fresh.Load() != 4 ||
				mode == "refresh-stream" && (s.DownloadMode != "single" || fresh.Load() != 0) ||
				success && s.State != "ready" || !success && s.State != "error" {
				t.Fatal("refresh counts", api.Load(), expired.Load(), fresh.Load(), s)
			}
			checkRangeFiles(t, u, success)
		})
	}
}

type stalledRangeBody struct{ ctx context.Context }

func (s stalledRangeBody) Read([]byte) (int, error) {
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}

func TestRangeTimeoutAndServerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		u := rangeUpdater(t, func(r *http.Request) *http.Response {
			res := rangePartial(t, r)
			if r.Header.Get("Range") == "bytes=0-6" {
				switch attempts.Add(1) {
				case 1:
					res.Body = io.NopCloser(io.MultiReader(strings.NewReader("s"), stalledRangeBody{r.Context()}))
				case 2, 3:
					return rangeResponse(503, "")
				}
			}
			return res
		})
		u.downloadOptions.readTimeout = 250 * time.Millisecond
		start := time.Now()
		s := runRangeDownload(t, u)
		if s.State != "ready" || attempts.Load() != 4 || time.Since(start) != 950*time.Millisecond {
			t.Fatal(attempts.Load(), time.Since(start), s)
		}
		checkRangeFiles(t, u, true)
	})
}

func TestRangeGlobalRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attempts atomic.Int32
		u := rangeUpdater(t, func(r *http.Request) *http.Response {
			switch r.Header.Get("Range") {
			case rangeProbe:
			case "bytes=0-6":
				if attempts.Add(1) == 1 {
					res := rangeResponse(429, "")
					res.Header.Set("Retry-After", "2")
					return res
				}
				if time.Since(start) < 2*time.Second {
					t.Error("retried rate-limited segment too early")
				}
			case "bytes=7-13":
				time.Sleep(300 * time.Millisecond)
			default:
				if time.Since(start) < 2*time.Second {
					t.Error("another worker ignored global pause")
				}
			}
			return rangePartial(t, r)
		})
		u.downloadOptions.workers = 2
		s := runRangeDownload(t, u)
		if s.State != "ready" || attempts.Load() != 2 {
			t.Fatal(attempts.Load(), s)
		}
	})
}

func TestRangeCancelAndClose(t *testing.T) {
	for _, mode := range []string{"cancel", "close"} {
		t.Run(mode, func(t *testing.T) {
			u := testUpdater(t)
			u.downloadOptions.minParallelBytes, u.downloadOptions.segmentSize = 1, 7
			var stall atomic.Bool
			stall.Store(true)
			var entered, exited atomic.Int32
			serveUpdateFixture(t, u, "", func(w http.ResponseWriter, r *http.Request) {
				a, b := rangeBounds(t, r)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(setupBody)))
				w.WriteHeader(206)
				if b > 0 && stall.Load() {
					io.WriteString(w, setupBody[a:a+1])
					w.(http.Flusher).Flush()
					entered.Add(1)
					<-r.Context().Done()
					exited.Add(1)
					return
				}
				io.WriteString(w, setupBody[a:b+1])
			})
			defer u.Close()
			u.resetLocked(updateConfig{Repo: "org/project"})
			if err := checkUpdate(t, u); err != nil {
				t.Fatal(err)
			}
			if err := u.StartDownload(); err != nil {
				t.Fatal(err)
			}
			waitUpdate(t, u, func(s desktopUpdateStatus) bool {
				return entered.Load() == 4 && s.DownloadedBytes == 4 && s.ActiveWorkers == 4
			})
			u.mu.Lock()
			old := u.activeDownload
			u.mu.Unlock()
			result := make(chan DesktopUpdateStatus, 1)
			go func() {
				if mode == "close" {
					u.Close()
					result <- u.Snapshot()
				} else {
					result <- u.CancelDownload()
				}
			}()
			var s DesktopUpdateStatus
			select {
			case s = <-result:
			case <-time.After(2 * time.Second):
				t.Fatal("stalled workers did not cancel promptly")
			}
			select {
			case <-old.Done:
			default:
				t.Fatal("returned before worker cleanup")
			}
			checkRangeFiles(t, u, false)
			waitUpdate(t, u, func(s desktopUpdateStatus) bool { return exited.Load() == 4 })
			if mode == "close" {
				if s.State != "error" || s.ActiveWorkers != 0 || u.StartDownload() == nil {
					t.Fatal(s)
				}
				return
			}
			if s.State != "available" || s.Message != "已取消下载" || s.ActiveWorkers != 0 || s.DownloadMode != "" ||
				s.Progress != 0 || s.DownloadedBytes != 0 || s.BytesPerSecond != 0 || s != u.CancelDownload() {
				t.Fatal(s)
			}
			// A delayed publication from the cancelled generation is ignored.
			var stale downloadProgress
			stale.written.Store(17)
			stop := stale.track(u, old, "parallel", 25, 2)
			stop()
			if got := u.Snapshot(); got != s {
				t.Fatal("stale progress changed status", got)
			}
			stall.Store(false)
			s = runRangeDownload(t, u)
			if s.State != "ready" || s != u.CancelDownload() {
				t.Fatal("retry after cancel", s)
			}
			checkRangeFiles(t, u, true)
		})
	}
}
