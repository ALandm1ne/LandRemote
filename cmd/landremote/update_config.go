package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	configByte uint32 = iota
	checkByte
	downloadByte
	controlByte
	controlTimeout = 5 * time.Second
	controlPoll    = 250 * time.Millisecond
)

var (
	errControlBusy   = errors.New("更新设置正在被其他实例使用")
	errStaleRevision = errors.New("更新设置已更改，请刷新后重试")
)

func lockUpdate(ctx context.Context, file string, offset uint32) (func(), error) {
	if file == "" {
		return nil, errUpdateConfig
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := tryUpdateLock(file, offset, true)
		if !errors.Is(err, errControlBusy) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type updateConfig struct {
	Source                  string
	MirrorURL               string
	Repo                    string
	Token                   string `json:"-"`
	AutoCheck, AutoDownload bool
	revision                string
	protected               string
	warning                 string
}

type storedUpdateConfig struct {
	AutoCheck      bool   `json:"auto_check"`
	AutoDownload   bool   `json:"auto_download"`
	Source         string `json:"source"`
	MirrorURL      string `json:"mirror_url"`
	Version        int    `json:"schema_version"`
	Repo           string `json:"repo"`
	ProtectedToken string `json:"protected_token"`
}

type legacyUpdateConfig struct {
	Version int    `json:"schema_version,omitempty"`
	Repo    string `json:"repo"`
	Token   string `json:"token,omitempty"`
}

// Shared source, URLs and protected tokens are never imported.
type sharedUpdateConfig struct {
	storedUpdateConfig
	Token string `json:"token,omitempty"`
}

func decodeSharedSettings(data []byte, old *sharedUpdateConfig) error {
	if _, err := qtFields(data, "source", "mirror_url", "schema_version", "repo", "token", "protected_token", "auto_check", "auto_download"); err != nil {
		return errUpdateConfig
	}
	return decodeSettings(data, old, "repo")
}

func sharedUpdatePath(file, dir string) string {
	legacy, err := filepath.Abs(filepath.Join(dir, updateConfigName))
	if err != nil || strings.EqualFold(file, legacy) {
		return ""
	}
	return legacy
}

func readUpdateFile(path string) ([]byte, error) { return readBoundedUpdateFile(path, maxUpdateConfig) }
func readBoundedUpdateFile(path string, limit int64) ([]byte, error) {
	if !regularUpdateFile(path) {
		return nil, errUpdateConfig
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readUpdateData(f, limit)
}

const cleanupWarning = "安全警告：无法确认共享更新设置中的明文令牌已清除，请检查文件权限。"

// Recheck on every private load/save. Never import shared values again once
// the private file exists, even if a previous scrub could not be published.
func scrubSharedToken(path string) string {
	if path == "" {
		return ""
	}
	data, err := readUpdateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	var old sharedUpdateConfig
	if err != nil || decodeSharedSettings(data, &old) != nil {
		return cleanupWarning
	}
	if old.Version > 1 || old.Version < 0 {
		return ""
	}
	if old.Token != "" {
		repo := old.Repo
		if strings.Contains(repo, old.Token) {
			repo = ""
		}
		if writePreferenceJSON(path, ".update-config-*", legacyUpdateConfig{Repo: repo}) != nil {
			return cleanupWarning
		}
	}
	return ""
}

func revisionOf(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func defaultUpdateConfig() updateConfig {
	return updateConfig{Source: "auto", AutoCheck: true, AutoDownload: true, revision: revisionOf(nil)}
}

func migratedSource(cfg updateConfig) string {
	if cfg.Source != "" {
		return cfg.Source
	}
	if (cfg.Repo == "" || strings.EqualFold(cfg.Repo, strings.TrimSpace(defaultUpdateRepo))) && (cfg.MirrorURL == "" || cfg.MirrorURL == strings.TrimSpace(defaultUpdateMirror)) {
		return "auto"
	}
	return cfg.effectiveSource()
}

// qtFields checks duplicate, aliased, unknown and null fields before the
// typed decode. Older schemas each have a separate, closed set of keys.
func decodeUpdateConfig(data []byte) (updateConfig, int, error) {
	var disk storedUpdateConfig
	var old legacyUpdateConfig
	fields, err := qtFields(data, "schema_version", "repo", "token", "source", "mirror_url", "protected_token", "auto_check", "auto_download")
	bad := func() (updateConfig, int, error) { return updateConfig{}, 0, errUpdateConfig }
	if err != nil || len(data) > maxUpdateConfig || fields["repo"] == nil {
		return bad()
	}
	if raw := fields["schema_version"]; raw != nil && json.Unmarshal(raw, &disk.Version) != nil {
		return bad()
	}
	cfg := defaultUpdateConfig()
	switch disk.Version {
	case 0, 1:
		if decodeQtJSON(data, &old) != nil {
			return bad()
		}
		cfg.Repo, cfg.Token, cfg.Source = old.Repo, old.Token, ""
	case 2, 3, 4:
		if decodeQtJSON(data, &disk) != nil || fields["protected_token"] == nil || fields["token"] != nil {
			return bad()
		}
		if disk.Version == 2 {
			if fields["source"] != nil || fields["mirror_url"] != nil {
				return bad()
			}
		} else if fields["source"] == nil || fields["mirror_url"] == nil {
			return bad()
		}
		if disk.Version == 4 {
			if fields["auto_check"] == nil || fields["auto_download"] == nil || disk.Source == "" {
				return bad()
			}
			cfg.AutoCheck, cfg.AutoDownload = disk.AutoCheck, disk.AutoDownload
		} else if disk.Source == "auto" || fields["auto_check"] != nil || fields["auto_download"] != nil {
			return bad()
		}
		cfg.Source, cfg.Repo, cfg.MirrorURL, cfg.protected = disk.Source, disk.Repo, disk.MirrorURL, disk.ProtectedToken
		if cfg.protected != "" {
			cfg.Token, err = unprotectUpdateToken(cfg.protected)
			if err != nil {
				return bad()
			}
		}
	default:
		return bad()
	}
	cfg.Source = migratedSource(cfg)
	if !cfg.valid() {
		return bad()
	}
	cfg.revision = revisionOf(data)
	return cfg, disk.Version, nil
}

func encodeV4(cfg updateConfig) ([]byte, error) {
	if !cfg.valid() || cfg.Source == "" {
		return nil, errUpdateConfig
	}
	disk := storedUpdateConfig{Version: 4, Source: cfg.Source, Repo: cfg.Repo, MirrorURL: cfg.MirrorURL, ProtectedToken: cfg.protected, AutoCheck: cfg.AutoCheck, AutoDownload: cfg.AutoDownload}
	if cfg.Token != "" && disk.ProtectedToken == "" {
		var err error
		disk.ProtectedToken, err = protectUpdateToken(cfg.Token)
		if err != nil {
			return nil, errUpdateConfig
		}
	}
	data, err := json.Marshal(disk)
	if err != nil || len(data) >= maxUpdateConfig {
		return nil, errUpdateConfig
	}
	return append(data, '\n'), nil
}

// The caller holds configByte until the published generation is verified.
func publishUpdateFile(file string, data []byte, limit int64) error {
	if int64(len(data)) > limit || !regularUpdateFile(file) {
		return errUpdateConfig
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".update-config-*")
	if err != nil {
		return errUpdateConfig
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil || closeErr != nil || replaceUpdateFile(tmp.Name(), file) != nil {
		return errUpdateConfig
	}
	got, err := readBoundedUpdateFile(file, limit)
	if err != nil || !bytes.Equal(got, data) {
		return errUpdateConfig
	}
	return nil
}

func persistV4(file string, cfg updateConfig) (updateConfig, error) {
	data, err := encodeV4(cfg)
	if err != nil {
		return updateConfig{}, err
	}
	verified, _, err := decodeUpdateConfig(data)
	if err != nil || verified.Token != cfg.Token || publishUpdateFile(file, data, maxUpdateConfig) != nil {
		return updateConfig{}, errUpdateConfig
	}
	verified.warning = cfg.warning
	return verified, nil
}

func loadUpdateConfig(file, dir string) (updateConfig, error) {
	// A read-only legacy snapshot must leave an empty state directory alone.
	// There is nothing to migrate here. Writers and admissions always re-read
	// under the lock, even when this optimistic read observed no file.
	if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) && sharedUpdatePath(file, dir) == "" && validUpdateDomain(file) {
		return defaultUpdateConfig(), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	unlock, err := lockUpdate(ctx, file, configByte)
	if err != nil {
		return updateConfig{}, err
	}
	legacy := sharedUpdatePath(file, dir)
	cfg, err := loadConfigLocked(file, legacy)
	unlock()
	if err == nil && cfg.revision != revisionOf(nil) {
		cfg.warning = strings.TrimSpace(cfg.warning + " " + scrubSharedToken(legacy))
	}
	return cfg, err
}

func loadConfigLocked(file, legacy string) (updateConfig, error) {
	data, err := readUpdateFile(file)
	if errors.Is(err, os.ErrNotExist) {
		cfg := defaultUpdateConfig()
		if legacy == "" {
			return cfg, nil
		}
		data, err = readUpdateFile(legacy)
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		var old sharedUpdateConfig
		if err != nil || decodeSharedSettings(data, &old) != nil {
			return cfg, errUpdateConfig
		}
		if old.Version < 0 || old.Version > 4 {
			return updateConfig{}, errUpdateConfig
		}
		cfg.Repo = strings.TrimSpace(defaultUpdateRepo)
		if old.Version <= 1 {
			cfg.Token = old.Token
		}
		if old.Repo != "" && !strings.EqualFold(old.Repo, cfg.Repo) {
			cfg.warning = "已忽略共享设置中的非默认仓库，请在个人更新设置中配置自定义仓库。"
		}
		if mirror := strings.TrimSpace(old.MirrorURL); mirror != "" && mirror != strings.TrimSpace(defaultUpdateMirror) {
			cfg.warning = strings.TrimSpace(cfg.warning + " 已忽略共享设置中的非默认镜像，请在个人更新设置中配置自定义镜像。")
		}

		return persistV4(file, cfg)
	}
	if err != nil {
		return updateConfig{}, errUpdateConfig
	}
	cfg, version, err := decodeUpdateConfig(data)
	if err != nil || version == 4 {
		return cfg, err
	}
	if version == 3 {
		original, err := restoreBackup(file, data)
		if err != nil {
			return updateConfig{}, err
		}
		if original != nil {
			restored, v, err := decodeUpdateConfig(original)
			if err != nil || v != 4 || publishUpdateFile(file, original, maxUpdateConfig) != nil {
				return updateConfig{}, errUpdateConfig
			}
			os.Remove(file + ".v4.bak")
			return restored, nil
		}
	}
	cfg, err = persistV4(file, cfg)
	if err == nil && version == 3 {
		os.Remove(file + ".v4.bak")
	}
	return cfg, err
}

// An already running V4 instance must never implicitly undo a downgrade.
func currentConfigLocked(file string) (updateConfig, error) {
	data, err := readUpdateFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return defaultUpdateConfig(), nil
	}
	if err != nil {
		return updateConfig{}, errUpdateConfig
	}
	cfg, v, err := decodeUpdateConfig(data)
	if err != nil || v != 4 {
		return updateConfig{}, errUpdateConfig
	}
	return cfg, nil
}

const maxUpdateBackup = 3 * maxUpdateConfig

// Authenticate the V3 digest and the exact original bytes together with DPAPI.
type downgradeBackup struct {
	Digest   string `json:"v3_sha256"`
	Original []byte `json:"original"`
}

func restoreBackup(file string, data []byte) ([]byte, error) {
	backup, err := readBoundedUpdateFile(file+".v4.bak", maxUpdateBackup)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errUpdateConfig
	}
	plain, err := unprotectUpdateToken(string(backup))
	var saved downgradeBackup
	if err != nil || decodeSettings([]byte(plain), &saved, "v3_sha256", "original") != nil {
		return nil, errUpdateConfig
	}
	if saved.Digest != revisionOf(data) {
		return nil, nil
	}
	return saved.Original, nil
}

func downgradeUpdateConfig(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	file, err := updateConfigPath(dir)
	if err != nil {
		return errUpdateConfig
	}
	release, err := lockUpdate(ctx, file, controlByte)
	if err != nil {
		return err
	}
	defer release()
	// Admission observes byte 3. Existing workers cancel at the next poll.
	for _, offset := range []uint32{checkByte, downloadByte} {
		unlock, err := lockUpdate(ctx, file, offset)
		if err != nil {
			return err
		}
		defer unlock()
	}
	unlock, err := lockUpdate(ctx, file, configByte)
	if err != nil {
		return err
	}
	defer unlock()
	original, err := readUpdateFile(file)
	if err != nil {
		return errUpdateConfig
	}
	cfg, v, err := decodeUpdateConfig(original)
	if err != nil || v != 4 {
		return errUpdateConfig
	}
	if cfg.Source == "auto" {
		cfg.Source, cfg.MirrorURL = "mirror", ""
	}
	disk := struct {
		Version        int    `json:"schema_version"`
		Source         string `json:"source"`
		MirrorURL      string `json:"mirror_url"`
		Repo           string `json:"repo"`
		ProtectedToken string `json:"protected_token"`
	}{3, cfg.Source, cfg.MirrorURL, cfg.Repo, cfg.protected}
	data, err := json.Marshal(disk)
	if err != nil {
		return errUpdateConfig
	}
	data = append(data, '\n')
	plain, err := json.Marshal(downgradeBackup{revisionOf(data), original})
	if err != nil {
		return errUpdateConfig
	}
	protected, err := protectUpdateToken(string(plain))
	if err != nil || publishUpdateFile(file+".v4.bak", []byte(protected), maxUpdateBackup) != nil {
		return errUpdateConfig
	}
	return publishUpdateFile(file, data, maxUpdateConfig)
}

type automationResult struct {
	// Both ends of this write are captured under configByte. A disable
	// may intentionally apply on top of another window's revision.
	PreviousConfigRevision string `json:"-"`
	ConfigRevision         string `json:"-"`
	Applied                bool   `json:"applied"`
	Persisted              bool   `json:"persisted"`
	Pending                bool   `json:"pending"`
}

// S4b supplies the scheduler. Tests can exercise admission and shutdown with
// synthetic work without starting network activity in production.
type updateCapabilities struct {
	automation, download, cache bool
}

var buildUpdateCapabilities = updateCapabilities{}

func (u *appUpdater) DisableAutomation(ctx context.Context, disableCheck, disableDownload bool) (automationResult, error) {
	off := false
	var check, download *bool
	if disableCheck {
		check = &off
	}
	if disableDownload {
		download = &off
	}
	return u.setAutomation(ctx, "", check, download)
}

func (u *appUpdater) setAutomation(ctx context.Context, revision string, check, download *bool) (result automationResult, err error) {
	if check == nil && download == nil {
		return result, errUpdateConfig
	}
	stopCheck := check != nil && !*check
	stopDownload := stopCheck || download != nil && !*download
	enabling := check != nil && *check || download != nil && *download
	u.mu.Lock()
	if u.ctx.Err() != nil {
		u.mu.Unlock()
		return result, context.Canceled
	}
	u.workers.Add(1)
	defer u.workers.Done()
	if stopCheck {
		u.stopping[0]++
	}
	if stopDownload {
		u.stopping[1]++
	}
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if stopCheck {
			u.stopping[0]--
		}
		if stopDownload {
			u.stopping[1]--
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	defer func() {
		if result.Persisted && u.legacyPath != "" {
			warning := scrubSharedToken(u.legacyPath)
			u.mu.Lock()
			u.config.warning = warning
			u.mu.Unlock()
		}
	}()
	release, err := lockUpdate(ctx, u.path, controlByte)
	if err != nil {
		return result, err
	}
	defer release()
	unlock, err := lockUpdate(ctx, u.path, configByte)
	if err != nil {
		return result, err
	}
	cfg, err := currentConfigLocked(u.path)
	if err != nil {
		u.invalidateConfig()
		unlock()
		return result, err
	}
	previous := cfg.revision
	if enabling && revision != previous {
		u.acceptConfig(cfg)
		unlock()
		return result, errStaleRevision
	}
	if check != nil {
		cfg.AutoCheck = *check
	}
	if download != nil {
		cfg.AutoDownload = *download
	}
	cfg, err = persistV4(u.path, cfg)
	if err != nil {
		u.invalidateConfig()
		unlock()
		return result, err
	}
	u.acceptConfig(cfg)
	result = automationResult{Applied: true, Persisted: true, Pending: stopCheck || stopDownload,
		PreviousConfigRevision: previous, ConfigRevision: cfg.revision}
	u.mu.Lock()
	u.pending = result.Pending
	u.mu.Unlock()
	unlock()

	// Never hold the admission mutex while a worker is draining.
	for i, stop := range []bool{stopCheck, stopDownload} {
		if !stop {
			continue
		}
		drained, waitErr := lockUpdate(ctx, u.path, checkByte+uint32(i))
		if waitErr != nil {
			if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
				return result, nil
			}
			return result, waitErr
		}
		drained()
	}
	unlock, err = lockUpdate(ctx, u.path, configByte)
	if err != nil {
		return result, err
	}
	defer unlock()
	cfg, err = currentConfigLocked(u.path)
	if err != nil {
		u.invalidateConfig()
		return automationResult{}, errUpdateConfig
	}
	u.acceptConfig(cfg)
	u.mu.Lock()
	u.pending = false
	u.mu.Unlock()
	if check != nil && cfg.AutoCheck != *check || download != nil && cfg.AutoDownload != *download {
		return automationResult{}, errStaleRevision
	}
	result.Pending = false
	return result, nil
}

// A negotiated poll observes changes made by another bridge without
// triggering migration or ever launching background work.
func (u *appUpdater) refreshConfig(ctx context.Context) {
	if ctx.Err() != nil || u.path == "" {
		return
	}
	unlock, err := tryUpdateLock(u.path, configByte, true)
	if err != nil {
		if !errors.Is(err, errControlBusy) {
			u.invalidateConfig()
		}
		return
	}
	defer unlock()
	cfg, err := currentConfigLocked(u.path)
	if err != nil {
		u.invalidateConfig()
		return
	}
	u.acceptConfig(cfg)
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.pending {
		return
	}
	for i, on := range []bool{cfg.AutoCheck, cfg.AutoCheck && cfg.AutoDownload} {
		if on {
			continue
		}
		drained, err := tryUpdateLock(u.path, checkByte+uint32(i), true)
		if err != nil {
			return
		}
		drained()
	}
	u.pending = false
}

func (u *appUpdater) invalidateConfig() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.configValid = false
	u.failLocked("无法验证更新设置，自动更新已停用")
}

func (u *appUpdater) acceptConfig(cfg updateConfig) {
	u.mu.Lock()
	defer u.mu.Unlock()
	old := u.config
	if old.Source != cfg.Source || old.MirrorURL != cfg.MirrorURL || old.Repo != cfg.Repo || old.Token != cfg.Token || !u.configValid {
		u.generation++
		if u.activeDownload != nil {
			u.activeDownload.cancel()
		}
		u.resetLocked(cfg)
	} else {
		cfg.warning = old.warning
		u.config = cfg
	}
	u.configValid = true
}

// A lease is released by the worker after it has stopped all I/O. The
// monitor signals cancellation only. Its exit is never evidence of drain.
func (u *appUpdater) admitAutomation(parent context.Context, download bool) (context.Context, func(), error) {
	offset := checkByte
	if download {
		offset = downloadByte
	}
	ctx, cancel := context.WithTimeout(parent, controlTimeout)
	defer cancel()
	unlock, err := lockUpdate(ctx, u.path, configByte)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	gate, err := tryUpdateLock(u.path, controlByte, false)
	if err != nil {
		return nil, nil, err
	}
	defer gate()
	cfg, err := currentConfigLocked(u.path)
	if err != nil {
		u.invalidateConfig()
		return nil, nil, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.capabilities.automation || !u.configValid || u.ctx.Err() != nil || u.stopping[offset-checkByte] != 0 || cfg.revision != u.config.revision ||
		!cfg.AutoCheck || download && (!u.capabilities.download || !cfg.AutoDownload) {
		return nil, nil, errUpdateConfig
	}
	release, err := tryUpdateLock(u.path, offset, false)
	if err != nil {
		return nil, nil, err
	}
	work, stop := context.WithCancel(parent)
	detach := context.AfterFunc(u.ctx, stop)
	u.workers.Add(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(controlPoll)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				data, err := readUpdateFile(u.path)
				if errors.Is(err, os.ErrNotExist) {
					data, err = nil, nil
				}
				if err != nil || revisionOf(data) != cfg.revision {
					stop()
					return
				}
				probe, err := tryUpdateLock(u.path, controlByte, false)
				if err != nil {
					stop()
					return
				}
				probe()
			}
		}
	}()
	return work, sync.OnceFunc(func() { detach(); stop(); <-done; release(); u.workers.Done() }), nil
}
