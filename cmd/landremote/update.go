package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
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

	"landremote/internal/rendezvous"
)

var defaultUpdateRepo = ""
var defaultUpdateMirror = ""
var defaultUpdatePublicKey = ""

// A partial set of linker flags can still enforce signature verification for
// manual updates. It cannot opt a development binary into background work.
func buildAllowsAutomation() bool {
	repo := strings.TrimSpace(defaultUpdateRepo)
	p, err := policyFor(updateConfig{Source: "auto"})
	return repo != "" && validUpdateRepo(repo) && err == nil && p.AutomaticAllowed
}

func buildAllowsAutoDownload() bool    { return buildAllowsAutomation() && buildAllowsPersistentCache() }
func buildAllowsPublicFallback() bool  { return buildAllowsAutomation() }
func buildAllowsPersistentCache() bool { return buildAllowsAutomation() }

// Publishing a v2 manifest is a separate release-tool decision. A desktop
// build may verify v2 evidence, but does not publish releases.
func buildAllowsV2Publishing() bool { return false }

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
	return source == "auto" || source == "" || source == "mirror" || source == "github"
}

func (cfg updateConfig) valid() bool {
	repo := cfg.effectiveRepo()
	return validUpdateSource(cfg.Source) && cfg.validMirror() &&
		validUpdateRepo(repo) && validUpdateToken(cfg.Token) && (cfg.Token == "" || !strings.Contains(repo, cfg.Token))
}

// DesktopUpdateStatus is the updater snapshot sent to the desktop client.
type DesktopUpdateStatus struct {
	publicDisabled        bool
	MirrorProbe           sourceProbeSnapshot `json:"mirrorProbe"`
	GitHubProbe           sourceProbeSnapshot `json:"githubProbe"`
	Summary               string              `json:"summary"`
	Notes                 string              `json:"notes"`
	UpdateSchema          int                 `json:"updateSchema"`
	UpdateNegotiated      bool                `json:"updateNegotiated"`
	AutomationSupported   bool                `json:"automationSupported"`
	BoundInstallSupported bool                `json:"boundInstallSupported"`
	SourceProbeSupported  bool                `json:"sourceProbeSupported"`
	CacheSupported        bool                `json:"cacheSupported"`
	ConfigValid           bool                `json:"configValid"`
	ConfigRevision        string              `json:"configRevision"`
	AutoCheck             bool                `json:"autoCheck"`
	AutoDownload          bool                `json:"autoDownload"`
	AutoCheckEffective    bool                `json:"autoCheckEffective"`
	AutoDownloadEffective bool                `json:"autoDownloadEffective"`
	AutomationPending     bool                `json:"automationPending"`
	AutomationPersisted   bool                `json:"automationPersisted"`
	ResolvedSource        string              `json:"resolvedSource"`
	DownloadSource        string              `json:"downloadSource"`
	OperationOrigin       string              `json:"operationOrigin"`
	ReleaseID             string              `json:"releaseId"`
	DownloadID            string              `json:"downloadId"`
	SignatureVerified     bool                `json:"signatureVerified"`
	UACFreeEligible       bool                `json:"uacFreeEligible"`
	UACFreeReason         string              `json:"uacFreeReason,omitempty"`
	SecurityCritical      bool                `json:"securityCritical"`
	DownloadDeferred      bool                `json:"downloadDeferred"`
	CheckingInBackground  bool                `json:"checkingInBackground"`
	Revalidating          bool                `json:"revalidating"`
	InstallOutcome        string              `json:"installOutcome"`
	InstallNotice         string              `json:"installNotice"`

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
	ReleaseRepo      string `json:"releaseRepo,omitempty"`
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
	RepoPublic *bool          `json:"repo_public,omitempty"`
	Tag        string         `json:"tag_name"`
	Name       string         `json:"name"`
	Body       string         `json:"body"`
	URL        string         `json:"html_url"`
	Assets     []releaseAsset `json:"assets"`
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$`)

func validUpdateRepo(repo string) bool {
	if repo == "" {
		return true
	}
	owner, name, _ := strings.Cut(repo, "/")
	return repoPattern.MatchString(repo) && owner != "." && name != "." && !strings.Contains(repo, "..")
}

func compareSemver(a, b string) (int, error) { return rendezvous.CompareAppVersion(a, b) }

type updateOrigin string

const (
	originManual    updateOrigin = "manual"
	originAutomatic updateOrigin = "automatic"
	originRecovery  updateOrigin = "recovery"
)

var (
	errUpdateConflict   = errors.New("同一版本的发布凭据不一致，已暂停安装")
	errUpdateRollback   = errors.New("忽略低于已确认版本的更新")
	errCacheUnavailable = errors.New("安全更新缓存不可用，请检查本地磁盘和权限")
)

type updateOperation struct {
	ID, Kind, ReleaseID, DownloadID string
	Generation, SourceRev, AutoRev  uint64
	Origin                          updateOrigin
	Cancel                          context.CancelFunc
	Done                            chan struct{}
	ctx                             context.Context
	started                         time.Time
}

// The V4 config controller may cancel the active download before resetLocked.
func (op *updateOperation) cancel() { op.Cancel() }

type stableUpdate struct {
	Release *verifiedRelease
	Cache   *cachedRelease
	// Manual, unapproved releases live only in a leased staging directory.
	transient *cacheStage
	frozen    bool
}

func (s *stableUpdate) clear() {
	if s.Cache != nil {
		s.Cache.Close()
	}
	if s.transient != nil {
		s.transient.Close()
	}
	*s = stableUpdate{}
}

func operationID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (u *appUpdater) beginLocked(kind string, origin updateOrigin, timeout time.Duration) *updateOperation {
	return u.beginContextLocked(u.ctx, kind, origin, timeout)
}

func (u *appUpdater) beginContextLocked(parent context.Context, kind string, origin updateOrigin, timeout time.Duration) *updateOperation {
	u.observeAutomationLocked()
	u.generation++
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	op := &updateOperation{
		ID: operationID(), Kind: kind, Origin: origin, ReleaseID: u.status.ReleaseID,
		Generation: u.generation, SourceRev: u.sourceRev, AutoRev: u.autoRev,
		Cancel: cancel, Done: make(chan struct{}), ctx: ctx, started: time.Now(),
	}
	u.current = op
	u.status.OperationOrigin = string(origin)
	if kind == "download" {
		u.status.DownloadDeferred = false
		if origin == originManual && u.scheduler != nil {
			u.scheduler.manualDownload(op.ReleaseID)
		}
		op.DownloadID = op.ID
		u.activeDownload = op
		u.status.DownloadID = op.ID
	}
	return op
}

func (u *appUpdater) automationStillAllowed(kind string) bool {
	if !u.configValid || !u.capabilities.automation || u.pending || !u.config.AutoCheck || u.stopping[0] != 0 {
		return false
	}
	p, err := policyFor(u.config)
	if err != nil || !p.BackgroundCheckAllowed {
		return false
	}
	switch kind {
	case "check":
		return true
	case "download":
		return p.AutomaticAllowed && u.capabilities.download && u.cache != nil && u.config.AutoDownload && u.stopping[1] == 0
	}
	return false
}

// Automation-only V4 saves replace the in-memory config without resetting
// manual work. An older automation admission must still become obsolete.
func (u *appUpdater) observeAutomationLocked() {
	if u.automationRevision != u.config.revision {
		u.automationRevision = u.config.revision
		u.autoRev++
		u.wakeUpdatesLocked()
	}
}

func (u *appUpdater) currentLocked(op *updateOperation) bool {
	if op == nil || u.current != op || op.Generation != u.generation || op.SourceRev != u.sourceRev ||
		u.closed || u.ctx.Err() != nil || !u.configValid {
		return false
	}
	if op.Origin != originAutomatic {
		return true
	}
	u.observeAutomationLocked()
	return op.AutoRev == u.autoRev && u.automationStillAllowed(op.Kind)
}

// Only the controller or the guarded worker can detach the primary operation.
// Done is closed by the worker, after all of its resources have been released.
func (u *appUpdater) detachLocked() {
	if u.current != nil {
		// cancelDownload invalidates the generation before detaching a live
		// transfer. Config replacement and shutdown cancel its context first.
		if op := u.activeDownload; op != nil && u.generation != op.Generation && op.ctx.Err() == nil && u.scheduler != nil {
			u.scheduler.suppress(op.ReleaseID)
		}
		u.current.Cancel()
		u.current, u.activeDownload = nil, nil
		u.wakeUpdatesLocked()
	}
	u.status.CheckingInBackground, u.status.Revalidating = false, false
}

func (u *appUpdater) finish(op *updateOperation) {
	op.Cancel()
	close(op.Done)
}

type appUpdater struct {
	installOutcome, installNotice, transactionPhase string
	negotiated                                      bool
	scheduler                                       *updateScheduler
	automationAdmitting                             bool
	lastSuccessfulCheck                             time.Time
	current, activeDownload, installing             *updateOperation
	sourceRev, autoRev                              uint64
	automationRevision                              string
	stopNetworkWatch                                func()
	closed                                          bool
	stable                                          stableUpdate
	cache                                           *updateCache
	probes                                          updateProbes
	cooldowns                                       updateCooldowns
	logQueue                                        []updateLogEntry
	capabilities                                    updateCapabilities
	configValid, pending                            bool
	stopping                                        [2]int

	mu                     sync.Mutex
	ctx                    context.Context
	cancel                 context.CancelFunc
	workers                sync.WaitGroup
	path, apiBase, tempDir string
	legacyPath             string
	client, mirrorClient   *http.Client
	launch                 func(string) error

	downloadOptions downloadOptions
	generation      uint64
	saving          bool
	config          updateConfig
	status          desktopUpdateStatus
	verifiedPath    string
	expected        [sha256.Size]byte
}

// Tests inject an isolated root so no test reads a user's approval records.
var openUpdaterCache = func(_ string) (*updateCache, error) { return newUpdateCache("") }

func newAppUpdater(parent context.Context, dir string) *appUpdater {
	ctx, cancel := context.WithCancel(parent)
	file, err := updateConfigPath(dir)
	u := &appUpdater{
		capabilities: buildUpdateCapabilities, ctx: ctx, cancel: cancel, path: file, apiBase: "https://api.github.com",
		client: newUpdateHTTPClient(), mirrorClient: newMirrorUpdateHTTPClient(), launch: launchInstaller,
		downloadOptions: downloadOptions{
			minParallelBytes: 8 << 20, segmentSize: 4 << 20, workers: 4, readTimeout: 30 * time.Second,
		},
	}
	// A later V4 config refresh can repair an invalid configuration without
	// restarting the process. Only restoration depends on a valid config.
	u.cache, _ = openUpdaterCache(dir)
	u.capabilities.automation = u.capabilities.automation || buildAllowsAutomation()
	u.capabilities.download = u.capabilities.download || buildAllowsAutoDownload()
	u.capabilities.cache = u.cache != nil && (u.capabilities.cache || buildAllowsPersistentCache())
	if u.cache != nil {
		u.tempDir = filepath.Join(u.cache.root, "staging")
	}
	var cfg updateConfig
	if err == nil {
		if b2ReleaseEnabled() {
			// Never import shared machine preferences or a legacy token.
			dir = filepath.Dir(file)
		}
		u.legacyPath = sharedUpdatePath(file, dir)
		cfg, err = loadUpdateConfig(file, dir)
	}
	if err != nil {
		u.resetLocked(updateConfig{})
		u.failLocked("无法读取更新设置，请重新配置")
	} else {
		u.configValid = true
		u.resetLocked(cfg)
	}
	return u
}

// Managed automation observes only public state on authenticated control
// IPC. The standalone observer also looks for external SCM domains.
func (b *desktopBridge) startDesktopUpdateScheduler() {
	if b.managed == nil {
		b.startUpdateScheduler()
		return
	}
	u := b.updater
	if !b.updateNegotiated || u == nil || !b2TrustAvailable() {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.negotiated || u.closed || u.ctx.Err() != nil {
		return
	}
	u.negotiated = true
	u.restoreLocked()
	if !u.capabilities.automation {
		return
	}
	var last managedInstallScope
	s := newUpdateScheduler(func(ctx context.Context) updateActivity {
		p, scope := b.inspectInstall(ctx, false)
		if p.Blocked || ctx.Err() != nil {
			return activityUnknown
		}
		prev := last
		last = scope.Managed
		if prev.ServiceEpoch != "" && prev != last {
			return activityUnknown
		}
		return activityIdle
	})
	b.model.setActivityWake(s.activityChanged)
	u.startSchedulerLocked(s)
}

func (u *appUpdater) Close() {
	u.mu.Lock()
	if !u.closed {
		u.closed = true
		u.cancel()
		u.generation++
		u.detachLocked()
		u.invalidateProbesLocked()
		if u.status.State == "checking" || u.status.State == "downloading" {
			u.status.ActiveWorkers, u.status.BytesPerSecond = 0, 0
			u.failLocked("更新操作已取消")
		}
	}
	stopWatch := u.stopNetworkWatch
	scheduler := u.scheduler
	u.mu.Unlock()
	if scheduler != nil {
		<-scheduler.done
	}
	// Wait outside u.mu. An in-flight IP notification invalidates its round
	// using the same mutex.
	if stopWatch != nil {
		stopWatch()
	}
	u.workers.Wait()
	u.mu.Lock()
	u.stable.clear()
	u.mu.Unlock()
	u.client.CloseIdleConnections()
	u.mirrorClient.CloseIdleConnections()
}

func (u *appUpdater) Snapshot() desktopUpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.snapshotLocked()
}

func (u *appUpdater) snapshotLocked() desktopUpdateStatus {
	u.observeAutomationLocked()
	s := u.status
	s.InstallOutcome, s.InstallNotice = u.installOutcome, u.installNotice
	s.UpdateNegotiated = u.negotiated
	s.publicDisabled = false
	s.UpdateSchema = 4
	s.BoundInstallSupported, s.SourceProbeSupported = true, true
	s.AutomationSupported, s.CacheSupported = u.negotiated && u.capabilities.automation, u.capabilities.cache
	s.ConfigValid, s.ConfigRevision = u.configValid, u.config.revision
	s.AutoCheck, s.AutoDownload = u.config.AutoCheck, u.config.AutoDownload
	s.AutomationPending = u.pending || u.stopping[0] > 0 || u.stopping[1] > 0
	s.AutomationPersisted = u.configValid && u.config.revision != revisionOf(nil)
	s.AutoCheckEffective = u.negotiated && u.automationStillAllowed("check") && u.ctx.Err() == nil
	s.AutoDownloadEffective = s.AutoCheckEffective && u.automationStillAllowed("download")
	if !s.AutoDownloadEffective {
		s.DownloadDeferred = false
	}
	s.ResolvedSource = u.config.effectiveSource()
	u.probeSnapshotLocked(&s)
	// Release text is supplied by the remote endpoint. Do not echo credentials
	// even if an authenticated endpoint reflects request data.
	if u.config.Token != "" {
		for _, field := range []*string{&s.ReleaseName, &s.ReleaseNotes, &s.Summary, &s.Notes, &s.ReleaseURL, &s.ReleaseRepo, &s.LatestVersion, &s.AssetName, &s.Message} {
			if mirrorValueContainsToken(*field, u.config.Token) {
				*field = ""
			}
		}
	}
	if u.config.warning != "" {
		s.Message = strings.TrimSpace(s.Message + " " + u.config.warning)
	}
	return s
}

func (u *appUpdater) resetLocked(cfg updateConfig) {
	u.detachLocked()
	u.lastSuccessfulCheck = time.Time{}
	u.wakeUpdatesLocked()
	u.sourceRev++
	u.autoRev++
	u.automationRevision = cfg.revision
	u.invalidateProbesLocked()
	u.probes.publicDisabled = false
	u.stable.clear()
	u.config = cfg
	u.status = initialUpdateStatus(cfg)
	u.verifiedPath = ""
	u.expected = [sha256.Size]byte{}
}

func (u *appUpdater) failLocked(msg string) error {
	if !u.configValid {
		u.detachLocked()
		u.invalidateProbesLocked()
	}
	u.status.State, u.status.Message = "error", msg
	return errors.New(msg)
}

func (u *appUpdater) busyLocked() bool {
	switch u.status.State {
	case "checking", "downloading", "applying", "authorizing", "draining", "launching", "outcome_unknown":
		return true
	}
	return u.saving || u.current != nil || u.installing != nil || u.closed || u.ctx.Err() != nil ||
		u.transactionPhase == "outcome_unknown" || u.transactionPhase == "committed"
}

type updateConfigChange struct {
	RequestID      string  `json:"requestId"`
	ConfigRevision string  `json:"configRevision"`
	Repo           *string `json:"repo"`
	Source         *string `json:"source"`
	MirrorURL      *string `json:"mirrorUrl"`
	Token          string  `json:"token"`
	ClearToken     bool    `json:"clearToken"`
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
	u.saving = true
	u.workers.Add(1)
	defer u.workers.Done()
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(u.ctx, controlTimeout)
	defer cancel()
	err := u.writeConfig(ctx, change)
	u.mu.Lock()
	u.saving = false
	if errors.Is(err, errStaleRevision) {
		// The disk snapshot was refreshed under the lock. A stale editor
		// must not replace another window's release state with an error.
		return err
	}
	if err != nil {
		return u.failLocked(err.Error())
	}
	u.restoreLocked()
	return u.ctx.Err()
}

func (u *appUpdater) writeConfig(ctx context.Context, change updateConfigChange) error {
	unlock, err := lockUpdate(ctx, u.path, configByte)
	if err != nil {
		return err
	}
	cfg, err := currentConfigLocked(u.path)
	if err != nil {
		u.invalidateConfig()
		unlock()
		return err
	}
	if change.ConfigRevision != "" && cfg.revision != change.ConfigRevision {
		u.acceptConfig(cfg)
		unlock()
		return errStaleRevision
	}
	if change.Repo != nil {
		cfg.Repo = *change.Repo
		// Only legacy repo-only requests implicitly select GitHub. A V4
		// patch leaves every omitted field at its locked on-disk value.
		if change.ConfigRevision == "" && change.Source == nil && cfg.Source == "auto" && cfg.Repo != "" && !strings.EqualFold(cfg.Repo, strings.TrimSpace(defaultUpdateRepo)) {
			cfg.Source = "github"
		}
	}
	if change.Source != nil {
		cfg.Source = *change.Source
	}
	if change.MirrorURL != nil {
		cfg.MirrorURL = strings.TrimSpace(*change.MirrorURL)
	}
	if change.ClearToken {
		cfg.Token, cfg.protected = "", ""
	} else if change.Token != "" {
		cfg.Token, cfg.protected = change.Token, ""
	}

	if cfg.Source == "" {
		cfg.Source = migratedSource(cfg)
	}
	if !cfg.valid() {
		unlock()
		return errUpdateConfig
	}
	cfg, err = persistV4(u.path, cfg)
	if err != nil {
		unlock()
		return errors.New("无法保存更新设置")
	}
	u.mu.Lock()
	u.configValid = true
	u.resetLocked(cfg)
	u.mu.Unlock()
	unlock()
	warning := scrubSharedToken(u.legacyPath)
	u.mu.Lock()
	if u.config.revision == cfg.revision {
		u.config.warning = warning
	}
	u.mu.Unlock()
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
	if !u.configValid {
		return desktopUpdateStatus{}, errUpdateConfig
	}
	if u.busyLocked() {
		return desktopUpdateStatus{}, errors.New("更新操作进行中")
	}
	op := u.beginLocked("check", originManual, 15*time.Minute)
	u.runCheckLocked(op, func() {})
	return u.snapshotLocked(), nil
}

func (u *appUpdater) runCheckLocked(op *updateOperation, release func()) {
	previous := u.status
	cfg, prior := u.config, u.stable
	if u.stable.Release != nil && (u.status.State == "available" || u.status.State == "ready") {
		u.status.CheckingInBackground = true
	} else {
		u.status.State, u.status.Message = "checking", "正在检查更新…"
	}
	u.workers.Go(func() {
		defer u.finish(op)
		defer release()
		u.check(op, cfg, prior)
		// A revision change can invalidate an admitted worker while leaving
		// the release intact. Never strand its slot or a checking overlay.
		u.mu.Lock()
		if u.current == op {
			u.detachLocked()
			u.status = previous
		}
		u.mu.Unlock()
	})
}

func initialUpdateStatus(cfg updateConfig) DesktopUpdateStatus {
	return DesktopUpdateStatus{
		State: "idle", Repo: cfg.effectiveRepo(), Source: cfg.effectiveSource(),
		MirrorURL: cfg.effectiveMirrorURL(), DefaultMirrorURL: strings.TrimSpace(defaultUpdateMirror),
		HasToken: cfg.Token != "", CurrentVersion: currentAppVersion(),
	}
}

func persistentAuthority(p sourcePolicy) bool {
	return p.RequireSignature && (p.Authority == "official-mirror" || p.Authority == "official-github")
}

func (u *appUpdater) check(op *updateOperation, cfg updateConfig, prior stableUpdate) {
	result := initialUpdateStatus(cfg)
	result.OperationOrigin = string(op.Origin)
	p, _ := policyFor(cfg)
	// Keep the network deadline independent of hashing a large local release.
	netCtx, cancel := context.WithTimeout(op.ctx, 30*time.Second)
	r, err := u.discover(netCtx, cfg, &result)
	// A legacy source only supplied checksums at download time. Before
	// carrying a ready installer forward, compare its evidence again.
	if err == nil && r != nil && prior.transient != nil && !p.RequireSignature && r.Version == prior.Release.Version {
		r, err = u.fetchReleaseEvidence(netCtx, cfg, p, r.Tag, r.Installer, r.SumsAsset, r.SigAsset, releaseAsset{})
	}
	if netCtx.Err() != nil {
		err = updateNetworkError(netCtx.Err())
	}
	cancel()
	result.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	u.mu.Lock()
	if !u.currentLocked(op) {
		u.mu.Unlock()
		return
	}
	old := u.stable.Release
	same := false
	if result.publicDisabled {
		u.probes.publicDisabled = true
	}
	if err == nil && old != nil {
		order, cmpErr := compareSemver(result.LatestVersion, old.Tag)
		switch {
		case cmpErr != nil || order < 0 || r == nil:
			err = errUpdateRollback
		case order == 0 && (u.stable.frozen || old.ReleaseID != "" && old.ReleaseID != r.ReleaseID):
			err = errUpdateConflict
		case order == 0:
			same = true
			u.status.Revalidating = u.stable.Cache != nil || u.stable.transient != nil
		}
	}
	u.mu.Unlock()

	var lease *cachedRelease
	reuseTransient := false
	if same && prior.transient != nil {
		hold, verifyErr := prior.transient.openVerified(op.ctx, r)
		if verifyErr == nil {
			defer hold.Close()
			reuseTransient = true
		}
	}
	if err == nil && r != nil && persistentAuthority(p) && u.cache != nil {
		// Only discovery raises a channel's high-water mark. A fallback
		// transfer never submits evidence for either discovery authority.
		err = u.cache.approve(op.ctx, r)
		if err == nil {
			var verifyErr error
			lease, verifyErr = u.cache.verifyCachedRelease(op.ctx, p, r.ReleaseID)
			// A missing or damaged local copy leaves the freshly authenticated
			// target available. Never ignore a conflicting or newer approval.
			if errors.Is(verifyErr, errUpdateConflict) || errors.Is(verifyErr, errUpdateRollback) {
				err = verifyErr
			}
		} else if !errors.Is(err, errUpdateRollback) && !errors.Is(err, errUpdateConflict) {
			err = errCacheUnavailable
		}
	}
	if op.ctx.Err() != nil {
		err = updateNetworkError(op.ctx.Err())
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.currentLocked(op) || op.Origin == originAutomatic && op.ctx.Err() == context.Canceled {
		if lease != nil {
			lease.Close()
		}
		return
	}
	u.detachLocked()
	u.recordCheckLocked(op, err)
	u.logUpdate(op, p.DiscoverySource, "check", err)
	if err != nil {
		if lease != nil {
			lease.Close()
		}
		u.status.CheckedAt = result.CheckedAt
		if errors.Is(err, errUpdateConflict) {
			u.stable.frozen = true
			u.failLocked(err.Error())
		} else if u.status.State == "ready" || u.status.State == "available" {
			u.status.Message = err.Error()
		} else {
			u.failLocked(err.Error())
		}
		return
	}
	u.probes.publicDisabled = result.publicDisabled
	if same && (lease != nil || reuseTransient) {
		result.DownloadSource = u.status.DownloadSource
		result.DownloadID = u.status.DownloadID
	}
	if reuseTransient {
		u.status, u.stable.Release = result, r
		u.readyLocked(nil)
		return
	}
	u.stable.clear()
	u.verifiedPath, u.expected = "", [sha256.Size]byte{}
	u.status = result
	u.stable.Release = r
	if r != nil {
		u.status.ReleaseID = r.ReleaseID
		u.status.SecurityCritical, u.status.SignatureVerified = r.SecurityCritical, r.ManifestFormat != ""
	}
	if lease != nil {
		u.readyLocked(lease)
	}
}

func (u *appUpdater) readyLocked(lease *cachedRelease) {
	if r := u.stable.Release; r != nil {
		u.status.ReleaseID = r.ReleaseID
	}
	if lease != nil {
		u.stable.Cache = lease
		u.verifiedPath, u.expected = lease.Path, lease.Release.Expected
		u.status.AssetSize = lease.Release.Installer.Size
	}
	u.status.DownloadedBytes = u.status.AssetSize
	u.status.State, u.status.Progress, u.status.Message = "ready", 100, "下载并校验完成，可立即安装并重启"
}

// Local recovery performs no network I/O. Start a hashing worker only for a
// matching approval. An absent or damaged approval requires online discovery.
func (u *appUpdater) restoreLocked() {
	p, err := policyFor(u.config)
	if err != nil || !u.negotiated || !u.capabilities.cache || !u.configValid || u.busyLocked() || u.cache == nil ||
		!persistentAuthority(p) || u.stable.Release != nil {
		return
	}
	ctx, cancel := context.WithTimeout(u.ctx, 250*time.Millisecond)
	id, err := u.cache.approvedID(ctx, p)
	cancel()
	if err != nil || id == "" {
		return
	}
	op := u.beginLocked("restore", originRecovery, 15*time.Minute)
	op.ReleaseID = id
	u.status.Revalidating = true
	u.workers.Go(func() {
		defer u.finish(op)
		lease, err := u.cache.verifyCachedRelease(op.ctx, p, id)
		u.mu.Lock()
		defer u.mu.Unlock()
		if !u.currentLocked(op) || op.ctx.Err() != nil {
			if lease != nil {
				lease.Close()
			}
			if u.currentLocked(op) {
				u.detachLocked()
			}
			return
		}
		u.detachLocked()
		u.logUpdate(op, p.DiscoverySource, "restore", err)
		if err != nil {
			return
		}
		r := lease.Release
		u.status.DownloadID = ""
		u.stable.Release = r
		u.status.ReleaseID, u.status.LatestVersion, u.status.AssetName = r.ReleaseID, r.Tag, r.Installer.Name
		u.status.SignatureVerified, u.status.SecurityCritical = true, r.SecurityCritical
		u.status.Summary, u.status.Notes = missingUpdateNotes, missingUpdateNotes
		u.status.ReleaseNotes = u.status.Notes
		u.readyLocked(lease)
	})
}

const hashFailure = "安装包 SHA-256 校验失败，已中止更新"

var errInstallerHash = errors.New(hashFailure)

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

func (u *appUpdater) installAllowedLocked() bool {
	return u.configValid && !u.automationAdmitting && !u.stable.frozen && !u.status.Revalidating && u.status.State == "ready" && !u.busyLocked()
}

// The installed helper still owns the final protected copy. Keep the local
// lease through handoff and repeat the complete offline verification here.
func (u *appUpdater) verifyForInstall(op *updateOperation) (func(), error) {
	u.mu.Lock()
	if !u.currentLocked(op) || u.stable.frozen {
		u.mu.Unlock()
		return nil, context.Canceled
	}
	cached := u.stable.Cache != nil
	transient, r := u.stable.transient, u.stable.Release
	path, expected, cfg := u.verifiedPath, u.expected, u.config
	u.mu.Unlock()
	if cached {
		p, err := policyFor(cfg)
		if err != nil {
			return nil, errUpdateConfig
		}
		lease, err := u.cache.verifyCachedRelease(op.ctx, p, op.ReleaseID)
		if err != nil {
			return nil, errors.New("无法复验更新缓存，请重新检查更新")
		}
		if lease.Path != path || lease.Release.Expected != expected {
			lease.Close()
			return nil, errUpdateConflict
		}
		return func() { lease.Close() }, nil
	}
	if transient != nil {
		if r == nil || path != filepath.Join(transient.Dir, r.Installer.Name) || expected != r.Expected {
			return nil, errUpdateConflict
		}
		f, err := transient.openVerified(op.ctx, r)
		if err != nil {
			return nil, err
		}
		return func() { f.Close() }, nil
	}
	f, err := openVerifiedInstaller(op.ctx, path, expected)
	if err != nil {
		return nil, err
	}
	return func() { f.Close() }, nil
}

func (u *appUpdater) PreparedInstaller() (installerPath, expectedSHA256, targetVersion string, ok bool) {
	u.mu.Lock()
	op := u.installing
	if u.installAllowedLocked() {
		op = u.beginLocked("verify-install", originManual, 15*time.Minute)
		u.workers.Add(1)
		defer u.workers.Done()
		defer u.finish(op)
	} else if !u.currentLocked(op) || u.status.State != "authorizing" || u.status.Revalidating {
		u.mu.Unlock()
		return "", "", "", false
	}
	u.status.Revalidating = true
	u.mu.Unlock()
	release, err := u.verifyForInstall(op)
	if release != nil {
		defer release()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.currentLocked(op) {
		return "", "", "", false
	}
	if op.ctx.Err() != nil {
		err = updateNetworkError(op.ctx.Err())
	}
	u.status.Revalidating = false
	if op.Kind == "verify-install" {
		u.detachLocked()
	}
	u.logUpdate(op, u.status.DownloadSource, "verify-install", err)
	if err != nil {
		u.failLocked(err.Error())
		return "", "", "", false
	}
	return u.verifiedPath, hex.EncodeToString(u.expected[:]), u.status.LatestVersion, true
}

// Reserve the exact source and release under the same lock as the install
// slot. A concurrent re-check must never substitute a different package.
func (u *appUpdater) startInstall(permit installPermit, run func(context.Context)) (DesktopUpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.installAllowedLocked() || permit.SourceRev != u.sourceRev || permit.ReleaseID != u.status.ReleaseID {
		return DesktopUpdateStatus{}, errors.New("请先下载并校验安装包")
	}
	op := u.beginLocked("install", originManual, 0)
	u.installing = op
	u.transactionPhase = "preparing"
	message := "正在请求 Windows 管理员授权…"
	if permit.ServiceIntent {
		message = "系统服务正在独立下载并校验官方更新…"
	}
	initial := u.setInstallPhaseLocked("authorizing", message, false)
	u.workers.Go(func() {
		defer u.finish(op)
		run(op.ctx)
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.currentLocked(op) {
			u.detachLocked()
		}
		if u.installing == op {
			u.installing = nil
		}
	})
	return initial, nil
}

func (u *appUpdater) SetInstallPhase(state, message string, handoffCommitted bool) DesktopUpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.currentLocked(u.installing) {
		return u.snapshotLocked()
	}
	return u.setInstallPhaseLocked(state, message, handoffCommitted)
}

func (u *appUpdater) setInstallPhaseLocked(state, message string, handoffCommitted bool) DesktopUpdateStatus {
	switch u.status.State {
	case "ready", "authorizing", "draining":
	default:
		return u.snapshotLocked()
	}
	u.status.State, u.status.Message, u.status.HandoffCommitted = state, message, handoffCommitted
	return u.snapshotLocked()
}

func (u *appUpdater) Apply() error {
	return u.applyInstaller(nil)
}

func (u *appUpdater) applyInstaller(permit *installPermit) error {
	if updateReleaseChannel != "" || !standaloneDomain() {
		return errors.New(updateHelperIncompatible)
	}
	u.mu.Lock()
	if !u.installAllowedLocked() || permit != nil && (permit.SourceRev != u.sourceRev || permit.ReleaseID != u.status.ReleaseID) {
		u.mu.Unlock()
		return errors.New("请先下载并校验安装包")
	}
	file, launch := u.verifiedPath, u.launch
	op := u.beginLocked("install", originManual, 0)
	u.status.State, u.status.Message, u.status.Revalidating = "applying", "正在复验安装包…", true
	u.workers.Add(1)
	u.mu.Unlock()
	defer u.workers.Done()
	defer u.finish(op)

	release, err := u.verifyForInstall(op)
	if release != nil {
		defer release()
	}
	u.mu.Lock()
	if !u.currentLocked(op) {
		u.mu.Unlock()
		return errors.New("更新操作已取消")
	}
	u.status.Revalidating = false
	u.mu.Unlock()
	retry := false
	if err == nil && op.ctx.Err() == nil {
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
	if !u.currentLocked(op) {
		return errors.New("更新操作已取消")
	}
	u.detachLocked()
	u.logUpdate(op, u.status.DownloadSource, "install", err)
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
			return errInstallerHash
		}
	}
	return ctx.Err()
}

// Windows installs its ShellExecuteW implementation during initialization.
var launchInstaller = func(string) error { return errors.New("仅支持 Windows 安装包") }
