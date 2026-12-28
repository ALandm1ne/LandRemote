//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"landremote/internal/windisplay"
)

const (
	uninstallExitOK      = 0
	uninstallExitPartial = 2
	uninstallExitNoData  = 3
	uninstallExitBusy    = 10
)

const (
	uninstallMaxPurgeDepth      = 32
	uninstallDirBufSize         = 64 * 1024
	pendingRecoveryManifestName = "uninstall-pending-recovery.json"
)

type pendingRecoveryManifest struct {
	StateDir   string `json:"state_dir,omitempty"`
	SASJournal string `json:"sas_journal,omitempty"`
}

type cliExitError struct {
	code int
	err  error
}

func (e cliExitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e cliExitError) Unwrap() error { return e.err }
func (e cliExitError) ExitCode() int { return e.code }

type winFileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32
}

type winFileDispositionInfo struct {
	DeleteFile byte
}

type winFileDispositionInfoEx struct {
	Flags uint32
}

const (
	winFileDispositionDelete       = 0x00000001
	winFileDispositionPosix        = 0x00000002
	winFileDispositionIgnoreROAttr = 0x00000010
)

type winFileFullDirInfo struct {
	NextEntryOffset uint32
	FileIndex       uint32
	CreationTime    int64
	LastAccessTime  int64
	LastWriteTime   int64
	ChangeTime      int64
	EndOfFile       int64
	AllocationSize  int64
	FileAttributes  uint32
	FileNameLength  uint32
	EaSize          uint32
	FileName        [1]uint16
}

type uninstallCleanupDeps struct {
	tempDir          func() string
	queryServicePID  func(serviceName string) (uint32, error)
	listProcesses    func() ([]runningProcess, error)
	knownFolder      func(id *windows.KNOWNFOLDERID) (string, error)
	reconcileSAS     func(path string) error
	reconcileSuper   func(ctx context.Context, path string) error
	reconcileDisplay func(path string) error
	autostartStore   autostartRunStore
}

type runningProcess struct {
	PID        uint32
	ParentPID  uint32
	CreateTime int64
	ExeName    string
	ImagePath  string
	AccessErr  error
}

type autostartRunStore interface {
	readValue(name string) (string, bool, error)
	deleteValue(name string) error
}

type hkcuAutostartRunStore struct{}

func (hkcuAutostartRunStore) readValue(name string) (string, bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (hkcuAutostartRunStore) deleteValue(name string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	err = k.DeleteValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}

func defaultUninstallCleanupDeps() uninstallCleanupDeps {
	return uninstallCleanupDeps{
		tempDir:         os.TempDir,
		queryServicePID: queryWindowsServicePID,
		listProcesses:   enumerateLandRemoteProcesses,
		knownFolder: func(id *windows.KNOWNFOLDERID) (string, error) {
			return windows.KnownFolderPath(id, 0)
		},
		reconcileSAS: func(path string) error {
			ctl := newServiceSASController(path, false, nil)
			return ctl.Reconcile()
		},
		reconcileSuper: func(ctx context.Context, path string) error {
			m := windisplay.NewSuperScreenManager(path)
			defer m.Close()
			if _, err := m.RecoverPending(ctx); err != nil {
				return err
			}
			pending, err := m.HasPendingRestore()
			if err != nil {
				return err
			}
			if pending {
				return errors.New("Super Screen restoration still pending")
			}
			return nil
		},
		reconcileDisplay: func(path string) error {
			m := windisplay.NewManager(path)
			if _, err := m.Restore(); err != nil {
				return err
			}
			pending, err := m.HasPendingRestore()
			if err != nil {
				return err
			}
			if pending {
				return errors.New("display restoration still pending")
			}
			return nil
		},
		autostartStore: hkcuAutostartRunStore{},
	}
}

func uninstallCleanupCommand(ctx context.Context, args []string, out io.Writer) error {
	return uninstallCleanupWithDeps(ctx, args, out, defaultUninstallCleanupDeps())
}

func uninstallCleanupWithDeps(ctx context.Context, args []string, out io.Writer, deps uninstallCleanupDeps) error {
	f := flag.NewFlagSet("uninstall-cleanup", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	action := f.String("action", "", "check-running | check-install | cleanup-program | setup-firewall | cleanup-firewall | cleanup-autostart | has-data | record-recovery | cleanup-data")
	appDir := f.String("app-dir", "", "installed application directory")
	stateDir := f.String("state-dir", "", "machine state directory")
	sasJournal := f.String("sas-journal", "", "optional SAS policy recovery journal path")
	serviceName := f.String("service-name", defaultServiceName, "Windows SCM service name")
	ignoreServicePID := f.Bool("ignore-service-pid", false, "ignore only the running LandRemoteService PID and its managed worker")
	purge := f.Bool("purge", false, "delete local LandRemote data directories")
	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		return errors.New("usage: landremote uninstall-cleanup --action <check-running|check-install|cleanup-program|setup-firewall|cleanup-firewall|cleanup-autostart|has-data|record-recovery|cleanup-data> --app-dir DIR [--state-dir DIR] [--sas-journal PATH] [--service-name NAME] [--ignore-service-pid] [--purge]")
	}
	cleanAppDir, err := normalizeFixedDir(*appDir)
	if err != nil {
		return fmt.Errorf("invalid --app-dir: %w", err)
	}
	switch *action {
	case "check-install", "cleanup-program":
		return cleanInstalledProgram(cleanAppDir, *action == "cleanup-program")
	case "check-running":
		return runCheckRunning(cleanAppDir, *serviceName, *ignoreServicePID, uint32(os.Getpid()), out, deps)
	case "setup-firewall", "cleanup-firewall":
		return withFirewallStore(func(store firewallStore) error {
			if *action == "setup-firewall" {
				return setupFirewallWithStore(store, cleanAppDir)
			}
			return cleanupFirewallWithStore(store, cleanAppDir)
		})
	case "cleanup-autostart":
		return runCleanupAutostart(cleanAppDir, deps.autostartStore)
	case "has-data":
		roots, err := resolvePurgeRoots(cleanAppDir, *stateDir, deps.knownFolder)
		if err != nil {
			return err
		}
		found, err := anyPurgeRootPresent(roots)
		if err != nil {
			return err
		}
		if !found {
			return cliExitError{code: uninstallExitNoData, err: errors.New("no local data present")}
		}
		return nil
	case "record-recovery":
		return runRecordPendingRecovery(cleanAppDir, *stateDir, *sasJournal, deps)
	case "cleanup-data":
		return runCleanupData(ctx, cleanAppDir, *stateDir, *sasJournal, *purge, out, deps)
	default:
		return errors.New("unknown uninstall-cleanup --action")
	}
}

func normalizeFixedDir(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty directory")
	}
	clean := filepath.Clean(raw)
	if len(clean) < 3 || clean[1:3] != `:\` {
		return "", errors.New("path must be an absolute drive path")
	}
	return clean, nil
}

func isLandRemoteAppImage(name string) bool {
	switch strings.ToLower(name) {
	case "landremote-qt.exe", "landremote.exe", "landremote-service.exe", "landremote-update.exe":
		return true
	default:
		return false
	}
}

func runCheckRunning(appDir, serviceName string, ignoreServicePID bool, selfPID uint32, out io.Writer, deps uninstallCleanupDeps) error {
	var svcPID uint32
	if ignoreServicePID {
		pid, err := deps.queryServicePID(serviceName)
		if err != nil {
			return err
		}
		svcPID = pid
	}
	procs, err := deps.listProcesses()
	if err != nil {
		return err
	}
	targetCLI := filepath.Join(appDir, "landremote.exe")
	targetManager := filepath.Join(appDir, "landremote-service.exe")
	targets := []string{
		filepath.Join(appDir, "landremote-qt.exe"),
		targetCLI, targetManager,
		filepath.Join(appDir, "landremote-update.exe"),
	}

	// Verify the running service supervisor process before exempting its managed worker.
	var svcProc runningProcess
	svcProcVerified := false
	if ignoreServicePID && svcPID != 0 {
		for _, p := range procs {
			if p.PID == svcPID && p.AccessErr == nil && (strings.EqualFold(filepath.Clean(p.ImagePath), targetCLI) ||
				strings.EqualFold(filepath.Clean(p.ImagePath), targetManager)) {
				svcProc = p
				svcProcVerified = true
				break
			}
		}
	}

	var busy []string
	for _, p := range procs {
		if p.PID == 0 || p.PID == selfPID {
			continue
		}
		if !isLandRemoteAppImage(p.ExeName) {
			continue
		}
		if p.AccessErr != nil {
			busy = append(busy, fmt.Sprintf("%s (pid=%d, inaccessible: %v)", p.ExeName, p.PID, p.AccessErr))
			continue
		}
		img := filepath.Clean(p.ImagePath)
		matched := false
		for _, want := range targets {
			if strings.EqualFold(img, want) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if ignoreServicePID && svcProcVerified {
			if p.PID == svcPID {
				continue
			}
			// A managed service worker is a direct child landremote.exe spawned by the
			// active service supervisor (creation time >= supervisor creation time).
			if p.ParentPID == svcPID &&
				strings.EqualFold(img, targetCLI) &&
				p.CreateTime >= svcProc.CreateTime {
				continue
			}
		}
		busy = append(busy, fmt.Sprintf("%s (pid=%d)", p.ExeName, p.PID))
	}
	if len(busy) > 0 {
		if out != nil {
			fmt.Fprintf(out, "running LandRemote processes: %s\n", strings.Join(busy, ", "))
		}
		return cliExitError{code: uninstallExitBusy, err: errors.New("LandRemote processes are still running")}
	}
	return nil
}

// queryWindowsServicePID returns the SCM supervisor PID only when the service is
// in the stable Running state. StartPending/StopPending report unstable PIDs and
// return an error so preflight never applies an invalid exemption.
func queryWindowsServicePID(serviceName string) (uint32, error) {
	m, err := mgr.Connect()
	if err != nil {
		return 0, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return 0, nil
		}
		return 0, err
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return 0, err
	}
	switch st.State {
	case svc.Running:
		if st.ProcessId == 0 {
			return 0, errors.New("running service reported zero PID")
		}
		return st.ProcessId, nil
	case svc.Stopped:
		return 0, nil
	default:
		return 0, fmt.Errorf("service %s is in transitional state %d", serviceName, st.State)
	}
}

func enumerateLandRemoteProcesses() ([]runningProcess, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return nil, nil
		}
		return nil, err
	}
	var out []runningProcess
	for {
		name := windows.UTF16ToString(pe.ExeFile[:])
		if isLandRemoteAppImage(name) {
			rp := runningProcess{
				PID:       pe.ProcessID,
				ParentPID: pe.ParentProcessID,
				ExeName:   name,
			}
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pe.ProcessID)
			if err != nil {
				if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
					rp.AccessErr = err
					out = append(out, rp)
				}
			} else {
				buf := make([]uint16, 1024)
				size := uint32(len(buf))
				qerr := windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
				var ct, et, kt, ut windows.Filetime
				terr := windows.GetProcessTimes(h, &ct, &et, &kt, &ut)
				windows.CloseHandle(h)
				if qerr == nil && size > 0 {
					rp.ImagePath = windows.UTF16ToString(buf[:size])
					if terr == nil {
						rp.CreateTime = ct.Nanoseconds()
					}
					out = append(out, rp)
				} else if qerr != nil && !errors.Is(qerr, windows.ERROR_GEN_FAILURE) {
					rp.AccessErr = qerr
					out = append(out, rp)
				}
			}
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return nil, err
		}
	}
	return out, nil
}

func commandTargetsInstalledApp(command, appDir string) bool {
	if strings.TrimSpace(command) == "" {
		return false
	}
	argv, err := windows.DecomposeCommandLine(command)
	if err != nil || len(argv) == 0 || argv[0] == "" {
		return false
	}
	exe := filepath.Clean(argv[0])
	return strings.EqualFold(exe, filepath.Join(appDir, "landremote-qt.exe")) ||
		strings.EqualFold(exe, filepath.Join(appDir, "landremote.exe"))
}

func runCleanupAutostart(appDir string, store autostartRunStore) error {
	var errs []error
	for _, name := range []string{"LandRemote", runValue} {
		cmd, ok, err := store.readValue(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("read Run\\%s: %w", name, err))
			continue
		}
		if !ok || !commandTargetsInstalledApp(cmd, appDir) {
			continue
		}
		if err := store.deleteValue(name); err != nil {
			errs = append(errs, fmt.Errorf("delete Run\\%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

type purgeRoots struct {
	machineState string
	roamingData  string
	localData    string
	appLocal     string
}

func resolvePurgeRoots(appDir, explicitStateDir string, knownFolder func(*windows.KNOWNFOLDERID) (string, error)) (purgeRoots, error) {
	pd, err := knownFolder(windows.FOLDERID_ProgramData)
	if err != nil {
		return purgeRoots{}, fmt.Errorf("resolve ProgramData: %w", err)
	}
	roaming, err := knownFolder(windows.FOLDERID_RoamingAppData)
	if err != nil {
		return purgeRoots{}, fmt.Errorf("resolve RoamingAppData: %w", err)
	}
	local, err := knownFolder(windows.FOLDERID_LocalAppData)
	if err != nil {
		return purgeRoots{}, fmt.Errorf("resolve LocalAppData: %w", err)
	}
	machine := filepath.Join(filepath.Clean(pd), "LandRemote")
	_ = explicitStateDir
	return purgeRoots{
		machineState: machine,
		roamingData:  filepath.Join(filepath.Clean(roaming), "LandRemote"),
		localData:    filepath.Join(filepath.Clean(local), "LandRemote"),
		appLocal:     filepath.Join(appDir, ".local"),
	}, nil
}

func anyPurgeRootPresent(roots purgeRoots) (bool, error) {
	for _, p := range []string{roots.machineState, roots.roamingData, roots.localData, roots.appLocal} {
		present, err := pathPresentNoFollow(p)
		if err != nil {
			return true, nil
		}
		if present {
			return true, nil
		}
	}
	return false, nil
}

func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) ||
		errors.Is(err, windows.STATUS_OBJECT_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, os.ErrNotExist)
}

func pathPresentNoFollow(path string) (bool, error) {
	parent, leaf, pins, err := pinParentDirectory(path)
	if err != nil {
		if isNotFoundErr(err) {
			return false, nil
		}
		return false, err
	}
	defer closeHandles(pins)
	h, err := ntOpenRelative(parent, leaf, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
	if err != nil {
		if isNotFoundErr(err) {
			return false, nil
		}
		return false, err
	}
	windows.CloseHandle(h)
	return true, nil
}

func reconcileJournalPath(label, path string, reconcile func(string) error, preserved map[string]bool, out io.Writer) bool {
	clean := filepath.Clean(path)
	key := strings.ToLower(clean)
	present, err := pathPresentNoFollow(clean)
	if err != nil {
		if out != nil {
			fmt.Fprintf(out, "inspect %s (%s) failed: %v\n", label, clean, err)
		}
		preserved[key] = true
		return true
	}
	if !present {
		return false
	}
	if err := reconcile(clean); err != nil {
		if out != nil {
			fmt.Fprintf(out, "reconcile %s (%s) incomplete: %v\n", label, clean, err)
		}
		preserved[key] = true
		return true
	}
	if stillThere, err := pathPresentNoFollow(clean); err != nil || stillThere {
		preserved[key] = true
		return true
	}
	return false
}

func runRecordPendingRecovery(appDir, explicitStateDir, explicitSASJournal string, deps uninstallCleanupDeps) error {
	roots, err := resolvePurgeRoots(appDir, explicitStateDir, deps.knownFolder)
	if err != nil {
		return err
	}
	rec := pendingRecoveryManifest{}
	if explicitStateDir != "" {
		if cleanState, err := normalizeFixedDir(explicitStateDir); err == nil && !strings.EqualFold(cleanState, roots.machineState) {
			rec.StateDir = cleanState
		}
	}
	if explicitSASJournal != "" {
		if cleanSAS, err := normalizeFixedDir(explicitSASJournal); err == nil {
			rec.SASJournal = cleanSAS
		}
	}
	if rec.StateDir == "" && rec.SASJournal == "" {
		return nil
	}
	if err := os.MkdirAll(roots.machineState, 0o755); err != nil {
		return fmt.Errorf("prepare recovery manifest directory: %w", err)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	manifestPath := filepath.Join(roots.machineState, pendingRecoveryManifestName)
	parent, leaf, pins, err := pinParentDirectory(manifestPath)
	if err != nil {
		return err
	}
	defer closeHandles(pins)
	n, err := windows.NewNTUnicodeString(leaf)
	if err != nil {
		return err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    n,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&h,
		windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&oa,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
		windows.FILE_OVERWRITE_IF,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		0,
		0,
	)
	if err != nil {
		return err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return errors.Join(err, errors.New("refusing to write reparse point recovery manifest"))
	}
	f := os.NewFile(uintptr(h), manifestPath)
	_, writeErr := f.Write(raw)
	syncErr := f.Sync()
	closeErr := f.Close()
	return errors.Join(writeErr, syncErr, closeErr)
}

func loadPendingRecoveryManifest(machineState string) (pendingRecoveryManifest, bool, error) {
	manifestPath := filepath.Join(machineState, pendingRecoveryManifestName)
	parent, leaf, pins, err := pinParentDirectory(manifestPath)
	if err != nil {
		if isNotFoundErr(err) {
			return pendingRecoveryManifest{}, false, nil
		}
		return pendingRecoveryManifest{}, true, err
	}
	defer closeHandles(pins)
	h, err := ntOpenRelative(parent, leaf, windows.FILE_GENERIC_READ|windows.SYNCHRONIZE, windows.FILE_NON_DIRECTORY_FILE, windows.FILE_SHARE_READ)
	if err != nil {
		if isNotFoundErr(err) {
			return pendingRecoveryManifest{}, false, nil
		}
		return pendingRecoveryManifest{}, true, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return pendingRecoveryManifest{}, true, errors.Join(err, errors.New("unsafe reparse point recovery manifest"))
	}
	f := os.NewFile(uintptr(h), manifestPath)
	raw, readErr := io.ReadAll(io.LimitReader(f, 64<<10))
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return pendingRecoveryManifest{}, true, err
	}
	var rec pendingRecoveryManifest
	if err := json.Unmarshal(raw, &rec); err != nil {
		return pendingRecoveryManifest{}, true, err
	}
	return rec, true, nil
}

func runCleanupData(ctx context.Context, appDir, explicitStateDir, explicitSASJournal string, purge bool, out io.Writer, deps uninstallCleanupDeps) error {
	roots, err := resolvePurgeRoots(appDir, explicitStateDir, deps.knownFolder)
	if err != nil {
		return err
	}

	incomplete := false
	preservedPaths := map[string]bool{}
	manifestPath := filepath.Join(roots.machineState, pendingRecoveryManifestName)
	recorded, hasManifest, manifestErr := loadPendingRecoveryManifest(roots.machineState)
	if manifestErr != nil {
		if out != nil {
			fmt.Fprintf(out, "read pending recovery manifest failed: %v\n", manifestErr)
		}
		preservedPaths[strings.ToLower(filepath.Clean(manifestPath))] = true
		incomplete = true
	}

	// Reconcile all supported backend state roots independently:
	// ProgramData\LandRemote, LocalAppData\LandRemote, app\.local, custom --state-dir,
	// and any state directory persisted from an earlier interrupted uninstall attempt.
	seenDir := map[string]bool{}
	var reconcileDirs []string
	addReconcileDir := func(dir string) {
		clean, err := normalizeFixedDir(dir)
		if err != nil {
			return
		}
		k := strings.ToLower(clean)
		if seenDir[k] {
			return
		}
		seenDir[k] = true
		reconcileDirs = append(reconcileDirs, clean)
	}
	addReconcileDir(roots.machineState)
	addReconcileDir(roots.localData)
	addReconcileDir(roots.appLocal)
	if explicitStateDir != "" {
		addReconcileDir(explicitStateDir)
	}
	if hasManifest && recorded.StateDir != "" {
		addReconcileDir(recorded.StateDir)
	}

	seenSAS := map[string]bool{}
	reconcileSASOnce := func(path string) {
		clean, err := normalizeFixedDir(path)
		if err != nil {
			return
		}
		k := strings.ToLower(clean)
		if seenSAS[k] {
			return
		}
		seenSAS[k] = true
		if reconcileJournalPath("SAS journal", clean, deps.reconcileSAS, preservedPaths, out) {
			incomplete = true
		}
	}

	// Reconcile canonical SAS journals in every state root, plus any explicit or
	// previously recorded custom --sas-journal.
	for _, dir := range reconcileDirs {
		reconcileSASOnce(filepath.Join(dir, "sas-policy-journal.json"))
	}
	if explicitSASJournal != "" {
		reconcileSASOnce(explicitSASJournal)
	}
	if hasManifest && recorded.SASJournal != "" {
		reconcileSASOnce(recorded.SASJournal)
	}

	// Reconcile Super Screen journals before physical display journals in every state root.
	for _, dir := range reconcileDirs {
		superPath := filepath.Join(dir, windisplay.SuperScreenJournalFilename)
		if reconcileJournalPath("Super Screen journal", superPath, func(p string) error {
			return deps.reconcileSuper(ctx, p)
		}, preservedPaths, out) {
			incomplete = true
		}
		displayPath := filepath.Join(dir, windisplay.JournalFilename)
		if reconcileJournalPath("display journal", displayPath, deps.reconcileDisplay, preservedPaths, out) {
			incomplete = true
		}
	}

	// Keep the recovery breadcrumb alive until every tracked journal resolves; remove it once clear.
	if hasManifest {
		if incomplete {
			preservedPaths[strings.ToLower(filepath.Clean(manifestPath))] = true
		} else if err := os.Remove(manifestPath); err != nil && !isNotFoundErr(err) {
			if out != nil {
				fmt.Fprintf(out, "remove resolved recovery manifest failed: %v\n", err)
			}
			preservedPaths[strings.ToLower(filepath.Clean(manifestPath))] = true
			incomplete = true
		}
	}

	// Fail closed before destructive purge if the pending recovery manifest cannot be
	// read or decoded, since an unknown custom recovery journal path could be deleted.
	if manifestErr != nil {
		return cliExitError{code: uninstallExitPartial, err: fmt.Errorf("pending recovery manifest unreadable: %w", manifestErr)}
	}

	targets := []string{filepath.Join(roots.localData, "updates"), filepath.Join(roots.localData, "updates-b2"), filepath.Join(roots.localData, "cache")}
	if purge {
		targets = []string{roots.machineState, roots.roamingData, roots.localData, roots.appLocal}
	}
	if deps.tempDir != nil {
		if temp, err := normalizeFixedDir(deps.tempDir()); err == nil {
			targets = append(targets, filepath.Join(temp, "landremote-update"))
		}
	}
	for _, target := range targets {
		inc, err := purgeTreePinned(target, preservedPaths, out)
		if err != nil {
			if out != nil {
				fmt.Fprintf(out, "purge %s: %v\n", target, err)
			}
			incomplete = true
		}
		if inc {
			incomplete = true
		}
	}

	if incomplete {
		return cliExitError{code: uninstallExitPartial, err: errors.New("cleanup completed with remaining or preserved files")}
	}
	return nil
}

func closeHandles(handles []windows.Handle) {
	for i := len(handles) - 1; i >= 0; i-- {
		if handles[i] != 0 && handles[i] != windows.InvalidHandle {
			windows.CloseHandle(handles[i])
		}
	}
}

// pinParentDirectory walks from the fixed drive root down to filepath.Dir(path),
// opening each ancestor without FILE_SHARE_DELETE to pin it against concurrent
// rename and rejecting reparse points.
func pinParentDirectory(path string) (windows.Handle, string, []windows.Handle, error) {
	clean, err := normalizeFixedDir(path)
	if err != nil {
		return 0, "", nil, err
	}
	parentPath := filepath.Dir(clean)
	leaf := filepath.Base(clean)
	if parentPath == clean || leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, `\/:`) {
		return 0, "", nil, windows.ERROR_INVALID_NAME
	}
	rootPtr, err := windows.UTF16PtrFromString(clean[:3])
	if err != nil || windows.GetDriveType(rootPtr) != windows.DRIVE_FIXED {
		return 0, "", nil, errors.New("cleanup requires a local fixed drive")
	}
	names := []string{`\??\` + clean[:3]}
	if len(parentPath) > 3 {
		names = append(names, strings.Split(parentPath[3:], `\`)...)
	}
	var pins []windows.Handle
	var cur windows.Handle
	for _, name := range names {
		h, err := ntOpenDirectoryPin(cur, name)
		if err != nil {
			closeHandles(pins)
			return 0, "", nil, err
		}
		pins = append(pins, h)
		cur = h
	}
	return cur, leaf, pins, nil
}

func ntOpenDirectoryPin(parent windows.Handle, name string) (windows.Handle, error) {
	if parent != 0 && (!filepath.IsLocal(name) || strings.ContainsAny(name, `\/:`)) {
		return 0, windows.ERROR_INVALID_NAME
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attrs := uint32(windows.OBJ_CASE_INSENSITIVE)
	if parent != 0 {
		attrs |= windows.OBJ_DONT_REPARSE
	}
	oa := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    n,
		Attributes:    attrs,
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	// Omit FILE_SHARE_DELETE on pinned ancestors (matching staging_windows.go) so
	// concurrent rename/replacement is blocked while handles remain open.
	err = windows.NtCreateFile(
		&h,
		windows.FILE_READ_ATTRIBUTES|windows.FILE_TRAVERSE|windows.SYNCHRONIZE,
		&oa,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		windows.FILE_OPEN,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		0,
		0,
	)
	if err != nil {
		return 0, err
	}
	if parent != 0 {
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			windows.CloseHandle(h)
			return 0, err
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			windows.CloseHandle(h)
			return 0, errors.New("refusing to traverse reparse point ancestor")
		}
	}
	return h, nil
}

func ntOpenRelative(parent windows.Handle, name string, access, extraOptions, share uint32) (windows.Handle, error) {
	if parent == 0 || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `\/:`) {
		return 0, windows.ERROR_INVALID_NAME
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    n,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&h,
		access,
		&oa,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		share,
		windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|extraOptions,
		0,
		0,
	)
	if err != nil {
		return 0, err
	}
	return h, nil
}

func openRelativeForDelete(parent windows.Handle, name string, wantList bool) (windows.Handle, error) {
	access := uint32(windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES | windows.DELETE | windows.SYNCHRONIZE)
	if wantList {
		access |= windows.FILE_LIST_DIRECTORY | windows.FILE_TRAVERSE
	}
	// Omit FILE_SHARE_DELETE so traversed directories cannot be concurrently renamed
	// while we enumerate and delete children relative to this handle.
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
	h, err := ntOpenRelative(parent, name, access, 0, share)
	if err == nil {
		return h, nil
	}
	if errors.Is(err, windows.STATUS_ACCESS_DENIED) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		fallback := uint32(windows.FILE_READ_ATTRIBUTES | windows.DELETE | windows.SYNCHRONIZE)
		if wantList {
			fallback |= windows.FILE_LIST_DIRECTORY | windows.FILE_TRAVERSE
		}
		return ntOpenRelative(parent, name, fallback, 0, share)
	}
	return 0, err
}

func markHandleForDelete(h windows.Handle, attrs uint32) error {
	ex := winFileDispositionInfoEx{
		Flags: winFileDispositionDelete | winFileDispositionPosix | winFileDispositionIgnoreROAttr,
	}
	err := windows.SetFileInformationByHandle(
		h,
		windows.FileDispositionInfoEx,
		(*byte)(unsafe.Pointer(&ex)),
		uint32(unsafe.Sizeof(ex)),
	)
	if err == nil {
		return nil
	}
	if attrs&windows.FILE_ATTRIBUTE_READONLY != 0 {
		next := attrs &^ windows.FILE_ATTRIBUTE_READONLY
		if next == 0 {
			next = windows.FILE_ATTRIBUTE_NORMAL
		}
		bi := winFileBasicInfo{FileAttributes: next}
		_ = windows.SetFileInformationByHandle(
			h,
			windows.FileBasicInfo,
			(*byte)(unsafe.Pointer(&bi)),
			uint32(unsafe.Sizeof(bi)),
		)
	}
	disp := winFileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(
		h,
		windows.FileDispositionInfo,
		(*byte)(unsafe.Pointer(&disp)),
		uint32(unsafe.Sizeof(disp)),
	)
}

func listPinnedDirNames(dirH windows.Handle) ([]string, error) {
	buf := make([]byte, uninstallDirBufSize)
	class := uint32(windows.FileFullDirectoryRestartInfo)
	var names []string
	nameOffset := int(unsafe.Offsetof(winFileFullDirInfo{}.FileName))
	for {
		err := windows.GetFileInformationByHandleEx(dirH, class, &buf[0], uint32(len(buf)))
		class = windows.FileFullDirectoryInfo
		if err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return names, err
		}
		offset := 0
		for {
			if offset+nameOffset > len(buf) {
				break
			}
			hdr := (*winFileFullDirInfo)(unsafe.Pointer(&buf[offset]))
			nameStart := offset + nameOffset
			nameBytes := int(hdr.FileNameLength)
			if nameBytes > 0 && nameStart+nameBytes <= len(buf) {
				u16 := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[nameStart])), nameBytes/2)
				name := windows.UTF16ToString(u16)
				if name != "." && name != ".." && name != "" {
					names = append(names, name)
				}
			}
			if hdr.NextEntryOffset == 0 {
				break
			}
			offset += int(hdr.NextEntryOffset)
		}
	}
	return names, nil
}

// pinnedTree operates strictly through pinned kernel directory handles
// with OBJ_DONT_REPARSE, FILE_OPEN_REPARSE_POINT, and no FILE_SHARE_DELETE on
// pinned directories. During deletion a reparse point is unlinked directly
// without ever traversing its target. Any path listed in preserved (lowercase
// cleaned absolute path) is skipped along with its ancestor directories.
// The same pinned walker serves uninstall, manual cleanup and read-only sizing.
// Only uninstall may remove identity/configuration data.
type pinnedTree struct {
	preserved map[string]bool
	out       io.Writer
	cache     *cacheInfo
	measure   bool
}

func init() {
	visitCacheTree = func(path string, clear bool, info *cacheInfo) (bool, error) {
		return (pinnedTree{cache: info, measure: !clear}).walk(path)
	}
}

func purgeTreePinned(path string, preservedPaths map[string]bool, out io.Writer) (bool, error) {
	return (pinnedTree{preserved: preservedPaths, out: out}).walk(path)
}

func (tree pinnedTree) walk(path string) (bool, error) {
	clean, err := normalizeFixedDir(path)
	if err != nil {
		return true, err
	}
	parent, leaf, pins, err := pinParentDirectory(clean)
	if err != nil {
		if isNotFoundErr(err) {
			return false, nil
		}
		return true, err
	}
	defer closeHandles(pins)
	return tree.child(parent, leaf, clean, 0)
}

func (tree pinnedTree) child(parent windows.Handle, name, fullPath string, depth int) (bool, error) {
	preservedPaths, out := tree.preserved, tree.out
	if tree.cache != nil {
		switch strings.ToLower(name) {
		case "device-key.json", "paired-peers.json", "signal-profiles.json", "signal-config.json",
			"signal-secrets", "ui-prefs.json", "peer_prefs", "sas-policy-journal.json",
			windisplay.JournalFilename, windisplay.SuperScreenJournalFilename, pendingRecoveryManifestName:
			return true, nil
		}
	}
	if len(preservedPaths) > 0 && preservedPaths[strings.ToLower(fullPath)] {
		return true, nil
	}
	if depth > uninstallMaxPurgeDepth {
		return true, fmt.Errorf("exceeded maximum cleanup depth (%d) at %s", uninstallMaxPurgeDepth, name)
	}
	var h windows.Handle
	var err error
	if tree.measure {
		h, err = ntOpenRelative(parent, name, windows.FILE_READ_ATTRIBUTES|windows.FILE_LIST_DIRECTORY|windows.SYNCHRONIZE, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	} else {
		h, err = openRelativeForDelete(parent, name, true)
	}
	if err != nil {
		if isNotFoundErr(err) {
			return false, nil
		}
		return true, fmt.Errorf("open %s: %w", name, err)
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return true, fmt.Errorf("stat %s: %w", name, err)
	}

	// Never traverse reparse points (junctions or symlinks): unlink only the link itself.
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		var size int64
		if tree.cache != nil && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
			if info.NumberOfLinks != 1 {
				return true, nil
			}
			size = int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
			tree.cache.TotalBytes += size
			tree.cache.CleanableBytes += size
			tree.cache.FileCount++
		}
		if tree.measure {
			return false, nil
		}
		if err := markHandleForDelete(h, info.FileAttributes); err != nil {
			return true, fmt.Errorf("delete %s: %w", name, err)
		}
		if tree.cache != nil {
			tree.cache.FreedBytes += size
		}
		return false, nil
	}

	children, err := listPinnedDirNames(h)
	incomplete := false
	if err != nil {
		if out != nil {
			fmt.Fprintf(out, "list %s: %v\n", name, err)
		}
		incomplete = true
	}

	for _, child := range children {
		childPath := filepath.Join(fullPath, child)
		if len(preservedPaths) > 0 && preservedPaths[strings.ToLower(childPath)] {
			incomplete = true
			continue
		}
		childInc, childErr := tree.child(h, child, childPath, depth+1)
		if childErr != nil {
			if out != nil {
				fmt.Fprintf(out, "remove %s/%s: %v\n", name, child, childErr)
			}
			incomplete = true
		}
		if childInc {
			incomplete = true
		}
	}

	if incomplete || tree.measure {
		return incomplete, nil
	}
	if err := markHandleForDelete(h, info.FileAttributes); err != nil {
		return true, fmt.Errorf("remove directory %s: %w", name, err)
	}
	return false, nil
}
