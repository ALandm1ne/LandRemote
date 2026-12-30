package winupdate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/winsecurestore"
)

const (
	applyImage    = "service-apply.exe"
	recoveryImage = "service-recover.exe"
)

// A worker also runs as SYSTEM, so checking the SID alone is not enough.
func systemSession() bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	var session uint32
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) &&
		windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) == nil && session == 0
}

func serviceSCM() (*mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, err
	}
	defer m.Disconnect()
	return m.OpenService(serviceName)
}

func checkManager(pid uint32, loc installationLocator) error {
	if !systemSession() || pid == 0 {
		return managedstate.ErrRecovery
	}
	s, err := serviceSCM()
	if err != nil {
		return err
	}
	defer s.Close()
	status, err := s.Query()
	if err != nil || status.State != svc.Running || status.ProcessId != pid {
		return managedstate.ErrRecovery
	}
	config, err := s.Config()
	if err != nil || !strings.EqualFold(config.ServiceStartName, "LocalSystem") || config.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS {
		return managedstate.ErrRecovery
	}
	initial, err := snapshotService()
	if err != nil || initial.BinaryPath != config.BinaryPathName || checkManagedService(initial, loc) != nil {
		return managedstate.ErrRecovery
	}
	return nil
}

func privateUpdateKey() (registry.Key, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key+"\\Private", registry.READ|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return 0, err
	}
	if !protectedObject(windows.Handle(k), windows.SE_REGISTRY_KEY, 0) {
		k.Close()
		return 0, managedstate.ErrRecovery
	}
	return k, nil
}

// Older B2 first-hop installers did not anchor an installed inventory.
// Never bootstrap trust by hashing whatever happens to be in Program Files.
func installedInventory(k registry.Key, version string) (serviceInventory, []byte, error) {
	var inv serviceInventory
	var digest string
	if _, _, err := k.GetValue("UpdateInventory", nil); errors.Is(err, registry.ErrNotExist) {
		return inv, nil, ErrServiceUnsupported
	}
	if readAnchor(k, "UpdateInventorySHA256", &digest) != nil || !validHex(digest, 32) {
		return inv, nil, managedstate.ErrRecovery
	}
	raw := make([]byte, MaxServiceInventorySize)
	n, typ, err := k.GetValue("UpdateInventory", raw)
	if err != nil || typ != registry.BINARY || n <= 0 || n > len(raw) || serviceDigest(raw[:n]) != digest {
		return inv, nil, managedstate.ErrRecovery
	}
	inv, err = parseServiceInventory(raw[:n], version)
	return inv, raw[:n], err
}

func installDirectory(version string) (string, error) {
	if _, err := stableParts(version); err != nil {
		return "", err
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "LandRemote", version), nil
}

// The caller must hold the entire directory chain against rename. The OS
// owns the volume and Program Files ACLs, unlike the application's protected
// DACL. Ordinary accounts must never be able to replace these components.
func safeInstallParents(dir string) bool {
	trusted := func(s *windows.SID) bool {
		return s != nil && (s.IsWellKnown(windows.WinLocalSystemSid) || s.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
			s.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464") // TrustedInstaller
	}
	for path := filepath.Dir(filepath.Dir(dir)); ; path = filepath.Dir(path) {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil || !sd.IsValid() {
			return false
		}
		owner, _, err := sd.Owner()
		if err != nil || !trusted(owner) {
			return false
		}
		dacl, _, err := sd.DACL()
		if err != nil || dacl == nil {
			return false
		}
		const replace = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_ALL | 0x40 // FILE_DELETE_CHILD
		for i := uint32(0); i < uint32(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if windows.GetAce(dacl, i, &ace) != nil {
				return false
			}
			if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
				continue
			}
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask&replace != 0 && !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
				return false
			}
		}
		if filepath.Dir(path) == path {
			return true
		}
	}
}

// Reject extra files as well as missing, renamed, writable or modified
// objects. Never grant a wildcard exception to DLLs, scripts or plugins.
func verifyInstallation(ctx context.Context, k registry.Key, inv serviceInventory, expectedSetup string) error {
	dir, err := installDirectory(inv.Version)
	if err != nil {
		return err
	}
	pins, err := pinB2Helper(filepath.Join(dir, helperName))
	if err != nil {
		return err
	}
	defer pins.close()
	if !ntfs(pins.last()) || !safeInstallParents(dir) {
		return managedstate.ErrRecovery
	}
	want := make(map[string]inventoryFile, len(inv.Files))
	for _, file := range inv.Files {
		want[file.Path] = file
	}
	// The K1 audio recovery executable is an exact copy of the signed Setup.
	// It cannot include its own hash in the embedded inventory. Bind it to
	// the protected installation record and, on upgrade, to the signed B2
	// descriptor independently checked by the executor.
	var setup string
	if readAnchor(k, "UpdateInstallerSHA256", &setup) != nil || !validHex(setup, 32) || expectedSetup != "" && setup != expectedSetup {
		return managedstate.ErrRecovery
	}
	recovery := "LandRemote-recovery-" + want["landremote.exe"].SHA256 + "-" + setup + ".exe"
	hasRecovery, uninstaller, uninstallData := false, false, false
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return managedstate.ErrRecovery
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			p, err := stagePinDirectory(filepath.Dir(path))
			if err != nil {
				return err
			}
			defer p.close()
			h, err := stageOpen(p.last(), d.Name(), windows.FILE_DIRECTORY_FILE, windows.FILE_GENERIC_READ, nil)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(h)
			if !protectedObject(h, windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) {
				return managedstate.ErrRecovery
			}
			return nil
		}
		f, err := stageOpenSource(path)
		if err != nil {
			return err
		}
		defer f.Close()
		h := windows.Handle(f.Fd())
		if _, err = serviceIdentity(h); err != nil || !protectedObject(h, windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) {
			return managedstate.ErrRecovery
		}
		switch rel {
		case recovery:
			hasRecovery = true
			info, err := f.Stat()
			if err != nil || info.Size() <= 0 {
				return managedstate.ErrRecovery
			}
			return checkFileDigest(ctx, f, info.Size(), setup)
		case "unins000.exe", "unins000.dat":
			// inno-service-v1 generates just this pair. No wildcard and no
			// exception for similarly named loadable dependencies.
			if rel == "unins000.exe" {
				uninstaller = true
			} else {
				uninstallData = true
			}
			return nil
		}
		w, ok := want[rel]
		if !ok {
			return managedstate.ErrRecovery
		}
		delete(want, rel)
		return checkFileDigest(ctx, f, int64(*w.Size), w.SHA256)
	})
	if err != nil || len(want) != 0 || !hasRecovery || uninstaller != uninstallData {
		return errors.Join(err, managedstate.ErrRecovery)
	}
	return nil
}

// Verify the **exact** installed generation too. A higher target cannot
// repair disagreement between a running binary and the protected record.
func checkCurrent(store *winsecurestore.Store, loc installationLocator, running, target string) error {
	dir, err := installDirectory(running)
	if err != nil || !strings.EqualFold(filepath.Join(dir, "landremote-service.exe"), loc.Manager.Path) ||
		!strings.EqualFold(filepath.Join(dir, "landremote.exe"), loc.Client.Path) {
		return managedstate.ErrRecovery
	}
	now, err := checkVersionFloor(store, loc.ID, running, true)
	if err != nil {
		return err
	}
	next, err := checkVersionFloor(store, loc.ID, target, false)
	if err != nil {
		return err
	}
	if now != next {
		return managedstate.ErrConflict
	}
	return nil
}

// ServiceUpgradeReady can be called only by the live B2 manager. It never
// acquires the maintenance lease or contacts a download source.
func ServiceUpgradeReady(running, target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return serviceUpgradeReady(ctx, running, target)
}

func serviceUpgradeReady(ctx context.Context, running, target string) error {
	if err := CheckServiceUpgrade(running, target); err != nil {
		return err
	}
	if _, err := releasesig.ParsePublicKeys(ReleasePublicKeys); err != nil || running != ServiceUpdateBuild {
		return ErrServiceUnsupported
	}
	loc, err := activeLocator()
	if err != nil {
		return err
	}
	if err = checkManager(windows.GetCurrentProcessId(), loc); err != nil {
		return err
	}
	store, err := boundStore(loc.ID)
	if err != nil {
		return err
	}
	defer store.Close()
	if err = checkCurrent(store, loc, running, target); err != nil {
		return err
	}
	k, err := privateUpdateKey()
	if err != nil {
		return err
	}
	defer k.Close()
	if _, _, err = k.GetValue("UpdateIntent", nil); !errors.Is(err, registry.ErrNotExist) {
		return managedstate.ErrRecovery
	}
	if err = checkPreviousLedger(k); err != nil {
		return err
	}
	inv, _, err := installedInventory(k, running)
	if err != nil {
		return err
	}
	return verifyInstallation(ctx, k, inv, "")
}

func serviceEnvironment(dir string) ([]string, error) {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	root, err := windows.GetWindowsDirectory()
	if err != nil {
		return nil, err
	}
	return []string{"PATH=" + sys, "SystemRoot=" + root, "TEMP=" + dir, "TMP=" + dir, "WINDIR=" + root}, nil
}

// Only a fixed, measured helper receives these anonymous stdio handles.
// IPC clients cannot supply a command, path, PID, channel or environment.
type ServiceUpgrade struct {
	mu                             sync.Mutex
	stage                          *serviceStage
	in                             io.WriteCloser
	out                            io.ReadCloser
	authorize                      func() error
	child                          *exec.Cmd
	final                          bool
	remoteOperation, remoteSubject string
}

// PrepareServiceUpgrade requires a local watcher transaction. A missing
// desktop must never silently authorize an unattended remote operation.
func PrepareServiceUpgrade(ctx context.Context, running, target string, e ServiceEvidence, installer io.Reader, authorize func() error, desktopID ...string) (*ServiceUpgrade, error) {
	if len(desktopID) > 1 {
		return nil, managedstate.ErrRecovery
	}
	var desktop string
	if len(desktopID) == 1 {
		desktop = desktopID[0]
	}
	return prepareServiceUpgrade(ctx, running, target, e, installer, authorize, desktop, "", "")
}

// PrepareRemoteServiceUpgrade receives the manager's freshly generated
// operation ID and authenticated subject binding. Neither selects a path,
// helper argument, installer parameter or publicly readable result.
func PrepareRemoteServiceUpgrade(ctx context.Context, running, target string, e ServiceEvidence, installer io.Reader, authorize func() error, operationID, subjectDigest string) (*ServiceUpgrade, error) {
	if !manageipc.ValidID(operationID) || !manageipc.ValidNonce(subjectDigest) {
		return nil, managedstate.ErrRecovery
	}
	return prepareServiceUpgrade(ctx, running, target, e, installer, authorize, "", operationID, subjectDigest)
}

func prepareServiceUpgrade(ctx context.Context, running, target string, e ServiceEvidence, installer io.Reader, authorize func() error, desktopID, operationID, subjectDigest string) (u *ServiceUpgrade, err error) {
	if authorize == nil || installer == nil {
		return nil, managedstate.ErrRecovery
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = authorize(); err != nil {
		return nil, err
	}
	if operationID == "" && !manageipc.ValidID(desktopID) {
		return nil, managedstate.ErrRecovery
	}
	if err = serviceUpgradeReady(ctx, running, target); err != nil {
		return nil, err
	}
	if operationID != "" && !RemoteServiceDesktopReady() {
		return nil, managedstate.ErrConflict
	}
	c, err := VerifyServiceRelease(running, target, e)
	if err != nil {
		return nil, err
	}
	loc, err := activeLocator()
	if err != nil {
		return nil, err
	}
	store, err := boundStore(loc.ID)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	k, err := privateUpdateKey()
	if err != nil {
		return nil, err
	}
	defer k.Close()
	inv, prior, err := installedInventory(k, running)
	if err != nil {
		return nil, err
	}
	op := randomHex(16)
	s, err := openServiceStage(store, op, true)
	if err != nil {
		return nil, err
	}
	tx := &ServiceUpgrade{stage: s, authorize: authorize, remoteOperation: operationID, remoteSubject: subjectDigest}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Abort())
		}
	}()
	helper, err := stageOpenSource(filepath.Join(filepath.Dir(loc.Client.Path), helperName))
	if err != nil {
		return nil, err
	}
	defer helper.Close()
	for _, entry := range inv.Files {
		if entry.Path == helperName {
			if err = s.stage(ctx, c, e, installer, helper, entry); err != nil {
				return nil, err
			}
			break
		}
	}
	if err = s.write(ctx, "previous.json", bytes.NewReader(prior), int64(len(prior))); err != nil {
		return nil, err
	}
	if _, err = s.verify(ctx, running, target, c.CandidateID); err != nil {
		return nil, err
	}
	if err = authorize(); err != nil {
		return nil, err
	}
	cmd := exec.Command(filepath.Join(s.dir, applyImage), "service-apply", loc.ID, op)
	cmd.Dir = s.dir
	cmd.Env, err = serviceEnvironment(s.dir)
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detached}
	if tx.in, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if tx.out, err = cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	tx.child = cmd
	var receipt string
	if desktopID != "" {
		receipt = serviceReceipt(loc.ID, desktopID, target, c.SumsSHA256, serviceDigest(e.Signature))
	}
	if err = send(tx.in, message{Kind: "prepare", OpID: op, AuthToken: c.CandidateID, Detail: target, Outcome: receipt,
		RemoteOperation: operationID, RemoteSubject: subjectDigest}); err != nil {
		return nil, err
	}
	if err = tx.wait(ctx, "reserved", 90*time.Second); err != nil {
		return nil, err
	}
	return tx, nil
}

func (u *ServiceUpgrade) wait(ctx context.Context, kind string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ch := make(chan error, 1)
	go func() {
		m, err := receive(u.out)
		if err == nil {
			err = m.expect(kind)
		}
		ch <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-ch:
		return err
	}
}

func (u *ServiceUpgrade) close(remove bool) error {
	if u.in != nil {
		u.in.Close()
	}
	if u.out != nil {
		u.out.Close()
	}
	if u.child != nil {
		done := make(chan struct{})
		go func() { u.child.Wait(); close(done) }()
		if remove {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				remove = false
			}
		}
	}
	if u.stage != nil {
		return u.stage.close(remove)
	}
	return nil
}

// Abort revokes a pre-commit pipe. It never kills a child by PID and can
// never undo or retry a possibly delivered committed handoff.
func (u *ServiceUpgrade) Abort() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.final {
		return nil
	}
	u.final = true
	return u.close(true)
}

// The helper owns X1 before Prepare returns. After the host has drained,
// it takes X0, rechecks its evidence and then asks for final authorization.
func (u *ServiceUpgrade) Commit(ctx context.Context) (err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.final || u.child == nil || u.authorize == nil {
		return managedstate.ErrConflict
	}
	u.final = true
	committed := false
	defer func() { u.close(!committed) }()
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = send(u.in, message{Kind: "drained"}); err != nil {
		return err
	}
	if err = u.wait(ctx, "authorized", 30*time.Second); err != nil {
		return err
	}
	k, err := privateUpdateKey()
	if err != nil {
		return err
	}
	defer k.Close()
	l, err := loadServiceLedger(k, filepath.Base(u.stage.dir))
	if err != nil || l.Executor != uint32(u.child.Process.Pid) || l.Phase != "drained" ||
		l.RemoteOperation != u.remoteOperation || l.RemoteSubject != u.remoteSubject {
		return managedstate.ErrRecovery
	}
	if err = u.authorize(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	committed = true
	if err = l.record(k, "committed"); err != nil {
		return errors.Join(ErrCommitUnknown, err)
	}
	if err = send(u.in, message{Kind: "commit"}); err != nil {
		return errors.Join(ErrCommitUnknown, err)
	}
	if err = u.wait(ctx, "handoff_committed", 15*time.Second); err != nil {
		return errors.Join(ErrCommitUnknown, err)
	}
	return nil
}

func runServiceHelper(args []string) error {
	if len(args) != 3 || !manageipc.ValidID(args[1]) || !manageipc.ValidID(args[2]) || !systemSession() || ServiceUpdateBuild == "" {
		return managedstate.ErrRecovery
	}
	store, err := boundStore(args[1])
	if err != nil {
		return err
	}
	defer store.Close()
	stage, err := openServiceStage(store, args[2], false)
	if err != nil {
		return err
	}
	defer stage.close(false)
	exe, err := os.Executable()
	if err != nil || !strings.EqualFold(exe, filepath.Join(stage.dir, args[0]+".exe")) || stage.checkPath(args[0]+".exe") != nil {
		return managedstate.ErrRecovery
	}
	switch args[0] {
	case "service-apply":
		return runServiceApply(stage, args[1], args[2])
	case "service-recover":
		return runServiceRecovery(store, stage, args[2])
	}
	return managedstate.ErrRecovery
}
