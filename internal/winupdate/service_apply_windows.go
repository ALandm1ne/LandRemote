package winupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"landremote/internal/managedstate"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

func serviceCommand(kind string, limit time.Duration) (message, error) {
	ch := make(chan message, 1)
	go func() {
		m, err := receive(os.Stdin)
		if err != nil {
			m = message{}
		}
		ch <- m
	}()
	select {
	case m := <-ch:
		if m.Kind == kind {
			return m, nil
		}
		return message{}, managedstate.ErrConflict
	case <-time.After(limit):
		return message{}, context.DeadlineExceeded
	}
}

// This role runs outside the service lifetime. Only the verified live SCM
// manager may send the prepare/drained/commit sequence over inherited pipes.
func runServiceApply(s *serviceStage, installation, op string) (err error) {
	loc, err := activeLocator()
	if err != nil || loc.ID != installation || checkManager(uint32(os.Getppid()), loc) != nil {
		return managedstate.ErrRecovery
	}
	m, err := serviceCommand("prepare", 5*time.Second)
	if err != nil || m.OpID != op || !validServiceSubject(m.Outcome, m.RemoteOperation, m.RemoteSubject) {
		return managedstate.ErrRecovery
	}
	initial, err := snapshotService()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c, err := s.verify(ctx, ServiceUpdateBuild, m.Detail, m.AuthToken)
	if err != nil {
		return err
	}
	req := TransactionRequest{TransactionID: op, TargetVersion: c.Version, InstallDir: filepath.Dir(loc.Client.Path), ExpectedSHA256: c.SHA256,
		Managed: &ManagedUpdateRequest{OperationID: op, InstallationID: installation, TargetVersion: c.Version, ReleaseBundleID: c.SumsSHA256}}
	// Keep the registered directory chain pinned through Setup. Old image
	// pins used to verify the inventory have a shorter lifetime.
	parents, err := stagePinDirectory(req.InstallDir)
	if err != nil {
		return err
	}
	defer parents.close()
	g, locks, err := reserveManaged(req, initial)
	if err != nil {
		return err
	}
	defer g.close()
	defer locks.close()
	if err = checkCurrent(g.store, loc, ServiceUpdateBuild, c.Version); err != nil {
		return err
	}
	if err = checkPreviousLedger(g.key); err != nil {
		return err
	}
	old, raw, err := installedInventory(g.key, ServiceUpdateBuild)
	if err != nil {
		return err
	}
	if err = verifyInstallation(ctx, g.key, old, ""); err != nil {
		return err
	}
	if err = verifyHelpers(ctx, s, old); err != nil {
		return err
	}
	job, err := setupJob()
	if err != nil {
		return err
	}
	defer windows.CloseHandle(job)
	started, err := processStart(windows.CurrentProcess())
	if err != nil {
		return err
	}
	l := serviceLedger{Installation: installation, Operation: op, Running: ServiceUpdateBuild, Target: c.Version, Candidate: c.CandidateID, Receipt: m.Outcome,
		RemoteOperation: m.RemoteOperation, RemoteSubject: m.RemoteSubject,
		BeforeSHA: serviceDigest(raw), AfterSHA: c.InventorySHA256, InstallerSHA: c.SHA256, Before: initial, Executor: windows.GetCurrentProcessId(),
		ProcessStart: started, Job: uint64(job)}
	if err = l.record(g.key, "reserved"); err != nil {
		return err
	}
	defer func() {
		// Never turn a lost commit acknowledgement into a new launch.
		if l.Phase == "reserved" || l.Phase == "drained" {
			if current, e := loadServiceLedger(g.key, op); e == nil && current.Digest == l.Digest {
				err = errors.Join(err, l.record(g.key, "aborted"))
			}
		}
	}()
	recovery, err := armRecovery(ctx, s, l)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(recovery)
	if err = send(os.Stdout, message{Kind: "reserved"}); err != nil {
		return err
	}
	if _, err = serviceCommand("drained", drainTimeout); err != nil {
		return err
	}
	for _, lock := range locks {
		if err = lock.acquire(activeByte, time.Now().Add(5*time.Second)); err != nil {
			return err
		}
	}
	if err = g.recheck(req); err != nil {
		return err
	}
	if now, e := snapshotService(); e != nil || now != initial || checkManager(uint32(os.Getppid()), loc) != nil {
		return managedstate.ErrRecovery
	}
	if err = recoveryAlive(s, recovery, l); err != nil {
		return err
	}
	desktop := make(processSet)
	defer desktop.close()
	if err = registeredDesktop(desktop, req.InstallDir, l.Receipt != ""); err != nil {
		return err
	}
	if err = l.record(g.key, "drained"); err != nil {
		return err
	}
	if err = send(os.Stdout, message{Kind: "authorized"}); err != nil {
		return err
	}
	if _, err = serviceCommand("commit", 15*time.Second); err != nil {
		return err
	}
	current, err := loadServiceLedger(g.key, op)
	if err != nil || !current.follows(l) || current.Phase != "committed" {
		return managedstate.ErrRecovery
	}
	l = current
	if err = recoveryAlive(s, recovery, l); err != nil {
		return err
	}
	if err = g.recheck(req); err != nil {
		return err
	}
	if err = l.record(g.key, "fencing"); err != nil {
		return err
	}
	// A missing reply cannot revoke a durable commit.
	_ = send(os.Stdout, message{Kind: "handoff_committed"})
	if l.Receipt == "" {
		// Keep the manager alive while the authenticated viewer receives
		// the final host_updating notice and session close.
		time.Sleep(2 * time.Second)
	} else if err = desktop.wait(serviceDesktopBudget); err != nil {
		return err
	}
	if err = registeredDesktop(desktop, req.InstallDir, false); err != nil {
		return err
	}
	return executeServiceUpdate(s, &l, g, req, locks, job, recovery, c)
}

const serviceDesktopBudget = 15 * time.Second

// RemoteServiceDesktopReady is for the manager's background capability
// projection. The operation always repeats the check under maintenance.
func RemoteServiceDesktopReady() bool {
	if !systemSession() || ServiceUpdateBuild == "" {
		return false
	}
	dir, err := installDirectory(ServiceUpdateBuild)
	return err == nil && registeredDesktop(nil, dir, false) == nil
}

// Enumerate the installed desktop independently of all request fields. A
// remote operation cannot force a running local desktop to close. A local
// operation pins verified handles before commit and waits for those objects.
func registeredDesktop(p processSet, dir string, local bool) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	bridge := false
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := windows.UTF16ToString(e.ExeFile[:])
		client := strings.EqualFold(name, "landremote.exe")
		if !client && !strings.EqualFold(name, "landremote-qt.exe") {
			continue
		}
		// The B2 SYSTEM worker uses the client image in the interactive
		// console session, so session number alone cannot identify it.
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			return err
		}
		if client && systemWorker(h, dir) {
			windows.CloseHandle(h)
			continue
		}
		if !local || p == nil || len(p) >= 64 || verifyDesktopProcess(h, e.ProcessID, dir) != nil {
			windows.CloseHandle(h)
			return managedstate.ErrConflict
		}
		p[e.ProcessID] = h
		bridge = bridge || client
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) || local && !bridge {
		return managedstate.ErrRecovery
	}
	return nil
}

func systemWorker(h windows.Handle, dir string) bool {
	var name [32768]uint16
	n := uint32(len(name))
	if windows.QueryFullProcessImageName(h, 0, &name[0], &n) != nil ||
		!strings.EqualFold(windows.UTF16ToString(name[:n]), filepath.Join(dir, "landremote.exe")) {
		return false
	}
	var token windows.Token
	if windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}

func verifyHelpers(ctx context.Context, s *serviceStage, inv serviceInventory) error {
	for _, entry := range inv.Files {
		if entry.Path != helperName {
			continue
		}
		for _, name := range []string{applyImage, recoveryImage} {
			f, err := s.pin(name)
			if err != nil {
				return err
			}
			if err = checkFileDigest(ctx, f, int64(*entry.Size), entry.SHA256); err != nil {
				return err
			}
		}
		return nil
	}
	return managedstate.ErrRecovery
}

func processStart(h windows.Handle) (int64, error) {
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &start, &exit, &kernel, &user); err != nil || start == (windows.Filetime{}) || exit != (windows.Filetime{}) {
		return 0, managedstate.ErrRecovery
	}
	return start.Nanoseconds(), nil
}

// SCM stopped and a dead worker process alone are not proof of a clean
// shutdown. The issuer clears Dirty only after resource and lease receipts.
func confirmWorkerRelease(store *winsecurestore.Store) error {
	journal, err := winservice.OpenRunJournal(store)
	if err != nil {
		return err
	}
	state, err := journal.ReadRunState()
	if err = errors.Join(err, journal.Close()); err != nil || state.Dirty || state.WorkerEpoch == "" {
		return managedstate.ErrRecovery
	}
	owner, err := store.Exclusive(winsecurestore.DisplayOwnerLock)
	if err != nil {
		return err
	}
	defer owner.Close()
	restore, err := store.Exclusive(winsecurestore.DisplayRecoveryLock)
	if err != nil {
		return err
	}
	defer restore.Close()
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return err
	}
	// OpenStore has pinned the bound directory and its ancestors.
	entries, err := os.ReadDir(filepath.Join(base, "LandRemoteService", "display"))
	if err != nil || len(entries) != 2 {
		return managedstate.ErrRecovery
	}
	for _, entry := range entries {
		switch entry.Name() {
		case filepath.Base(string(winsecurestore.DisplayOwnerLock)), filepath.Base(string(winsecurestore.DisplayRecoveryLock)):
		default:
			return managedstate.ErrRecovery
		}
	}
	return nil
}

// Change only the startup policy. Never round-trip the account, dependencies,
// arguments, password, privileges or service security descriptor.
func changeStartup(s *mgr.Service, kind uint32, delayed bool) error {
	const keep = windows.SERVICE_NO_CHANGE
	if err := windows.ChangeServiceConfig(s.Handle, keep, kind, keep, nil, nil, nil, nil, nil, nil, nil); err != nil {
		return err
	}
	var info windows.SERVICE_DELAYED_AUTO_START_INFO
	if delayed {
		info.IsDelayedAutoStartUp = 1
	}
	if err := windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_DELAYED_AUTO_START_INFO, (*byte)(unsafe.Pointer(&info))); err != nil {
		return err
	}
	current, err := s.Config()
	if err != nil || current.StartType != kind || current.DelayedAutoStart != delayed {
		return managedstate.ErrRecovery
	}
	return nil
}

func executeServiceUpdate(stage *serviceStage, l *serviceLedger, g *managedMaintenance, req TransactionRequest, locks maintenanceLocks, job, recovery windows.Handle, c ServiceCandidate) (err error) {
	s, err := serviceSCM()
	if err != nil {
		return err
	}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil || cfg.BinaryPathName != l.Before.BinaryPath || !strings.EqualFold(cfg.ServiceStartName, "LocalSystem") {
		return managedstate.ErrRecovery
	}
	status, err := s.Query()
	if err != nil || status.State != svc.Running || status.ProcessId != uint32(os.Getppid()) {
		return managedstate.ErrRecovery
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, status.ProcessId)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	if err = changeStartup(s, mgr.StartDisabled, false); err != nil {
		return err
	}
	if err = l.record(g.key, "stopping"); err != nil {
		return err
	}
	if err = winservice.StopService(serviceName, 45*time.Second); err != nil {
		return err
	}
	if event, e := windows.WaitForSingleObject(process, 5000); e != nil || event != windows.WAIT_OBJECT_0 {
		return managedstate.ErrRecovery
	}
	now, err := snapshotService()
	if err != nil || now.BinaryPath != l.Before.BinaryPath || now.StartType != "disabled" || now.State != "stopped" {
		return managedstate.ErrRecovery
	}
	if err = confirmWorkerRelease(g.store); err != nil {
		return err
	}
	if err = recoveryAlive(stage, recovery, *l); err != nil {
		return err
	}
	if err = stage.checkPath(c.Installer); err != nil {
		return err
	}
	if err = g.publish(req, stage.files[c.Installer]); err != nil {
		return err
	}
	// A replacement installer may already have activated its new locator.
	// Keep admission fenced on any inconclusive result, including loss of
	// worker health after an otherwise successful Setup exit.
	defer func() {
		if l.Phase != "ready" && l.Phase != "reboot_required" {
			err = errors.Join(err, g.fence(false))
		}
	}()
	if err = l.record(g.key, "installing"); err != nil {
		return err
	}
	for _, lock := range locks {
		if err = lock.release(activeByte); err != nil {
			return err
		}
	}
	env, err := serviceEnvironment(stage.dir)
	if err != nil {
		return err
	}
	var block []uint16
	for _, v := range env {
		raw, err := windows.UTF16FromString(v)
		if err != nil {
			return err
		}
		block = append(block, raw...)
	}
	args := append(slices.Clone(setupArgs), "/B2OP="+l.Operation)
	file := stage.files[c.Installer]
	if err = stage.checkPath(c.Installer); err != nil {
		return err
	}
	code, err := startSetup(file.Name(), args, 5*time.Minute, append(block, 0), job, file, func(process windows.Handle) error {
		pid, err := windows.GetProcessId(process)
		if err != nil {
			return err
		}
		created, err := processStart(process)
		if err != nil {
			return err
		}
		if err = recoveryAlive(stage, recovery, *l); err != nil {
			return err
		}
		l.SetupPID, l.SetupStart = pid, created
		return l.record(g.key, "setup_started")
	})
	if err != nil {
		return err
	}
	l.SetupExit = &code
	if err = l.record(g.key, "recovering"); err != nil {
		return err
	}
	for _, lock := range locks {
		if err = lock.acquire(activeByte, time.Now().Add(5*time.Second)); err != nil {
			return err
		}
	}
	if code == 3010 {
		if err = g.phase("reboot_required"); err != nil {
			return err
		}
		if err = g.fence(false); err != nil {
			return err
		}
		return l.record(g.key, "reboot_required")
	}
	if code != 0 || recoveryAlive(stage, recovery, *l) != nil {
		return managedstate.ErrRecovery
	}
	return restoreVerifiedService(g.key, l, true)
}

// A complete inventory and a matching B2 generation are both needed before
// allowing SCM to start any image. Recovery never chooses an arbitrary path.
func restoreVerifiedService(k registry.Key, l *serviceLedger, target bool) (err error) {
	version, digest, outcome := l.Running, l.BeforeSHA, "failed"
	if target {
		if l.SetupExit == nil || *l.SetupExit != 0 || l.Phase != "recovering" {
			return managedstate.ErrRecovery
		}
		version, digest, outcome = l.Target, l.AfterSHA, "ready"
	}
	loc, err := activeLocator()
	if err != nil || loc.ID != l.Installation {
		return managedstate.ErrRecovery
	}
	dir, err := installDirectory(version)
	if err != nil || !strings.EqualFold(loc.Manager.Path, filepath.Join(dir, "landremote-service.exe")) ||
		!strings.EqualFold(loc.Client.Path, filepath.Join(dir, "landremote.exe")) {
		return managedstate.ErrRecovery
	}
	inv, raw, err := installedInventory(k, version)
	if err != nil || serviceDigest(raw) != digest {
		return managedstate.ErrRecovery
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	setup := ""
	if target {
		setup = l.InstallerSHA
	}
	if err = verifyInstallation(ctx, k, inv, setup); err != nil {
		return err
	}
	store, err := boundStore(loc.ID)
	if err != nil {
		return err
	}
	defer store.Close()
	if _, err = checkVersionFloor(store, loc.ID, version, true); err != nil {
		return err
	}
	s, err := serviceSCM()
	if err != nil {
		return err
	}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil || !strings.EqualFold(cfg.ServiceStartName, "LocalSystem") || cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS {
		return managedstate.ErrRecovery
	}
	// Validate the installed command and identity before dropping the startup
	// fence. Only the startup fields are allowed to differ from the snapshot.
	expected := l.Before
	expected.BinaryPath = cfg.BinaryPathName
	if err = checkManagedService(expected, loc); err != nil {
		return err
	}
	if target {
		// Drop the startup fence only for a verified command and inventory.
		// Health or persistence failures keep the replacement unavailable.
		defer func() {
			if err != nil && l.Phase != "ready" {
				err = errors.Join(err, changeStartup(s, mgr.StartDisabled, false), winservice.StopService(serviceName, 45*time.Second))
			}
		}()
	}
	kind := uint32(mgr.StartAutomatic)
	if l.Before.StartType == "manual" {
		kind = mgr.StartManual
	}
	if cfg.StartType == mgr.StartDisabled {
		if err = changeStartup(s, kind, l.Before.DelayedAutoStart); err != nil {
			return err
		}
	} else if cfg.StartType != kind || cfg.DelayedAutoStart != l.Before.DelayedAutoStart {
		return managedstate.ErrRecovery
	}
	status, err := s.Query()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Minute)
	if status.State == svc.Stopped {
		if err = confirmWorkerRelease(store); err != nil {
			return err
		}
		if err = winservice.StartService(serviceName, 45*time.Second); err != nil {
			return err
		}
	} else if status.State != svc.Running {
		return managedstate.ErrRecovery
	}
	after, err := snapshotService()
	if err != nil || after != expected || checkManagedService(after, loc) != nil {
		return managedstate.ErrRecovery
	}
	if target {
		if err = waitServiceHealth(k, *l, s, loc, deadline); err != nil {
			return err
		}
		var intent serviceUpdateIntent
		if readAnchor(k, "UpdateIntent", &intent) != nil || intent.OperationID != l.Operation || intent.InstallationID != l.Installation ||
			intent.TargetVersion != version || intent.Phase != "setup" {
			return managedstate.ErrRecovery
		}
		if err = k.DeleteValue("UpdateIntent"); err != nil {
			return err
		}
		if err = flushKey(k); err != nil {
			return err
		}
	}
	return l.record(k, outcome)
}
