package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"landremote/internal/releasesig"
)

func isolatedUpdateCache(t *testing.T) *updateCache {
	t.Helper()
	cache, err := newUpdateCache(filepath.Join(t.TempDir(), "updates"))
	if err != nil {
		t.Fatal(err)
	}
	return cache
}

type signedCacheFixture struct {
	cache          *updateCache
	key            ed25519.PrivateKey
	mirror, github sourcePolicy
}

func signedTestCache(t *testing.T) signedCacheFixture {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("user-scoped approval records require DPAPI")
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	oldRepo, oldMirror, oldKey := defaultUpdateRepo, defaultUpdateMirror, defaultUpdatePublicKey
	t.Cleanup(func() { defaultUpdateRepo, defaultUpdateMirror, defaultUpdatePublicKey = oldRepo, oldMirror, oldKey })
	defaultUpdateRepo, defaultUpdateMirror, defaultUpdatePublicKey = "official/test", "https://updates.example.invalid/latest.json", releasesig.FormatPublicKey(pub)
	f := signedCacheFixture{cache: isolatedUpdateCache(t), key: key}
	f.mirror, err = policyFor(updateConfig{Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	f.github, err = policyFor(updateConfig{Source: "github"})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f signedCacheFixture) release(t *testing.T, p sourcePolicy, tag, body string, v2 bool) *verifiedRelease {
	t.Helper()
	installer := releaseAsset{Name: updateInstallerName(tag), Size: int64(len(body))}
	sums := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256([]byte(body)), installer.Name)
	at := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	var sig []byte
	var err error
	if v2 {
		sig, err = releasesig.SignManifestV2(f.key, tag, at, sums, true)
	} else {
		sig, _, err = releasesig.SignSums(f.key, tag, sums, at)
	}
	if err != nil {
		t.Fatal(err)
	}
	r, err := verifyReleaseEvidence(p, tag, installer, sums, sig)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f signedCacheFixture) stage(t *testing.T, r *verifiedRelease, body string) *cacheStage {
	t.Helper()
	s, err := f.cache.stage(t.Context(), operationID(), r.Installer.Size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	file, err := s.createInstaller(r.Installer.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(body); err != nil || file.Sync() != nil || file.Close() != nil {
		t.Fatal("write staged fixture", err)
	}
	return s
}

func (f signedCacheFixture) publish(t *testing.T, r *verifiedRelease, body string) *cachedRelease {
	t.Helper()
	if err := f.cache.approve(t.Context(), r); err != nil {
		t.Fatal("approve", err)
	}
	s := f.stage(t, r, body)
	cached, err := f.cache.publish(t.Context(), s, r)
	if err != nil {
		t.Fatal("publish", err)
	}
	t.Cleanup(cached.Close)
	return cached
}

func TestUpdateCacheAtomicPublishAndReopen(t *testing.T) {
	f := signedTestCache(t)
	for i, v2 := range []bool{false, true} {
		r := f.release(t, f.mirror, fmt.Sprintf("v2.%d.0", i), "payload", v2)
		cached := f.publish(t, r, "payload")
		if cached.Release.SecurityCritical != v2 || cached.Release.ReleaseID != r.ReleaseID {
			t.Fatal("signed metadata lost")
		}
		before, err := os.Stat(cached.Path)
		if err != nil {
			t.Fatal(err)
		}
		again := f.publish(t, r, "payload")
		after, err := os.Stat(again.Path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatal("overwrote existing cache")
		}
		again.Close()
		cached.Close()
		staging, err := os.ReadDir(filepath.Join(f.cache.root, "staging"))
		if err != nil || len(staging) != 0 {
			t.Fatal("unpublished staging remains")
		}
		c, err := newUpdateCache(f.cache.root)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := c.verifyCachedRelease(t.Context(), f.mirror, r.ReleaseID)
		if err != nil || restored.Release.ManifestFormat != r.ManifestFormat {
			t.Fatal("offline verify", err)
		}
		restored.Close()
		data, err := os.ReadFile(filepath.Join(filepath.Dir(cached.Path), "receipt.json"))
		var fields map[string]any
		if err != nil || json.Unmarshal(data, &fields) != nil || len(fields) != 8 || fields["verified"] != nil ||
			strings.Contains(string(data), f.cache.root) || fields["installer_name"] != r.Installer.Name {
			t.Fatal("invalid receipt")
		}
	}
}

func TestUpdateCacheTamperingAndCancelledPublish(t *testing.T) {
	f := signedTestCache(t)
	r := f.release(t, f.mirror, "v2.0.0", "installer", true)
	cached := f.publish(t, r, "installer")
	cached.Close()
	root := filepath.Dir(cached.Path)
	reject := func() {
		t.Helper()
		if got, err := f.cache.verifyCachedRelease(t.Context(), f.mirror, r.ReleaseID); err == nil {
			got.Close()
			t.Fatal("accepted changed cache")
		}
	}
	for _, name := range []string{"receipt.json", "SHA256SUMS.txt", "SHA256SUMS.txt.sig", r.Installer.Name} {
		path := filepath.Join(root, name)
		old, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		malformed := [][]byte{[]byte(strings.Repeat("x", len(old)))}
		if name == "receipt.json" {
			for _, field := range []string{`"verified":true,`, `"schema_version":1,`, `"SCHEMA_VERSION":1,`} {
				malformed = append(malformed, []byte("{"+field+string(old[1:])))
			}
			malformed = append(malformed, append(old, []byte(strings.Repeat(" ", cacheReceiptLimit))...))
		}
		for _, data := range malformed {
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			reject()
		}
		if err := os.WriteFile(path, old, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cached.Path, []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	s := f.stage(t, r, "installer")
	if got, err := f.cache.publish(t.Context(), s, r); err == nil {
		got.Close()
		t.Fatal("replaced invalid existing cache")
	}
	s.Close()
	if data, err := os.ReadFile(cached.Path); err != nil || string(data) != "corrupted" {
		t.Fatal("overwrote directory")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.cache.verifyCachedRelease(ctx, f.mirror, r.ReleaseID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := f.cache.stage(ctx, operationID(), 20); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestUpdateCacheBudgetHonorsActiveLeases(t *testing.T) {
	f := signedTestCache(t)
	first := f.publish(t, f.release(t, f.mirror, "v1.0.0", "first", false), "first")
	second := f.publish(t, f.release(t, f.mirror, "v2.0.0", "second", true), "second")
	r := f.release(t, f.mirror, "v3.0.0", "third", true)
	if err := f.cache.approve(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	s := f.stage(t, r, "third")
	if got, err := f.cache.publish(t.Context(), s, r); !errors.Is(err, errCacheBudget) {
		if got != nil {
			got.Close()
		}
		t.Fatal("cleanup affected leased releases", err)
	}
	s.Close()
	first.Close()
	third := f.publish(t, r, "third")
	if _, err := os.Stat(first.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("oldest stale release not removed")
	}
	for _, path := range []string{second.Path, third.Path} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("lost leased release", err)
		}
	}
}

func TestUpdateCacheStagingBounds(t *testing.T) {
	c := isolatedUpdateCache(t)
	if _, err := c.stage(t.Context(), "../staging", 1); err == nil {
		t.Fatal("unsafe id")
	}
	if _, err := c.stage(t.Context(), operationID(), maxInstallerSize+1); err == nil {
		t.Fatal("oversize")
	}
	active, err := c.stage(t.Context(), operationID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	root := filepath.Join(c.root, "staging")
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(active.Dir, old, old); err != nil {
		t.Fatal(err)
	}
	for range cacheCleanupLimit + 1 {
		dir := filepath.Join(root, operationID())
		if err := createPrivateUpdateDir(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	stage, err := c.stage(t.Context(), operationID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	stage.Close()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) < 2 || len(entries) >= cacheCleanupLimit+2 {
		t.Fatal("cleanup pass budget", len(entries), err)
	}
	if _, err := os.Stat(active.Dir); err != nil {
		t.Fatal("removed active stage", err)
	}
	for range cacheScanLimit {
		if err := createPrivateUpdateDir(filepath.Join(root, operationID())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.stage(t.Context(), operationID(), 1); !errors.Is(err, errCacheBudget) {
		t.Fatal("unbounded scan", err)
	}
}

func TestUpdateCacheFreeSpaceAndConcurrentReservations(t *testing.T) {
	c := isolatedUpdateCache(t)
	other, err := newUpdateCache(c.root)
	if err != nil {
		t.Fatal(err)
	}
	c.freeSpace = func(string) (uint64, error) { return cacheReserve + cacheMetadataLimit, nil }
	if _, err := c.stage(t.Context(), operationID(), 1); !errors.Is(err, errCacheBudget) {
		t.Fatal("allowed download to consume disk reserve", err)
	}
	c.freeSpace = func(string) (uint64, error) { return 0, os.ErrPermission }
	if _, err := c.stage(t.Context(), operationID(), 1); !errors.Is(err, errCacheBudget) {
		t.Fatal("unverifiable free space", err)
	}
	c.freeSpace = func(string) (uint64, error) { return cacheTotalBudget + cacheReserve, nil }
	other.freeSpace = c.freeSpace
	a, err := c.stage(t.Context(), operationID(), maxInstallerSize)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := other.stage(t.Context(), operationID(), maxInstallerSize)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := other.stage(t.Context(), operationID(), maxInstallerSize); !errors.Is(err, errCacheBudget) {
		t.Fatal("overcommitted total staging budget", err)
	}
}

func TestUpdateCacheConcurrentPublish(t *testing.T) {
	f := signedTestCache(t)
	ctx := t.Context()
	r := f.release(t, f.mirror, "v2.2.0", "payload", true)
	if err := f.cache.approve(ctx, r); err != nil {
		t.Fatal(err)
	}
	second := f
	var err error
	second.cache, err = newUpdateCache(f.cache.root)
	if err != nil {
		t.Fatal(err)
	}
	type publication struct {
		lease *cachedRelease
		err   error
	}
	ready := make(chan struct{})
	results := make(chan publication, 2)
	for _, fixture := range []signedCacheFixture{f, second} {
		stage := fixture.stage(t, r, "payload")
		go func() {
			<-ready
			lease, err := fixture.cache.publish(ctx, stage, r)
			results <- publication{lease, err}
		}()
	}
	close(ready)
	first, other := <-results, <-results
	if first.lease != nil {
		defer first.lease.Close()
	}
	if other.lease != nil {
		defer other.lease.Close()
	}
	if first.err != nil || other.err != nil {
		t.Fatal(first.err, other.err)
	}
	if first.lease.Path != other.lease.Path {
		t.Fatal("different publication paths")
	}
	for dir, want := range map[string]int{"staging": 0, "releases": 1} {
		names, err := os.ReadDir(filepath.Join(f.cache.root, dir))
		if err != nil || len(names) != want {
			t.Fatal("publication residue", dir, len(names), err)
		}
	}
}
