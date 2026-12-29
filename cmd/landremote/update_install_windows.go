package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
	"landremote/internal/winupdate"
)

func init() {
	queryManagedSession = winupdate.InteractiveSession
	// Use the same attribute-only, handle-relative parent pins as the
	// privileged installer. No SYNCHRONIZE or directory listing needed.
	openUpdateParent = func(parent *os.File, path string) (*os.File, error) {
		if parent != nil {
			path = filepath.Base(path)
		}
		return winupdate.OpenDirectoryPin(parent, path)
	}
}

const hostAudioCapabilities = "hostAudioPolicyV1,hostAudioRevocationV1,audioDuplexLeaseV1,hostAudioStatusV1,safeAudioRecoveryV1"

var errAudioRecovery = errors.New("无法验证本机声音共享策略所需的安装文件和兼容回滚包")

// Setup K1 binds the capability list to the actual host, Qt, helper and
// optional B2 manager images. The marker alone is never an authorization:
// target bytes must match the verified release and the fallback is a full,
// content-addressed Setup retained in the protected installation directory.
type audioRelease struct{ version, seal string }

func (r audioRelease) supports(floor int) bool {
	cmp, err := compareSemver(r.version, "0.2.1")
	return floor >= 0 && floor <= 1 && err == nil && cmp > 0 && cacheHex(r.seal, 64)
}

func (r audioRelease) matches(images [4]string) bool {
	for i, digest := range images {
		if !cacheHex(digest, 64) && !(i == 3 && digest == "-") {
			return false
		}
	}
	return r.supports(1) && r.seal == revisionOf([]byte(hostAudioCapabilities+"|"+r.version+"|"+strings.Join(images[:], "|")))
}

func audioRollbackAllowed(floor int, target, recovery audioRelease) bool {
	return target.supports(floor) && recovery.supports(floor)
}

// Use only the neutral Inno resource of the pinned executable. Do not
// execute a downloaded package as a "capability probe".
func readAudioSetup(path string) audioRelease {
	var zero windows.Handle
	n, err := windows.GetFileVersionInfoSize(path, &zero)
	if err != nil || n == 0 || n > 64<<10 {
		return audioRelease{}
	}
	buf := make([]byte, n)
	base := unsafe.Pointer(&buf[0])
	if windows.GetFileVersionInfo(path, 0, n, base) != nil {
		return audioRelease{}
	}
	field := func(name string) string {
		var p *uint16
		var count uint32
		if windows.VerQueryValue(base, "\\StringFileInfo\\000004b0\\"+name, unsafe.Pointer(&p), &count) != nil ||
			p == nil || count == 0 || count > 256 || count*2 > n || uintptr(unsafe.Pointer(p))-uintptr(base) > uintptr(n-count*2) {
			return ""
		}
		return strings.TrimSpace(windows.UTF16ToString(unsafe.Slice(p, count)))
	}
	seal, ok := strings.CutPrefix(field("LegalCopyright"), "LandRemote K1 SHA256 ")
	if !ok || field("FileDescription") != "LandRemote Setup K1" {
		return audioRelease{}
	}
	return audioRelease{field("ProductVersion"), seal}
}

// Inherited read/execute is expected under Program Files. An owner with
// implicit WRITE_DAC, or a parent granting DELETE_CHILD, invalidates it.
func protectedAudioArtifact(h windows.Handle, ancestor bool) bool {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !sd.IsValid() {
		return false
	}
	trusted := func(s *windows.SID) bool {
		return s != nil && (s.IsWellKnown(windows.WinLocalSystemSid) || s.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
			s.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464") // TrustedInstaller
	}
	owner, _, err := sd.Owner()
	if err != nil || !trusted(owner) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	mask := windows.ACCESS_MASK(windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE | 0x40) // FILE_DELETE_CHILD
	if !ancestor {
		mask |= windows.GENERIC_WRITE | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Mask&mask != 0 && !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return false
		}
	}
	return true
}

func protectedAudioInstallDir(dir string, fresh bool) bool {
	if checkCacheVolume(dir) != nil {
		return false
	}
	path := dir[:3]
	// Include the volume root before checking its children.
	for _, name := range append([]string{""}, strings.Split(dir[3:], "\\")...) {
		path = filepath.Join(path, name)
		f, err := cacheHandle(path, windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, true, false)
		if err != nil {
			return fresh && dir == path && errors.Is(err, os.ErrNotExist) && protectedAudioInstallDir(filepath.Dir(dir), false)
		}
		secure := protectedAudioArtifact(windows.Handle(f.Fd()), path != dir)
		f.Close()
		if !secure {
			return false
		}
	}
	return true
}

func audioImageDigest(path string, protected bool) string {
	f, err := cacheHandle(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, false, false)
	if err != nil {
		return ""
	}
	defer f.Close()
	if protected && !protectedAudioArtifact(windows.Handle(f.Fd()), false) {
		return ""
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxInstallerSize+1))
	if err != nil || n == 0 || n > maxInstallerSize {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func audioServiceMatches(cmd, dir string, manager bool) bool {
	args, err := windows.DecomposeCommandLine(cmd)
	if err != nil || len(args) < 2 {
		return false
	}
	if args[1] == "service-manager" {
		return manager && strings.EqualFold(args[0], filepath.Join(dir, "landremote-service.exe")) &&
			len(args) == 4 && args[2] == "--installation-id" && manageipc.ValidID(args[3])
	}
	host := filepath.Join(dir, "landremote.exe")
	var opts serviceRunOptions
	flags := flag.NewFlagSet("service-run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	opts.bindFlags(flags)
	return !manager && args[1] == "service-run" && strings.EqualFold(args[0], host) && flags.Parse(args[2:]) == nil &&
		flags.NArg() == 0 && strings.EqualFold(opts.serviceName, defaultServiceName) &&
		(opts.worker == "" || strings.EqualFold(opts.worker, host))
}

func installedAudioRelease(dir string) audioRelease {
	return verifyAudioRelease(dir, true)
}

// B2 stages a new version directory while SCM still points to the old
// installation. Check the new SCM binding separately after B2 commits.
func verifyAudioRelease(dir string, installed bool) audioRelease {
	if !protectedAudioInstallDir(dir, false) {
		return audioRelease{}
	}
	var images [4]string
	for i, name := range []string{"landremote.exe", "landremote-qt.exe", "landremote-update.exe", "landremote-service.exe"} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); i == 3 && errors.Is(err, os.ErrNotExist) {
			images[i] = "-"
		} else if images[i] = audioImageDigest(path, true); images[i] == "" {
			return audioRelease{}
		}
	}
	if installed {
		svc, err := winservice.QueryServiceStatus(defaultServiceName)
		if err != nil || svc.Installed && !audioServiceMatches(svc.BinaryPath, dir, images[3] != "-") {
			return audioRelease{}
		}
	}
	prefix := "LandRemote-recovery-" + images[0] + "-"
	files, err := os.ReadDir(dir)
	if err != nil {
		return audioRelease{}
	}
	for _, entry := range files {
		sum, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok || !strings.HasSuffix(sum, ".exe") || !cacheHex(strings.TrimSuffix(sum, ".exe"), 64) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if audioImageDigest(path, true) == strings.TrimSuffix(sum, ".exe") {
			if r := readAudioSetup(path); r.matches(images) {
				return r
			}
		}
	}
	return audioRelease{}
}

func hostAudioBaselineReady(loc installationLocator) bool {
	dir := filepath.Dir(loc.Client.Path)
	for i, im := range []winmanage.Image{loc.Client, loc.Worker, loc.Offline, loc.Manager} {
		if i < 3 && !strings.EqualFold(im.Path, loc.Client.Path) {
			return false
		}
		h, err := pinImage(im)
		if err != nil {
			return false
		}
		defer windows.CloseHandle(h)
	}
	return strings.EqualFold(loc.Client.Path, filepath.Join(dir, "landremote.exe")) &&
		strings.EqualFold(loc.Manager.Path, filepath.Join(dir, "landremote-service.exe")) &&
		installedAudioRelease(dir).version == currentAppVersion()
}

// Setup extracts this verifier from its own payload. It has no install,
// policy mutation, launch or recovery verbs. Legacy SCM arguments remain
// untouched and cannot turn a pre-K image into a safe rollback.
func audioInstallCheck(args []string) error {
	if len(args) != 7 || !windows.GetCurrentProcessToken().IsElevated() {
		return errAudioRecovery
	}
	phase, dir, setup := args[0], args[1], args[2]
	exe, err := os.Executable()
	if err != nil || !validCachePath(setup) || audioImageDigest(exe, false) != args[3] {
		return errAudioRecovery
	}
	target := readAudioSetup(setup)
	if target.version != currentAppVersion() || !target.matches([4]string(args[3:])) {
		return errAudioRecovery
	}
	floor, err := minimumHostAudioCapability()
	if err != nil || !target.supports(floor) {
		return errAudioRecovery
	}
	switch phase {
	case "clean":
		// Check the embedded target before removing any old binaries. Older
		// releases need not contain their own K1 rollback installer.
		if !protectedAudioInstallDir(dir, true) {
			return errAudioRecovery
		}
		return nil
	case "staged":
		// The protected, versioned directory and its full recovery Setup
		// must already match before the B2 helper can stop the old service.
		if args[6] == "-" || !b2ReleaseEnabled() || verifyAudioRelease(dir, false) != target {
			return errAudioRecovery
		}
		if floor == 0 {
			return nil // First K1 baseline, including a side-by-side legacy migration.
		}
		loc, err := audioInstallationLocator()
		if err != nil || withManagedAudioStore(func(db audioDB) error {
			f, err := db.floor()
			if err != nil || f.Dirty || f.MinimumHostCapability != floor {
				return errAudioRecovery
			}
			return nil
		}) != nil {
			return errAudioRecovery
		}
		service, err := winservice.QueryServiceStatus(defaultServiceName)
		if err != nil || service.Installed && !audioRollbackAllowed(floor, target, installedAudioRelease(filepath.Dir(loc.Client.Path))) {
			return errAudioRecovery
		}
		return nil
	case "prepare":
		// SCM must be readable even when bootstrapping a legacy installation.
		_, err := winservice.QueryServiceStatus(defaultServiceName)
		if err != nil || !protectedAudioInstallDir(dir, true) {
			return errAudioRecovery
		}
	case "installed", "recover":
	default:
		return errAudioRecovery
	}
	return checkAudioInstallRollback(phase, floor, target, withManagedAudioStore, func() audioRelease {
		return installedAudioRelease(dir)
	})
}

func checkAudioInstallRollback(phase string, floor int, target audioRelease,
	withStore func(func(audioDB) error) error, loadRecovery func() audioRelease) error {
	if phase == "prepare" {
		err := withStore(func(db audioDB) error {
			f, err := db.floor()
			if err != nil || f.Dirty || f.MinimumHostCapability != floor {
				return errAudioRecovery
			}
			return nil
		})
		if err != nil && !errors.Is(err, errAudioUnmanaged) {
			return errAudioRecovery
		}
		if floor == 0 {
			return nil // Fresh installs and pre-K1 upgrades establish their first recovery package.
		}
	}
	recovery := loadRecovery()
	if !audioRollbackAllowed(floor, target, recovery) || phase == "installed" && target != recovery {
		return errAudioRecovery
	}
	return nil
}

func init() {
	verifyAudioUpdatePreflight = audioUpdatePreflight
	verifyAudioRecovery = func(ctx context.Context) bool {
		dir, guarded, err := audioUpdateDirectory(ctx)
		if err != nil || !guarded {
			return err == nil
		}
		return installedAudioRelease(dir).version == currentAppVersion() && audioMaintenanceReady(ctx)
	}
}

// Preserve the idle-only, unpackaged development launcher when there is
// positively no protected installation or release configuration.
func audioUpdateDirectory(ctx context.Context) (string, bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", false, errAudioRecovery
	}
	dir := filepath.Dir(exe)
	// A medium-integrity desktop must not open the private service store
	// or its locks. Managed updates always require K1. The manager proves
	// current capability over IPC and Setup rereads the actual floor.
	loc, err := audioInstallationLocator()
	if err == nil {
		if !strings.EqualFold(loc.Client.Path, exe) || !hostAudioBaselineReady(loc) {
			return dir, false, errAudioRecovery
		}
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		status, err := managedAudioExchange(ctx, loc, audioQuery())
		if err != nil || !status.Capable {
			return dir, false, errAudioRecovery
		}
		// The authenticated exchange above verifies the running manager.
		// Require its matching protocol instead of probing service-run.
		if !b2ReleaseEnabled() || winupdate.CheckManagedHelper(ctx, filepath.Join(dir, "landremote-update.exe")) != nil {
			return dir, false, errAudioRecovery
		}
		return dir, true, nil
	}
	if !errors.Is(err, errAudioUnmanaged) {
		return dir, false, errAudioRecovery
	}
	_, helperErr := os.Lstat(filepath.Join(dir, "landremote-update.exe"))
	return dir, defaultUpdatePublicKey != "" || !errors.Is(helperErr, os.ErrNotExist), nil
}

func audioUpdatePreflight(u *appUpdater) error {
	u.mu.Lock()
	ready, cfg, r, path, expected := u.installAllowedLocked(), u.config, u.stable.Release, u.verifiedPath, u.expected
	u.mu.Unlock()
	if !ready {
		return nil // The normal state machine rejects a missing download.
	}
	dir, guarded, err := audioUpdateDirectory(u.ctx)
	if err != nil || !guarded {
		return err
	}
	p, err := policyFor(cfg)
	if err != nil || r == nil || !p.RequireSignature {
		return errAudioRecovery
	}
	evidence, err := verifyReleaseBundle(p, r.Tag, r.Installer, r.Sums, r.Signature, r.Descriptor)
	if err != nil || evidence.Expected != expected || evidence.ReleaseID != r.ReleaseID {
		return errAudioRecovery
	}
	return checkAudioUpdatePair(u.ctx, dir, path, r.Version, hex.EncodeToString(expected[:]))
}

func checkAudioUpdatePair(ctx context.Context, dir, path, version, sum string) error {
	digest, err := hex.DecodeString(sum)
	if err != nil || len(digest) != sha256.Size || checkCacheVolume(path) != nil {
		return errAudioRecovery
	}
	// The version API reopens by name. Pin each parent without delete
	// sharing, and reject reparse points on the whole verified path.
	var pins cachePins
	defer func() { pins.close() }()
	parent := path[:3]
	for _, name := range append([]string{""}, strings.Split(filepath.Dir(path)[3:], `\`)...) {
		parent = filepath.Join(parent, name)
		pin, err := cacheDirectory(parent, false)
		if err != nil {
			return errAudioRecovery
		}
		pins = append(pins, pin)
	}
	f, err := cacheHandle(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, false, false)
	if err != nil {
		return errAudioRecovery
	}
	defer f.Close()
	if verifyInstaller(ctx, f, [sha256.Size]byte(digest)) != nil {
		return errAudioRecovery
	}
	target, recovery := readAudioSetup(path), installedAudioRelease(dir)
	if target.version != releasesig.CanonicalVersion(version) || recovery.version != currentAppVersion() ||
		!audioRollbackAllowed(1, target, recovery) {
		return errAudioRecovery
	}
	return nil
}

func platformInstallEnvironment(dir string) (env installEnvironment, err error) {
	if env.SessionID, err = winupdate.InteractiveSession(); err != nil {
		return
	}
	if env.StateDirs, err = winupdate.MaintenanceDirs(dir); err != nil {
		return
	}
	env.ServiceDir, env.ServiceRunning, err = winupdate.InstalledServiceDomain()
	if err != nil {
		return
	}
	if len(env.StateDirs) == 2 && (env.ServiceDir == "" ||
		!strings.EqualFold(env.ServiceDir, env.StateDirs[0]) && !strings.EqualFold(env.ServiceDir, env.StateDirs[1])) ||
		len(env.StateDirs) == 1 && env.ServiceDir != "" && !strings.EqualFold(env.ServiceDir, env.StateDirs[0]) {
		return env, errActivityChanged
	}
	return
}

func lastSystemBoot() time.Time { return time.Now().Add(-windows.DurationSinceBoot()) }

func installedServiceDomain() (string, bool, error) { return winupdate.InstalledServiceDomain() }

type windowsUpdateSupervisor struct {
	installDir, helperPath string
}

func installedUpdateSupervisor() (updateSupervisor, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("无法确定 LandRemote 安装目录")
	}
	dir := filepath.Dir(exe)
	helper := filepath.Join(dir, "landremote-update.exe")
	info, err := os.Stat(helper)
	if errors.Is(err, os.ErrNotExist) {
		if _, guarded, check := audioUpdateDirectory(context.Background()); check != nil || guarded {
			return nil, errAudioRecovery
		}
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("无法访问更新助手 landremote-update.exe，请检查安装目录")
	}
	check := winupdate.CheckHelperV2
	if b2ReleaseEnabled() {
		check = winupdate.CheckManagedHelper
	}
	if installedAudioRelease(dir).version != currentAppVersion() || check(context.Background(), helper) != nil {
		return nil, errors.New(updateHelperIncompatible)
	}
	return windowsUpdateSupervisor{installDir: dir, helperPath: helper}, nil
}

func (s windowsUpdateSupervisor) Begin(ctx context.Context, req winupdate.TransactionRequest) (updateTransaction, error) {
	req.InstallDir, req.HelperSourcePath = s.installDir, s.helperPath
	if req.Managed == nil {
		if !standaloneDomain() {
			return nil, errManagedUnavailable
		}
		defaultDir, err := resolveDefaultStateDir("")
		req.CustomStateDir = err != nil || !strings.EqualFold(comparisonPath(req.StateDir), comparisonPath(defaultDir))
	}
	if err := checkAudioUpdatePair(ctx, s.installDir, req.InstallerPath, req.TargetVersion, req.ExpectedSHA256); err != nil {
		return nil, err
	}
	tx, err := winupdate.BeginTransaction(ctx, req)
	if err != nil {
		return nil, err
	}
	return audioUpdateTransaction{tx, req}, nil
}

type audioUpdateTransaction struct {
	updateTransaction
	req winupdate.TransactionRequest
}

// After UAC and the ordinary session drain, refuse handoff if either
// package changed or an authenticated revocation has not yet completed.
func (tx audioUpdateTransaction) Commit(ctx context.Context, pids []uint32) error {
	if checkAudioUpdatePair(ctx, tx.req.InstallDir, tx.req.InstallerPath, tx.req.TargetVersion, tx.req.ExpectedSHA256) != nil ||
		!audioMaintenanceReady(ctx) {
		return errAudioRecovery
	}
	return tx.updateTransaction.Commit(ctx, pids)
}
