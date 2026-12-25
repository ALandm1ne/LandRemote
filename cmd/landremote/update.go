package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"landremote/internal/releasesig"
)

var defaultUpdateRepo = ""
var defaultUpdateMirror = ""
var defaultUpdatePublicKey = ""

const (
	updateConfigName = "update-config.json"
	maxUpdateConfig  = 32 << 10
	maxUpdateToken   = 4096
)

var (
	errUpdateConfig           = errors.New("更新设置无效")
	errUpdatePublicKey        = errors.New("内置发布公钥无效，已中止更新")
	errUpdateMissingSignature = errors.New("新版本缺少 SHA256SUMS.txt.sig 发布签名，已中止更新")
)

type updateConfig struct {
	Source    string
	MirrorURL string
	Repo      string
	Token     string `json:"-"`
	warning   string
}

type storedUpdateConfig struct {
	Source         string `json:"source"`
	MirrorURL      string `json:"mirror_url"`
	Version        int    `json:"schema_version"`
	Repo           string `json:"repo"`
	ProtectedToken string `json:"protected_token"`
}

func validUpdateToken(token string) bool {
	if len(token) > maxUpdateToken {
		return false
	}
	for _, c := range token {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func (cfg updateConfig) effectiveRepo() string {
	if cfg.Repo != "" {
		return cfg.Repo
	}
	return strings.TrimSpace(defaultUpdateRepo)
}

func (cfg updateConfig) effectiveMirrorURL() string {
	if custom := strings.TrimSpace(cfg.MirrorURL); custom != "" {
		return custom
	}
	return strings.TrimSpace(defaultUpdateMirror)
}

func (cfg updateConfig) effectiveSource() string {
	if cfg.Source != "" {
		return cfg.Source
	}
	if cfg.effectiveMirrorURL() != "" && (cfg.Repo == "" || strings.EqualFold(cfg.Repo, strings.TrimSpace(defaultUpdateRepo))) {
		return "mirror"
	}
	return "github"
}

func (cfg updateConfig) requiresReleaseSignature() bool {
	if strings.TrimSpace(defaultUpdatePublicKey) == "" {
		return false
	}
	switch cfg.effectiveSource() {
	case "mirror":
		mirror := strings.TrimSpace(defaultUpdateMirror)
		return mirror == "" || strings.EqualFold(cfg.effectiveMirrorURL(), mirror)
	case "github":
		repo := strings.TrimSpace(defaultUpdateRepo)
		return repo == "" || strings.EqualFold(cfg.effectiveRepo(), repo)
	}
	return false
}

func validMirrorURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 512 || strings.ContainsAny(raw, "?#") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && secureUpdateURL(u) && cleanUpdatePath(u.Path) && strings.HasSuffix(u.Path, ".json")
}

func cleanUpdatePath(p string) bool {
	return path.Clean(p) == p && !strings.ContainsRune(p, '\\')
}

func (cfg updateConfig) validMirror() bool {
	mirror := strings.TrimSpace(cfg.MirrorURL)
	return validMirrorURL(mirror) && !mirrorValueContainsToken(mirror, cfg.Token)
}

func validUpdateSource(source string) bool {
	return source == "" || source == "mirror" || source == "github"
}

func (cfg updateConfig) valid() bool {
	repo := cfg.effectiveRepo()
	return validUpdateSource(cfg.Source) && cfg.validMirror() &&
		validUpdateRepo(repo) && validUpdateToken(cfg.Token) && (cfg.Token == "" || !strings.Contains(repo, cfg.Token))
}

func saveUpdateConfig(file string, cfg updateConfig) error {
	if file == "" || !cfg.valid() {
		return errUpdateConfig
	}
	disk := storedUpdateConfig{Version: 3, Source: cfg.Source, MirrorURL: strings.TrimSpace(cfg.MirrorURL), Repo: cfg.Repo}
	if cfg.Token != "" {
		var err error
		disk.ProtectedToken, err = protectUpdateToken(cfg.Token)
		if err != nil {
			return errUpdateConfig
		}
	}
	data, err := json.Marshal(disk)
	if err != nil || len(data)+1 > maxUpdateConfig || prepareUpdateDir(filepath.Dir(file)) != nil {
		return errUpdateConfig
	}
	return writePreferenceJSON(file, ".update-config-*", disk)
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

func sharedUpdatePath(file, dir string) string {
	legacy, err := filepath.Abs(filepath.Join(dir, updateConfigName))
	if err != nil || strings.EqualFold(file, legacy) {
		return ""
	}
	return legacy
}

func readUpdateFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readUpdateData(f, maxUpdateConfig)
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
	if err != nil || decodeSettings(data, &old, "repo") != nil {
		return cleanupWarning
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

func loadUpdateConfig(file, dir string) (updateConfig, error) {
	var cfg updateConfig
	legacy := sharedUpdatePath(file, dir)
	data, err := readUpdateFile(file)
	shared := errors.Is(err, os.ErrNotExist) && legacy != ""
	if shared {
		data, err = readUpdateFile(legacy)
	}
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, errUpdateConfig
	}
	if shared {
		var old sharedUpdateConfig
		if decodeSettings(data, &old, "repo") != nil {
			return cfg, errUpdateConfig
		}
		cfg.Repo, cfg.Token = strings.TrimSpace(defaultUpdateRepo), old.Token
		if old.Repo != "" && !strings.EqualFold(old.Repo, cfg.Repo) {
			cfg.warning = "已忽略共享设置中的非默认仓库，请在个人更新设置中配置自定义仓库。"
		}
		if mirror := strings.TrimSpace(old.MirrorURL); mirror != "" && mirror != strings.TrimSpace(defaultUpdateMirror) {
			cfg.warning = strings.TrimSpace(cfg.warning + " 已忽略共享设置中的非默认镜像，请在个人更新设置中配置自定义镜像。")
		}
		if saveUpdateConfig(file, cfg) != nil {
			return updateConfig{}, errUpdateConfig
		}
	} else if cfg, err = loadPrivateUpdateConfig(file, data); err != nil {
		return updateConfig{}, err
	}
	cfg.warning = strings.TrimSpace(cfg.warning + " " + scrubSharedToken(legacy))
	return cfg, nil
}

func loadPrivateUpdateConfig(file string, data []byte) (updateConfig, error) {
	var disk storedUpdateConfig
	if decodeSettings(data, &disk, "schema_version", "repo", "protected_token") == nil {
		cfg := updateConfig{Repo: disk.Repo}
		switch disk.Version {
		case 2:
		case 3:
			if decodeSettings(data, &disk, "source", "mirror_url") != nil {
				return updateConfig{}, errUpdateConfig
			}
			cfg.Source, cfg.MirrorURL = disk.Source, disk.MirrorURL
		default:
			return updateConfig{}, errUpdateConfig
		}
		if disk.ProtectedToken != "" {
			var err error
			cfg.Token, err = unprotectUpdateToken(disk.ProtectedToken)
			if err != nil {
				return updateConfig{}, errUpdateConfig
			}
		}
		if !cfg.valid() {
			return updateConfig{}, errUpdateConfig
		}
		return cfg, nil
	}
	var old legacyUpdateConfig
	if decodeSettings(data, &old, "repo") != nil || (old.Version != 0 && old.Version != 1) {
		return updateConfig{}, errUpdateConfig
	}
	cfg := updateConfig{Repo: old.Repo, Token: old.Token}
	if saveUpdateConfig(file, cfg) != nil {
		return updateConfig{}, errUpdateConfig
	}
	return cfg, nil
}

// DesktopUpdateStatus is the updater snapshot sent to the desktop client.
type DesktopUpdateStatus struct {
	Source           string `json:"source"`
	MirrorURL        string `json:"mirrorUrl"`
	DefaultMirrorURL string `json:"defaultMirrorUrl,omitempty"`
	State            string `json:"state"`
	Repo             string `json:"repo"`
	HasToken         bool   `json:"hasToken"`
	CurrentVersion   string `json:"currentVersion"`
	LatestVersion    string `json:"latestVersion"`
	ReleaseName      string `json:"releaseName"`
	ReleaseNotes     string `json:"releaseNotes"`
	ReleaseURL       string `json:"releaseUrl"`
	AssetName        string `json:"assetName"`
	AssetSize        int64  `json:"assetSize"`
	DownloadedBytes  int64  `json:"downloadedBytes"`
	Progress         int    `json:"progress"`
	DownloadMode     string `json:"downloadMode,omitempty"`
	ActiveWorkers    int    `json:"activeWorkers,omitempty"`
	BytesPerSecond   int64  `json:"bytesPerSecond,omitempty"`
	HandoffCommitted bool   `json:"handoffCommitted,omitempty"`
	Message          string `json:"message"`
	CheckedAt        string `json:"checkedAt"`
}

type desktopUpdateStatus = DesktopUpdateStatus

type releaseAsset struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	BrowserURL string `json:"browser_download_url"`
	Size       int64  `json:"size"`
}
type githubRelease struct {
	Tag    string         `json:"tag_name"`
	Name   string         `json:"name"`
	Body   string         `json:"body"`
	URL    string         `json:"html_url"`
	Assets []releaseAsset `json:"assets"`
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$`)

func validUpdateRepo(repo string) bool {
	if repo == "" {
		return true
	}
	owner, name, _ := strings.Cut(repo, "/")
	return repoPattern.MatchString(repo) && owner != "." && name != "." && !strings.Contains(repo, "..")
}

var versionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var numericID = regexp.MustCompile(`^[0-9]+$`)

func parseVersion(s string) ([]string, error) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return nil, errors.New("版本号格式无效")
	}
	parts := m[1:4]
	if m[4] != "" {
		for _, id := range strings.Split(m[4], ".") {
			if numericID.MatchString(id) && len(id) > 1 && id[0] == '0' {
				return nil, errors.New("预发布版本号格式无效")
			}
			parts = append(parts, id)
		}
	}
	return parts, nil
}

// Compare numeric identifiers by length first, without integer overflow.
func compareSemver(a, b string) (int, error) {
	x, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	y, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < min(len(x), len(y)); i++ {
		l, r := x[i], y[i]
		if l == r {
			continue
		}
		ln, rn := numericID.MatchString(l), numericID.MatchString(r)
		switch {
		case ln && !rn:
			return -1, nil
		case !ln && rn:
			return 1, nil
		case ln && len(l) != len(r):
			return cmp.Compare(len(l), len(r)), nil
		default:
			return strings.Compare(l, r), nil
		}
	}
	if len(x) == 3 || len(y) == 3 {
		return cmp.Compare(len(y), len(x)), nil
	}
	return cmp.Compare(len(x), len(y)), nil
}

type appUpdater struct {
	mu                     sync.Mutex
	ctx                    context.Context
	cancel                 context.CancelFunc
	workers                sync.WaitGroup
	path, apiBase, tempDir string
	legacyPath             string
	client, mirrorClient   *http.Client
	launch                 func(string) error

	downloadOptions      downloadOptions
	activeDownload       *downloadOperation
	generation           uint64
	saving               bool
	config               updateConfig
	status               desktopUpdateStatus
	installer, sums, sig releaseAsset
	verifiedPath         string
	expected             [sha256.Size]byte
}

func newAppUpdater(parent context.Context, dir string) *appUpdater {
	ctx, cancel := context.WithCancel(parent)
	file, err := updateConfigPath(dir)
	u := &appUpdater{
		ctx: ctx, cancel: cancel, path: file, apiBase: "https://api.github.com",
		tempDir: os.TempDir(), client: newUpdateHTTPClient(), mirrorClient: newMirrorUpdateHTTPClient(), launch: launchInstaller,
		downloadOptions: downloadOptions{
			minParallelBytes: 8 << 20, segmentSize: 4 << 20, workers: 4, readTimeout: 30 * time.Second,
		},
	}
	var cfg updateConfig
	if err == nil {
		u.legacyPath = sharedUpdatePath(file, dir)
		cfg, err = loadUpdateConfig(file, dir)
	}
	if err != nil {
		u.resetLocked(updateConfig{})
		u.failLocked("无法读取更新设置，请重新配置")
	} else {
		u.resetLocked(cfg)
	}
	return u
}

func (u *appUpdater) Close() {
	u.mu.Lock()
	u.cancel()
	u.generation++
	if u.status.State == "checking" || u.status.State == "downloading" {
		u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
		u.failLocked("更新操作已取消")
	}
	u.mu.Unlock()
	u.workers.Wait()
	u.client.CloseIdleConnections()
	u.mirrorClient.CloseIdleConnections()
}

func (u *appUpdater) Snapshot() desktopUpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.snapshotLocked()
}

func (u *appUpdater) snapshotLocked() desktopUpdateStatus {
	s := u.status
	if u.config.warning != "" {
		s.Message = strings.TrimSpace(s.Message + " " + u.config.warning)
	}
	return s
}

func (u *appUpdater) resetLocked(cfg updateConfig) {
	u.config = cfg
	u.status = desktopUpdateStatus{
		State: "idle", Repo: cfg.effectiveRepo(), Source: cfg.effectiveSource(),
		MirrorURL: cfg.effectiveMirrorURL(), DefaultMirrorURL: strings.TrimSpace(defaultUpdateMirror),
		HasToken: cfg.Token != "", CurrentVersion: currentAppVersion(),
	}
	u.installer, u.sums, u.sig = releaseAsset{}, releaseAsset{}, releaseAsset{}
	u.verifiedPath = ""
	u.expected = [sha256.Size]byte{}
}

func (u *appUpdater) failLocked(msg string) error {
	u.status.State, u.status.Message = "error", msg
	return errors.New(msg)
}

func (u *appUpdater) busyLocked() bool {
	switch u.status.State {
	case "checking", "downloading", "applying", "authorizing", "draining", "launching":
		return true
	}
	return u.saving || u.ctx.Err() != nil
}

type updateConfigChange struct {
	Repo       *string `json:"repo"`
	Source     *string `json:"source"`
	MirrorURL  *string `json:"mirrorUrl"`
	Token      string  `json:"token"`
	ClearToken bool    `json:"clearToken"`
}

func (u *appUpdater) SetConfig(repo, token string, clear bool) error {
	return u.setConfig(updateConfigChange{Repo: &repo, Token: token, ClearToken: clear})
}

func (u *appUpdater) setConfig(change updateConfigChange) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busyLocked() {
		return errors.New("更新操作进行中")
	}
	cfg := u.config
	if change.Repo != nil {
		cfg.Repo = *change.Repo
	}
	if change.Source != nil {
		cfg.Source = *change.Source
	}
	if change.MirrorURL != nil {
		cfg.MirrorURL = strings.TrimSpace(*change.MirrorURL)
	}
	if change.ClearToken {
		cfg.Token = ""
	} else if change.Token != "" {
		cfg.Token = change.Token
	}
	if !validUpdateRepo(cfg.Repo) {
		return u.failLocked("GitHub 仓库格式应为 owner/repo")
	}
	if !validUpdateSource(cfg.Source) {
		return u.failLocked("更新源无效")
	}
	if !cfg.validMirror() {
		return u.failLocked("镜像地址必须为有效的 HTTPS JSON 地址")
	}
	if !cfg.valid() {
		return u.failLocked("访问令牌格式无效")
	}
	u.saving = true
	u.workers.Add(1)
	defer u.workers.Done()
	u.mu.Unlock()
	err := saveUpdateConfig(u.path, cfg)
	if err == nil {
		cfg.warning = scrubSharedToken(u.legacyPath)
	}
	u.mu.Lock()
	u.saving = false
	if err != nil {
		return u.failLocked("无法保存更新设置")
	}
	if u.ctx.Err() != nil {
		return u.ctx.Err()
	}
	u.resetLocked(cfg)
	return nil
}

func readUpdateData(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, updateNetworkError(err)
	}
	if int64(len(data)) > limit {
		return nil, errors.New("无法读取更新数据或数据过大")
	}
	return data, nil
}

func (u *appUpdater) StartCheck() error {
	_, err := u.startCheck()
	return err
}

// Return the initial snapshot even when the worker finishes before the JSONL reply.
func (u *appUpdater) startCheck() (desktopUpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busyLocked() {
		return desktopUpdateStatus{}, errors.New("更新操作进行中")
	}
	cfg := u.config
	u.resetLocked(cfg)
	u.status.State, u.status.Message = "checking", "正在检查更新…"
	u.generation++
	gen := u.generation
	status := u.status
	u.workers.Add(1)
	go func() {
		defer u.workers.Done()
		ctx, cancel := context.WithTimeout(u.ctx, 30*time.Second)
		defer cancel()
		release, err := u.latest(ctx, cfg)
		var installer, sums, sig releaseAsset
		result := status
		result.CheckedAt = time.Now().UTC().Format(time.RFC3339)
		if err == nil {
			installer, sums, sig, err = describeRelease(&result, release, cfg.requiresReleaseSignature())
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		if gen != u.generation {
			return
		}
		u.status = result
		if err != nil {
			u.failLocked(err.Error())
			return
		}
		u.installer, u.sums, u.sig = installer, sums, sig
	}()
	return u.snapshotLocked(), nil
}

func boundedUpdateText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func describeRelease(s *desktopUpdateStatus, r githubRelease, requireSig bool) (installer, sums, sig releaseAsset, err error) {
	if len(r.Tag) > 128 {
		return installer, sums, sig, errors.New("无法识别发布版本号")
	}
	order, err := compareSemver(r.Tag, s.CurrentVersion)
	if err != nil {
		return installer, sums, sig, errors.New("无法识别发布版本号")
	}
	s.LatestVersion = r.Tag
	if order <= 0 {
		s.State, s.Message = "up_to_date", "当前已是最新版本"
		return installer, sums, sig, nil
	}
	if requireSig {
		if _, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey); err != nil {
			return installer, sums, sig, errUpdatePublicKey
		}
	}
	want := "LandRemote-Setup-" + strings.TrimPrefix(r.Tag, "v") + "-x64.exe"
	for _, a := range r.Assets {
		switch {
		case strings.EqualFold(a.Name, "SHA256SUMS.txt"):
			if sums.Name != "" || a.Name != "SHA256SUMS.txt" {
				return installer, sums, sig, errors.New("SHA256SUMS.txt 重复或名称无效")
			}
			sums = a
		case strings.EqualFold(a.Name, "SHA256SUMS.txt.sig"):
			if sig.Name != "" || a.Name != "SHA256SUMS.txt.sig" || a.Size < 0 || a.Size > releasesig.MaxSignatureFileSize {
				return installer, sums, sig, errors.New("SHA256SUMS.txt.sig 重复、名称或大小无效")
			}
			sig = a
		case strings.HasPrefix(strings.ToLower(a.Name), "landremote-setup-") && strings.HasSuffix(strings.ToLower(a.Name), ".exe"):
			if installer.Name != "" || a.Name != want || a.Size < 0 || a.Size > maxInstallerSize {
				return installer, sums, sig, errors.New("Windows x64 安装包重复或与发布版本不匹配")
			}
			installer = a
		}
	}
	if installer.Name == "" {
		return installer, sums, sig, errors.New("新版本缺少 Windows x64 安装包")
	}
	if sums.Name == "" {
		return installer, sums, sig, errors.New("新版本缺少 SHA256SUMS.txt 校验文件")
	}
	if requireSig && sig.Name == "" {
		return installer, sums, sig, errUpdateMissingSignature
	}
	s.ReleaseName = boundedUpdateText(r.Name, 256)
	s.ReleaseNotes = boundedUpdateText(r.Body, 16<<10)
	if s.Source == "mirror" {
		if validMirrorReleaseURL(r.URL) {
			s.ReleaseURL = r.URL
		}
	} else if len(r.URL) <= 2048 && strings.HasPrefix(r.URL, "https://github.com/"+s.Repo+"/") {
		if link, e := url.Parse(r.URL); e == nil && path.Clean(link.Path) == link.Path && !strings.Contains(link.Path, "\\") && link.RawQuery == "" && link.Fragment == "" {
			s.ReleaseURL = r.URL
		}
	}
	s.AssetName, s.AssetSize = installer.Name, installer.Size
	s.State, s.Message = "available", "发现新版本 "+r.Tag
	return installer, sums, sig, nil
}

func validMirrorReleaseURL(raw string) bool {
	if len(raw) > 2048 || !strings.HasPrefix(raw, "https://github.com/") || strings.ContainsAny(raw, "?#") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !cleanUpdatePath(u.Path) {
		return false
	}
	repo, tag, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/releases/tag/")
	return ok && repo != "" && validUpdateRepo(repo) && tag != ""
}

func (u *appUpdater) latest(ctx context.Context, cfg updateConfig) (githubRelease, error) {
	var r githubRelease
	var res *http.Response
	var err error
	if cfg.effectiveSource() == "mirror" {
		mirror := cfg.effectiveMirrorURL()
		if mirror == "" {
			return r, errors.New("请先在设置中配置镜像地址")
		}
		if !validMirrorURL(mirror) {
			return r, errors.New("镜像地址无效")
		}
		res, err = u.fetch(ctx, mirrorRequest(cfg, mirror, "application/json", false))
	} else {
		repo := cfg.effectiveRepo()
		if repo == "" {
			return r, errors.New("请先在设置中配置 GitHub 仓库（owner/repo）")
		}
		if !validUpdateRepo(repo) {
			return r, errors.New("GitHub 仓库格式应为 owner/repo")
		}
		res, err = u.get(ctx, u.apiBase+"/repos/"+repo+"/releases/latest", "application/vnd.github+json", cfg.Token)
	}
	if err != nil {
		return r, err
	}
	defer res.Body.Close()
	data, err := readUpdateData(res.Body, 4<<20)
	if err != nil {
		return r, err
	}
	if json.Unmarshal(data, &r) != nil {
		return r, errors.New("无法解析发布信息")
	}
	if cfg.Token != "" {
		for _, field := range []string{r.Tag, r.Name, r.Body, r.URL} {
			if strings.Contains(field, cfg.Token) {
				return r, errors.New("发布信息包含敏感内容")
			}
		}
		for _, a := range r.Assets {
			if strings.Contains(a.Name, cfg.Token) {
				return r, errors.New("资源名称包含敏感内容")
			}
		}
	}
	return r, nil
}

func parseUpdateChecksum(data []byte, name string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	invalid := errors.New("SHA256SUMS.txt 缺少有效的安装包校验值")
	found := false
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if len(line) <= 66 || (line[64:66] != "  " && line[64:66] != " *") {
			return sum, invalid
		}
		digest, err := hex.DecodeString(line[:64])
		if err != nil {
			return sum, invalid
		}
		if line[66:] == name {
			if found {
				return sum, invalid
			}
			copy(sum[:], digest)
			found = true
		}
	}
	if !found || scanner.Err() != nil {
		return sum, invalid
	}
	return sum, nil
}

const hashFailure = "安装包 SHA-256 校验失败，已中止更新"

var errInstallCancelled = errors.New("已取消系统授权，可重试安装")

func (u *appUpdater) rejectApply(message string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State == "ready" {
		u.status.Message = message
	}
	return errors.New(message)
}

// Keep the handle open through ShellExecute in the legacy path. The elevated
// helper independently verifies its own protected copy before reporting ready.
func openVerifiedInstaller(ctx context.Context, path string, expected [sha256.Size]byte) (*os.File, error) {
	f, err := openUpdateInstaller(path)
	if err != nil {
		return nil, errors.New("无法打开已下载的安装包，请重新下载")
	}
	if err := verifyInstaller(ctx, f, expected); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (u *appUpdater) PreparedInstaller() (installerPath, expectedSHA256, targetVersion string, ok bool) {
	u.mu.Lock()
	if (u.status.State != "ready" && u.status.State != "authorizing") || u.saving || u.ctx.Err() != nil {
		u.mu.Unlock()
		return "", "", "", false
	}
	path, expected, version := u.verifiedPath, u.expected, u.status.LatestVersion
	gen, state := u.generation, u.status.State
	u.mu.Unlock()

	f, err := openVerifiedInstaller(u.ctx, path, expected)
	if err == nil {
		f.Close()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if gen != u.generation || u.ctx.Err() != nil || u.verifiedPath != path || u.status.State != state {
		return "", "", "", false
	}
	if err != nil {
		u.failLocked(err.Error())
		return "", "", "", false
	}
	return path, hex.EncodeToString(expected[:]), version, true
}

// Reserve the release before starting any slow I/O. Close cancels and joins
// this worker just like a check or download, including any rollback it owns.
func (u *appUpdater) startInstall(run func(context.Context)) (DesktopUpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State != "ready" || u.busyLocked() {
		return DesktopUpdateStatus{}, errors.New("请先下载并校验安装包")
	}
	u.generation++
	initial := u.setInstallPhaseLocked("authorizing", "正在请求 Windows 管理员授权…", false)
	u.workers.Go(func() { run(u.ctx) })
	return initial, nil
}

func (u *appUpdater) SetInstallPhase(state, message string, handoffCommitted bool) DesktopUpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.setInstallPhaseLocked(state, message, handoffCommitted)
}

func (u *appUpdater) setInstallPhaseLocked(state, message string, handoffCommitted bool) DesktopUpdateStatus {
	// A stale phase notification cannot replace a download or reopen a handoff.
	switch u.status.State {
	case "ready", "authorizing", "draining":
	default:
		return u.snapshotLocked()
	}
	u.status.State, u.status.Message, u.status.HandoffCommitted = state, message, handoffCommitted
	return u.snapshotLocked()
}

func (u *appUpdater) Apply() error {
	u.mu.Lock()
	if u.status.State != "ready" || u.busyLocked() {
		u.mu.Unlock()
		return errors.New("请先下载并校验安装包")
	}
	file, expected, launch := u.verifiedPath, u.expected, u.launch
	u.status.State, u.status.Message = "applying", "正在复验安装包…"
	u.generation++
	gen := u.generation
	u.workers.Add(1)
	u.mu.Unlock()
	defer u.workers.Done()

	f, err := openVerifiedInstaller(u.ctx, file, expected)
	if err == nil {
		defer f.Close()
	}
	retry := false
	if err == nil && u.ctx.Err() == nil {
		if launchErr := launch(file); launchErr != nil {
			retry = true
			err = errors.New("无法启动安装程序，请确认系统授权")
			if errors.Is(launchErr, errInstallCancelled) {
				err = errInstallCancelled
			}
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if gen != u.generation || u.ctx.Err() != nil {
		return u.failLocked("更新操作已取消")
	}
	if retry {
		u.status.State, u.status.Message = "ready", err.Error()
		return err
	}
	if err != nil {
		return u.failLocked(err.Error())
	}
	u.status.Message = "正在启动安装程序并退出客户端…"
	u.status.HandoffCommitted = true
	return nil
}

func verifyInstaller(ctx context.Context, f io.Reader, expected [sha256.Size]byte) error {
	h := sha256.New()
	buf := make([]byte, 64<<10)
	for ctx.Err() == nil {
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF && subtle.ConstantTimeCompare(expected[:], h.Sum(nil)) == 1 {
			return nil
		}
		if err != nil {
			return errors.New(hashFailure)
		}
	}
	return ctx.Err()
}

// Windows installs its ShellExecuteW implementation during initialization.
var launchInstaller = func(string) error { return errors.New("仅支持 Windows 安装包") }
