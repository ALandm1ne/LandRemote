package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"landremote/internal/releasesig"
)

func signedSourceFixture(t *testing.T) (githubRelease, []byte, []byte) {
	t.Helper()
	repo, mirror, key, public := defaultUpdateRepo, defaultUpdateMirror, defaultUpdatePublicKey, defaultUpdateRepoPublic
	t.Cleanup(func() {
		defaultUpdateRepo, defaultUpdateMirror, defaultUpdatePublicKey, defaultUpdateRepoPublic = repo, mirror, key, public
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const host = "https://updates.example.invalid"
	defaultUpdateRepo, defaultUpdateMirror = "official/project", host+"/Stable/latest.json"
	defaultUpdatePublicKey, defaultUpdateRepoPublic = releasesig.FormatPublicKey(pub), false
	sums := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256([]byte(setupBody)), setupName)
	signature, err := releasesig.SignManifestV2(priv, "1.2.3", time.Unix(1, 0), sums, true)
	if err != nil {
		t.Fatal(err)
	}
	r := githubRelease{Tag: "v1.2.3", URL: "https://github.com/official/project/releases/tag/v1.2.3"}
	for _, a := range []releaseAsset{
		{Name: setupName, Size: int64(len(setupBody))},
		{Name: "SHA256SUMS.txt", Size: int64(len(sums))},
		{Name: "SHA256SUMS.txt.sig", Size: int64(len(signature))},
	} {
		a.BrowserURL = host + "/releases/" + r.Tag + "/" + a.Name
		r.Assets = append(r.Assets, a)
	}
	return r, sums, signature
}

func TestUpdateSourcePolicy(t *testing.T) {
	signedSourceFixture(t)
	auto := updateConfig{Source: "auto", MirrorURL: "https://custom.invalid/stable.json", Repo: "private/fork"}
	baseline, err := policyFor(auto)
	if err != nil || baseline.Authority != "official-mirror" || baseline.DiscoverySource != "mirror" ||
		!baseline.RequireSignature || !baseline.AutomaticAllowed || !baseline.BackgroundCheckAllowed || !baseline.FallbackAllowed || !baseline.PublicAssetAllowed {
		t.Fatal(baseline, err)
	}
	equivalent, err := policyFor(updateConfig{Source: "mirror", MirrorURL: "https://UPDATES.example.invalid:443/Stable/latest.json"})
	if err != nil || equivalent != baseline {
		t.Fatal("HTTPS host or effective port mismatch", equivalent, err)
	}
	github, err := policyFor(updateConfig{Source: "github", Repo: "Official/Project"})
	if err != nil || github.Authority != "official-github" || github.TrustID != baseline.TrustID || !github.FallbackAllowed {
		t.Fatal(github, err)
	}
	for _, cfg := range []updateConfig{
		{Source: "mirror", MirrorURL: "https://updates.example.invalid/stable/latest.json"},
		{Source: "mirror", MirrorURL: "https://updates.example.invalid:444/Stable/latest.json"},
		{Source: "mirror", MirrorURL: auto.MirrorURL},
		{Source: "github", Repo: auto.Repo},
	} {
		p, err := policyFor(cfg)
		if err != nil || p.AutomaticAllowed || p.BackgroundCheckAllowed || p.FallbackAllowed || p.PublicAssetAllowed || p.RequireSignature {
			t.Fatal("custom channel promoted", p, err)
		}
	}
	if _, err := policyFor(updateConfig{Source: "unknown"}); err == nil {
		t.Fatal("unknown source accepted")
	}
	for _, endpoint := range []string{"", "https://api.github.com/latest.json", "https://github.com/latest.json"} {
		defaultUpdateMirror = endpoint
		if _, err := policyFor(auto); err == nil {
			t.Fatal("auto bypassed mirror gate", endpoint)
		}
	}
}

func TestUpdateSourceAutoMirrorAudit(t *testing.T) {
	r, sums, sig := signedSourceFixture(t)
	cfg := updateConfig{Source: "auto", MirrorURL: "https://custom.invalid/latest.json", Repo: "private/fork", Token: rangeToken}
	var requests []string
	var api, latest, auth int
	client := &http.Client{Transport: updateRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.github.com" {
			api++
		}
		if strings.Contains(req.URL.Path, "/releases/latest") {
			latest++
		}
		if req.Header.Get("Authorization") != "" {
			auth++
		}
		requests = append(requests, req.URL.String())
		switch req.URL.String() {
		case defaultUpdateMirror:
			data, err := json.Marshal(r)
			return rangeResponse(200, string(data)), err
		case r.Assets[1].BrowserURL:
			return rangeResponse(200, string(sums)), nil
		case r.Assets[2].BrowserURL:
			return rangeResponse(200, string(sig)), nil
		default:
			t.Error("unapproved endpoint or premature installer fetch")
			return nil, errors.New("unexpected request")
		}
	})}
	u := &appUpdater{ctx: t.Context(), client: client, mirrorClient: client, apiBase: "https://api.github.com", downloadOptions: downloadOptions{readTimeout: time.Second}}
	yes, no := true, false
	for _, tc := range []struct {
		field            *bool
		capability, want bool
	}{
		{nil, false, false}, {nil, true, true}, {&yes, false, true}, {&no, true, false},
	} {
		r.RepoPublic, defaultUpdateRepoPublic = tc.field, tc.capability
		requests = nil
		s := initialUpdateStatus(cfg)
		release, err := u.discover(t.Context(), cfg, &s)
		if s.Repo != "private/fork" || s.ReleaseRepo != "official/project" {
			t.Fatal("saved custom repo replaced the official release authority", s)
		}
		if err != nil || release.PublicAllowed != tc.want || !s.SignatureVerified || !s.SecurityCritical ||
			s.ReleaseID != release.ReleaseID || s.ReleaseURL != r.URL || s.ResolvedSource != "mirror" || len(release.ReleaseID) != 64 {
			t.Fatal("invalid discovery", s, err)
		}
		if !slices.Equal(requests, []string{defaultUpdateMirror, r.Assets[1].BrowserURL, r.Assets[2].BrowserURL}) || api != 0 || latest != 0 || auth != 0 {
			t.Fatal("auto discovery request audit failed", requests, api, latest, auth)
		}
	}
	r.Body = strings.Repeat("测", 9000)
	s := initialUpdateStatus(cfg)
	if _, err := u.discover(t.Context(), cfg, &s); err != nil || utf8.RuneCountInString(s.Summary) != 240 ||
		utf8.RuneCountInString(s.Notes) != 600 || len(s.ReleaseNotes) != 16383 || !utf8.ValidString(s.ReleaseNotes) {
		t.Fatal("summary, details or legacy field length", err)
	}
	for _, raw := range []string{rangeToken, "private%2dtest-token", "private&#45;test-token", "private**-test**-token"} {
		r.Body = raw
		s = initialUpdateStatus(cfg)
		if _, err := u.discover(t.Context(), cfg, &s); err == nil || strings.Contains(err.Error(), rangeToken) ||
			s.Notes != "" || s.Summary != "" || s.ReleaseNotes != "" {
			t.Fatal("reflected credential accepted")
		}
	}
	r.Body = ""
	sig[0] ^= 1
	s = initialUpdateStatus(cfg)
	if _, err := u.discover(t.Context(), cfg, &s); !errors.Is(err, errUpdateSignature) || s.SignatureVerified || s.SecurityCritical {
		t.Fatal("invalid evidence accepted during check", err)
	}
	defaultUpdatePublicKey = ""
	requests = nil
	if _, err := u.discover(t.Context(), cfg, &s); !errors.Is(err, errUpdatePublicKey) || len(requests) != 0 {
		t.Fatal("unkeyed official discovery", err)
	}
}

func TestUpdateSourceCustomReleaseRepo(t *testing.T) {
	r, _, _ := signedSourceFixture(t)
	cfg := updateConfig{Source: "github", Repo: "private/fork"}
	u := testUpdater(t)
	u.client.Transport = updateRoundTrip(func(req *http.Request) (*http.Response, error) {
		data, err := json.Marshal(r)
		return rangeResponse(200, string(data)), err
	})
	for _, link := range []string{r.URL, "https://github.com/private/fork/releases/tag/v1.2.3"} {
		r.URL = link
		s := initialUpdateStatus(cfg)
		_, err := u.discover(t.Context(), cfg, &s)
		if err != nil || s.ReleaseRepo != cfg.Repo || s.ReleaseURL != releaseLink(link, cfg.Repo, r.Tag) {
			t.Fatal(s, err)
		}
	}
}

func TestUpdateSourceReleaseIdentity(t *testing.T) {
	r, sums, sig := signedSourceFixture(t)
	p, err := policyFor(updateConfig{Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	verify := func(p sourcePolicy, tag string, a releaseAsset) *verifiedRelease {
		t.Helper()
		release, err := verifyReleaseEvidence(p, tag, a, sums, sig)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = hex.DecodeString(release.ReleaseID); err != nil || len(release.ReleaseID) != 64 || strings.ToLower(release.ReleaseID) != release.ReleaseID {
			t.Fatal("noncanonical release ID")
		}
		return release
	}
	a := r.Assets[0]
	baseline := verify(p, r.Tag, a)
	a.BrowserURL = publicAssetURL(r.Tag, a.Name)
	if a.BrowserURL != "https://github.com/official/project/releases/download/v1.2.3/"+setupName ||
		publicAssetURL("latest", setupName) != "" || publicAssetURL("v1.2.3/../", setupName) != "" || publicAssetURL(r.Tag, "other.exe") != "" {
		t.Fatal("public route not bound to exact tag and installer")
	}
	if verify(p, r.Tag, a).ReleaseID != baseline.ReleaseID {
		t.Fatal("download route changed release identity")
	}
	other := p
	other.Authority = "official-github"
	for _, alt := range []*verifiedRelease{verify(p, "1.2.3", a), verify(other, r.Tag, a)} {
		if baseline.ContentID != alt.ContentID || baseline.ReleaseID == alt.ReleaseID {
			t.Fatal("release identity failed to bind channel or tag")
		}
	}
	if updateDigest("content", "a", "bc") == updateDigest("content", "ab", "c") || updateDigest("release", "a") == updateDigest("content", "a") {
		t.Fatal("ambiguous release identity")
	}
	sums[0] ^= 1
	sig[0] ^= 1
	if baseline.SumsSHA256 != revisionOf(baseline.Sums) || baseline.SignatureSHA256 != revisionOf(baseline.Signature) {
		t.Fatal("release retained caller-owned evidence")
	}
}

func TestUpdateSourceAutoCrossRangeFallback(t *testing.T) {
	r, sums, sig := signedSourceFixture(t)
	public := true
	r.RepoPublic = &public
	u := testUpdater(t)
	u.resetLocked(updateConfig{Source: "auto", Repo: "private/fork", MirrorURL: "https://custom.invalid/latest.json", Token: rangeToken})
	u.downloadOptions.minParallelBytes, u.downloadOptions.segmentSize, u.downloadOptions.workers = 1, 7, 2
	var api, latest, mirrorAuth, publicAuth, publicRequests atomic.Int32
	var stopped atomic.Bool
	wroteSegment := make(chan struct{})
	transport := updateRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.github.com" {
			api.Add(1)
		}
		if strings.Contains(req.URL.Path, "/releases/latest") {
			latest.Add(1)
		}
		if req.Header.Get("Authorization") != "" {
			if req.URL.Host == "github.com" {
				publicAuth.Add(1)
			} else {
				mirrorAuth.Add(1)
			}
		}
		switch req.URL.String() {
		case defaultUpdateMirror:
			data, err := json.Marshal(r)
			return rangeResponse(200, string(data)), err
		case r.Assets[1].BrowserURL:
			return rangeResponse(200, string(sums)), nil
		case r.Assets[2].BrowserURL:
			return rangeResponse(200, string(sig)), nil
		case r.Assets[0].BrowserURL:
			switch req.Header.Get("Range") {
			case rangeProbe:
				return rangePartial(t, req), nil
			case "bytes=0-6":
				// Stale bytes in segment zero must not survive the switch.
				part := rangePartial(t, req)
				part.Body = io.NopCloser(strings.NewReader("xxxxxxx"))
				return part, nil
			case "bytes=7-13":
				select {
				case <-wroteSegment:
					return rangeResponse(404, ""), nil
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case "bytes=14-20":
				// This worker has completed its first segment. Keep it
				// occupied until the other worker fails and cancels it.
				close(wroteSegment)
				<-req.Context().Done()
				stopped.Store(true)
				return nil, req.Context().Err()
			}
		case "https://github.com/official/project/releases/download/v1.2.3/" + setupName:
			publicRequests.Add(1)
			s := u.Snapshot()
			if !stopped.Load() || req.Header.Get("Range") != rangeProbe || req.Header.Get("If-Range") != "" ||
				s.DownloadSource != "github" || s.Progress != 0 || s.DownloadedBytes != 0 || s.ActiveWorkers != 0 || s.BytesPerSecond != 0 {
				t.Error("stale range worker or progress at source switch", s)
			}
			stages, err := os.ReadDir(filepath.Join(u.cache.root, "staging"))
			if err != nil || len(stages) != 1 || stages[0].Name() == s.DownloadID {
				t.Error("previous staging directory still present", err)
			}
			return rangeResponse(200, setupBody), nil
		}
		t.Error("unexpected source request")
		return nil, errors.New("unapproved request")
	})
	u.client.Transport, u.mirrorClient.Transport = transport, transport
	if err := checkUpdate(t, u); err != nil {
		t.Fatal(err)
	}
	initial := u.Snapshot()
	if initial.State != "available" || !initial.SecurityCritical || !initial.SignatureVerified || initial.ReleaseID == "" {
		t.Fatal("missing early verification", initial)
	}
	final := runRangeDownload(t, u)
	if final.State != "ready" || final.ReleaseID != initial.ReleaseID || final.DownloadSource != "github" || final.ResolvedSource != "mirror" ||
		final.Progress != 100 || final.DownloadedBytes != int64(len(setupBody)) || !final.SecurityCritical {
		t.Fatal("incorrect cross-source completion", final)
	}
	if api.Load() != 0 || latest.Load() != 0 || mirrorAuth.Load() != 0 || publicAuth.Load() != 0 || publicRequests.Load() != 1 {
		t.Fatal("request audit", api.Load(), latest.Load(), mirrorAuth.Load(), publicAuth.Load(), publicRequests.Load())
	}
}

func TestUpdateSourceGitHubMirrorFallback(t *testing.T) {
	for _, mode := range []string{"exact", "different-tag", "different-signature", "different-size", "bad-bytes"} {
		t.Run(mode, func(t *testing.T) {
			mirror, sums, sig := signedSourceFixture(t)
			github := mirror
			github.Assets = slices.Clone(mirror.Assets)
			for i := range github.Assets {
				github.Assets[i].ID = int64(i + 1)
			}
			mirrorSig, body := string(sig), setupBody
			switch mode {
			case "different-tag":
				mirror.Tag = "1.2.3"
			case "different-signature":
				mirrorSig += "\n" // a valid signature envelope, but different evidence
				mirror.Assets[2].Size++
			case "different-size":
				mirror.Assets[0].Size++
			case "bad-bytes":
				body = strings.Repeat("x", len(setupBody))
			}
			u := testUpdater(t)
			u.resetLocked(updateConfig{Source: "github", Token: rangeToken})
			const base = "https://api.github.com/repos/official/project/releases/"
			var apiInstaller, mirrorInstaller int
			transport := updateRoundTrip(func(req *http.Request) (*http.Response, error) {
				wantAuth := ""
				if req.URL.Host == "api.github.com" {
					wantAuth = "Bearer " + rangeToken
				}
				if req.Header.Get("Authorization") != wantAuth {
					t.Error("wrong route credential")
				}
				switch req.URL.String() {
				case base + "latest":
					data, err := json.Marshal(github)
					return rangeResponse(200, string(data)), err
				case base + "assets/2":
					return rangeResponse(200, string(sums)), nil
				case base + "assets/3":
					return rangeResponse(200, string(sig)), nil
				case base + "assets/1":
					apiInstaller++
					return rangeResponse(404, ""), nil
				case defaultUpdateMirror:
					data, err := json.Marshal(mirror)
					return rangeResponse(200, string(data)), err
				case mirror.Assets[1].BrowserURL:
					return rangeResponse(200, string(sums)), nil
				case mirror.Assets[2].BrowserURL:
					return rangeResponse(200, mirrorSig), nil
				case mirror.Assets[0].BrowserURL:
					mirrorInstaller++
					return rangeResponse(200, body), nil
				}
				t.Error("unexpected endpoint")
				return nil, errors.New("unapproved request")
			})
			u.client.Transport, u.mirrorClient.Transport = transport, transport
			if err := checkUpdate(t, u); err != nil {
				t.Fatal(err)
			}
			checked := u.Snapshot()
			final := runRangeDownload(t, u)
			if final.ReleaseID == "" || final.ReleaseID != checked.ReleaseID || apiInstaller != 1 || final.ResolvedSource != "github" {
				t.Fatal("changed discovery identity", final)
			}
			if (mode == "exact") != (final.State == "ready") || (mode == "exact" || mode == "bad-bytes") != (mirrorInstaller == 1) {
				t.Fatal("mirror evidence or final hash not enforced", mirrorInstaller, final)
			}
			if mode == "exact" && final.DownloadSource != "mirror" {
				t.Fatal("wrong transport", final)
			}
			p, err := policyFor(updateConfig{Source: "auto"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = u.cache.approvedID(t.Context(), p); !errors.Is(err, errNoApproval) {
				t.Fatal("GitHub discovery approved auto", err)
			}
		})
	}
}

func TestUpdateSourceRejectsAmbiguousAssets(t *testing.T) {
	r, sums, _ := signedSourceFixture(t)
	for _, asset := range []releaseAsset{
		{Name: strings.ToLower(setupName), Size: 100}, {Name: setupName, Size: 0}, {Name: setupName, Size: maxInstallerSize + 1},
		{Name: "SHA256SUMS.txt", Size: maxSumsBytes + 1}, {Name: "SHA256SUMS.txt.sig", Size: releasesig.MaxSignatureFileSize + 1},
	} {
		release := r
		release.Assets = slices.Clone(r.Assets)
		for i, a := range release.Assets {
			if asset.Name == a.Name {
				release.Assets[i] = asset
			}
		}
		if asset.Name == strings.ToLower(setupName) {
			release.Assets = append(release.Assets, asset)
		}
		if _, _, _, err := describeRelease(&desktopUpdateStatus{CurrentVersion: "0.1.0"}, release, true); err == nil {
			t.Fatal("accepted invalid asset", asset.Name)
		}
	}
	for _, extra := range []string{strings.ToLower(string(sums)), strings.Repeat(strings.ReplaceAll(string(sums), setupName, "other.exe"), 2)} {
		if _, err := parseUpdateChecksum(append(slices.Clone(sums), extra...), setupName); err == nil {
			t.Fatal("ambiguous checksum accepted")
		}
	}
	for _, raw := range []string{
		"{\"repo_public\":false,\"repo_public\":true}",
		"{\"repo_public\":false,\"Repo_Public\":true}",
		"{\"repo_public\":null}",
		"{}{}",
	} {
		if _, err := decodeLatest([]byte(raw)); err == nil {
			t.Fatal("ambiguous metadata accepted")
		}
	}
}

func TestUpdateSourceReleaseNotes(t *testing.T) {
	const tag = "v1.2.3"
	raw := "# LandRemote v1.2.3\r\n\r\n- **第一项**\r\n- [详情](https://example.invalid/path)\r" +
		"3. <b>文字</b>\x00\u202e\u2066\u200f [更多][details]\n![secret](https://image.invalid)\n" +
		"- \x60code\x60\n- 第五项\n  <!-- more -->  \n更多详情\n[details]: https://example.invalid/secret"
	summary, notes := releaseNotes(raw, tag)
	if summary != "第一项\n详情\n文字 更多\ncode" || !strings.Contains(notes, "更多详情") || strings.ContainsAny(notes, "<>\x60[]\r\x00\u202e\u2066\u200f") || strings.Contains(notes, "secret") || strings.Contains(notes, "https") {
		t.Fatalf("summary=%q notes=%q", summary, notes)
	}
	summary, notes = releaseNotes("## v1.2.3\n\nParagraph\ncontinues here.\n\nSecond paragraph.", tag)
	if summary != "Paragraph continues here." || !strings.Contains(notes, "Second paragraph.") {
		t.Fatal(summary, notes)
	}
	for _, tc := range []struct {
		raw   string
		count int
	}{
		{strings.Repeat("长", 9000), 240},
		{strings.Repeat("长", 900) + "\n<!-- more -->", 600},
	} {
		summary, notes = releaseNotes(tc.raw, tag)
		if utf8.RuneCountInString(summary) != tc.count || len(notes) > 16<<10 || !utf8.ValidString(notes) {
			t.Fatal("incorrect note limits")
		}
	}
	if s, n := releaseNotes("## v1.2.3\n\n<!-- empty -->\n![img](https://cdn.invalid/image)", tag); s != missingUpdateNotes || n != s {
		t.Fatal(s, n)
	}
	if s, _ := releaseNotes("_Check_ \x60auto_download\x60 <!-- more --> now.\n\nhttps://release-assets.githubusercontent.com/x?sig=redacted", tag); s != "Check auto_download now." {
		t.Fatal(s)
	}
	const route = "https://github.com/org/repo/releases/tag/v1.2.3"
	for _, raw := range []string{route, route + "?", route + "#", route + "/..", route + "%2F", strings.Replace(route, "github.com", "user@github.com", 1),
		strings.Replace(route, "github.com", "github.com:443", 1), strings.Replace(route, "org", "other", 1), strings.Replace(route, "v1.2.3", "1.2.3", 1)} {
		if (releaseLink(raw, "org/repo", tag) != "") != (raw == route) {
			t.Error("incorrect release URL decision", raw)
		}
	}
}
