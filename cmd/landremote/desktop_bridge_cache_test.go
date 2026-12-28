//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"landremote/internal/winupdate"
)

// No bridge fixture may garbage-collect the interactive user's temp directory.
func init() { legacyTempDir = func() string { return "" } }

func testCacheBridge(t *testing.T, records []winupdate.ResultRecord) *desktopBridge {
	t.Helper()
	temp := t.TempDir()
	oldTemp, oldRead := legacyTempDir, readInstallResults
	legacyTempDir = func() string { return temp }
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return records, nil }
	t.Cleanup(func() { legacyTempDir, readInstallResults = oldTemp, oldRead })
	return &desktopBridge{updater: &appUpdater{cache: isolatedUpdateCache(t), ctx: t.Context()}}
}

func putCacheFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
}

func requireCachePath(t *testing.T, path string, present bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if present && err != nil || !present && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected present=%v: %s (%v)", present, path, err)
	}
}

func TestCacheManualBoundaries(t *testing.T) {
	pending, ready := strings.Repeat("a", 64), strings.Repeat("b", 64)
	b := testCacheBridge(t, []winupdate.ResultRecord{{ReleaseID: pending, Phase: "committed"}})
	c := b.updater.cache
	b.updater.status.State, b.updater.status.ReleaseID = "ready", ready
	home := filepath.Dir(c.root)
	keep := []string{filepath.Join(c.root, "cache.lock")}
	for _, name := range []string{"device-key.json", "paired-peers.json", "signal-config.json", "signal-profiles.json", "signal-secrets/token", "ui-prefs.json", "peer_prefs/config", "sas-policy-journal.json", "updates/approvals/record", "updates/results/record"} {
		path := filepath.Join(home, name)
		putCacheFixture(t, path)
		keep = append(keep, path)
	}
	entry := func(kind, name string) string {
		dir := filepath.Join(c.root, kind, name)
		if err := createPrivateUpdateDir(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := writeCacheObject(filepath.Join(dir, updateInstallerName(currentAppVersion())), []byte("data")); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	leased := entry("staging", strings.Repeat("a", 32))
	unlock, err := c.tryLock(cacheLeaseOffset(leased), true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	keep = append(keep, leased, entry("releases", pending), entry("releases", ready))
	gone := []string{entry("releases", strings.Repeat("c", 64)), entry("staging", strings.Repeat("b", 32)), filepath.Join(home, "cache"), legacyCachePath()}
	for _, dir := range gone[2:] {
		putCacheFixture(t, filepath.Join(dir, "nested", "blob"))
	}
	info := b.handle(t.Context(), desktopRequest{Op: "get-cache-info"}).CacheInfo
	if info == nil || info.TotalBytes != 28 || info.CleanableBytes != 16 || info.FileCount != 7 || info.ProtectedCount != 3 {
		t.Fatalf("before: %+v", info)
	}
	b.updater.status.State = "downloading"
	if r := b.handle(t.Context(), desktopRequest{Op: "clear-cache"}); r.Code != "busy" || r.OK {
		t.Fatal(r.Code)
	}
	for _, path := range gone {
		requireCachePath(t, path, true)
	}
	b.updater.status.State = "ready"
	info = b.handle(t.Context(), desktopRequest{Op: "clear-cache"}).CacheInfo
	if info == nil || info.TotalBytes != 12 || info.FreedBytes != 16 || info.CleanableBytes != 0 || info.ProtectedCount != 3 || info.SkippedCount != 0 {
		t.Fatalf("after: %+v", info)
	}
	for _, path := range gone {
		requireCachePath(t, path, false)
	}
	for _, path := range keep {
		requireCachePath(t, path, true)
	}
}

func TestCacheLegacyAndJunction(t *testing.T) {
	b := testCacheBridge(t, nil)
	outside := filepath.Join(t.TempDir(), "outside")
	putCacheFixture(t, outside)
	path := legacyCachePath()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", path, filepath.Dir(outside)).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if i := b.handleCache(t.Context(), false).CacheInfo; i.TotalBytes != 0 {
		t.Fatalf("followed junction: %+v", i)
	}
	b.handleCache(t.Context(), true)
	requireCachePath(t, outside, true)
	requireCachePath(t, path, false)
	putCacheFixture(t, filepath.Join(path, "old"))
	b.updater.status.State = "downloading"
	b.reconcileInstall(t.Context(), true)
	requireCachePath(t, path, true)
	b.updater.status.State = "idle"
	b.reconcileInstall(t.Context(), true)
	requireCachePath(t, path, false)
}

func TestCacheStartupRetiresOnlyStaleUnleasedStages(t *testing.T) {
	b := testCacheBridge(t, nil)
	c := b.updater.cache
	old := time.Now().Add(-25 * time.Hour)
	active, err := c.stage(t.Context(), operationID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	recent, stale := filepath.Join(c.root, "staging", operationID()), filepath.Join(c.root, "staging", operationID())
	for _, dir := range []string{recent, stale} {
		if err := createPrivateUpdateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{active.Dir, stale} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	b.reconcileInstall(t.Context(), false)
	requireCachePath(t, active.Dir, true)
	requireCachePath(t, recent, true)
	requireCachePath(t, stale, false)
}

func TestCacheLiveDownloadSize(t *testing.T) {
	b := testCacheBridge(t, nil)
	stage, err := b.updater.cache.stage(t.Context(), strings.Repeat("d", 32), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	f, err := stage.createInstaller(updateInstallerName(currentAppVersion()))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	info := b.handleCache(t.Context(), true).CacheInfo
	if info.TotalBytes != 4 || info.ProtectedCount != 1 || info.CleanableBytes != 0 || info.FreedBytes != 0 {
		t.Fatalf("%+v", info)
	}
	requireCachePath(t, f.Name(), true)
}

func TestCacheUnsafeEntries(t *testing.T) {
	b := testCacheBridge(t, nil)
	root := b.updater.cache.root
	bad := filepath.Join(root, "staging", "unexpected", "file")
	journal := filepath.Join(filepath.Dir(root), "cache", "display-restore-journal.json")
	putCacheFixture(t, bad)
	putCacheFixture(t, journal)
	readInstallResults = func() ([]winupdate.ResultRecord, error) { return nil, errors.New("unreadable") }
	dir := filepath.Join(root, "releases", strings.Repeat("f", 64))
	if err := createPrivateUpdateDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := writeCacheObject(filepath.Join(dir, "receipt.json"), []byte("data")); err != nil {
		t.Fatal(err)
	}
	info := b.handleCache(t.Context(), true).CacheInfo
	if info.SkippedCount == 0 || info.FreedBytes != 0 || info.ProtectedCount != 1 {
		t.Fatalf("%+v", info)
	}
	for _, path := range []string{bad, journal, dir} {
		requireCachePath(t, path, true)
	}
}

func TestB2CleanupKeepsRecoveryAndPendingPackages(t *testing.T) {
	oldVersion, oldChannel := appVersion, updateReleaseChannel
	t.Cleanup(func() { appVersion, updateReleaseChannel = oldVersion, oldChannel })
	appVersion, updateReleaseChannel = "0.3.0", "b2"
	records := []winupdate.ResultRecord{
		{ReleaseID: strings.Repeat("a", 64), Phase: "committed"},
		{ReleaseID: strings.Repeat("b", 64), Phase: "install_done", Outcome: "installed"},
		{ReleaseID: strings.Repeat("c", 64), Phase: "install_done", Outcome: "installed"},
	}
	b := testCacheBridge(t, records)
	cache := b.updater.cache
	var paths []string
	for _, record := range records {
		dir := filepath.Join(cache.root, "releases", record.ReleaseID)
		if err := createPrivateUpdateDir(dir); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, updateInstallerName("0.2.6"))
		if _, err := writeCacheObject(path, []byte("data")); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	cache.cleanupInstalled(t.Context(), records)
	requireCachePath(t, paths[2], false)
	if info := b.handleCache(t.Context(), true).CacheInfo; info.ProtectedCount != 2 || info.FreedBytes != 0 {
		t.Fatalf("lost B2 package protection: %+v", info)
	}
	requireCachePath(t, paths[0], true)
	requireCachePath(t, paths[1], true)
}
