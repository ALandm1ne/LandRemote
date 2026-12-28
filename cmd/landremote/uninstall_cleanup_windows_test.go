//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"landremote/internal/windisplay"
)

type fakeAutostartRunStore struct {
	values  map[string]string
	deleted []string
}

func (f *fakeAutostartRunStore) readValue(name string) (string, bool, error) {
	v, ok := f.values[name]
	return v, ok, nil
}

func (f *fakeAutostartRunStore) deleteValue(name string) error {
	f.deleted = append(f.deleted, name)
	delete(f.values, name)
	return nil
}

func TestPurgeTreePinnedRemovesNestedReadOnlyAndNeverFollowsJunction(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside-secret")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("must-survive"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "LandRemote")
	nested := filepath.Join(target, "sub", "deep")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(nested, "readonly.txt")
	if err := os.WriteFile(roFile, []byte("ro"), 0o444); err != nil {
		t.Fatal(err)
	}
	roPtr, _ := windows.UTF16PtrFromString(roFile)
	_ = windows.SetFileAttributes(roPtr, windows.FILE_ATTRIBUTE_READONLY)

	junc := filepath.Join(target, "evil-junction")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", junc, outside).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, out)
	}

	var logBuf bytes.Buffer
	inc, err := purgeTreePinned(target, nil, &logBuf)
	if err != nil || inc {
		t.Fatalf("purgeTreePinned failed: inc=%v err=%v log=%s", inc, err, logBuf.String())
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target still exists: err=%v", err)
	}
	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != "must-survive" {
		t.Fatalf("outside junction target was modified! got=%q err=%v", string(got), err)
	}
}

func TestPurgeTreePinnedRootJunctionUnlinksOnlyLink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside-root")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("intact"), 0o644); err != nil {
		t.Fatal(err)
	}

	juncRoot := filepath.Join(root, "LandRemote")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", juncRoot, outside).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, out)
	}

	inc, err := purgeTreePinned(juncRoot, nil, nil)
	if err != nil || inc {
		t.Fatalf("purgeTreePinned on root junction failed: inc=%v err=%v", inc, err)
	}
	if _, err := os.Lstat(juncRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root junction still exists: err=%v", err)
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "intact" {
		t.Fatalf("outside root target damaged: got=%q err=%v", string(got), err)
	}
}

func TestUninstallCleanupCaches(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(map[bool]string{false: "keep", true: "purge"}[purge], func(t *testing.T) {
			base := t.TempDir()
			app, temp := filepath.Join(base, "app"), filepath.Join(base, "temp")
			deps := uninstallCleanupDeps{
				tempDir: func() string { return temp },
				knownFolder: func(id *windows.KNOWNFOLDERID) (string, error) {
					switch id {
					case windows.FOLDERID_ProgramData:
						return filepath.Join(base, "machine"), nil
					case windows.FOLDERID_RoamingAppData:
						return filepath.Join(base, "roaming"), nil
					case windows.FOLDERID_LocalAppData:
						return filepath.Join(base, "local"), nil
					}
					return "", errors.New("unexpected folder")
				},
			}
			roots, err := resolvePurgeRoots(app, "", deps.knownFolder)
			if err != nil {
				t.Fatal(err)
			}
			cache := []string{filepath.Join(roots.localData, "updates"), filepath.Join(roots.localData, "cache"), filepath.Join(temp, "landremote-update"), filepath.Join(roots.localData, "updates-b2")}
			for _, path := range cache {
				putCacheFixture(t, filepath.Join(path, "nested", "data"))
			}
			files := []string{filepath.Join(roots.machineState, "device-key.json"), filepath.Join(roots.roamingData, "paired-peers.json"), filepath.Join(roots.localData, "signal-config.json"), filepath.Join(roots.appLocal, "ui-prefs.json")}
			for _, path := range files {
				putCacheFixture(t, path)
			}
			putCacheFixture(t, filepath.Join(temp, "keep"))
			args := []string{"--action", "cleanup-data", "--app-dir", app}
			if purge {
				args = append(args, "--purge")
			}
			if err := uninstallCleanupWithDeps(t.Context(), args, nil, deps); err != nil {
				t.Fatal(err)
			}
			for _, path := range cache {
				requireCachePath(t, path, false)
			}
			for _, path := range files {
				requireCachePath(t, path, !purge)
			}
			requireCachePath(t, filepath.Join(temp, "keep"), true)

			// Even a custom recovery path nested inside a cache survives a
			// failed reconciliation. Unrelated bytes are still disposable.
			journal := filepath.Join(cache[2], "custom-sas.json")
			sibling := filepath.Join(cache[2], "old.exe")
			putCacheFixture(t, journal)
			putCacheFixture(t, sibling)
			deps.reconcileSAS = func(string) error { return errors.New("still pending") }
			err = uninstallCleanupWithDeps(t.Context(), append(args, "--sas-journal", journal), nil, deps)
			var partial cliExitError
			if !errors.As(err, &partial) || partial.code != uninstallExitPartial {
				t.Fatal(err)
			}
			requireCachePath(t, journal, true)
			requireCachePath(t, sibling, false)
		})
	}
}

func TestPurgeTreePinnedMissingRootIsCleanSuccess(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist", "LandRemote")
	inc, err := purgeTreePinned(missing, nil, nil)
	if err != nil || inc {
		t.Fatalf("expected clean no-op for missing root, got inc=%v err=%v", inc, err)
	}
}

func TestPurgeTreePinnedRespectsMaxDepth(t *testing.T) {
	root := t.TempDir()
	cur := filepath.Join(root, "LandRemote")
	for i := 0; i <= uninstallMaxPurgeDepth+2; i++ {
		cur = filepath.Join(cur, "d")
	}
	if err := os.MkdirAll(cur, 0o755); err != nil {
		t.Fatal(err)
	}
	inc, _ := purgeTreePinned(filepath.Join(root, "LandRemote"), nil, nil)
	if !inc {
		t.Fatalf("expected incomplete result when depth exceeds %d", uninstallMaxPurgeDepth)
	}
}

func TestCleanupDataPreservesUnresolvedRecoveryJournalsAcrossAllRootsAndNestedSAS(t *testing.T) {
	base := t.TempDir()
	pd := filepath.Join(base, "ProgramData")
	roaming := filepath.Join(base, "Roaming")
	local := filepath.Join(base, "Local")
	appDir := filepath.Join(base, "App")

	machineDir := filepath.Join(pd, "LandRemote")
	nestedSASDir := filepath.Join(machineDir, "nested-sas")
	roamingDir := filepath.Join(roaming, "LandRemote")
	localDir := filepath.Join(local, "LandRemote")
	appLocalDir := filepath.Join(appDir, ".local")
	for _, d := range []string{machineDir, nestedSASDir, roamingDir, localDir, appLocalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	canonicalSAS := filepath.Join(machineDir, "sas-policy-journal.json")
	customNestedSAS := filepath.Join(nestedSASDir, "custom-sas.json")
	localDisplayJournal := filepath.Join(localDir, windisplay.JournalFilename)

	if err := os.WriteFile(filepath.Join(machineDir, "device-key.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canonicalSAS, []byte(`{"pending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customNestedSAS, []byte(`{"pending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localDisplayJournal, []byte(`{"pending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "update-config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roamingDir, "LandRemoteQt.ini"), []byte("[viewer]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appLocalDir, "paired-peers.json"), []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}

	reconciledSAS := map[string]bool{}
	reconciledDisplay := map[string]bool{}
	deps := uninstallCleanupDeps{
		knownFolder: func(id *windows.KNOWNFOLDERID) (string, error) {
			switch id {
			case windows.FOLDERID_ProgramData:
				return pd, nil
			case windows.FOLDERID_RoamingAppData:
				return roaming, nil
			case windows.FOLDERID_LocalAppData:
				return local, nil
			default:
				return "", errors.New("unexpected folder")
			}
		},
		reconcileSAS: func(path string) error {
			reconciledSAS[strings.ToLower(path)] = true
			if strings.EqualFold(path, canonicalSAS) {
				return os.Remove(path) // Canonical SAS reconciled cleanly.
			}
			return errors.New("nested SAS still locked")
		},
		reconcileSuper: func(context.Context, string) error { return nil },
		reconcileDisplay: func(path string) error {
			reconciledDisplay[strings.ToLower(path)] = true
			return errors.New("desktop locked, LocalAppData restore pending")
		},
	}

	var logBuf bytes.Buffer
	err := uninstallCleanupWithDeps(context.Background(), []string{
		"--action", "cleanup-data", "--app-dir", appDir, "--sas-journal", customNestedSAS, "--purge",
	}, &logBuf, deps)
	var exitErr cliExitError
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitPartial {
		t.Fatalf("expected exit %d, got err=%v", uninstallExitPartial, err)
	}
	// Both canonical SAS and custom nested SAS must be reconciled independently!
	if !reconciledSAS[strings.ToLower(canonicalSAS)] || !reconciledSAS[strings.ToLower(customNestedSAS)] {
		t.Fatalf("expected both canonical and custom SAS reconciled, got %v", reconciledSAS)
	}
	// LocalAppData display journal must be reconciled and preserved!
	if !reconciledDisplay[strings.ToLower(localDisplayJournal)] {
		t.Fatalf("expected LocalAppData display journal reconciled, got %v", reconciledDisplay)
	}
	if _, err := os.Stat(filepath.Join(machineDir, "device-key.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("device-key.json should have been purged: %v", err)
	}
	if _, err := os.Stat(canonicalSAS); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolved canonical SAS journal should be gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, "update-config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("update-config.json should have been purged: %v", err)
	}
	// Unresolved nested SAS and LocalAppData display journal MUST survive!
	if _, err := os.Stat(customNestedSAS); err != nil {
		t.Fatalf("unresolved nested SAS journal was deleted! err=%v", err)
	}
	if _, err := os.Stat(localDisplayJournal); err != nil {
		t.Fatalf("unresolved LocalAppData display journal was deleted! err=%v", err)
	}
	// Roaming and app\.local had no pending journals and must be removed cleanly.
	for _, gone := range []string{roamingDir, appLocalDir} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should have been purged: err=%v", gone, err)
		}
	}
}

func TestCleanupAutostartMatchesOnlyExactExecutablePath(t *testing.T) {
	appDir := `C:\Program Files\LandRemote`
	store := &fakeAutostartRunStore{
		values: map[string]string{
			"LandRemote":    `"C:\Program Files\LandRemote\landremote-qt.exe" --autostart`,
			"LandRemoteApp": `"C:\Program Files\OtherTool\helper.exe" --ref "C:\Program Files\LandRemote\landremote.exe"`,
		},
	}
	if err := runCleanupAutostart(appDir, store); err != nil {
		t.Fatalf("runCleanupAutostart: %v", err)
	}
	if _, ok := store.values["LandRemote"]; ok {
		t.Fatalf("expected LandRemote matching installed binary to be deleted")
	}
	if _, ok := store.values["LandRemoteApp"]; !ok {
		t.Fatalf("unrelated command referencing install dir in arguments must NOT be deleted")
	}

	store.values["LandRemoteApp"] = `"c:\program files\landremote\landremote.exe" host-daemon`
	if err := runCleanupAutostart(appDir, store); err != nil {
		t.Fatalf("runCleanupAutostart second pass: %v", err)
	}
	if _, ok := store.values["LandRemoteApp"]; ok {
		t.Fatalf("expected LandRemoteApp pointing to installed landremote.exe to be deleted")
	}
}

func TestCheckRunningExemptsServiceAndManagedWorkerWhileCatchingIndependentBackend(t *testing.T) {
	appDir := `C:\Program Files\LandRemote`
	deps := uninstallCleanupDeps{
		queryServicePID: func(string) (uint32, error) { return 4242, nil },
		listProcesses: func() ([]runningProcess, error) {
			return []runningProcess{
				// Healthy service supervisor + its managed host-daemon worker + unrelated dev build.
				{PID: 4242, ParentPID: 600, CreateTime: 1000, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
				{PID: 5555, ParentPID: 4242, CreateTime: 1050, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
				{PID: 9999, ParentPID: 800, CreateTime: 1100, ExeName: "landremote.exe", ImagePath: `D:\Code\LandRemote\bin\landremote.exe`},
			}, nil
		},
	}
	// Healthy service + managed worker + dev build: preflight with ignoreServicePID must PASS!
	if err := runCheckRunning(appDir, defaultServiceName, true, 1000, nil, deps); err != nil {
		t.Fatalf("expected clean preflight for healthy service + managed worker, got %v", err)
	}
	legacy := deps.listProcesses
	deps.listProcesses = func() ([]runningProcess, error) {
		procs, err := legacy()
		procs[0].ExeName = "landremote-service.exe"
		procs[0].ImagePath = filepath.Join(appDir, procs[0].ExeName)
		return procs, err
	}
	if err := runCheckRunning(appDir, defaultServiceName, true, 1000, nil, deps); err != nil {
		t.Fatal("B2 manager or its own worker blocked uninstall", err)
	}
	// Without ignoreServicePID (post-service gate), both supervisor and worker are caught!
	err := runCheckRunning(appDir, defaultServiceName, false, 1000, nil, deps)
	var exitErr cliExitError
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitBusy {
		t.Fatalf("expected busy exit %d without ignoreServicePID, got %v", uninstallExitBusy, err)
	}
	// Simultaneous service PID + managed worker + independent backend PID 6666: MUST catch 6666!
	deps.listProcesses = func() ([]runningProcess, error) {
		return []runningProcess{
			{PID: 4242, ParentPID: 600, CreateTime: 1000, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
			{PID: 5555, ParentPID: 4242, CreateTime: 1050, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
			{PID: 6666, ParentPID: 888, CreateTime: 1200, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
		}, nil
	}
	var out bytes.Buffer
	err = runCheckRunning(appDir, defaultServiceName, true, 1000, &out, deps)
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitBusy || !strings.Contains(out.String(), "6666") || strings.Contains(out.String(), "5555") {
		t.Fatalf("expected only independent backend PID 6666 caught, got err=%v out=%q", err, out.String())
	}
	// A child claiming ParentPID==4242 with earlier CreateTime (recycled PID) must NOT be exempted!
	deps.listProcesses = func() ([]runningProcess, error) {
		return []runningProcess{
			{PID: 4242, ParentPID: 600, CreateTime: 2000, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
			{PID: 7777, ParentPID: 4242, CreateTime: 1500, ExeName: "landremote.exe", ImagePath: `C:\Program Files\LandRemote\landremote.exe`},
		}, nil
	}
	out.Reset()
	err = runCheckRunning(appDir, defaultServiceName, true, 1000, &out, deps)
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitBusy || !strings.Contains(out.String(), "7777") {
		t.Fatalf("expected recycled-parent PID 7777 caught, got err=%v out=%q", err, out.String())
	}
}

func TestTwoAttemptUninstallPreservesCustomJournalAfterServiceDeletion(t *testing.T) {
	base := t.TempDir()
	pd := filepath.Join(base, "ProgramData")
	roaming := filepath.Join(base, "Roaming")
	local := filepath.Join(base, "Local")
	appDir := filepath.Join(base, "App")

	machineDir := filepath.Join(pd, "LandRemote")
	nestedDir := filepath.Join(machineDir, "custom-nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customSAS := filepath.Join(nestedDir, "custom-sas.json")
	if err := os.WriteFile(customSAS, []byte(`{"pending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machineDir, "device-key.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	sasAllowResolve := false
	deps := uninstallCleanupDeps{
		knownFolder: func(id *windows.KNOWNFOLDERID) (string, error) {
			switch id {
			case windows.FOLDERID_ProgramData:
				return pd, nil
			case windows.FOLDERID_RoamingAppData:
				return roaming, nil
			case windows.FOLDERID_LocalAppData:
				return local, nil
			default:
				return "", errors.New("unexpected folder")
			}
		},
		reconcileSAS: func(path string) error {
			if !sasAllowResolve {
				return errors.New("SAS reconciliation failed on attempt 2a")
			}
			return os.Remove(path)
		},
		reconcileSuper:   func(context.Context, string) error { return nil },
		reconcileDisplay: func(string) error { return nil },
	}

	// Attempt 1 (before service deletion): Inno records the custom SAS path, then SCM delete
	// succeeds while service-uninstall fails SAS reconciliation and aborts uninstall.
	if err := uninstallCleanupWithDeps(context.Background(), []string{
		"--action", "record-recovery", "--app-dir", appDir, "--state-dir", machineDir, "--sas-journal", customSAS,
	}, nil, deps); err != nil {
		t.Fatalf("record-recovery failed: %v", err)
	}

	// Attempt 2 (service is now gone so Inno passes --sas-journal=""): purge must STILL
	// discover, reconcile, and preserve customSAS when reconciliation fails!
	err := uninstallCleanupWithDeps(context.Background(), []string{
		"--action", "cleanup-data", "--app-dir", appDir, "--state-dir", machineDir, "--purge",
	}, nil, deps)
	var exitErr cliExitError
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitPartial {
		t.Fatalf("attempt 2 should report partial exit %d, got %v", uninstallExitPartial, err)
	}
	if _, err := os.Stat(customSAS); err != nil {
		t.Fatalf("custom nested SAS journal was lost on retry! err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(machineDir, pendingRecoveryManifestName)); err != nil {
		t.Fatalf("pending recovery manifest must be preserved while unresolved: err=%v", err)
	}

	// Attempt 3 (reconciliation now succeeds): both customSAS and manifest are cleaned and tree is purged!
	sasAllowResolve = true
	if err := uninstallCleanupWithDeps(context.Background(), []string{
		"--action", "cleanup-data", "--app-dir", appDir, "--state-dir", machineDir, "--purge",
	}, nil, deps); err != nil {
		t.Fatalf("attempt 3 after resolution should succeed cleanly, got %v", err)
	}
	if _, err := os.Lstat(machineDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("machineDir should be completely removed once recovery resolved: err=%v", err)
	}
}

func TestMalformedRecoveryManifestFailsClosedBeforeDestructivePurge(t *testing.T) {
	base := t.TempDir()
	pd := filepath.Join(base, "ProgramData")
	roaming := filepath.Join(base, "Roaming")
	local := filepath.Join(base, "Local")
	appDir := filepath.Join(base, "App")

	machineDir := filepath.Join(pd, "LandRemote")
	nestedDir := filepath.Join(machineDir, "custom-nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customSAS := filepath.Join(nestedDir, "custom-sas.json")
	if err := os.WriteFile(customSAS, []byte(`{"pending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machineDir, pendingRecoveryManifestName), []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := uninstallCleanupDeps{
		knownFolder: func(id *windows.KNOWNFOLDERID) (string, error) {
			switch id {
			case windows.FOLDERID_ProgramData:
				return pd, nil
			case windows.FOLDERID_RoamingAppData:
				return roaming, nil
			case windows.FOLDERID_LocalAppData:
				return local, nil
			default:
				return "", errors.New("unexpected folder")
			}
		},
		reconcileSAS:     func(string) error { return nil },
		reconcileSuper:   func(context.Context, string) error { return nil },
		reconcileDisplay: func(string) error { return nil },
	}
	err := uninstallCleanupWithDeps(context.Background(), []string{
		"--action", "cleanup-data", "--app-dir", appDir, "--state-dir", machineDir, "--purge",
	}, nil, deps)
	var exitErr cliExitError
	if !errors.As(err, &exitErr) || exitErr.code != uninstallExitPartial {
		t.Fatalf("expected exit %d on malformed recovery manifest, got %v", uninstallExitPartial, err)
	}
	if _, err := os.Stat(customSAS); err != nil {
		t.Fatalf("nested custom journal must survive when recovery manifest is malformed: %v", err)
	}
}
