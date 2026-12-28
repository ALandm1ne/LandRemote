# Build release files only. The compiler never runs the installer.
[CmdletBinding(DefaultParameterSetName = 'Build')]
param(
    [string]$Version = '0.2.6',
    [string]$Commit = '',
    [string]$DefaultUpdateRepo = '',
    [string]$DefaultUpdateMirror = '',
    [string]$QtRoot = $env:QT_ROOT,
    [string]$MingwBin = $env:MINGW_BIN,
    [string]$InnoCompiler = '',
    [Parameter(Mandatory, ParameterSetName = 'Build')]
    [Parameter(ParameterSetName = 'Validate')][string]$OutputDir,
    [Parameter(Mandatory, ParameterSetName = 'Validate')][switch]$ValidateOnly,
    [switch]$Archive,
    [string]$DefaultUpdatePublicKey = '',
    [string]$DefaultSignalURL = '',
    [string]$DefaultSignalCertPin = '',
    [string]$DefaultSignalTokenFile = '',
    [string]$ReleaseSigningKey = '',
    [switch]$B2Channel,
    [string]$B2ReleasePublicKeys = '',
    [switch]$OfficialRelease,
    [switch]$DefaultUpdateRepoPublic
)
$ErrorActionPreference = 'Stop'
# Validate the same inputs as direct packaging before opening a signing key or creating files.
$package = @{
    Version = $Version
    Commit = $Commit  # package-qt-windows resolves an empty revision once for Qt and Go
    OfficialRelease = $OfficialRelease
    DefaultUpdateRepo = $DefaultUpdateRepo
    DefaultUpdateRepoPublic = $DefaultUpdateRepoPublic
    DefaultUpdateMirror = $DefaultUpdateMirror
    DefaultUpdatePublicKey = $DefaultUpdatePublicKey
    DefaultSignalURL = $DefaultSignalURL
    DefaultSignalCertPin = $DefaultSignalCertPin
    DefaultSignalTokenFile = $DefaultSignalTokenFile
    B2Channel = $B2Channel
    B2ReleasePublicKeys = $B2ReleasePublicKeys
}
& "$PSScriptRoot\package-qt-windows.ps1" @package -ValidateOnly
if ($ValidateOnly) { return }
if ($B2Channel -and !$ReleaseSigningKey) {
    throw 'B2Channel requires -ReleaseSigningKey to create and verify the signed release bundle.'
}
$Version = $Version -creplace '^v', ''

if ([string]::IsNullOrWhiteSpace($QtRoot) -or !(Test-Path -LiteralPath $QtRoot -PathType Container)) {
    throw 'Provide -QtRoot or set QT_ROOT to an existing Qt SDK directory (see BUILDING.md).'
}
if ([string]::IsNullOrWhiteSpace($MingwBin) -or !(Test-Path -LiteralPath $MingwBin -PathType Container)) {
    throw 'Provide -MingwBin or set MINGW_BIN to an existing MinGW bin directory (see BUILDING.md).'
}
if (!$InnoCompiler) {
    $InnoCompiler = Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'
    if (!(Test-Path -LiteralPath $InnoCompiler -PathType Leaf)) {
        $InnoCompiler = (Get-Command ISCC.exe -ErrorAction Stop).Source
    }
}
$compiler = (Resolve-Path -LiteralPath $InnoCompiler).Path
$output = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDir)
if (Test-Path -LiteralPath $output) { throw 'OutputDir must be a new directory.' }

function Invoke-ReleaseSign([string[]]$Arguments) {
    $oldCgo = $env:CGO_ENABLED
    $oldGoPath = $env:GOPATH
    Push-Location -LiteralPath $root
    try {
        $env:CGO_ENABLED = '0'
        if (Test-Path -LiteralPath (Join-Path $root '.local\gopath') -PathType Container) {
            $env:GOPATH = Join-Path $root '.local\gopath'
        }
        & $go run ./tools/release-sign @Arguments
        if ($LASTEXITCODE -ne 0) { throw "release-sign $($Arguments[0]) failed (exit $LASTEXITCODE)." }
    } finally {
        $env:CGO_ENABLED = $oldCgo
        $env:GOPATH = $oldGoPath
        Pop-Location
    }
}

if ($ReleaseSigningKey) {
    if (!(Test-Path -LiteralPath $ReleaseSigningKey -PathType Leaf)) { throw 'ReleaseSigningKey file not found.' }
    $resolvedKey = (Resolve-Path -LiteralPath $ReleaseSigningKey).Path
    $root = Split-Path $PSScriptRoot -Parent
    . "$PSScriptRoot\go-toolchain.ps1"
    $go = Resolve-LandRemoteGo
    $derivedPublicKey = Invoke-ReleaseSign @('pubkey', '-key', $resolvedKey)
    if (!$DefaultUpdatePublicKey) {
        $DefaultUpdatePublicKey = $derivedPublicKey
        $package.DefaultUpdatePublicKey = $derivedPublicKey
    } elseif (($DefaultUpdatePublicKey -split ',') -cnotcontains $derivedPublicKey) {
        throw 'ReleaseSigningKey does not match DefaultUpdatePublicKey.'
    }
    if ($B2Channel) {
        if (!$B2ReleasePublicKeys) { $B2ReleasePublicKeys = $DefaultUpdatePublicKey }
        if (($B2ReleasePublicKeys -split ',') -cnotcontains $derivedPublicKey) {
            throw 'ReleaseSigningKey does not match B2ReleasePublicKeys.'
        }
        $package.B2ReleasePublicKeys = $B2ReleasePublicKeys
    }
}

# Build an installer-only entry point with the same B2 store, migration, SCM
# and recovery types as the application. No source file is written in the tree.
function New-B2SetupHelper([string]$Directory, [string]$Version) {
    $source = @'
// Compiled into the Inno payload only. This file is added through Go's build
// overlay so the machine coordinator can reuse the exact protected store,
// denial writer, policy and run journal implementations in cmd/landremote.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

// Run before the application startup dispatcher. There is no desktop fallback.
// Failures unwind all handles and return only a stage number to elevated Setup.
func init() {
	defer func() {
		if recover() != nil {
			os.Exit(setupStage)
		}
	}()
	if len(os.Args) == 2 && os.Args[1] == "wait-ready" {
		setupRequire(!windows.GetCurrentProcessToken().IsElevated())
		setupWaitReady()
		os.Exit(0)
	}
	setupRequire(windows.GetCurrentProcessToken().IsElevated())
	// The application dispatcher denies legacy commands after B2 activation.
	// Keep native uninstall and firewall actions inside the elevated Setup image.
	if len(os.Args) > 2 && os.Args[1] == "uninstall-cleanup" {
		err := uninstallCleanupCommand(context.Background(), os.Args[2:], os.Stdout)
		var coded interface{ ExitCode() int }
		if errors.As(err, &coded) {
			os.Exit(coded.ExitCode())
		}
		setupCheck(err)
		os.Exit(0)
	}
	setupRun(os.Args[1:])
	os.Exit(0)
}

var setupStage = 10

// The interactive probe never observes success from SCM Running alone.
func setupWaitReady() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pf := setupMust(windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0))
	client := filepath.Join(pf, "LandRemote", appVersion, "landremote.exe")
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, client, "service-status")
		cmd.Dir = filepath.Dir(client)
		if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) == "management-ready" {
			return
		}
		select {
		case <-ctx.Done():
			setupCheck(ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
	setupCheck(ctx.Err())
}

func setupRequire(ok bool) {
	if !ok {
		panic(managedstate.ErrRecovery)
	}
}

func setupCheck(err error) {
	if err != nil {
		panic(err)
	}
}

func setupMust[T any](v T, err error) T { setupCheck(err); return v }

const setupPrivate = installKey + "\\Private"
const setupRead = registry.READ | registry.WOW64_64KEY
const setupWrite = setupRead | registry.SET_VALUE

func setupOpenKey(path string, create bool) registry.Key {
	var key registry.Key
	private := path == setupPrivate
	if create {
		k, exists, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.ALL_ACCESS|registry.WOW64_64KEY)
		setupCheck(err)
		setupRequire(!exists)
		key = k
		dacl := "O:BAD:P(A;;KA;;;SY)(A;;KA;;;BA)"
		if !private {
			dacl += "(A;;KR;;;BU)"
		}
		setupProtect(windows.Handle(k), windows.SE_REGISTRY_KEY, dacl)
	} else {
		key = setupMust(registry.OpenKey(registry.LOCAL_MACHINE, path, setupWrite))
	}
	setupRequire(protectedInstallKey(key, private))
	return key
}

func setupProtect(h windows.Handle, kind windows.SE_OBJECT_TYPE, sddl string) {
	sd := setupMust(windows.SecurityDescriptorFromString(sddl))
	owner, _, err := sd.Owner()
	setupCheck(err)
	acl, _, err := sd.DACL()
	setupCheck(err)
	setupCheck(windows.SetSecurityInfo(h, kind, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, acl, nil))
}

func setupFlush(k registry.Key) {
	code, _, _ := windows.NewLazySystemDLL("advapi32.dll").NewProc("RegFlushKey").Call(uintptr(k))
	setupRequire(code == 0)
}

func setupWriteValue(k registry.Key, name string, value any) {
	b := setupMust(json.Marshal(value, json.Deterministic(true)))
	setupRequire(len(b) <= 64<<10)
	setupCheck(k.SetBinaryValue(name, b))
	data, _, err := k.GetBinaryValue(name)
	setupCheck(err)
	setupRequire(bytes.Equal(b, data))
	setupFlush(k)
}

func setupPin(path string, dir, protect bool) (*os.File, winsecurestore.FileIdentity) {
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if dir {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	access := uint32(windows.FILE_GENERIC_READ)
	if protect {
		access |= windows.WRITE_DAC | windows.WRITE_OWNER
	}
	share := uint32(windows.FILE_SHARE_READ)
	if dir || filepath.Base(path) == string(winsecurestore.ActivityLock) {
		share |= windows.FILE_SHARE_WRITE
	}
	h := setupMust(windows.CreateFile(setupMust(windows.UTF16PtrFromString(path)), access, share, nil, windows.OPEN_EXISTING, flags, 0))
	f := os.NewFile(uintptr(h), path)
	var info windows.ByHandleFileInformation
	setupCheck(windows.GetFileInformationByHandle(h, &info))
	setupRequire(info.NumberOfLinks == 1 && info.FileIndexLow|info.FileIndexHigh != 0 && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) == 0 && (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) == dir)
	if protect {
		acl := "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFX;;;BU)"
		if dir {
			acl = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FRFX;;;BU)"
		}
		setupProtect(h, windows.SE_FILE_OBJECT, acl)
	}
	return f, winsecurestore.FileIdentity{VolumeSerialNumber: info.VolumeSerialNumber, FileIndexHigh: info.FileIndexHigh, FileIndexLow: info.FileIndexLow}
}

func setupID(path string, dir bool) winsecurestore.FileIdentity {
	f, id := setupPin(path, dir, false)
	setupCheck(f.Close())
	return id
}

func setupImage(path string) winmanage.Image {
	f, id := setupPin(path, false, true)
	setupCheck(f.Close())
	return winmanage.Image{Path: path, VolumeSerial: id.VolumeSerialNumber, FileIndex: uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)}
}

func setupDigest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func setupAbsent(path string) bool {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	setupCheck(err)
	return false
}

type setupIntent struct {
	Schema          uint32 `json:"schema"`
	OperationID     string `json:"operation_id"`
	InstallationID  string `json:"installation_id"`
	ReleaseBundleID string `json:"release_bundle_id"`
	TargetVersion   string `json:"target_version"`
	Generation      uint64 `json:"generation,string"`
	InstallerVolume uint32 `json:"installer_volume"`
	InstallerIndex  uint64 `json:"installer_index,string"`
	InstallerSHA256 string `json:"installer_sha256"`
	DeadlineMS      int64  `json:"deadline_ms,string"`
	Phase           string `json:"phase"`
}

func setupVerifyIntent(key registry.Key, op, path string, c managedstate.CurrentGeneration) setupIntent {
	var intent setupIntent
	setupCheck(readAnchorValue(key, "UpdateIntent", &intent))
	remaining := intent.DeadlineMS - windows.DurationSinceBoot().Milliseconds()
	setupRequire(intent.Schema == 1 && intent.Phase == "setup" && intent.OperationID == op && intent.InstallationID == c.InstallationID &&
		intent.Generation == c.Generation && intent.TargetVersion == appVersion && remaining > 0 && remaining <= 60000 &&
		len(setupMust(hex.DecodeString(intent.ReleaseBundleID))) == 32)
	f, id := setupPin(path, false, false)
	defer f.Close()
	setupRequire(id.VolumeSerialNumber == intent.InstallerVolume && uint64(id.FileIndexHigh)<<32|uint64(id.FileIndexLow) == intent.InstallerIndex)
	hash := sha256.New()
	setupMust(io.Copy(hash, f))
	setupRequire(hex.EncodeToString(hash.Sum(nil)) == intent.InstallerSHA256)
	return intent
}

// The supervisor owns the installation exclusive and X1. A shared probe must
// conflict on byte 1, and only byte 0 may be taken by the child installer.
func setupTakeX0(dir string, want winsecurestore.FileIdentity) windows.Handle {
	path := filepath.Join(dir, string(winsecurestore.ActivityLock))
	h := setupMust(windows.CreateFile(setupMust(windows.UTF16PtrFromString(path)), windows.FILE_GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0))
	var info windows.ByHandleFileInformation
	setupCheck(windows.GetFileInformationByHandle(h, &info))
	setupRequire(info.NumberOfLinks == 1 && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0 &&
		info.VolumeSerialNumber == want.VolumeSerialNumber && info.FileIndexHigh == want.FileIndexHigh && info.FileIndexLow == want.FileIndexLow)
	conflict := windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{Offset: 1})
	setupRequire(errors.Is(conflict, windows.ERROR_LOCK_VIOLATION))
	setupCheck(windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY|windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{Offset: 0}))
	return h
}

func setupService() winservice.ServiceStatusInfo {
	return setupMust(winservice.QueryServiceStatus(defaultServiceName))
}

func setupStopped() error {
	s, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil || s.Installed && s.State != "stopped" {
		return managedstate.ErrRecovery
	}
	return nil
}

func setupStop(s *mgr.Service) {
	start := time.Now()
	setupMust(s.Control(svc.Stop))
	for {
		q := setupMust(s.Query())
		if q.State == svc.Stopped {
			return
		}
		elapsed := time.Since(start)
		if elapsed >= 45*time.Second {
			setupRequire(q.State == svc.StopPending && elapsed < (45+15)*time.Second)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Disable the old SCM image before asking it to stop. Restore only the
// captured startup policy, never the legacy ImagePath or other SCM fields.
func setupStartup(s *mgr.Service, path string, start uint32, delayed bool) {
	cfg := setupMust(s.Config())
	setupRequire(cfg.BinaryPathName == path && strings.EqualFold(cfg.ServiceStartName, "LocalSystem"))
	cfg.ServiceStartName = ""
	cfg.StartType, cfg.DelayedAutoStart = start, delayed
	setupCheck(s.UpdateConfig(cfg))
	readback := setupMust(s.Config())
	setupRequire(readback.BinaryPathName == path && readback.StartType == start && readback.DelayedAutoStart == delayed)
}

// Parse only switches from the historical service-run grammar. The SCM
// command is never reused. Nonstandard credentials or journals require review.
func setupLegacy(argv []string, dir string) serviceRunOptions {
	setupRequire(len(argv) >= 2 && argv[1] == "service-run" && strings.EqualFold(filepath.Base(argv[0]), "landremote.exe"))
	seen := map[string]bool{}
	for i := 2; i < len(argv); i++ {
		arg := argv[i]
		setupRequire(strings.HasPrefix(arg, "-"))
		name, value, inline := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		setupRequire(!seen[name])
		seen[name] = true
		switch name {
		case "allow-temp-sas", "redact":
			setupRequire(!inline || value == "true" || value == "false")
		case "worker", "state-dir", "sas-journal", "service-name", "signal", "cert-pin", "token-file", "host-log":
			if !inline {
				i++
				setupRequire(i < len(argv))
				value = argv[i]
			}
			setupRequire(value != "")
		default:
			panic(managedstate.ErrReview)
		}
	}
	options := setupMust(parseServiceRunOptions(argv[2:]))
	setupRequire(options.serviceName == defaultServiceName && strings.EqualFold(options.stateDir, dir) &&
		strings.EqualFold(options.sasJournal, filepath.Join(dir, "sas-policy-journal.json")) &&
		options.tokenFile == "" && options.signal == "" && options.pin == "" && (!seen["worker"] || strings.EqualFold(options.worker, argv[0])))
	return options
}

func setupRecoveryHash(s *mgr.Service) string {
	// The SCM uses milliseconds. json/v2 requires an explicit duration format.
	var actions [][2]int64
	for _, a := range setupMust(s.RecoveryActions()) {
		actions = append(actions, [2]int64{int64(a.Type), a.Delay.Milliseconds()})
	}
	return setupDigest(setupMust(json.Marshal(actions)))
}

func setupPrevious(s *mgr.Service, initial winservice.ServiceStatusInfo, loc installationLocator, legacyDir string) managedstate.ServiceIntent {
	cfg := setupMust(s.Config())
	setupRequire(strings.EqualFold(cfg.ServiceStartName, "LocalSystem") && cfg.ServiceType == windows.SERVICE_WIN32_OWN_PROCESS &&
		cfg.BinaryPathName == initial.BinaryPath && (initial.State == "stopped" || initial.State == "running" && cfg.StartType != mgr.StartDisabled))
	argv := setupMust(windows.DecomposeCommandLine(initial.BinaryPath))
	setupRequire(len(argv) >= 2 && filepath.IsAbs(argv[0]))
	old := managedstate.ServiceIntent{Installed: true, WasRunning: initial.State == "running", StartType: initial.StartType,
		DelayedAutoStart: initial.DelayedAutoStart, AccountClass: "LocalSystem", RecoveryPolicyID: "preserve-scm",
		FailureConfigHash: setupRecoveryHash(s),
		ImageIdentity:     setupID(argv[0], false).ManagedIdentity(), LegacyStateRef: "managed", LegacyJournalRef: "protected"}
	if old.DelayedAutoStart {
		old.StartType = "auto"
	}
	if loc.ID != "" {
		setupRequire(len(argv) == 4 && strings.EqualFold(argv[0], loc.Manager.Path) && argv[1] == "service-manager" &&
			argv[2] == "--installation-id" && argv[3] == loc.ID)
		setupCheck(windows.CloseHandle(setupMust(pinImage(loc.Manager))))
	} else {
		options := setupLegacy(argv, legacyDir)
		old.AllowTemporarySAS = options.allowTempSAS
		old.LegacyStateRef, old.LegacyJournalRef = "program-data", "default-sas"
	}
	return old
}

// An existing source is read only under the cutover fence. No untrusted
// grants are imported and unexplained policy or recovery files stop setup.
type setupEvidence struct {
	plan            offlinePlan
	source          managedstate.LegacySource
	store           *winsecurestore.Store
	key             registry.Key
	public          registry.Key
	loc             installationLocator
	bound           bool
	retired         bool
	supervisedFiles map[string]*os.File
}

func (e *setupEvidence) Source() (managedstate.LegacySource, error) { return e.source, nil }

func (e *setupEvidence) Verify(r managedstate.MigrationRecord, phase managedstate.Phase) error {
	r.Phase, r.ManifestSHA256 = managedstate.Approved, ""
	var marker installationLocator
	if r != e.plan.Record || setupStopped() != nil || readAnchorValue(e.public, "Locator", &marker) != nil || marker != e.loc || marker.State != "maintenance" {
		return managedstate.ErrConflict
	}
	switch phase {
	case managedstate.ServiceBound, managedstate.ManagementReady:
		if !e.bound {
			return managedstate.ErrRecovery
		}
		s := setupService()
		argv, err := windows.DecomposeCommandLine(s.BinaryPath)
		if err != nil || !s.Installed || s.State != "stopped" || len(argv) != 4 || !strings.EqualFold(argv[0], marker.Manager.Path) ||
			argv[1] != "service-manager" || argv[2] != "--installation-id" || argv[3] != marker.ID {
			return managedstate.ErrRecovery
		}
	case managedstate.LegacyRetired, managedstate.Completed:
		if !e.bound || !e.retired {
			return managedstate.ErrRecovery
		}
	}
	return nil
}

func setupCheckJournal(store *winsecurestore.Store) {
	journal := setupMust(winservice.OpenRunJournal(store))
	defer journal.Close()
	run := setupMust(journal.ReadRunState())
	setupRequire(!run.Dirty)
}

// During an independent first hop the old watcher already holds X1. Pin
// only fixed machine-owned source slots, never an environment-selected path.
func setupSupervisedSource(path string, id winsecurestore.FileIdentity) (*os.File, managedstate.SourceFile) {
	h := setupMust(windows.CreateFile(setupMust(windows.UTF16PtrFromString(path)), windows.FILE_GENERIC_READ|windows.DELETE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0))
	f := os.NewFile(uintptr(h), path)
	sd := setupMust(windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION))
	owner, _, err := sd.Owner()
	setupCheck(err)
	setupRequire(owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	var info windows.ByHandleFileInformation
	setupCheck(windows.GetFileInformationByHandle(h, &info))
	setupRequire(info.NumberOfLinks == 1 && info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE|windows.FILE_ATTRIBUTE_REPARSE_POINT) == 0 &&
		info.VolumeSerialNumber == id.VolumeSerialNumber && info.FileIndexHigh == id.FileIndexHigh && info.FileIndexLow == id.FileIndexLow)
	limit := managedstate.AssetLimit(filepath.Base(path))
	setupRequire(limit > 0 && info.FileSizeHigh == 0 && info.FileSizeLow <= uint32(limit))
	data := setupMust(io.ReadAll(io.LimitReader(f, int64(limit)+1)))
	setupRequire(len(data) == int(info.FileSizeLow))
	return f, managedstate.SourceFile{Identity: id.ManagedIdentity(), Data: data}
}

func setupReadSource(e *setupEvidence, dir string, old *winsecurestore.Maintenance) {
	e.source = managedstate.LegacySource{Release: "v0.2.1", Files: map[string]managedstate.SourceFile{}}
	if len(e.plan.Domains) == 0 {
		// The initial seed exists only in memory until the protected generation
		// is staged. Encode the same v1 identity format the migration reader uses.
		identity := setupMust(rendezvous.NewEphemeralIdentity())
		defer clear(identity.Private)
		data := setupMust(json.Marshal(map[string]any{"version": 1, "device_id": identity.DeviceID, "seed": base64.StdEncoding.EncodeToString(identity.Private.Seed())}))
		e.source.Files["device-key.json"] = managedstate.SourceFile{Identity: e.store.Binding().Objects["LandRemoteService"].File.ManagedIdentity(), Data: data}
		return
	}
	parent := e.plan.Domains[0].Parent
	for _, name := range []string{"device-key.json", "paired-peers.json", "pairing-policy.json", "signal-config.json", "signal-profiles.json",
		"sas-policy-journal.json", "display-restore-journal.json", "super-screen-restore-journal.json", "direct.key", "direct.crt"} {
		path := filepath.Join(dir, name)
		if setupAbsent(path) {
			continue
		}
		pin := pinnedSource{Parent: parent, File: setupID(path, false)}
		e.plan.Sources[name] = pin
		if old != nil {
			e.source.Files[name] = setupMust(old.ReadLegacy(pin.Parent, name, pin.File))
		} else {
			e.supervisedFiles[name], e.source.Files[name] = setupSupervisedSource(path, pin.File)
		}
	}
}

func setupCommit(e *setupEvidence, tx string, prior managedstate.ServiceIntent, previous *winsecurestore.Maintenance, legacyDir string) {
	store, loc := e.store, e.loc
	user := setupMust(windows.GetCurrentProcessToken().GetTokenUser())
	r := managedstate.MigrationRecord{Schema: managedstate.Schema, TransactionID: tx, InstallationID: loc.ID, Phase: managedstate.Approved,
		ApprovalID: manageipc.NewID(), ApproverBinding: user.User.Sid.String(), ApprovedScope: "install-managed", ApprovalExpiry: time.Now().Add(5 * time.Minute).Unix(),
		PreviousService: prior, TargetVersion: appVersion}
	var m *managedstate.Migration
	var writer *serviceStateWriter
	var before managedstate.Snapshot
	if raw, err := store.ReadCurrent(); err == nil {
		setupCheckJournal(store)
		current, s, err := loadManagedState(store, loc.ID)
		setupCheck(err)
		before = s
		defer clearApprovalSecrets(&before)
		writer = setupMust(openServiceWriter(store, current, s))
		r.SourceFormat = "managed-v2"
		r.PreviousCurrentSHA256 = setupDigest(raw)
		r.Candidate = current.Generation + 1
		r.DenyRevision = s.History.DenyRevision
		r.SourceDigest = s.Receipt.SourceDigest
		m = setupMust(managedstate.BeginRepair(store, r, time.Now()))
	} else {
		setupRequire(errors.Is(err, fs.ErrNotExist) && e.plan.Sources != nil)
		if e.source.Files == nil {
			setupReadSource(e, legacyDir, previous)
		}
		imported := setupMust(managedstate.ImportLegacy(e.source))
		defer clearApprovalSecrets(&imported)
		r.SourceFormat = e.source.Release
		r.SourceDigest = imported.Receipt.SourceDigest
		r.Candidate = 1
		r.DenyRevision = imported.History.DenyRevision
		m = setupMust(managedstate.Begin(store, r, e.source, time.Now()))
	}
	e.plan.Record = r
	e.plan.Verified = map[managedstate.Phase]bool{managedstate.Approved: true}
	e.plan.Facts = managedstate.RecoveryFacts{TrustedRoot: true, TrustedObjects: true, MarkerPresent: true, Layout: managedstate.LayoutVersion,
		ReaderFloor: managedstate.MinimumReader, ExitConfirmed: true, StoppedIntent: true}
	setupWriteValue(e.key, "Maintenance", e.plan)
	for m.Record().Phase != managedstate.Completed {
		setupStage = 41
		setupCheck(m.Advance(e, time.Now()))
		phase := m.Record().Phase
		switch phase {
		case managedstate.Committed:
			setupStage = 42
			c, s, err := managedstate.ReadCommitted(store, loc.ID)
			setupCheck(err)
			defer clearApprovalSecrets(&s)
			if writer != nil {
				setupCheck(writer.carryRepairDenials(m.Record(), before, c, s))
			} else {
				setupCheck(initializeDenials(store, c, s))
				setupCheck(setupMust(winservice.CreateRunJournal(store)).Close())
			}
			setupCheckJournal(store)
			setupMust(openServiceWriter(store, c, s))
			setupStage = 43
			setupCheck(winservice.InstallService(winservice.ServiceSpec{Name: defaultServiceName, DisplayName: defaultServiceName,
				ExePath: loc.Manager.Path, Args: []string{"service-manager", "--installation-id", loc.ID},
				StartAutomatic: true, PreserveStartType: prior.Installed}, false))
			e.bound = true
		case managedstate.ServiceBound:
			setupStage = 44
			setupCheckJournal(store)
			setupCheck(windows.CloseHandle(setupMust(pinImage(loc.Manager))))
			setupCheck(windows.CloseHandle(setupMust(pinImage(loc.Worker))))
			e.plan.Facts.ServiceVerified = true
		case managedstate.ManagementReady:
			setupStage = 45
			for name, pin := range e.plan.Sources {
				if previous != nil {
					setupCheck(previous.RetireLegacy(pin.Parent, name, pin.File, setupDigest(e.source.Files[name].Data)))
				} else {
					f := e.supervisedFiles[name]
					setupRequire(f != nil)
					var status windows.IO_STATUS_BLOCK
					remove := byte(1)
					setupCheck(windows.NtSetInformationFile(windows.Handle(f.Fd()), &status, &remove, 1, windows.FileDispositionInformation))
					setupCheck(f.Close())
					delete(e.supervisedFiles, name)
				}
			}
			e.retired = true
			e.plan.Facts.RetirementVerified = true
		}
		e.plan.Verified[phase] = true
		setupWriteValue(e.key, "Maintenance", e.plan)
	}
	setupRequire(managedstate.Recover(store, loc.ID, tx, e.plan.Facts) == managedstate.VerifyOffline)
	current, s, err := loadManagedState(store, loc.ID)
	setupCheck(err)
	defer clearApprovalSecrets(&s)
	setupRequire(current.TransactionID == tx)
	setupMust(openServiceWriter(store, current, s))
}

// A normal uninstall retains the machine identity. Only an explicit clean
// reinstall can retire it, after service removal and journal reconciliation.
// Leave the closed locator in place if any verification or deletion fails.
func setupPurgeRemoved(dir string) {
	public := setupOpenKey(installKey, false)
	private := setupOpenKey(setupPrivate, false)
	var loc installationLocator
	setupCheck(readAnchorValue(public, "Locator", &loc))
	setupRequire(loc.State == "maintenance" && manageipc.ValidID(loc.ID) &&
		strings.EqualFold(loc.Client.Path, filepath.Join(dir, "landremote.exe")))
	var removed managedstate.CurrentGeneration
	setupCheck(readAnchorValue(private, "Removed", &removed))
	_, _, err := private.GetValue("UpdateIntent", nil)
	setupRequire(errors.Is(err, registry.ErrNotExist) && !setupService().Installed)
	pd := setupMust(windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0))
	store := setupMust(openMachineStore(loc))
	binding := store.Binding()
	func() {
		defer store.Close()
		guard := setupMust(store.BeginMaintenance(nil, setupStopped, setupStopped))
		defer guard.Close()
		setupRequire(setupMust(managedstate.DecodeCurrent(setupMust(store.ReadCurrent()), loc.ID)) == removed)
		setupCheckJournal(store)
		setupCheck(withAudioLock(store, func(db audioDB) error {
			floor, err := db.floor()
			if err != nil || floor.Dirty {
				return managedstate.ErrRecovery
			}
			return nil
		}))
		owner := setupMust(store.Exclusive(winsecurestore.DisplayOwnerLock))
		defer owner.Close()
		recovery := setupMust(store.Exclusive(winsecurestore.DisplayRecoveryLock))
		defer recovery.Close()
		for _, entry := range setupMust(os.ReadDir(filepath.Join(pd, "LandRemoteService", "display"))) {
			setupRequire(entry.Name() == filepath.Base(string(winsecurestore.DisplayOwnerLock)) ||
				entry.Name() == filepath.Base(string(winsecurestore.DisplayRecoveryLock)))
		}
		setupRequire(!setupService().Installed)
	}()
	for _, root := range []string{"LandRemoteService", "LandRemoteCoord"} {
		path := filepath.Join(pd, root)
		setupRequire(setupID(path, true) == binding.Objects[root].File)
		setupRequire(!setupMust(purgeTreePinned(path, nil, nil)) && setupAbsent(path))
	}
	// Close both handles before deleting the private key and then its parent.
	setupCheck(private.Close())
	setupCheck(public.Close())
	setupCheck(registry.DeleteKey(registry.LOCAL_MACHINE, setupPrivate))
	setupCheck(registry.DeleteKey(registry.LOCAL_MACHINE, installKey))
}

func setupRun(args []string) {
	if len(args) == 2 && args[0] == "purge-removed" {
		setupPurgeRemoved(args[1])
		return
	}
	clean := len(args) == 2 && args[0] == "uninstall"
	setupRequire(clean || len(args) == 1 && (args[0] == "uninstall" || args[0] == "check-uninstall") || len(args) == 3 && (args[0] == "prepare" || args[0] == "commit"))
	uninstall := clean || len(args) == 1
	op, installer := "", ""
	if !uninstall {
		installer, op = args[1], args[2]
		setupRequire(op == "" || manageipc.ValidID(op))
	}
	pf := setupMust(windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0))
	pd := setupMust(windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0))
	root, legacy := filepath.Join(pf, "LandRemote"), filepath.Join(pd, "LandRemote")
	dir := filepath.Join(root, appVersion)
	initial := setupService()
	var e setupEvidence
	var service *mgr.Service
	var prior managedstate.ServiceIntent
	var original mgr.Config
	var intent setupIntent
	var current managedstate.CurrentGeneration
	probe, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey, setupRead)
	managed := err == nil
	if managed {
		probe.Close()
	} else {
		setupRequire(errors.Is(err, registry.ErrNotExist))
	}
	setupStage = 11
	if managed {
		e.public = setupOpenKey(installKey, false)
		defer e.public.Close()
		e.key = setupOpenKey(setupPrivate, false)
		defer e.key.Close()
		setupCheck(readAnchorValue(e.public, "Locator", &e.loc))
		setupRequire(manageipc.ValidID(e.loc.ID) && e.loc.MinimumReader == managedstate.MinimumReader)
		e.store = setupMust(openMachineStore(e.loc))
		defer e.store.Close()
		current = setupMust(managedstate.DecodeCurrent(setupMust(e.store.ReadCurrent()), e.loc.ID))
		manifest := setupMust(e.store.ReadManifest(current.ManifestSHA256))
		var info managedstate.GenerationManifest
		setupCheck(json.Unmarshal(manifest, &info, json.RejectUnknownMembers(true)))
		setupRequire(setupDigest(manifest) == current.ManifestSHA256 && info.Generation == current.Generation &&
			info.InstallationID == e.loc.ID && info.MinimumReader == managedstate.MinimumReader &&
			info.Schema == managedstate.Schema && info.TransactionID == current.TransactionID)
		if clean {
			// The bundled helper may be newer than the installed generation.
			setupRequire(setupMust(rendezvous.CompareAppVersion(appVersion, info.AcceptedVersion)) >= 0 &&
				setupMust(rendezvous.CompareAppVersion(appVersion, info.MinimumVersion)) >= 0)
			dir = filepath.Join(root, info.AcceptedVersion)
			setupRequire(strings.EqualFold(dir, args[1]))
		}
		if uninstall {
			setupRequire(initial.Installed && strings.EqualFold(e.loc.Client.Path, filepath.Join(dir, "landremote.exe")))
		} else {
			setupRequire((setupMust(rendezvous.CompareAppVersion(appVersion, info.AcceptedVersion)) > 0 ||
				!initial.Installed && appVersion == info.AcceptedVersion) &&
				setupMust(rendezvous.CompareAppVersion(appVersion, info.MinimumVersion)) >= 0 &&
				setupMust(rendezvous.CompareAppVersion(appVersion, managedstate.MinimumVersion)) >= 0)
		}
		if op != "" {
			setupRequire(e.loc.State == "maintenance" && initial.State == "running")
			intent = setupVerifyIntent(e.key, op, installer, current)
		} else {
			_, _, err := e.key.GetValue("UpdateIntent", nil)
			if initial.Installed {
				setupRequire(e.loc.State == "active" && errors.Is(err, registry.ErrNotExist))
			} else {
				// Only a completed removal can authorize reinstallation over an
				// existing store. An interrupted upgrade never creates this receipt.
				setupRequire(e.loc.State == "maintenance" && errors.Is(err, registry.ErrNotExist))
				var removed managedstate.CurrentGeneration
				setupCheck(readAnchorValue(e.key, "Removed", &removed))
				setupRequire(removed == current)
			}
		}
	} else {
		setupRequire(!uninstall && (op == "" || !initial.Installed) && setupAbsent(filepath.Join(pd, "LandRemoteService")) && setupAbsent(filepath.Join(pd, "LandRemoteCoord")))
		if op != "" {
			setupRequire(strings.EqualFold(os.Getenv("LANDREMOTE_UPDATE_STATE_DIR"), legacy))
		}
		if setupAbsent(filepath.Join(legacy, "device-key.json")) {
			setupRequire(!initial.Installed)
			for _, name := range []string{"paired-peers.json", "pairing-policy.json", "signal-config.json", "signal-profiles.json", "sas-policy-journal.json", "display-restore-journal.json", "super-screen-restore-journal.json", "direct.crt", "direct.key"} {
				setupRequire(setupAbsent(filepath.Join(legacy, name)))
			}
		}
	}
	setupStage = 12
	if initial.Installed {
		scm := setupMust(mgr.Connect())
		defer scm.Disconnect()
		service = setupMust(scm.OpenService(defaultServiceName))
		defer service.Close()
		prior = setupPrevious(service, initial, e.loc, legacy)
		original = setupMust(service.Config())
	}
	if args[0] == "check-uninstall" {
		return
	}
	if args[0] == "prepare" {
		if setupAbsent(root) {
			setupCheck(os.Mkdir(root, 0755))
		}
		f, _ := setupPin(root, true, true)
		defer f.Close()
		if setupAbsent(dir) {
			setupCheck(os.Mkdir(dir, 0755))
		}
		v, _ := setupPin(dir, true, true)
		defer v.Close()
		// A canceled wizard can leave its empty directory behind. Never
		// merge a release into a partial tree or an older installation.
		setupRequire(len(setupMust(os.ReadDir(dir))) == 0)
		return
	}
	setupStage = 20
	if !uninstall {
		for _, path := range []string{root, dir} {
			f, _ := setupPin(path, true, true)
			defer f.Close()
		}
		setupImage(filepath.Join(dir, "landremote-update.exe"))
		setupImage(filepath.Join(dir, "landremote-qt.exe"))
		setupImage(filepath.Join(dir, "b2-setup.exe"))
	}
	var previous *winsecurestore.Maintenance
	verify := func() error {
		if setupService() != initial {
			return managedstate.ErrConflict
		}
		return nil
	}
	if managed && op != "" {
		lock := "LandRemoteCoord/" + e.loc.ID + "/session-activity.lock"
		want := e.store.Binding().Objects[lock]
		setupRequire(want.Kind == winsecurestore.MachineLock)
		h := setupTakeX0(filepath.Join(pd, "LandRemoteCoord", e.loc.ID), want.File)
		defer windows.CloseHandle(h)
		setupRequire(setupVerifyIntent(e.key, op, installer, current) == intent)
	} else if managed {
		guard := setupMust(e.store.BeginMaintenance(nil, verify, verify))
		defer guard.Close()
	} else if op != "" {
		parent, id := setupPin(legacy, true, false)
		defer parent.Close()
		sd := setupMust(windows.GetSecurityInfo(windows.Handle(parent.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION))
		owner, _, err := sd.Owner()
		setupCheck(err)
		setupRequire(owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid))
		lock := setupID(filepath.Join(legacy, string(winsecurestore.ActivityLock)), false)
		h := setupTakeX0(legacy, lock)
		defer windows.CloseHandle(h)
		if !setupAbsent(filepath.Join(legacy, "device-key.json")) {
			e.plan.Domains = []winsecurestore.LegacyDomain{{Directory: legacy, Parent: id, Lock: lock}}
			e.supervisedFiles = map[string]*os.File{}
			defer func() {
				for _, f := range e.supervisedFiles {
					f.Close()
				}
			}()
		}
	} else if initial.Installed || !setupAbsent(filepath.Join(legacy, "device-key.json")) {
		e.plan.Domains = []winsecurestore.LegacyDomain{{Directory: legacy, Parent: setupID(legacy, true),
			Lock: setupID(filepath.Join(legacy, "session-activity.lock"), false)}}
		previous = setupMust(winsecurestore.BeginCutover(e.plan.Domains, verify, verify))
		defer previous.Close()
	}
	if !managed {
		e.plan.Sources = map[string]pinnedSource{}
		if len(e.plan.Domains) != 0 {
			// Reject unsupported legacy data before stopping the service or
			// publishing a locator. The source handles stay pinned until retirement.
			setupReadSource(&e, legacy, previous)
			checked := setupMust(managedstate.ImportLegacy(e.source))
			clearApprovalSecrets(&checked)
		}
	}
	setupRequire(setupService() == initial)
	setupStage = 21
	if managed {
		e.loc.State = "maintenance"
		setupWriteValue(e.public, "Locator", e.loc)
	}
	if initial.Installed {
		setupRequire(original.BinaryPathName == initial.BinaryPath && setupService() == initial)
		// A pre-publication failure may restore the untouched legacy image only
		// while the original service handle and configuration still match.
		defer func() {
			if managed || e.public != 0 {
				return
			}
			now, err := service.Config()
			if err != nil || now.BinaryPathName != initial.BinaryPath || now.StartType != mgr.StartDisabled {
				return
			}
			setupStartup(service, initial.BinaryPath, original.StartType, original.DelayedAutoStart)
			if prior.WasRunning && setupStopped() == nil {
				setupCheck(service.Start())
			}
		}()
		setupStartup(service, initial.BinaryPath, mgr.StartDisabled, false)
		if prior.WasRunning {
			setupStop(service)
		}
	}
	setupCheck(setupStopped())
	if managed {
		setupCheckJournal(e.store)
		c, s, err := loadManagedState(e.store, e.loc.ID)
		setupCheck(err)
		defer clearApprovalSecrets(&s)
		setupRequire(c == current)
		setupMust(openServiceWriter(e.store, c, s))
		if uninstall {
			// Never let the uninstaller erase recovery images for an unresolved
			// operation. Keep the closed locator and protected state on disk.
			facts := managedstate.RecoveryFacts{TrustedRoot: true, TrustedObjects: true, MarkerPresent: true, ExitConfirmed: true, StoppedIntent: true,
				Layout: managedstate.LayoutVersion, ReaderFloor: managedstate.MinimumReader, ServiceVerified: true, RetirementVerified: true}
			setupRequire(managedstate.Recover(e.store, e.loc.ID, c.TransactionID, facts) == managedstate.VerifyOffline)
			setupCheck(service.Delete())
			setupWriteValue(e.key, "Removed", c)
			return
		}
		if !initial.Installed {
			setupCheck(e.key.DeleteValue("Removed"))
			setupFlush(e.key)
		}
	}
	if !managed {
		setupStage = 30
		e.loc.ID = manageipc.NewID()
		e.loc.State = "maintenance"
		e.loc.MinimumReader = managedstate.MinimumReader
		e.public = setupOpenKey(installKey, true)
		defer e.public.Close()
		e.key = setupOpenKey(setupPrivate, true)
		defer e.key.Close()
		setupWriteValue(e.public, "Locator", e.loc)
		if previous != nil {
			e.store = setupMust(previous.CreateReplacement(e.loc.ID))
		} else {
			e.store = setupMust(winsecurestore.CreateStore(e.loc.ID))
		}
		defer e.store.Close()
		setupWriteValue(e.key, "Store", e.store.Binding())
		guard := setupMust(e.store.BeginMaintenance(nil, setupStopped, setupStopped))
		defer guard.Close()
	}
	setupStage = 40
	e.loc.Manager = setupImage(filepath.Join(dir, "landremote-service.exe"))
	e.loc.Client = setupImage(filepath.Join(dir, "landremote.exe"))
	e.loc.Worker, e.loc.Offline = e.loc.Client, e.loc.Client
	setupWriteValue(e.public, "Locator", e.loc)
	if op == "" {
		op = manageipc.NewID()
	}
	setupCommit(&e, op, prior, previous, legacy)
	setupStage = 50
	if prior.Installed {
		expected := windows.ComposeCommandLine([]string{e.loc.Manager.Path, "service-manager", "--installation-id", e.loc.ID})
		setupRequire(setupMust(service.Config()).StartType == mgr.StartDisabled && setupStopped() == nil &&
			setupRecoveryHash(service) == prior.FailureConfigHash)
		setupStartup(service, expected, mgr.StartAutomatic, original.DelayedAutoStart)
	}
	after := setupService()
	setupRequire(after.Installed && after.State == "stopped" && (after.StartType == "auto" || after.StartType == "delayed-auto" && after.DelayedAutoStart))
	e.loc.State = "active"
	setupWriteValue(e.public, "Locator", e.loc)
	// The built-in host must also start after upgrading a stopped service.
	{
		started := false
		defer func() {
			if !started {
				e.loc.State = "maintenance"
				setupWriteValue(e.public, "Locator", e.loc)
			}
		}()
		scm := setupMust(mgr.Connect())
		defer scm.Disconnect()
		s := setupMust(scm.OpenService(defaultServiceName))
		defer s.Close()
		setupCheck(s.Start())
		deadline := time.Now().Add(15 * time.Second)
		for setupMust(s.Query()).State != svc.Running {
			setupRequire(time.Now().Before(deadline))
			time.Sleep(200 * time.Millisecond)
		}
		started = true
	}
}
'@
    $utf8 = [Text.UTF8Encoding]::new($false)
    $file = Join-Path $Directory 'b2_setup_windows.go'
    $overlay = Join-Path $Directory 'setup-overlay.json'
    $entry = Join-Path $root 'cmd\landremote\aaa_b2_setup_windows.go'
    if (Test-Path -LiteralPath $entry) { throw 'Reserved installer entry point already exists.' }
    [IO.File]::WriteAllText($file, $source, $utf8)
    $map = @{ Replace = @{ $entry = $file } } | ConvertTo-Json -Compress
    [IO.File]::WriteAllText($overlay, $map, $utf8)
    $oldCgo = $env:CGO_ENABLED
    Push-Location -LiteralPath $root
    try {
        $env:CGO_ENABLED = '0'
        & $go build -trimpath "-overlay=$overlay" -ldflags "-s -w -X main.appVersion=$Version" -o "$Directory\b2-setup.exe" ./cmd/landremote
        if ($LASTEXITCODE -ne 0) { throw 'B2 Setup coordinator build failed.' }
    } finally {
        $env:CGO_ENABLED = $oldCgo
        Pop-Location
    }
}

# Stage outside the release directory so it contains only artifacts and checksums.
$temp = [IO.Path]::GetFullPath([IO.Path]::GetTempPath())
$scratch = Join-Path $temp ("landremote-build-" + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $scratch
try {
    $stage = Join-Path $scratch "LandRemote-$Version-x64"
    $package.QtRoot = $QtRoot
    $package.MingwBin = $MingwBin
    $package.BuildDirectory = Join-Path $scratch 'build'
    $package.PackageDirectory = $stage
    $package.Archive = $Archive
    & "$PSScriptRoot\package-qt-windows.ps1" @package
    $null = New-Item -ItemType Directory -Path $output
    $defines = @("/DMyAppVersion=$Version", "/DSourceDir=$stage", "/DOutputDir=$output")
    if ($B2Channel) {
        New-B2SetupHelper -Directory $scratch -Version $Version
        $defines += @('/DB2Channel=1', "/DB2Helper=$scratch\b2-setup.exe")
    }
    & $compiler @defines "$PSScriptRoot\installer\LandRemote.iss"
    if ($LASTEXITCODE -ne 0) { throw "ISCC failed (exit $LASTEXITCODE)." }
    if ($Archive) {
        # An optional local archive stays outside the release directory.
        if (Test-Path -LiteralPath "$output.zip") { throw 'Archive already exists.' }
        Copy-Item -LiteralPath "$stage.zip" -Destination "$output.zip"
    }
    $sums = Join-Path $output 'SHA256SUMS.txt'
    if ($B2Channel) {
        # The B2 signer exclusively creates the descriptor, two-entry SUMS and signature.
        $installer = Join-Path $output "LandRemote-B2-Setup-$Version-x64.exe"
        $descriptor = Join-Path $output "LandRemote-B2-Release-$Version-x64.json"
        $signature = Join-Path $output 'SHA256SUMS.txt.sig'
        Invoke-ReleaseSign @(
            'sign', '-key', $resolvedKey, '-version', $Version, '-sums', $sums, '-out', $signature,
            '-format', 'v1', '-b2-installer', $installer
        )
        Invoke-ReleaseSign @(
            'verify', '-pub', $DefaultUpdatePublicKey, '-version', $Version, '-sums', $sums,
            '-sig', $signature, '-b2-installer', $installer
        )
        # Also check the independent key set actually linked into the privileged helper.
        & "$stage\landremote-update.exe" --verify-b2 $Version $output | Out-Null
        if ($LASTEXITCODE -ne 0) { throw 'The staged updater rejected the B2 release.' }
        $assets = @(Get-ChildItem -LiteralPath $output -Force)
        if ($assets.Count -ne 4 -or $assets.Name -cnotcontains (Split-Path $descriptor -Leaf)) {
            throw 'Unexpected assets in isolated B2 release directory.'
        }
        return
    }
    $installer = Join-Path $output "LandRemote-Setup-$Version-x64.exe"
    $digest = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash.ToLowerInvariant()
    $lines = "$digest  $(Split-Path $installer -Leaf)"
    Set-Content -LiteralPath $sums -Value $lines -Encoding Ascii
    if ($ReleaseSigningKey) {
        $signature = Join-Path $output 'SHA256SUMS.txt.sig'
        # Keep the V1 default so v0.2.0 clients can verify this upgrade.
        Invoke-ReleaseSign @('sign', '-key', $resolvedKey, '-version', $Version, '-sums', $sums, '-out', $signature)
        Invoke-ReleaseSign @('verify', '-pub', $DefaultUpdatePublicKey, '-version', $Version, '-sums', $sums, '-sig', $signature)
    }
} finally {
    $resolved = (Resolve-Path -LiteralPath $scratch).Path
    if ($resolved -eq $scratch -and (Split-Path $resolved -Parent) -eq $temp.TrimEnd('\')) {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
