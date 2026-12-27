package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"landremote/internal/releasesig"
	"landremote/internal/winupdate"
)

const (
	cacheReceiptLimit  = 8 << 10
	cacheApprovalLimit = 32 << 10
	cacheReserve       = 256 << 20
	cacheReleaseBudget = 4 << 30
	cacheTotalBudget   = 6 << 30
	cacheScanLimit     = 32
	cacheCleanupLimit  = 8
	cacheMetadataLimit = maxSumsBytes + releasesig.MaxSignatureFileSize + releasesig.MaxB2DescriptorSize + cacheReceiptLimit
)

var (
	errUnsafeCache = errors.New("更新缓存不安全或不可用")
	errCacheBusy   = errors.New("更新缓存正在使用，请稍后重试")
	errCacheBudget = errors.New("更新缓存空间不足")
	errNoApproval  = errors.New("请先联网确认此更新")
)

type cacheIdentity struct{ volume, index uint64 }

type updateCache struct {
	root, trustedFrom string
	identities        map[string]cacheIdentity
	freeSpace         func(string) (uint64, error)
}

func newUpdateCache(override string) (*updateCache, error) {
	root, trustedFrom := override, override
	if root == "" {
		var err error
		root, err = defaultCacheRoot()
		if err != nil {
			return nil, errUnsafeCache
		}
		if b2ReleaseEnabled() {
			// Separate high-water marks, locks, leases and cleanup budgets.
			root = filepath.Join(filepath.Dir(root), "updates-b2")
		}
		trustedFrom = filepath.Dir(root)
	}
	if checkCacheVolume(root) != nil {
		return nil, errUnsafeCache
	}
	c := &updateCache{root: root, trustedFrom: trustedFrom, identities: make(map[string]cacheIdentity), freeSpace: cacheFreeSpace}
	pins, err := c.pin(true)
	if err != nil {
		return nil, errUnsafeCache
	}
	pins.close()
	return c, nil
}

type cachePins []*os.File

var openUpdateParent = func(_ *os.File, path string) (*os.File, error) { return cacheDirectory(path, false) }

func (pins cachePins) close() {
	for i := len(pins) - 1; i >= 0; i-- {
		pins[i].Close()
	}
}

// Walk from the volume root with no-delete sharing. Keep the entire chain
// pinned until the lock/lease closes, and remember its identity between uses.
func (c *updateCache) pin(create bool) (cachePins, error) {
	var pins cachePins
	volume := filepath.VolumeName(c.root) + string(filepath.Separator)
	private := false
	open := func(path string, directory bool) error {
		if path == c.trustedFrom {
			private = true
		}
		var f *os.File
		var err error
		if directory && !private {
			var parent *os.File
			if len(pins) != 0 {
				parent = pins[len(pins)-1]
			}
			f, err = openUpdateParent(parent, path)
		} else if directory {
			f, err = cacheDirectory(path, true)
			if create && errors.Is(err, os.ErrNotExist) {
				if err = createPrivateUpdateDir(path); err == nil || errors.Is(err, os.ErrExist) {
					f, err = cacheDirectory(path, true)
				}
			}
		} else {
			f, err = openCacheLock(path, create)
		}
		if err != nil {
			return err
		}
		pins = append(pins, f)
		id, err := cacheObjectID(f, directory)
		if err != nil || path != volume && id.volume != c.identities[volume].volume {
			return errUnsafeCache
		}
		if create {
			c.identities[path] = id
		} else if id != c.identities[path] {
			return errUnsafeCache
		}
		return nil
	}
	path := volume
	err := open(path, true)
	for component := range strings.SplitSeq(c.root[len(volume):], string(filepath.Separator)) {
		path = filepath.Join(path, component)
		if err == nil {
			err = open(path, true)
		}
	}
	for _, dir := range []string{"approvals", "results", "releases", "staging"} {
		if err == nil {
			err = open(filepath.Join(c.root, dir), true)
		}
	}
	if err == nil && private {
		err = open(filepath.Join(c.root, "cache.lock"), false)
	}
	if err != nil || !private {
		pins.close()
		return nil, errUnsafeCache
	}
	return pins, nil
}

// Offset 0 serializes short mutations, 1 is reserved for the log. Other
// offsets are shared read leases or exclusive cleanup/staging leases.
func cacheLeaseOffset(dir string) uint64 {
	sum := sha256.Sum256([]byte(filepath.Base(filepath.Dir(dir)) + "/" + filepath.Base(dir)))
	return binary.BigEndian.Uint64(sum[:8])>>1 | 2
}

func (c *updateCache) tryLock(offset uint64, exclusive bool) (func(), error) {
	pins, err := c.pin(false)
	if err != nil {
		return nil, err
	}
	unlock, err := tryCacheByte(pins[len(pins)-1], offset, exclusive)
	if err != nil {
		pins.close()
		return nil, err
	}
	return sync.OnceFunc(func() { unlock(); pins.close() }), nil
}

func (c *updateCache) lock(ctx context.Context, offset uint64, exclusive bool) (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		unlock, err := c.tryLock(offset, exclusive)
		if !errors.Is(err, errControlBusy) || time.Now().After(deadline) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func cacheHex(s string, n int) bool {
	if len(s) != n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func cacheJSON(data []byte, out any, keys ...string) error {
	fields, err := qtFields(data, keys...)
	if !utf8.Valid(data) || err != nil || len(fields) != len(keys) || json.Unmarshal(data, out) != nil {
		return errUnsafeCache
	}
	return nil
}

func validCacheTime(value string) bool {
	t, err := time.Parse(time.RFC3339, value)
	return err == nil && t.UTC().Format(time.RFC3339) == value
}

type cacheReceipt struct {
	SchemaVersion   int    `json:"schema_version"`
	ReleaseID       string `json:"release_id"`
	SourceAuthority string `json:"source_authority"`
	Tag             string `json:"tag"`
	Version         string `json:"version"`
	InstallerName   string `json:"installer_name"`
	InstallerSize   int64  `json:"installer_size"`
	CreatedAt       string `json:"created_at"`
}

type channelApproval struct {
	SchemaVersion   int    `json:"schema_version"`
	Authority       string `json:"authority"`
	TrustID         string `json:"trust_id"`
	ExactTag        string `json:"exact_tag"`
	Version         string `json:"version"`
	ReleaseID       string `json:"release_id"`
	SumsSHA256      string `json:"sums_sha256"`
	SignatureSHA256 string `json:"signature_sha256"`
	InstallerSHA256 string `json:"installer_sha256"`
	ManifestFormat  string `json:"manifest_format"`
	HighestVersion  string `json:"highest_version"`
	ApprovedAt      string `json:"approved_at"`
	PolicyEpoch     int    `json:"policy_epoch"`
}

func approvalFor(r *verifiedRelease, at string) channelApproval {
	return channelApproval{SchemaVersion: 1, Authority: r.Authority, TrustID: r.TrustID, ExactTag: r.Tag, Version: r.Version,
		ReleaseID: r.ReleaseID, SumsSHA256: r.SumsSHA256, SignatureSHA256: r.SignatureSHA256,
		InstallerSHA256: hex.EncodeToString(r.Expected[:]), ManifestFormat: r.ManifestFormat,
		HighestVersion: r.Version, ApprovedAt: at, PolicyEpoch: 1}
}

func cachePolicy(authority, trustID string) (sourcePolicy, error) {
	var source string
	switch authority {
	case "official-mirror":
		source = "mirror"
	case "official-github":
		source = "github"
	default:
		return sourcePolicy{}, errNoApproval
	}
	p, err := policyFor(updateConfig{Source: source})
	if err != nil || p.Authority != authority || !p.RequireSignature || trustID == "" || p.TrustID != trustID {
		return sourcePolicy{}, errNoApproval
	}
	return p, nil
}

func (c *updateCache) approvalPath(authority string) string {
	return filepath.Join(c.root, "approvals", authority+".bin")
}

// Only a missing or undecryptable record may be replaced after an online
// check. An unsafe object or an I/O error must not bypass the high-water mark.
func (c *updateCache) readApproval(authority string) (channelApproval, error) {
	var a channelApproval
	if authority != "official-mirror" && authority != "official-github" {
		return a, errNoApproval
	}
	f, err := cacheFile(c.approvalPath(authority), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return a, errNoApproval
	}
	if err != nil {
		return a, errUnsafeCache
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, cacheApprovalLimit+1))
	if err != nil {
		return a, errUnsafeCache
	}
	if len(data) == 0 || len(data) > cacheApprovalLimit {
		return a, errNoApproval
	}
	raw, err := protectApproval(data, true)
	defer clear(raw)
	if err != nil || len(raw) > cacheApprovalLimit || cacheJSON(raw, &a,
		"schema_version", "authority", "trust_id", "exact_tag", "version", "release_id", "sums_sha256", "signature_sha256",
		"installer_sha256", "manifest_format", "highest_version", "approved_at", "policy_epoch") != nil ||
		a.SchemaVersion != 1 || a.PolicyEpoch != 1 || a.Authority != authority || a.TrustID == "" ||
		!validCacheTime(a.ApprovedAt) || a.HighestVersion != a.Version || a.Version != releasesig.CanonicalVersion(a.ExactTag) ||
		!cacheHex(a.ReleaseID, 64) || !cacheHex(a.SumsSHA256, 64) || !cacheHex(a.SignatureSHA256, 64) || !cacheHex(a.InstallerSHA256, 64) ||
		(a.ManifestFormat != releasesig.FormatV1 && a.ManifestFormat != releasesig.FormatV2) {
		return channelApproval{}, errNoApproval
	}
	return a, nil
}

func newerCacheVersion(tag string) bool {
	order, err := compareSemver(tag, currentAppVersion())
	return len(tag) <= 128 && err == nil && order > 0
}

func (c *updateCache) approve(ctx context.Context, r *verifiedRelease) error {
	if r == nil || !newerCacheVersion(r.Tag) {
		return errUpdateRollback
	}
	p, err := cachePolicy(r.Authority, r.TrustID)
	if err != nil {
		return err
	}
	verified, err := verifyReleaseBundle(p, r.Tag, r.Installer, r.Sums, r.Signature, r.Descriptor)
	if err != nil || approvalFor(verified, "") != approvalFor(r, "") {
		return errUpdateSignature
	}
	a := approvalFor(r, time.Now().UTC().Format(time.RFC3339))
	raw, err := json.Marshal(a)
	if err != nil {
		return errUnsafeCache
	}
	data, err := protectApproval(raw, false)
	if err != nil || len(data) > cacheApprovalLimit {
		return errUnsafeCache
	}
	unlock, err := c.lock(ctx, 0, true)
	if err != nil {
		return err
	}
	defer unlock()
	old, err := c.readApproval(r.Authority)
	if err == nil {
		order, err := compareSemver(r.Version, old.HighestVersion)
		if err != nil || order < 0 {
			return errUpdateRollback
		}
		if order == 0 {
			if old != approvalFor(r, old.ApprovedAt) {
				return errUpdateConflict
			}
			return nil
		}
	} else if !errors.Is(err, errNoApproval) {
		return err
	}
	dest := c.approvalPath(r.Authority)
	temp := dest + "." + rand.Text()
	id, err := writeCacheObject(temp, data)
	if err != nil {
		return errUnsafeCache
	}
	if ctx.Err() != nil || os.Rename(temp, dest) != nil {
		removeCacheObject(temp, id, false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errUnsafeCache
	}
	return nil
}

func (c *updateCache) approval(ctx context.Context, p sourcePolicy) (channelApproval, error) {
	canonical, err := cachePolicy(p.Authority, p.TrustID)
	if err != nil || !p.RequireSignature || p.DiscoverySource != canonical.DiscoverySource {
		return channelApproval{}, errNoApproval
	}
	unlock, err := c.lock(ctx, 0, false)
	if err != nil {
		return channelApproval{}, err
	}
	defer unlock()
	a, err := c.readApproval(p.Authority)
	if err != nil {
		return channelApproval{}, err
	}
	if a.TrustID != p.TrustID || !newerCacheVersion(a.ExactTag) {
		return channelApproval{}, errNoApproval
	}
	return a, ctx.Err()
}

func (c *updateCache) approvedID(ctx context.Context, p sourcePolicy) (string, error) {
	a, err := c.approval(ctx, p)
	return a.ReleaseID, err
}

func writeCacheObject(path string, data []byte) (cacheIdentity, error) {
	f, err := cacheFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return cacheIdentity{}, err
	}
	id, err := cacheObjectID(f, false)
	if err == nil {
		if _, err = f.Write(data); err == nil {
			err = f.Sync()
		}
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		removeCacheObject(path, id, false)
		return cacheIdentity{}, errUnsafeCache
	}
	return id, nil
}

type cachedRelease struct {
	Release *verifiedRelease
	Path    string
	release func()
}

func (cached *cachedRelease) Close() { cached.release() }

type cacheEntry struct {
	dir      string
	id       cacheIdentity
	files    map[string]cacheIdentity
	size     int64
	modified time.Time
}

// Only a failed content check of a safely inspected entry authorizes repair.
// Approval changes, cancellation and unsafe filesystem objects never do.
type damagedCacheEntry struct {
	entry cacheEntry
	cause error
}

func (d *damagedCacheEntry) Error() string { return d.cause.Error() }
func (d *damagedCacheEntry) Unwrap() error { return d.cause }

func cacheNames(path string, maxNames int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errUnsafeCache
	}
	defer f.Close()
	names, err := f.Readdirnames(maxNames + 1)
	if err != nil && err != io.EOF || len(names) > maxNames {
		return nil, errCacheBudget
	}
	return names, nil
}

// An entry is flat. Reject unrecognized names, subdirectories, junctions and
// links before performing *any* removal; never follow a path from a receipt.
func cacheInstallerVersion(name string) string {
	prefix := "LandRemote-Setup-"
	if b2ReleaseEnabled() {
		prefix = "LandRemote-B2-Setup-"
	}
	return strings.TrimSuffix(strings.TrimPrefix(name, prefix), "-x64.exe")
}

func validCacheInstaller(name string) bool {
	version := cacheInstallerVersion(name)
	return validUpdateTag(version) && updateInstallerName(version) == name
}

func cacheFileCount() int {
	if b2ReleaseEnabled() {
		return 5
	}
	return 4
}

func inspectCacheEntry(dir string) (cacheEntry, error) {
	e := cacheEntry{dir: dir, files: make(map[string]cacheIdentity)}
	d, err := cacheDirectory(dir, true)
	if err != nil {
		return e, errUnsafeCache
	}
	defer d.Close()
	e.id, err = cacheObjectID(d, true)
	if err != nil {
		return e, errUnsafeCache
	}
	info, err := d.Stat()
	if err != nil {
		return e, errUnsafeCache
	}
	e.modified = info.ModTime()
	names, err := cacheNames(dir, cacheFileCount())
	if err != nil {
		return e, errUnsafeCache
	}
	var installer, descriptor string
	for _, name := range names {
		switch name {
		case "receipt.json", "SHA256SUMS.txt", "SHA256SUMS.txt.sig":
		default:
			if b2ReleaseEnabled() && strings.HasPrefix(name, "LandRemote-B2-Release-") {
				tag := strings.TrimSuffix(strings.TrimPrefix(name, "LandRemote-B2-Release-"), "-x64.json")
				if descriptor != "" || !validUpdateTag(tag) || name != releasesig.B2DescriptorName(tag) {
					return e, errUnsafeCache
				}
				descriptor = name
			} else if installer != "" || !validCacheInstaller(name) {
				return e, errUnsafeCache
			} else {
				installer = name
			}
		}
		f, err := cacheFile(filepath.Join(dir, name), os.O_RDONLY)
		if err != nil {
			return e, errUnsafeCache
		}
		defer f.Close()
		id, err := cacheObjectID(f, false)
		if err != nil || id.volume != e.id.volume {
			return e, errUnsafeCache
		}
		fi, err := f.Stat()
		if err != nil || fi.Size() < 0 || fi.Size() > maxInstallerSize {
			return e, errUnsafeCache
		}
		e.files[name] = id
		e.size += fi.Size()
		if fi.ModTime().After(e.modified) {
			e.modified = fi.ModTime()
		}
	}
	if descriptor != "" && installer != "" && descriptor != releasesig.B2DescriptorName(cacheInstallerVersion(installer)) {
		return e, errUnsafeCache
	}
	return e, nil
}

func (e cacheEntry) unchanged() bool {
	current, err := inspectCacheEntry(e.dir)
	return err == nil && current.id == e.id && maps.Equal(current.files, e.files) &&
		current.size == e.size && current.modified.Equal(e.modified)
}

func (e cacheEntry) remove() error {
	d, err := cacheDirectory(e.dir, true)
	if err != nil {
		return errUnsafeCache
	}
	got, err := cacheObjectID(d, true)
	if err != nil || got != e.id {
		d.Close()
		return errUnsafeCache
	}
	for name, id := range e.files {
		if err := removeCacheObject(filepath.Join(e.dir, name), id, false); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.Close()
			return errUnsafeCache
		}
	}
	d.Close()
	return removeCacheObject(e.dir, e.id, true)
}

type cacheStage struct {
	Dir        string
	cache      *updateCache
	pin        *os.File
	entry      cacheEntry
	verifiedID string
	unlock     func()
	once       sync.Once
}

func (s *cacheStage) Close() {
	s.once.Do(func() {
		defer s.unlock()
		if s.pin != nil {
			s.pin.Close()
		}
		// Clear entry.dir immediately after rename: a stale worker has no
		// path by which it can delete a published release.
		if s.entry.dir != "" {
			s.entry.remove()
		}
	})
}

func (s *cacheStage) createInstaller(name string) (*os.File, error) {
	if !validCacheInstaller(name) || len(s.entry.files) != 0 || s.pin == nil {
		return nil, errUnsafeCache
	}
	f, err := cacheFile(filepath.Join(s.Dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		return nil, errUnsafeCache
	}
	id, err := cacheObjectID(f, false)
	if err != nil || id.volume != s.entry.id.volume {
		f.Close()
		return nil, errUnsafeCache
	}
	s.entry.files[name] = id
	return f, nil
}

func checkCacheInstaller(ctx context.Context, f *os.File, id cacheIdentity, r *verifiedRelease) error {
	got, err := cacheObjectID(f, false)
	if err != nil || got != id {
		return errUnsafeCache
	}
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxInstallerSize || r.Installer.Size != 0 && info.Size() != r.Installer.Size {
		return errInstallerHash
	}
	if err := verifyInstaller(ctx, f, r.Expected); err != nil {
		return err
	}
	if after, err := cacheObjectID(f, false); err != nil || after != id {
		return errUnsafeCache
	}
	return ctx.Err()
}

func (s *cacheStage) openVerified(ctx context.Context, r *verifiedRelease) (*os.File, error) {
	if r == nil || !validCacheInstaller(r.Installer.Name) {
		return nil, errUnsafeCache
	}
	name := r.Installer.Name
	id, ok := s.entry.files[name]
	if !ok {
		return nil, errUnsafeCache
	}
	f, err := cacheFile(filepath.Join(s.Dir, name), os.O_RDONLY)
	if err != nil {
		return nil, errUnsafeCache
	}
	if err := checkCacheInstaller(ctx, f, id, r); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (s *cacheStage) verifyInstaller(ctx context.Context, r *verifiedRelease) error {
	if s.pin == nil {
		return errUnsafeCache
	}
	f, err := s.openVerified(ctx, r)
	if err != nil {
		return err
	}
	f.Close()
	s.verifiedID = r.ReleaseID
	return nil
}

func (c *updateCache) stage(ctx context.Context, id string, size int64) (*cacheStage, error) {
	if !cacheHex(id, 32) || size <= 0 || size > maxInstallerSize {
		return nil, errUnsafeCache
	}
	unlock, err := c.lock(ctx, 0, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := c.reserve(ctx, "", size+cacheMetadataLimit); err != nil {
		return nil, err
	}
	dir := filepath.Join(c.root, "staging", id)
	lease, err := c.tryLock(cacheLeaseOffset(dir), true)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil || createPrivateUpdateDir(dir) != nil {
		lease()
		return nil, errUnsafeCache
	}
	d, err := cacheDirectory(dir, true)
	if err != nil {
		lease()
		return nil, errUnsafeCache
	}
	identity, err := cacheObjectID(d, true)
	if err != nil || identity.volume != c.identities[c.root].volume {
		d.Close()
		lease()
		return nil, errUnsafeCache
	}
	return &cacheStage{Dir: dir, cache: c, pin: d, unlock: lease,
		entry: cacheEntry{dir: dir, id: identity, files: make(map[string]cacheIdentity)}}, nil
}

func (s *cacheStage) seal(ctx context.Context, r *verifiedRelease) error {
	if s.verifiedID != r.ReleaseID {
		if err := s.verifyInstaller(ctx, r); err != nil {
			return err
		}
	}
	receipt := cacheReceipt{SchemaVersion: 1, ReleaseID: r.ReleaseID, SourceAuthority: r.Authority, Tag: r.Tag,
		Version: r.Version, InstallerName: r.Installer.Name, InstallerSize: r.Installer.Size, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	raw, err := json.Marshal(receipt)
	if err != nil || len(raw) > cacheReceiptLimit || len(r.Sums) > maxSumsBytes || len(r.Signature) > releasesig.MaxSignatureFileSize ||
		len(r.Descriptor) > releasesig.MaxB2DescriptorSize || b2ReleaseEnabled() != (len(r.Descriptor) > 0) {
		return errUnsafeCache
	}
	type cacheObject struct {
		name string
		data []byte
	}
	objects := []cacheObject{
		{"SHA256SUMS.txt", r.Sums}, {"SHA256SUMS.txt.sig", r.Signature}, {"receipt.json", raw},
	}
	if b2ReleaseEnabled() {
		if !validUpdateTag(r.Tag) || r.Installer.Name != updateInstallerName(r.Tag) {
			return errUnsafeCache
		}
		objects = append(objects, cacheObject{releasesig.B2DescriptorName(r.Tag), r.Descriptor})
	}
	for _, obj := range objects {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		id, err := writeCacheObject(filepath.Join(s.Dir, obj.name), obj.data)
		if err != nil {
			return errUnsafeCache
		}
		s.entry.files[obj.name] = id
	}
	e, err := inspectCacheEntry(s.Dir)
	if err != nil || e.id != s.entry.id || !maps.Equal(e.files, s.entry.files) {
		return errUnsafeCache
	}
	s.entry = e
	return nil
}

func (c *updateCache) publish(ctx context.Context, s *cacheStage, r *verifiedRelease) (*cachedRelease, error) {
	if s == nil || s.cache != c || r == nil || !cacheHex(r.ReleaseID, 64) || s.pin == nil {
		return nil, errUnsafeCache
	}
	p, err := cachePolicy(r.Authority, r.TrustID)
	if err != nil {
		return nil, err
	}
	if err := s.seal(ctx, r); err != nil {
		return nil, err
	}
	cached, err := c.publishStage(ctx, s, p, r, nil)
	var damaged *damagedCacheEntry
	if s.pin != nil && errors.As(err, &damaged) {
		// The existing entry failed verification. Retry just once, with the
		// sealed download still pinned and the exact failed entry identified.
		cached, err = c.publishStage(ctx, s, p, r, &damaged.entry)
	}
	if err == nil {
		s.Close()
	}
	return cached, err
}

func (c *updateCache) publishStage(ctx context.Context, s *cacheStage, p sourcePolicy, r *verifiedRelease, damaged *cacheEntry) (*cachedRelease, error) {
	target := filepath.Join(c.root, "releases", r.ReleaseID)
	unlock, err := c.lock(ctx, 0, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	a, err := c.readApproval(p.Authority)
	if err != nil {
		return nil, err
	}
	if a != approvalFor(r, a.ApprovedAt) {
		if order, err := compareSemver(r.Version, a.HighestVersion); err == nil && order < 0 {
			return nil, errUpdateRollback
		}
		return nil, errUpdateConflict
	}
	offset := cacheLeaseOffset(target)
	lease, err := c.tryLock(offset, damaged != nil)
	if errors.Is(err, errControlBusy) {
		return nil, errCacheBusy
	}
	if err != nil {
		return nil, err
	}
	defer lease()
	if damaged != nil {
		// Verification ran outside the mutation lock. Do not remove another
		// publisher's winner or a changed set of files after reacquiring it.
		if damaged.dir != target || !damaged.unchanged() || !s.entry.unchanged() {
			return nil, errUnsafeCache
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := damaged.remove(); err != nil {
			return nil, err
		}
	}
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		if err := c.reserve(ctx, s.Dir, s.entry.size); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.pin.Close()
		s.pin = nil
		if err := cacheRenameExclusive(s.Dir, target, s.entry.id, true); err == nil {
			s.entry.dir = ""
			e, err := inspectCacheEntry(target)
			if err != nil || e.id != s.entry.id || !maps.Equal(e.files, s.entry.files) {
				return nil, errUnsafeCache
			}
		} else if _, statErr := os.Lstat(target); statErr != nil {
			return nil, errUnsafeCache
		}
	} else if err != nil {
		return nil, errUnsafeCache
	}
	// The publisher holds a shared lease across the handoff, never the
	// global lock during a full hash. A racing winner goes through the same
	// verifier. In particular its receipt alone cannot authorize reuse.
	if damaged != nil {
		lease()
		shared, err := c.tryLock(offset, false)
		if err != nil {
			return nil, err
		}
		defer shared()
	}
	unlock()
	return c.verifyCachedRelease(ctx, p, r.ReleaseID)
}

func (pins *cachePins) readObject(e cacheEntry, name string, limit int64) ([]byte, error) {
	f, err := cacheFile(filepath.Join(e.dir, name), os.O_RDONLY)
	if err != nil {
		return nil, errUnsafeCache
	}
	*pins = append(*pins, f)
	got, err := cacheObjectID(f, false)
	if err != nil || got != e.files[name] {
		return nil, errUnsafeCache
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errUnsafeCache
	}
	if int64(len(data)) > limit {
		return nil, &damagedCacheEntry{e, errUnsafeCache}
	}
	return data, nil
}

// Publication, offline recovery, re-check and install all use this verifier.
// Only the DPAPI record binds the channel. Receipt fields are untrusted hints.
func (c *updateCache) verifyCachedRelease(ctx context.Context, p sourcePolicy, id string) (*cachedRelease, error) {
	if !cacheHex(id, 64) {
		return nil, errUnsafeCache
	}
	a, err := c.approval(ctx, p)
	if err != nil {
		return nil, err
	}
	if id != a.ReleaseID {
		// A concurrent discovery superseded this target before we acquired
		// the lease. Do not present it as just a missing local installer.
		return nil, errUpdateRollback
	}
	dir := filepath.Join(c.root, "releases", id)
	lease, err := c.lock(ctx, cacheLeaseOffset(dir), false)
	if err != nil {
		return nil, err
	}
	d, err := cacheDirectory(dir, true)
	if err != nil {
		lease()
		return nil, errUnsafeCache
	}
	var pinnedInstaller *os.File
	closeLease := sync.OnceFunc(func() {
		if pinnedInstaller != nil {
			pinnedInstaller.Close()
		}
		d.Close()
		lease()
	})
	success := false
	defer func() {
		if !success {
			closeLease()
		}
	}()
	e, err := inspectCacheEntry(dir)
	if err != nil || e.id.volume != c.identities[c.root].volume {
		return nil, errUnsafeCache
	}
	if len(e.files) != cacheFileCount() {
		return nil, &damagedCacheEntry{e, errUnsafeCache}
	}
	// Keep all evidence open with read-only sharing until hashing finishes.
	var evidence cachePins
	defer func() { evidence.close() }()
	raw, err := evidence.readObject(e, "receipt.json", cacheReceiptLimit)
	if err != nil {
		return nil, err
	}
	var receipt cacheReceipt
	if cacheJSON(raw, &receipt, "schema_version", "release_id", "source_authority", "tag", "version", "installer_name", "installer_size", "created_at") != nil ||
		receipt.SchemaVersion != 1 || receipt.ReleaseID != id || receipt.SourceAuthority != p.Authority || receipt.Tag != a.ExactTag ||
		receipt.Version != a.Version || !validCacheTime(receipt.CreatedAt) || receipt.InstallerName != updateInstallerName(a.ExactTag) ||
		receipt.InstallerSize <= 0 || receipt.InstallerSize > maxInstallerSize {
		return nil, &damagedCacheEntry{e, errUnsafeCache}
	}
	sums, err := evidence.readObject(e, "SHA256SUMS.txt", maxSumsBytes)
	if err != nil {
		return nil, err
	}
	sig, err := evidence.readObject(e, "SHA256SUMS.txt.sig", releasesig.MaxSignatureFileSize)
	if err != nil {
		return nil, err
	}
	var descriptor []byte
	if b2ReleaseEnabled() {
		descriptor, err = evidence.readObject(e, releasesig.B2DescriptorName(a.ExactTag), releasesig.MaxB2DescriptorSize)
		if err != nil {
			return nil, err
		}
	}
	installer := releaseAsset{Name: receipt.InstallerName, Size: receipt.InstallerSize}
	r, err := verifyReleaseBundle(p, a.ExactTag, installer, sums, sig, descriptor)
	if err != nil {
		if errors.Is(err, errUpdateSignature) {
			return nil, &damagedCacheEntry{e, err}
		}
		return nil, err
	}
	if a != approvalFor(r, a.ApprovedAt) {
		return nil, errUpdateConflict
	}
	path := filepath.Join(dir, installer.Name)
	if _, ok := e.files[installer.Name]; !ok {
		return nil, &damagedCacheEntry{e, errUnsafeCache}
	}
	pinnedInstaller, err = cacheFile(path, os.O_RDONLY)
	if err != nil {
		return nil, errUnsafeCache
	}
	if err := checkCacheInstaller(ctx, pinnedInstaller, e.files[installer.Name], r); err != nil {
		if errors.Is(err, errInstallerHash) {
			return nil, &damagedCacheEntry{e, err}
		}
		return nil, err
	}
	// A concurrent online check may have approved a newer release while
	// the hash was streaming. Never commit the superseded target as ready.
	latest, err := c.approval(ctx, p)
	if err != nil {
		return nil, err
	}
	if latest != a {
		return nil, errUpdateRollback
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	success = true
	return &cachedRelease{Release: r, Path: path, release: closeLease}, nil
}

// Never use a first desktop launch or a handoff as proof of success. Pending
// records protect the installer even after the bridge's read lease is gone.
func protectedInstallers(records []winupdate.ResultRecord) map[string]bool {
	keep := make(map[string]bool)
	// Results are newest first. Retain the last working B2 installer as a
	// recovery package until a newer successful installation supersedes it.
	needRecovery := b2ReleaseEnabled()
	for _, r := range records {
		if needRecovery && r.Phase == "install_done" && r.Outcome == "installed" {
			keep[r.ReleaseID] = true
			needRecovery = false
		}
		if b2ReleaseEnabled() && r.Outcome == "recovery_failed" && r.Phase != "retired" {
			keep[r.ReleaseID] = true
		}
		unresolved := r.Phase != "retired" && (r.Phase != "install_done" || r.Outcome == "unknown")
		if unresolved || r.RebootRequired && !lastSystemBoot().After(r.CompletedAt) {
			keep[r.ReleaseID] = true
		}
	}
	return keep
}

// Hold the mutation lock while checking result records and taking per-entry
// leases. Never wait for a lease held by a download, ready update or installer.
func (c *updateCache) scanEntries(ctx context.Context, ready string, clear bool, info *cacheInfo) {
	unlock, err := c.lock(ctx, 0, true)
	if err != nil {
		info.SkippedCount++
		return
	}
	defer unlock()
	records, readErr := readInstallResults()
	keep := protectedInstallers(records)
	if readErr != nil {
		info.SkippedCount++
	}
	skipped := c.visitEntriesLocked(ctx, func(kind, dir string, leased bool) bool {
		name := filepath.Base(dir)
		protected := leased || kind == "releases" && (readErr != nil || keep[name] || ready == name)
		if protected {
			info.ProtectedCount++
		}
		scanCacheEntry(dir, protected, clear, info)
		return true
	})
	info.SkippedCount += skipped
}

// Caller holds byte zero. Only a successful exclusive lease authorizes
// deletion. Returning false from visit ends the bounded cleanup pass.
func (c *updateCache) visitEntriesLocked(ctx context.Context, visit func(kind, dir string, leased bool) bool) (skipped int) {
	for _, kind := range []string{"releases", "staging"} {
		root := filepath.Join(c.root, kind)
		names, err := cacheNames(root, cacheScanLimit)
		if err != nil {
			skipped++
			continue
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return skipped + 1
			}
			if kind == "releases" && !cacheHex(name, 64) || kind == "staging" && !cacheHex(name, 32) {
				skipped++
				continue
			}
			dir := filepath.Join(root, name)
			release, err := c.tryLock(cacheLeaseOffset(dir), true)
			if err != nil && !errors.Is(err, errControlBusy) {
				skipped++
				continue
			}
			more := visit(kind, dir, err != nil)
			if err == nil {
				release()
			}
			if !more {
				return skipped
			}
		}
	}
	return skipped
}

func scanCacheEntry(dir string, protected, clear bool, info *cacheInfo) {
	// An active writer prevents inspectCacheEntry's no-write sharing.
	// A pinned read can still report the partial size without acquiring
	// delete access or counting these bytes as cleanable.
	if protected && visitCacheTree != nil {
		var measured cacheInfo
		if partial, err := visitCacheTree(dir, false, &measured); partial || err != nil {
			info.SkippedCount++
		}
		info.TotalBytes += measured.TotalBytes
		info.FileCount += measured.FileCount
		return
	}
	entry, err := inspectCacheEntry(dir)
	if err != nil {
		info.SkippedCount++
		return
	}
	info.TotalBytes += entry.size
	info.FileCount += len(entry.files)
	if protected {
		return
	}
	info.CleanableBytes += entry.size
	if clear {
		if entry.remove() != nil {
			info.SkippedCount++
		} else {
			info.FreedBytes += entry.size
		}
	}
}

func (c *updateCache) cleanupInstalled(ctx context.Context, records []winupdate.ResultRecord) {
	keep := protectedInstallers(records)
	unlock, err := c.tryLock(0, true)
	if err != nil {
		return
	}
	defer unlock()
	removed := 0
	c.visitEntriesLocked(ctx, func(kind, dir string, leased bool) bool {
		if leased || kind == "releases" && keep[filepath.Base(dir)] {
			return true
		}
		e, err := inspectCacheEntry(dir)
		if err == nil && e.stale(kind) && e.remove() == nil {
			removed++
		}
		return removed < cacheCleanupLimit
	})
}

func (e cacheEntry) stale(kind string) bool {
	if kind == "staging" {
		return time.Since(e.modified) >= 24*time.Hour
	}
	for file := range e.files {
		if validCacheInstaller(file) {
			version := cacheInstallerVersion(file)
			order, err := compareSemver(version, currentAppVersion())
			return err == nil && order <= 0
		}
	}
	return false
}

// reserve is called only with cache.lock byte zero held. When publishing,
// "moving" already occupies its bytes on disk and must be counted just once.
func (c *updateCache) reserve(ctx context.Context, moving string, additional int64) error {
	deadline := time.Now().Add(250 * time.Millisecond)
	remaining, cleaned := cacheScanLimit, 0
	canClean := func() bool { return cleaned < cacheCleanupLimit && time.Now().Before(deadline) && ctx.Err() == nil }
	var releaseBytes, stagingBytes int64
	var releases []cacheEntry
	for _, kind := range []string{"staging", "releases"} {
		root := filepath.Join(c.root, kind)
		names, err := cacheNames(root, remaining)
		if err != nil {
			return err
		}
		remaining -= len(names)
		for _, name := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			dir := filepath.Join(root, name)
			if kind == "releases" {
				if !cacheHex(name, 64) {
					return errUnsafeCache
				}
				e, err := inspectCacheEntry(dir)
				if err != nil {
					return err
				}
				releases = append(releases, e)
				releaseBytes += e.size
				continue
			}
			if dir == moving {
				continue
			}
			if !cacheHex(name, 32) {
				return errUnsafeCache
			}
			unlock, err := c.tryLock(cacheLeaseOffset(dir), true)
			if errors.Is(err, errControlBusy) {
				// A live transfer may still grow. Reserve its full upper bound
				// even if another instance has only just created the directory.
				stagingBytes += maxInstallerSize + cacheMetadataLimit
				continue
			}
			if err != nil {
				return err
			}
			e, err := inspectCacheEntry(dir)
			if err == nil && e.stale(kind) && canClean() {
				cleaned++
				if e.remove() == nil {
					e.size = 0
				}
			}
			unlock()
			if err != nil {
				return err
			}
			stagingBytes += e.size
		}
	}
	count := len(releases)
	if moving != "" {
		count++
		releaseBytes += additional
	} else {
		stagingBytes += additional
	}
	fits := func() bool {
		return count <= 2 && releaseBytes <= cacheReleaseBudget && releaseBytes+stagingBytes <= cacheTotalBudget
	}
	slices.SortFunc(releases, func(a, b cacheEntry) int { return a.modified.Compare(b.modified) })
	var keep map[string]bool
	if !fits() {
		records, err := readInstallResults()
		if err != nil {
			return errCacheBudget
		}
		keep = protectedInstallers(records)
	}
	for _, e := range releases {
		if fits() || !canClean() {
			break
		}
		if keep[filepath.Base(e.dir)] {
			continue
		}
		unlock, err := c.tryLock(cacheLeaseOffset(e.dir), true)
		if err != nil {
			continue
		}
		if canClean() {
			cleaned++
			if e.remove() == nil {
				count--
				releaseBytes -= e.size
			}
		}
		unlock()
	}
	if !fits() {
		return errCacheBudget
	}
	free, err := c.freeSpace(c.root)
	need := uint64(cacheReserve)
	if moving == "" {
		need += uint64(additional)
	}
	if err != nil || free < need {
		return errCacheBudget
	}
	return ctx.Err()
}
