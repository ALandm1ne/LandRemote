package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateControlCrossProcess(t *testing.T) {
	const key = "LANDREMOTE_TEST_AUTOMATION_DIR"
	if dir := os.Getenv(key); dir != "" {
		u := newAppUpdater(t.Context(), dir)
		defer u.Close()
		result, err := u.DisableAutomation(t.Context(), true, false)
		if err != nil || !result.Persisted || result.Pending {
			t.Fatal(result, err)
		}
		return
	}
	u := testUpdater(t)
	u.capabilities = updateCapabilities{automation: true}
	work, finish, err := u.admitAutomation(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUpdateControlCrossProcess$")
	cmd.Env = append(os.Environ(), key+"="+filepath.Dir(u.path))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-work.Done():
	case err := <-done:
		t.Fatalf("control returned before cancellation: %v %s", err, output.String())
	case <-ctx.Done():
		t.Fatal("no cancellation from second process")
	}
	finish()
	if err = <-done; err != nil {
		t.Fatal(err, output.String())
	}
	u.refreshConfig(t.Context())
	if u.Snapshot().AutoCheck {
		t.Fatal("other process did not persist disable")
	}
}

func TestUpdateControlBarrier(t *testing.T) {
	for _, download := range []bool{true, false} {
		u := testUpdater(t)
		u.capabilities = updateCapabilities{automation: true, download: true}
		other := newAppUpdater(t.Context(), filepath.Dir(u.path))
		defer other.Close()
		other.capabilities = u.capabilities
		work, release, err := u.admitAutomation(t.Context(), download)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		work2, finish, err := other.admitAutomation(t.Context(), download)
		if err != nil {
			t.Fatal(err)
		}
		defer finish()
		done := make(chan automationResult, 1)
		go func() {
			r, err := other.DisableAutomation(t.Context(), !download, download)
			if err != nil {
				t.Error(err)
			}
			done <- r
		}()
		for _, w := range []context.Context{work, work2} {
			select {
			case <-w.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("worker did not observe disable")
			}
		}
		finish()
		if _, stop, err := u.admitAutomation(t.Context(), download); err == nil {
			stop()
			t.Fatal("readmission during drain")
		}
		unlock, err := tryUpdateLock(u.path, configByte, true)
		if err != nil {
			t.Fatal("admission mutex held during drain", err)
		}
		unlock()
		select {
		case <-done:
			t.Fatal("returned before I/O drained")
		default:
		}
		release()
		select {
		case r := <-done:
			if !r.Applied || !r.Persisted || r.Pending {
				t.Fatal(r)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("barrier stuck")
		}
		u.refreshConfig(t.Context())
		if _, stop, err := u.admitAutomation(t.Context(), download); err == nil {
			stop()
			t.Fatal("disabled work admitted")
		}
		// Download-only disable leaves checks enabled. A check disable
		// also closes the download gate, even with auto_download still set.
		_, stop, err := u.admitAutomation(t.Context(), !download)
		if err == nil {
			stop()
		}
		if (err == nil) != download {
			t.Fatalf("wrong admission after disabling download=%t: %v", download, err)
		}
	}
}

func TestUpdateControlPending(t *testing.T) {
	u := testUpdater(t)
	downloadLease, err := tryUpdateLock(u.path, downloadByte, false)
	if err != nil {
		t.Fatal(err)
	}
	defer downloadLease()
	lease, err := tryUpdateLock(u.path, checkByte, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lease()
	ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer cancel()
	r, err := u.DisableAutomation(ctx, true, false)
	if err != nil || !r.Pending || !r.Persisted || !r.Applied || !u.Snapshot().AutomationPending || u.Snapshot().AutoCheck {
		t.Fatal(r, err)
	}
	lease()
	u.refreshConfig(t.Context())
	if !u.Snapshot().AutomationPending {
		t.Fatal("pending cleared with live download lease")
	}
	downloadLease()
	u.refreshConfig(t.Context())
	if u.Snapshot().AutomationPending {
		t.Fatal("pending after drain")
	}
}

func TestDisableCheckDrainsRemoteDownload(t *testing.T) {
	u := testUpdater(t)
	u.capabilities = updateCapabilities{automation: true, download: true}
	work, finish, err := u.admitAutomation(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	other := newAppUpdater(t.Context(), filepath.Dir(u.path))
	defer other.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	result, err := other.DisableAutomation(ctx, true, false)
	if err != nil || !result.Pending || !result.Persisted || work.Err() == nil || !other.Snapshot().AutoDownload {
		t.Fatal("check disable did not cancel and wait for the download", result, err)
	}
	finish()
	other.refreshConfig(t.Context())
	if other.Snapshot().AutomationPending {
		t.Fatal("download drain not observed")
	}
}

func TestUpdateControlRejectsLinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "other")
	if err := os.WriteFile(target, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, filepath.Join(dir, "update-control.lock")); err != nil {
		t.Fatal(err)
	}
	if unlock, err := tryUpdateLock(filepath.Join(dir, updateConfigName), configByte, true); err == nil {
		unlock()
		t.Fatal("hard-linked control domain")
	}
	link := filepath.Join(t.TempDir(), "redirect")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skip("symlink privilege unavailable")
	}
	if unlock, err := tryUpdateLock(filepath.Join(link, updateConfigName), configByte, true); err == nil {
		unlock()
		t.Fatal("redirected control domain")
	}
}

func TestUpdateConfigDowngrade(t *testing.T) {
	for _, source := range []string{"auto", "mirror", "github"} {
		t.Run(source, func(t *testing.T) {
			u := testUpdater(t)
			dir := filepath.Dir(u.path)
			mirror := "https://other.invalid/latest.json"
			if err := u.setConfig(updateConfigChange{Source: &source, MirrorURL: &mirror}); err != nil {
				t.Fatal(err)
			}
			if _, err := u.DisableAutomation(t.Context(), true, true); err != nil {
				t.Fatal(err)
			}
			original, _ := readUpdateFile(u.path)
			args := []string{"update-config-downgrade", "--to", "3", "--state-dir", dir}
			if err := cli(t.Context(), append(args, "--token", "fixture")); err == nil {
				t.Fatal("token flag accepted")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			release, err := tryUpdateLock(u.path, downloadByte, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err := cli(ctx, args); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("downgrade bypassed barrier", err)
			}
			release()
			if err := cli(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			v3, _ := readUpdateFile(u.path)
			var fields map[string]any
			want := source
			if want == "auto" {
				want, mirror = "mirror", ""
			}
			if json.Unmarshal(v3, &fields) != nil || len(fields) != 5 || fields["schema_version"] != float64(3) || fields["source"] != want || fields["mirror_url"] != mirror || fields["auto_check"] != nil || fields["auto_download"] != nil {
				t.Fatal("bad downgrade")
			}
			backup, err := os.ReadFile(u.path + ".v4.bak")
			if err != nil || bytes.Contains(backup, []byte("auto_check")) || bytes.Contains(backup, []byte("other.invalid")) {
				t.Fatal("unprotected backup")
			}
			if err := u.SetConfig("stale/client", "", false); err == nil {
				t.Fatal("live V4 writer undid downgrade")
			}
			cfg, err := loadUpdateConfig(u.path, dir)
			restored, _ := readUpdateFile(u.path)
			if err != nil || cfg.AutoCheck || cfg.AutoDownload || !bytes.Equal(restored, original) {
				t.Fatal("matching backup lost", err)
			}
			if err := cli(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(u.path, append(v3, ' '), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err = loadUpdateConfig(u.path, dir)
			if err != nil || !cfg.AutoCheck || !cfg.AutoDownload || cfg.Source != want {
				t.Fatal("edited V3 overwritten", err)
			}
		})
	}
}
