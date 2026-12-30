package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
	"landremote/internal/winupdate"
)

// Like defaultUpdateRepo, this string can be supplied by an official build
// via -X. Explicit repo_public=false still takes precedence.
var updateRepoPublicCapability = ""
var defaultUpdateRepoPublic = updateRepoPublicCapability == "true"

// Only the Full build may discover B2 artifacts. The selected channel is
// immutable for this process and cannot be selected by metadata or settings.
var updateReleaseChannel = ""

func b2ReleaseEnabled() bool {
	if updateReleaseChannel != "b2" {
		return false
	}
	order, err := compareSemver(currentAppVersion(), managedstate.MinimumVersion)
	return err == nil && order >= 0
}

func b2TrustAvailable() bool {
	_, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey)
	return b2ReleaseEnabled() && err == nil
}

const (
	maxLatestBytes = 4 << 20
	maxSumsBytes   = 256 << 10
)

type sourcePolicy struct {
	DiscoverySource, Authority, TrustID                        string
	RequireSignature, BackgroundCheckAllowed, AutomaticAllowed bool
	PublicAssetAllowed, FallbackAllowed                        bool
}

func (cfg updateConfig) effectiveRepo() string {
	if cfg.Repo != "" {
		return cfg.Repo
	}
	return strings.TrimSpace(defaultUpdateRepo)
}

func (cfg updateConfig) effectiveMirrorURL() string {
	if custom := strings.TrimSpace(cfg.MirrorURL); cfg.Source != "auto" && custom != "" {
		return custom
	}
	return strings.TrimSpace(defaultUpdateMirror)
}

func (cfg updateConfig) effectiveSource() string {
	switch cfg.Source {
	case "auto", "mirror":
		return "mirror"
	case "github":
		return "github"
	case "": // v0.2.0 config migration only
		if cfg.effectiveMirrorURL() != "" && (cfg.Repo == "" || strings.EqualFold(cfg.Repo, strings.TrimSpace(defaultUpdateRepo))) {
			return "mirror"
		}
		return "github"
	default:
		return ""
	}
}

func officialMirror(raw string) bool {
	baked := strings.TrimSpace(defaultUpdateMirror)
	if raw == "" || baked == "" || !validMirrorURL(raw) || !validMirrorURL(baked) {
		return false
	}
	a, _ := url.Parse(raw)
	b, _ := url.Parse(baked)
	port := func(u *url.URL) string {
		if u.Port() == "" {
			return "443"
		}
		return u.Port()
	}
	return strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b) && a.EscapedPath() == b.EscapedPath()
}

func policyFor(cfg updateConfig) (sourcePolicy, error) {
	var p sourcePolicy
	if !cfg.valid() || updateReleaseChannel != "" && !b2ReleaseEnabled() {
		return p, errUpdateConfig
	}
	p.DiscoverySource = cfg.effectiveSource()
	repo, mirror := strings.TrimSpace(defaultUpdateRepo), strings.TrimSpace(defaultUpdateMirror)
	knownRepo := repo != "" && validUpdateRepo(repo)
	var official, noDefault bool
	switch p.DiscoverySource {
	case "mirror":
		raw := cfg.effectiveMirrorURL()
		if raw == "" {
			return p, errors.New("请先在设置中配置镜像地址")
		}
		if !validMirrorURL(raw) || mirrorValueContainsToken(raw, cfg.Token) {
			return p, errors.New("镜像地址无效")
		}
		official, noDefault = officialMirror(raw), mirror == ""
		if cfg.Source == "auto" {
			endpoint, _ := url.Parse(raw)
			switch strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), ".") {
			case "api.github.com", "github.com":
				return p, errUpdateConfig
			}
		}
		p.Authority = "custom-mirror-" + revisionOf([]byte(raw))
	case "github":
		if cfg.effectiveRepo() == "" {
			return p, errors.New("请先在设置中配置 GitHub 仓库（owner/repo）")
		}
		official, noDefault = knownRepo && strings.EqualFold(repo, cfg.effectiveRepo()), repo == ""
		p.Authority = "custom-github-" + revisionOf([]byte(strings.ToLower(cfg.effectiveRepo())))
	default:
		return p, errUpdateConfig
	}
	if official {
		p.Authority = "official-" + p.DiscoverySource
	} else if b2ReleaseEnabled() {
		// Full has no checksum-only or custom-source downgrade.
		return sourcePolicy{}, errUpdateConfig
	}
	// Preserve the legacy signature requirement for builds that pin keys
	// without baking in a channel. Such a channel remains manual-only.
	p.RequireSignature = official || noDefault && strings.TrimSpace(defaultUpdatePublicKey) != ""
	if p.RequireSignature {
		if keys, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey); err == nil {
			canonical := make([]string, len(keys))
			for i, key := range keys {
				canonical[i] = releasesig.FormatPublicKey(key)
			}
			slices.Sort(canonical)
			domain := "trust"
			if b2ReleaseEnabled() {
				domain = "trust-b2"
			}
			p.TrustID = updateDigest(domain, slices.Compact(canonical)...)
		}
	}
	p.BackgroundCheckAllowed = official && p.TrustID != ""
	p.AutomaticAllowed = p.BackgroundCheckAllowed
	p.PublicAssetAllowed = p.AutomaticAllowed && knownRepo
	p.FallbackAllowed = p.PublicAssetAllowed && officialMirror(mirror)
	return p, nil
}

func (cfg updateConfig) requiresReleaseSignature() bool {
	p, err := policyFor(cfg)
	return err == nil && p.RequireSignature
}

// All components, including the domain, have a four-byte big-endian length.
// Digest components are lowercase hexadecimal so IDs have one representation
// in memory, on the wire, and when reconstructed from an offline receipt.
func updateDigest(domain string, fields ...string) string {
	h := sha256.New()
	write := func(s string) {
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(s)))
		h.Write(size[:])
		io.WriteString(h, s)
	}
	write("LandRemote/update/v1/" + domain)
	for _, s := range fields {
		write(s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type verifiedRelease struct {
	Sums, Signature, Descriptor                            []byte
	SumsSHA256, SignatureSHA256, ManifestFormat            string
	Expected                                               [sha256.Size]byte
	SecurityCritical, PublicAllowed                        bool
	Authority, TrustID, Tag, Version, ContentID, ReleaseID string
	Installer, SumsAsset, SigAsset                         releaseAsset
}

func updateInstallerName(tag string) string {
	if b2ReleaseEnabled() {
		return releasesig.B2InstallerName(tag)
	}
	return "LandRemote-Setup-" + releasesig.CanonicalVersion(tag) + "-x64.exe"
}

func validUpdateTag(tag string) bool {
	if len(tag) > 128 {
		return false
	}
	_, err := compareSemver(tag, "0.0.0")
	return err == nil
}

func publicAssetURL(tag, name string) string {
	repo := strings.TrimSpace(defaultUpdateRepo)
	if repo == "" || !validUpdateRepo(repo) || !validUpdateTag(tag) || name != updateInstallerName(tag) {
		return ""
	}
	owner, project, _ := strings.Cut(repo, "/")
	return "https://github.com/" + url.PathEscape(owner) + "/" + url.PathEscape(project) +
		"/releases/download/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
}

// Decode only the exact field names we consume. GitHub and the mirror add
// unrelated fields. In particular a second repo_public cannot override false.
func decodeLatest(data []byte) (githubRelease, error) {
	var r githubRelease
	bad := errors.New("无法解析发布信息")
	if len(data) > maxLatestBytes || !utf8.Valid(data) || !json.Valid(data) {
		return r, bad
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return r, bad
	}
	fields := map[string]any{
		"tag_name": &r.Tag, "name": &r.Name, "body": &r.Body, "html_url": &r.URL,
		"repo_public": &r.RepoPublic, "assets": &r.Assets,
	}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if !ok || err != nil {
			return r, bad
		}
		target, known := fields[key]
		if !known {
			var discard json.RawMessage
			if strings.EqualFold(key, "repo_public") || d.Decode(&discard) != nil {
				return r, bad
			}
			continue
		}
		if target == nil || d.Decode(target) != nil || key == "repo_public" && r.RepoPublic == nil {
			return r, bad
		}
		fields[key] = nil
	}
	return r, nil
}

func (u *appUpdater) latest(ctx context.Context, cfg updateConfig) (githubRelease, error) {
	p, err := policyFor(cfg)
	if err != nil {
		return githubRelease{}, err
	}
	return u.latestForPolicy(ctx, cfg, p)
}

func (u *appUpdater) latestForPolicy(ctx context.Context, cfg updateConfig, p sourcePolicy) (githubRelease, error) {
	var res *http.Response
	var err error
	switch p.DiscoverySource {
	case "mirror":
		res, err = u.fetch(ctx, mirrorRequest(cfg, cfg.effectiveMirrorURL(), "application/json", false))
	case "github":
		res, err = u.get(ctx, u.apiBase+"/repos/"+cfg.effectiveRepo()+"/releases/latest", "application/vnd.github+json", cfg.Token)
	default:
		return githubRelease{}, errUpdateConfig
	}
	if err != nil {
		return githubRelease{}, err
	}
	defer res.Body.Close()
	data, err := readUpdateData(res.Body, maxLatestBytes)
	if err != nil {
		return githubRelease{}, err
	}
	r, err := decodeLatest(data)
	if err != nil {
		return githubRelease{}, err
	}
	if cfg.Token != "" {
		for _, field := range []string{r.Tag, r.Name, r.Body, r.URL} {
			if mirrorValueContainsToken(field, cfg.Token) {
				return githubRelease{}, errors.New("发布信息包含敏感内容")
			}
		}
		for _, a := range r.Assets {
			if mirrorValueContainsToken(a.Name, cfg.Token) {
				return githubRelease{}, errors.New("资源名称包含敏感内容")
			}
		}
	}
	r.Name = boundedUpdateText(r.Name, 256)
	r.Body = boundedUpdateText(r.Body, 16<<10)
	return r, nil
}

func describeRelease(s *desktopUpdateStatus, r githubRelease, requireSig bool) (installer, sums, sig releaseAsset, err error) {
	return describeReleaseAssets(s, r, requireSig, nil)
}

func describeReleaseAssets(s *desktopUpdateStatus, r githubRelease, requireSig bool, descriptor *releaseAsset) (installer, sums, sig releaseAsset, err error) {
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
	want := updateInstallerName(r.Tag)
	b2 := b2ReleaseEnabled()
	var desc releaseAsset
	if b2 {
		order, err := compareSemver(s.CurrentVersion, managedstate.MinimumVersion)
		if err != nil || order < 0 || !requireSig {
			return installer, sums, sig, errUpdateSignature
		}
	}
	for _, a := range r.Assets {
		lower := strings.ToLower(a.Name)
		switch {
		case strings.EqualFold(a.Name, "SHA256SUMS.txt"):
			if sums.Name != "" || a.Name != "SHA256SUMS.txt" || a.Size < 0 || a.Size > maxSumsBytes {
				return installer, sums, sig, errors.New("SHA256SUMS.txt 重复、名称或大小无效")
			}
			sums = a
		case strings.EqualFold(a.Name, "SHA256SUMS.txt.sig"):
			if sig.Name != "" || a.Name != "SHA256SUMS.txt.sig" || a.Size < 0 || a.Size > releasesig.MaxSignatureFileSize {
				return installer, sums, sig, errors.New("SHA256SUMS.txt.sig 重复、名称或大小无效")
			}
			sig = a
		case strings.HasPrefix(lower, "landremote-b2-release-"):
			if !b2 || desc.Name != "" || a.Name != releasesig.B2DescriptorName(r.Tag) || a.Size <= 0 || a.Size > releasesig.MaxB2DescriptorSize {
				return installer, sums, sig, errUpdateSignature
			}
			desc = a
		case strings.EqualFold(a.Name, want) || (strings.HasPrefix(lower, "landremote-setup-") || strings.HasPrefix(lower, "landremote-b2-setup-")) && strings.HasSuffix(lower, ".exe"):
			if installer.Name != "" || a.Name != want || a.Size <= 0 || a.Size > maxInstallerSize {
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
	if b2 && desc.Name == "" {
		return installer, sums, sig, errUpdateSignature
	}
	if descriptor != nil {
		*descriptor = desc
	}
	s.ReleaseName = boundedUpdateText(cleanNoteLine(boundedUpdateText(r.Name, 256)), 256)
	s.Summary, s.ReleaseNotes = releaseNotes(r.Body, r.Tag)
	s.Notes = limitedNote(s.ReleaseNotes, 600)
	s.AssetName, s.AssetSize = installer.Name, installer.Size
	s.State, s.Message = "available", "发现新版本 "+r.Tag
	return installer, sums, sig, nil
}

func (u *appUpdater) discover(ctx context.Context, cfg updateConfig, s *DesktopUpdateStatus) (*verifiedRelease, error) {
	p, err := policyFor(cfg)
	if err != nil {
		return nil, err
	}
	if p.RequireSignature && p.TrustID == "" {
		return nil, errUpdatePublicKey
	}
	r, err := u.latestForPolicy(ctx, cfg, p)
	if err != nil {
		return nil, failureAt(err, p.DiscoverySource, "metadata")
	}
	s.publicDisabled = r.RepoPublic != nil && !*r.RepoPublic
	s.ResolvedSource = p.DiscoverySource
	var descriptor releaseAsset
	installer, sums, sig, err := describeReleaseAssets(s, r, p.RequireSignature, &descriptor)
	if err != nil || s.State == "up_to_date" {
		return nil, err
	}
	// Formatting or HTML entities may have hidden a reflected credential
	// until the notes were converted to plain text. Drop all note variants
	// together, including a shorter prefix that might split a credential.
	if cfg.Token != "" && (mirrorValueContainsToken(s.ReleaseNotes, cfg.Token) ||
		mirrorValueContainsToken(s.Summary, cfg.Token) || mirrorValueContainsToken(s.ReleaseName, cfg.Token)) {
		s.ReleaseName, s.ReleaseNotes, s.Summary, s.Notes = "", "", "", ""
		return nil, errors.New("发布信息包含敏感内容")
	}
	// The saved GitHub repo may be a dormant custom preference under auto.
	// Select the release authority locally, never from the returned URL.
	repo := cfg.effectiveRepo()
	if p.Authority == "official-mirror" || p.Authority == "official-github" {
		repo = strings.TrimSpace(defaultUpdateRepo)
	}
	if validUpdateRepo(repo) {
		s.ReleaseRepo = repo
		s.ReleaseURL = releaseLink(r.URL, repo, r.Tag)
	}
	if !p.RequireSignature {
		// Legacy manual sources have no trust root. They cannot grant a
		// cache approval, a public fallback, or a security-critical alert.
		return &verifiedRelease{
			Authority: p.Authority, Tag: r.Tag, Version: releasesig.CanonicalVersion(r.Tag),
			Installer: installer, SumsAsset: sums, SigAsset: sig,
		}, nil
	}
	release, err := u.fetchReleaseEvidence(ctx, cfg, p, r.Tag, installer, sums, sig, descriptor)
	if err != nil {
		return nil, err
	}
	release.PublicAllowed = p.PublicAssetAllowed && !s.publicDisabled && (r.RepoPublic != nil || defaultUpdateRepoPublic)
	s.SignatureVerified, s.SecurityCritical, s.ReleaseID = true, release.SecurityCritical, release.ReleaseID
	return release, nil
}

func (u *appUpdater) fetchReleaseEvidence(ctx context.Context, cfg updateConfig, p sourcePolicy, tag string, installer, sums, sig, descriptor releaseAsset) (*verifiedRelease, error) {
	read := func(a releaseAsset, limit int64) ([]byte, error) {
		res, err := u.asset(ctx, cfg, a)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		return readUpdateData(res.Body, limit)
	}
	data, err := read(sums, maxSumsBytes)
	if err != nil {
		return nil, failureAt(err, p.DiscoverySource, "manifest")
	}
	var signature []byte
	if p.RequireSignature {
		if sig.Name != "SHA256SUMS.txt.sig" {
			return nil, errUpdateMissingSignature
		}
		signature, err = read(sig, releasesig.MaxSignatureFileSize)
		if err != nil {
			var failure *updateFailure
			if errors.As(err, &failure) && failure.HTTPStatus != http.StatusNotFound {
				return nil, failureAt(err, p.DiscoverySource, "signature")
			}
			f := &updateFailure{Source: p.DiscoverySource, Stage: "signature", Kind: "integrity", cause: errUpdateSignature}
			if failure != nil {
				f.HTTPStatus = failure.HTTPStatus
			}
			return nil, f
		}
	}
	var raw []byte
	if b2ReleaseEnabled() {
		if descriptor.Name != releasesig.B2DescriptorName(tag) {
			return nil, errUpdateSignature
		}
		raw, err = read(descriptor, releasesig.MaxB2DescriptorSize)
		if err != nil {
			return nil, failureAt(err, p.DiscoverySource, "manifest")
		}
		if int64(len(raw)) != descriptor.Size || int64(len(data)) != sums.Size || int64(len(signature)) != sig.Size {
			return nil, errUpdateSignature
		}
	}
	r, err := verifyReleaseBundle(p, tag, installer, data, signature, raw)
	if err != nil {
		stage := "manifest"
		if errors.Is(err, errUpdateSignature) || errors.Is(err, errUpdatePublicKey) {
			stage = "signature"
		}
		return nil, &updateFailure{Source: p.DiscoverySource, Stage: stage, Kind: "integrity", cause: err}
	}
	// A manual source may need a fresh copy after a local file is damaged.
	// Keep its asset references separate from the immutable evidence.
	r.SumsAsset, r.SigAsset = sums, sig
	return r, nil
}

func verifyReleaseEvidence(p sourcePolicy, tag string, installer releaseAsset, sums, signature []byte) (*verifiedRelease, error) {
	return verifyReleaseBundle(p, tag, installer, sums, signature, nil)
}

func verifyReleaseBundle(p sourcePolicy, tag string, installer releaseAsset, sums, signature, descriptor []byte) (*verifiedRelease, error) {
	if !validUpdateTag(tag) || installer.Name != updateInstallerName(tag) || installer.Size < 0 || installer.Size == 0 && p.RequireSignature ||
		installer.Size > maxInstallerSize || len(sums) > maxSumsBytes || len(signature) > releasesig.MaxSignatureFileSize ||
		len(descriptor) > releasesig.MaxB2DescriptorSize || b2ReleaseEnabled() != (len(descriptor) != 0) {
		return nil, errUpdateSignature
	}
	if b2ReleaseEnabled() && (!persistentAuthority(p) || p.TrustID == "") {
		return nil, errUpdateSignature
	}
	r := &verifiedRelease{
		Authority: p.Authority, TrustID: p.TrustID, Tag: tag, Version: releasesig.CanonicalVersion(tag), Installer: installer,
		Sums: bytes.Clone(sums), Signature: bytes.Clone(signature),
	}
	if p.RequireSignature {
		keys, err := releasesig.ParsePublicKeys(defaultUpdatePublicKey)
		if err != nil {
			return nil, errUpdatePublicKey
		}
		manifest, err := releasesig.VerifyManifest(keys, tag, r.Sums, r.Signature)
		if err != nil {
			return nil, errUpdateSignature
		}
		r.ManifestFormat, r.SecurityCritical = manifest.Format, manifest.SecurityCritical
		if b2ReleaseEnabled() {
			d, err := releasesig.VerifyB2Release(keys, tag, r.Sums, r.Signature, descriptor)
			if err != nil {
				d, err = winupdate.VerifyServiceBundle(keys, tag, r.Sums, r.Signature, descriptor)
			}
			if err != nil || d.Size != installer.Size || d.Installer != installer.Name {
				return nil, errUpdateSignature
			}
			r.Descriptor = bytes.Clone(descriptor)
		}
	}
	expected, err := parseUpdateChecksum(r.Sums, r.Installer.Name)
	if err != nil {
		return nil, err
	}
	r.Expected = expected
	r.SumsSHA256, r.SignatureSHA256 = revisionOf(r.Sums), revisionOf(r.Signature)
	r.ContentID = updateDigest("content", r.Version, r.SumsSHA256, hex.EncodeToString(expected[:]))
	r.ReleaseID = updateDigest("release", r.Authority, r.TrustID, tag, r.ContentID, r.SignatureSHA256, r.ManifestFormat)
	return r, nil
}

func parseUpdateChecksum(data []byte, name string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	invalid := errors.New("SHA256SUMS.txt 缺少有效的安装包校验值")
	seen := make(map[string]bool)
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
		file := line[66:]
		key := strings.ToLower(file)
		if err != nil || seen[key] || strings.EqualFold(file, name) && file != name {
			return sum, invalid
		}
		seen[key] = true
		if file == name {
			copy(sum[:], digest)
			found = true
		}
	}
	if !found || scanner.Err() != nil {
		return sum, invalid
	}
	return sum, nil
}
