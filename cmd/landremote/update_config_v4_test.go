package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateConfigV4Migration(t *testing.T) {
	repo, mirror := defaultUpdateRepo, defaultUpdateMirror
	defer func() { defaultUpdateRepo, defaultUpdateMirror = repo, mirror }()
	defaultUpdateRepo, defaultUpdateMirror = "org/repo", "https://updates.example.com/latest.json"
	for _, tc := range []struct{ raw, source, repo, mirror string }{
		{`{"repo":"Org/Repo"}`, "auto", "Org/Repo", ""},
		{`{"schema_version":1,"repo":"org/custom"}`, "github", "org/custom", ""},
		{`{"schema_version":2,"repo":"","protected_token":""}`, "auto", "", ""},
		{`{"schema_version":2,"repo":"org/custom","protected_token":""}`, "github", "org/custom", ""},
		{`{"schema_version":3,"repo":"","source":"github","mirror_url":"","protected_token":""}`, "github", "", ""},
		{`{"schema_version":3,"repo":"org/custom","source":"mirror","mirror_url":"https://test.invalid/x.json","protected_token":""}`, "mirror", "org/custom", "https://test.invalid/x.json"},
		{`{"schema_version":3,"repo":"","source":"","mirror_url":"","protected_token":""}`, "auto", "", ""},
		{`{"schema_version":3,"repo":"","source":"","mirror_url":"https://test.invalid/x.json","protected_token":""}`, "mirror", "", "https://test.invalid/x.json"},
		{`{"schema_version":3,"repo":"other/custom","source":"","mirror_url":"https://test.invalid/x.json","protected_token":""}`, "github", "other/custom", "https://test.invalid/x.json"},
	} {
		dir := t.TempDir()
		file := filepath.Join(dir, updateConfigName)
		if err := os.WriteFile(file, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadUpdateConfig(file, dir)
		if err != nil || cfg.Source != tc.source || cfg.Repo != tc.repo || cfg.MirrorURL != tc.mirror || !cfg.AutoCheck || !cfg.AutoDownload {
			t.Fatal(tc.raw, err)
		}
		raw, err := readUpdateFile(file)
		var disk storedUpdateConfig
		if err != nil || json.Unmarshal(raw, &disk) != nil || disk.Version != 4 || disk.Source != tc.source || cfg.revision != revisionOf(raw) {
			t.Fatal("migration not published")
		}
	}
}

func TestUpdateConfigV4Strict(t *testing.T) {
	const good = `{"schema_version":4,"repo":"","source":"auto","mirror_url":"","protected_token":"","auto_check":false,"auto_download":false}`
	cfg, v, err := decodeUpdateConfig([]byte(good))
	if err != nil || v != 4 || cfg.AutoCheck || cfg.AutoDownload {
		t.Fatal("explicit false lost")
	}
	invalid := []string{good + "[]", good + strings.Repeat(" ", maxUpdateConfig), strings.Replace(good, `"repo":""`, `"repo":"`+"\xff"+`"`, 1),
		`{"schema_version":2,"repo":"","protected_token":"","auto_check":false}`,
		`{"schema_version":3,"repo":"","source":"mirror","mirror_url":"","protected_token":"","auto_download":false}`,
		`{"schema_version":3,"repo":"","source":"auto","mirror_url":"","protected_token":""}`}
	for _, replace := range []string{`"schema_version":5`, `"Schema_Version":4`, `"schema_version":4,"schema_version":4`, `"schema_version":4,"token":""`, `"schema_version":4,"auto_Check":false`, `"schema_version":4,"auto\u005fcheck":true`} {
		invalid = append(invalid, strings.Replace(good, `"schema_version":4`, replace, 1))
	}
	for _, replace := range []string{"", `,"auto_download":1`, `,"auto_download":null`, `,"auto_download":"false"`} {
		invalid = append(invalid, strings.Replace(good, `,"auto_download":false`, replace, 1))
	}
	for _, raw := range invalid {
		dir := t.TempDir()
		file := filepath.Join(dir, updateConfigName)
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		u := newAppUpdater(t.Context(), dir)
		u.capabilities = updateCapabilities{automation: true, download: true}
		s := u.Snapshot()
		if s.ConfigValid || s.AutoCheckEffective || s.AutoDownloadEffective || s.Message == "" || s.State != "error" {
			t.Fatal("invalid file enabled automation")
		}
		if _, err := u.DisableAutomation(t.Context(), true, true); err == nil || u.SetConfig("valid/repo", "", false) == nil {
			t.Fatal("overwrote corrupt config")
		}
		u.Close()
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, []byte(raw)) {
			t.Fatal("invalid file modified")
		}
	}
}

func TestAutoDownloadRequiresAutoCheck(t *testing.T) {
	signedSourceFixture(t)
	u := testUpdater(t)
	u.negotiated = true
	if !u.Snapshot().AutoDownloadEffective {
		t.Fatal("fixture must allow automatic downloads")
	}
	if _, err := u.DisableAutomation(t.Context(), true, false); err != nil {
		t.Fatal(err)
	}
	s := u.Snapshot()
	if s.AutoCheck || s.AutoCheckEffective || s.AutoDownloadEffective || !s.AutoDownload || u.automationStillAllowed("download") {
		t.Fatal("auto-check must gate downloads while preserving the user's preference", s)
	}
	on := true
	if _, err := u.setAutomation(t.Context(), s.ConfigRevision, &on, nil); err != nil || !u.Snapshot().AutoDownloadEffective {
		t.Fatal("download preference did not survive re-enabling checks", err)
	}
}

func TestUpdateAutomationRevision(t *testing.T) {
	u := testUpdater(t)
	s := u.Snapshot()
	if !s.AutoCheck || !s.AutoDownload || !s.ConfigValid || s.AutoDownloadEffective || u.config.Source != "auto" {
		t.Fatal(s)
	}
	other := newAppUpdater(t.Context(), filepath.Dir(u.path))
	defer other.Close()
	if err := other.SetConfig("custom/repo", "", false); err != nil {
		t.Fatal(err)
	}
	result, err := u.DisableAutomation(t.Context(), false, true)
	if err != nil || !result.Applied || !result.Persisted || result.Pending || u.Snapshot().Repo != "custom/repo" {
		t.Fatal(result, err)
	}
	on := true
	if _, err = other.setAutomation(t.Context(), s.ConfigRevision, nil, &on); !errors.Is(err, errStaleRevision) || other.Snapshot().AutoDownload {
		t.Fatal("stale enable", err)
	}
	if _, err = other.DisableAutomation(t.Context(), true, false); err != nil {
		t.Fatal(err)
	}
	if err = u.SetConfig("custom/next", "", false); err != nil {
		t.Fatal(err)
	}
	if current := u.Snapshot(); current.AutoCheck || current.AutoDownload {
		t.Fatal("lost concurrent disable")
	}
	if _, err = u.setAutomation(t.Context(), u.Snapshot().ConfigRevision, &on, nil); err != nil || !u.Snapshot().AutoCheck || u.Snapshot().AutoDownload {
		t.Fatal("enable", err)
	}
}
