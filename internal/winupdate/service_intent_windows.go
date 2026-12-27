package winupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/rendezvous"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
)

const b2Key = `SOFTWARE\LandRemote\B2`

var regFlushKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegFlushKey")

func flushKey(k registry.Key) error {
	if status, _, _ := regFlushKey.Call(uintptr(k)); status != 0 {
		return syscall.Errno(status)
	}
	return nil
}

// Match the installer-owned B2 Locator exactly. No field in an update
// request can select the service command, state location or trust keys.
type installationLocator struct {
	ID                               string `json:"installation_id"`
	MinimumReader                    uint32 `json:"minimum_reader"`
	State                            string `json:"state"`
	Manager, Client, Worker, Offline winmanage.Image
}

func readAnchor(key registry.Key, name string, out any) error {
	var buf [64 << 10]byte
	n, t, err := key.GetValue(name, buf[:])
	if err != nil || t != registry.BINARY || n <= 0 || n > len(buf) || json.Unmarshal(buf[:n], out, json.RejectUnknownMembers(true)) != nil {
		return managedstate.ErrRecovery
	}
	return nil
}

func activeLocator() (installationLocator, error) {
	var loc installationLocator
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return loc, err
	}
	defer k.Close()
	if !protectedObject(windows.Handle(k), windows.SE_REGISTRY_KEY, windows.KEY_READ) || readAnchor(k, "Locator", &loc) != nil ||
		!manageipc.ValidID(loc.ID) || loc.MinimumReader != managedstate.MinimumReader || loc.State != "active" {
		return loc, managedstate.ErrRecovery
	}
	return loc, nil
}

func noManagedInstallation() error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key, registry.READ|registry.WOW64_64KEY)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err == nil {
		k.Close()
	}
	return managedstate.ErrRecovery
}

func pinInstalledImage(image winmanage.Image) (*os.File, error) {
	f, err := stageOpenSource(image.Path)
	if err != nil {
		return nil, err
	}
	id, err := identifyFile(windows.Handle(f.Fd()))
	if err != nil || id.Volume != image.VolumeSerial || id.Index != image.FileIndex {
		f.Close()
		return nil, managedstate.ErrRecovery
	}
	return f, nil
}

func checkManagedService(s serviceSnapshot, loc installationLocator) error {
	args, err := windows.DecomposeCommandLine(s.BinaryPath)
	if !s.Installed || s.State != "running" || (s.StartType != "manual" && s.StartType != "auto" && s.StartType != "delayed-auto") ||
		s.DelayedAutoStart != (s.StartType == "delayed-auto") || err != nil || len(args) != 4 ||
		!strings.EqualFold(args[0], loc.Manager.Path) || args[1] != "service-manager" || args[2] != "--installation-id" || args[3] != loc.ID {
		return managedstate.ErrRecovery
	}
	for _, image := range []winmanage.Image{loc.Manager, loc.Client, loc.Worker} {
		f, err := pinInstalledImage(image)
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func boundStore(id string) (*winsecurestore.Store, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key+`\Private`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	var binding winsecurestore.Binding
	if !protectedObject(windows.Handle(k), windows.SE_REGISTRY_KEY, 0) || readAnchor(k, "Store", &binding) != nil || binding.InstallationID != id {
		return nil, managedstate.ErrRecovery
	}
	return winsecurestore.OpenStore(binding)
}

// Read only the protected pointer and its immutable manifest. The updater
// neither needs nor loads the service identity or signaling credentials.
func checkVersionFloor(store *winsecurestore.Store, id, target string, installed bool) (managedstate.CurrentGeneration, error) {
	raw, err := store.ReadCurrent()
	if err != nil {
		return managedstate.CurrentGeneration{}, err
	}
	current, err := managedstate.DecodeCurrent(raw, id)
	if err != nil {
		return current, err
	}
	raw, err = store.ReadManifest(current.ManifestSHA256)
	hash := sha256.Sum256(raw)
	var m managedstate.GenerationManifest
	if err != nil || hex.EncodeToString(hash[:]) != current.ManifestSHA256 || json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)) != nil ||
		m.Schema != managedstate.Schema || m.MinimumReader != managedstate.MinimumReader || m.InstallationID != id ||
		m.Generation != current.Generation || m.TransactionID != current.TransactionID {
		return current, managedstate.ErrRecovery
	}
	for _, floor := range []string{m.MinimumVersion, m.AcceptedVersion, managedstate.MinimumVersion} {
		n, err := rendezvous.CompareAppVersion(target, floor)
		if err != nil || n < 0 || (!installed && n == 0 && floor == m.AcceptedVersion) {
			return current, managedstate.ErrFloor
		}
	}
	if installed && releasesig.CanonicalVersion(target) != releasesig.CanonicalVersion(m.AcceptedVersion) {
		return current, managedstate.ErrRecovery
	}
	return current, nil
}

// Durable intent is private to the privileged supervisor and Setup. X1
// remains held when Setup takes X0. The installer must consume the operation
// only for this image and before the boot-relative handoff deadline.
type serviceUpdateIntent struct {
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

type managedMaintenance struct {
	loc     installationLocator
	current managedstate.CurrentGeneration
	store   *winsecurestore.Store
	install winsecurestore.VerifiedObject
	key     registry.Key
	intent  serviceUpdateIntent
}

func (g *managedMaintenance) close() error {
	var err error
	if g.key != 0 {
		err = g.key.Close()
	}
	if g.install != nil {
		err = errors.Join(err, g.install.Close())
	}
	if g.store != nil {
		err = errors.Join(err, g.store.Close())
	}
	return err
}

func reserveManaged(r TransactionRequest, initial serviceSnapshot) (*managedMaintenance, maintenanceLocks, error) {
	loc, err := activeLocator()
	if err != nil || loc.ID != r.Managed.InstallationID || !strings.EqualFold(loc.Client.Path, filepath.Join(r.InstallDir, "landremote.exe")) ||
		checkManagedService(initial, loc) != nil {
		return nil, nil, managedstate.ErrRecovery
	}
	g := &managedMaintenance{loc: loc}
	ok := false
	defer func() {
		if !ok {
			g.close()
		}
	}()
	g.store, err = boundStore(loc.ID)
	if err != nil {
		return nil, nil, err
	}
	g.install, err = g.store.Exclusive(winsecurestore.InstallLock)
	if err != nil {
		return nil, nil, err
	}
	g.key, err = registry.OpenKey(registry.LOCAL_MACHINE, b2Key+`\Private`, registry.READ|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil || !protectedObject(windows.Handle(g.key), windows.SE_REGISTRY_KEY, 0) {
		return nil, nil, managedstate.ErrRecovery
	}
	if _, _, err = g.key.GetValue("UpdateIntent", nil); !errors.Is(err, registry.ErrNotExist) {
		return nil, nil, managedstate.ErrRecovery
	}
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return nil, nil, err
	}
	lock, err := pinMaintenance(filepath.Join(root, "LandRemoteCoord", loc.ID), false)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if !ok {
			lock.close()
		}
	}()
	want := g.store.Binding().Objects["LandRemoteCoord/"+loc.ID+"/session-activity.lock"]
	if want.Kind != winsecurestore.MachineLock || want.File.VolumeSerialNumber != lock.id.Volume ||
		uint64(want.File.FileIndexHigh)<<32|uint64(want.File.FileIndexLow) != lock.id.Index {
		return nil, nil, managedstate.ErrRecovery
	}
	if err = lock.tryLock(admissionByte, windows.LOCKFILE_EXCLUSIVE_LOCK); err != nil {
		return nil, nil, err
	}
	if g.current, err = checkVersionFloor(g.store, loc.ID, r.TargetVersion, false); err != nil {
		return nil, nil, err
	}
	ok = true
	return g, maintenanceLocks{lock}, nil
}

func (g *managedMaintenance) recheck(r TransactionRequest) error {
	loc, err := activeLocator()
	if err != nil || loc != g.loc {
		return managedstate.ErrRecovery
	}
	current, err := checkVersionFloor(g.store, g.loc.ID, r.TargetVersion, false)
	if err != nil || current != g.current {
		return managedstate.ErrConflict
	}
	return nil
}

func (g *managedMaintenance) publish(r TransactionRequest, file *os.File) error {
	if err := g.recheck(r); err != nil {
		return err
	}
	id, err := identifyFile(windows.Handle(file.Fd()))
	if err != nil {
		return err
	}
	if _, _, err = g.key.GetValue("UpdateIntent", nil); !errors.Is(err, registry.ErrNotExist) {
		return managedstate.ErrRecovery
	}
	g.intent = serviceUpdateIntent{Schema: 1, OperationID: r.TransactionID, InstallationID: g.loc.ID, ReleaseBundleID: r.Managed.ReleaseBundleID,
		TargetVersion: r.TargetVersion, Generation: g.current.Generation, InstallerVolume: id.Volume, InstallerIndex: id.Index,
		InstallerSHA256: r.ExpectedSHA256, DeadlineMS: (windows.DurationSinceBoot() + time.Minute).Milliseconds()}
	if err = g.phase("setup"); err != nil {
		return err
	}
	return g.fence(true)
}

// Store the public closed state before Setup receives X0. The signed installer
// may publish its new active locator to start the service under the retained
// X1. On any unresolved outcome re-close it before releasing that lock.
func (g *managedMaintenance) fence(original bool) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key, registry.READ|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	var loc installationLocator
	if !protectedObject(windows.Handle(k), windows.SE_REGISTRY_KEY, windows.KEY_READ) || readAnchor(k, "Locator", &loc) != nil ||
		loc.ID != g.loc.ID || (original && loc != g.loc) {
		return managedstate.ErrRecovery
	}
	if loc.State == "maintenance" {
		return nil
	}
	if loc.State != "active" {
		return managedstate.ErrRecovery
	}
	loc.State = "maintenance"
	data, err := json.Marshal(loc)
	if err != nil {
		return err
	}
	if err = k.SetBinaryValue("Locator", data); err != nil {
		return err
	}
	var next installationLocator
	if readAnchor(k, "Locator", &next) != nil || next != loc {
		return managedstate.ErrRecovery
	}
	return flushKey(k)
}

func (g *managedMaintenance) phase(phase string) error {
	if g.intent.Phase != "" {
		var previous serviceUpdateIntent
		if readAnchor(g.key, "UpdateIntent", &previous) != nil || previous != g.intent {
			return managedstate.ErrRecovery
		}
	}
	if phase == "installed" {
		if err := g.key.DeleteValue("UpdateIntent"); err != nil {
			return err
		}
		return flushKey(g.key)
	}
	g.intent.Phase = phase
	data, err := json.Marshal(g.intent)
	if err != nil {
		return err
	}
	if err = g.key.SetBinaryValue("UpdateIntent", data); err != nil {
		return err
	}
	var check serviceUpdateIntent
	if readAnchor(g.key, "UpdateIntent", &check) != nil || check != g.intent {
		return managedstate.ErrRecovery
	}
	return flushKey(g.key)
}

func confirmB2Installation(req TransactionRequest, initial serviceSnapshot) (installationLocator, error) {
	loc, err := activeLocator()
	if err != nil || req.Managed != nil && loc.ID != req.Managed.InstallationID {
		return loc, managedstate.ErrRecovery
	}
	next, err := snapshotService()
	if err != nil || checkManagedService(next, loc) != nil ||
		initial.Installed && (next.StartType != initial.StartType || next.DelayedAutoStart != initial.DelayedAutoStart) {
		return loc, managedstate.ErrRecovery
	}
	store, err := boundStore(loc.ID)
	if err != nil {
		return loc, err
	}
	defer store.Close()
	_, err = checkVersionFloor(store, loc.ID, req.TargetVersion, true)
	return loc, err
}

// Only the medium-integrity watcher may ask the authenticated console
// client for worker readiness. Never run a path supplied by the helper.
func waitB2Worker(ctx context.Context, req TransactionRequest) error {
	loc, err := activeLocator()
	if err != nil || req.Managed != nil && loc.ID != req.Managed.InstallationID {
		return managedstate.ErrRecovery
	}
	image, err := pinInstalledImage(loc.Client)
	if err != nil {
		return err
	}
	defer image.Close()
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, loc.Client.Path, "service-status")
		cmd.Dir = filepath.Dir(loc.Client.Path)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
		if b, err := cmd.Output(); err == nil && strings.TrimSpace(string(b)) == "management-ready" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return ctx.Err()
}
