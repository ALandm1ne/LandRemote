package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

// C10 sets -X main.serviceImageRole=manager when staging the SCM image.
// Renaming a manager cannot enable the desktop or the old service-run flags.
var serviceImageRole = "application"
var processProbe = func(args []string) (ModeProbe, installationLocator) {
	// Setup's read-only verifier runs from a staged image, before any
	// application or service dispatch. It cannot start a host or worker.
	if serviceImageRole == "application" && len(args) > 0 && args[0] == "audio-install-check" {
		if audioInstallCheck(args[1:]) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	return probeWindowsStartup(args)
}

const installKey = `SOFTWARE\LandRemote\B2`

// The installer publishes a bounded, public locator. Store bindings and
// preflight evidence belong under the separate privileged subkey.
type installationLocator struct {
	ID                               string `json:"installation_id"`
	MinimumReader                    uint32 `json:"minimum_reader"`
	State                            string `json:"state"`
	Manager, Client, Worker, Offline winmanage.Image
}

func managedStartupFailure(err error) string {
	switch {
	case errors.Is(err, managedstate.ErrUpgrade):
		return "upgrade-required"
	case errors.Is(err, managedstate.ErrRecovery), errors.Is(err, winservice.ErrRunState):
		return "recovery-required"
	default:
		return "managed service unavailable"
	}
}

func protectedInstallKey(k registry.Key, private bool) bool {
	sd, err := windows.GetSecurityInfo(windows.Handle(k), windows.SE_REGISTRY_KEY, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !sd.IsValid() {
		return false
	}
	trusted := func(sid *windows.SID) bool {
		return sid != nil && (sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	}
	owner, _, err := sd.Owner()
	if err != nil || !trusted(owner) {
		return false
	}
	flags, _, err := sd.Control()
	if err != nil || flags&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, def, err := sd.DACL()
	if err != nil || def || acl == nil || acl.AceCount == 0 {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !trusted(sid) && (private || uint32(ace.Mask) & ^uint32(windows.KEY_READ) != 0) {
			return false
		}
	}
	return true
}

func readAnchorValue(k registry.Key, name string, dest any) error {
	buf := make([]byte, 64<<10)
	n, typ, err := k.GetValue(name, buf)
	if err != nil || typ != registry.BINARY || n <= 0 || n > len(buf) ||
		json.Unmarshal(buf[:n], dest, json.RejectUnknownMembers(true)) != nil {
		return managedstate.ErrRecovery
	}
	return nil
}

func startupImageRole(exe string, args []string) startupRole {
	op := ""
	if len(args) > 0 {
		op = args[0]
	}
	if serviceImageRole == "manager" {
		if op == "service-manager" && len(args) == 3 && args[1] == "--installation-id" && manageipc.ValidID(args[2]) {
			return managerRole
		}
		return 0
	}
	if serviceImageRole != "application" || strings.EqualFold(filepath.Base(exe), "landremote-service.exe") {
		return 0
	}
	switch op {
	case "service-manager":
		return 0
	case "managed-worker":
		return workerRole
	case "service-migrate", "service-recover":
		return offlineRole
	default:
		return clientRole
	}
}

// Keep the approved image open without write/delete sharing during launch.
// Neither a command line nor a registry path alone proves file identity.
func pinImage(img winmanage.Image) (windows.Handle, error) {
	if !filepath.IsAbs(img.Path) || len(filepath.VolumeName(img.Path)) != 2 || filepath.Clean(img.Path) != img.Path || img.FileIndex == 0 {
		return 0, winmanage.ErrIdentity
	}
	path, err := windows.UTF16PtrFromString(img.Path)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	var i windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &i) != nil || i.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 ||
		i.NumberOfLinks != 1 || i.VolumeSerialNumber != img.VolumeSerial || uint64(i.FileIndexHigh)<<32|uint64(i.FileIndexLow) != img.FileIndex {
		windows.CloseHandle(h)
		return 0, winmanage.ErrIdentity
	}
	return h, nil
}

func probeWindowsStartup(args []string) (ModeProbe, installationLocator) {
	var loc installationLocator
	var p ModeProbe
	exe, err := os.Executable()
	if err != nil {
		p.ProbeError = err
		return p, loc
	}
	p.Role = startupImageRole(exe, args)
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey, registry.READ|registry.WOW64_64KEY)
	switch {
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
		p.Anchor = absent
	case err != nil:
		p.ProbeError = err
		return p, loc
	default:
		defer k.Close()
		p.Anchor = present
		if !protectedInstallKey(k, false) || readAnchorValue(k, "Locator", &loc) != nil || (loc.State != "active" && loc.State != "maintenance") {
			p.RootError = managedstate.ErrRecovery
			return p, loc
		}
		p.ProtectedAnchor = true
		p.MinimumReader, p.InstallationID, p.MaintenancePending = loc.MinimumReader, loc.ID, loc.State == "maintenance"
		image := map[startupRole]winmanage.Image{clientRole: loc.Client, managerRole: loc.Manager, offlineRole: loc.Offline, workerRole: loc.Worker}[p.Role]
		if p.Role == clientRole && len(args) > 0 && args[0] == "host-audio-approve" {
			image = loc.Offline
		}
		if strings.EqualFold(exe, image.Path) {
			handle, err := pinImage(image)
			if err == nil {
				p.SupportedImage = windows.CloseHandle(handle) == nil
			}
		}
		if p.Role == managerRole && args[2] != loc.ID {
			p.SupportedImage = false
		}
	}
	status, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil {
		p.ProbeError = err
		return p, loc
	}
	probeStartupService(&p, status, exe, loc, args, windows.GetCurrentProcessToken().IsElevated, protectedAudioInstallDir)
	return p, loc
}

func classicServiceOptions(argv []string) (serviceRunOptions, bool) {
	opts, ok := installedServiceOptions(argv)
	return opts, ok && opts.serviceName == defaultServiceName && filepath.IsAbs(opts.worker) &&
		filepath.IsAbs(opts.sasJournal) && slices.Equal(argv[1:], opts.serviceArgs())
}

// Setup runs these two commands from a temporary copy. Only a protected,
// self-hosted classic service can stand in for an exact image path match.
func probeStartupService(p *ModeProbe, status winservice.ServiceStatusInfo, exe string, loc installationLocator,
	args []string, elevated func() bool, protectedDir func(string, bool) bool) {
	if status.Installed && p.Anchor == absent && p.Role == clientRole && p.ProbeError == nil &&
		len(args) > 0 && (args[0] == "uninstall-cleanup" || args[0] == "service-uninstall") && elevated() {
		argv, err := windows.DecomposeCommandLine(status.BinaryPath)
		if opts, ok := classicServiceOptions(argv); err == nil && ok && filepath.IsAbs(argv[0]) &&
			strings.EqualFold(filepath.Base(argv[0]), "landremote.exe") && strings.EqualFold(opts.worker, argv[0]) &&
			protectedDir(filepath.Dir(argv[0]), false) {
			p.Service = absent
			return
		}
	}
	probeManagedService(p, status, exe, loc)
}

// The mandatory pre-B2 service shares the SCM name. Only its exact installer
// command for this application, with a positively absent B2 anchor, proves
// that no B2 service is registered. The desktop still checks the actual SCM
// status and worker state directory before enabling the host.
func probeManagedService(p *ModeProbe, status winservice.ServiceStatusInfo, exe string, loc installationLocator) {
	p.Service = absent
	if !status.Installed {
		return
	}
	argv, err := windows.DecomposeCommandLine(status.BinaryPath)
	if err == nil && p.Anchor == absent && p.Role == clientRole {
		if _, ok := classicServiceOptions(argv); ok && filepath.IsAbs(exe) && strings.EqualFold(argv[0], exe) {
			return
		}
	}
	p.Service = present
	p.ServiceRunning, p.ServiceStarting = status.State == "running", status.State == "start-pending"
	if err == nil && len(argv) == 4 && strings.EqualFold(argv[0], loc.Manager.Path) && argv[1] == "service-manager" && argv[2] == "--installation-id" {
		p.ServiceInstallationID = argv[3]
	}
}

func openMachineStore(loc installationLocator) (*winsecurestore.Store, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey+`\Private`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	var binding winsecurestore.Binding
	if !protectedInstallKey(k, true) || readAnchorValue(k, "Store", &binding) != nil || binding.InstallationID != loc.ID {
		return nil, managedstate.ErrRecovery
	}
	return winsecurestore.OpenStore(binding)
}

func isSystemSession(session uint32) bool {
	var current uint32
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) &&
		windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &current) == nil && current == session
}

func dispatchManagedStartup(ctx context.Context, mode ManagedMode, role startupRole, loc installationLocator, args []string, out io.Writer) error {
	switch {
	case mode == Maintenance && role == managerRole && loc.State == "active":
		svc, err := winservice.IsWindowsService()
		if err != nil || !svc || !isSystemSession(0) {
			return winmanage.ErrIdentity
		}
		return runServiceManager(loc)
	case mode == Maintenance && role == offlineRole && loc.State == "maintenance":
		return offlineServiceCommand(loc, args, out)
	case mode == ManagedWorker && role == workerRole:
		return runManagedWorker(ctx, loc, args)
	case (mode == ManagedClient || mode == Maintenance) && role == clientRole && len(args) == 1 && args[0] == "host-audio-control":
		return hostAudioControl(ctx, os.Stdin, out, func(ctx context.Context, q hostAudioRequest) (hostAudioStatus, error) {
			if mode == Maintenance && q.Op == audioApplyOp {
				return unavailableAudio(), manageipc.ErrAccessDenied
			}
			return requestManagedAudio(ctx, loc, q)
		})
	case mode == ManagedClient && role == clientRole && len(args) > 0 && args[0] == "host-audio-approve":
		return approveManagedAudio(ctx, loc, args[1:])
	case mode == ManagedClient && role == clientRole && len(args) == 1 && args[0] == "service-status":
		status, err := managedStatus(ctx, loc)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, status.Phase)
		return err
	default:
		// C07 owns desktop/client routing. In particular, no state-dir
		// override, old worker arguments or legacy SAS endpoint is accepted.
		return errManagedUnavailable
	}
}

// The SCM supervisor owns start and exit in one goroutine. SCM notifications
// can fence the current worker concurrently, including during registration.
type serviceManager struct {
	loc         installationLocator
	store       *winsecurestore.Store
	journal     *winservice.RunJournal
	pinned      windows.Handle
	epoch       string
	writer      *serviceStateWriter
	state       managedstate.Snapshot
	console     winmanage.Console
	active      atomic.Pointer[workerControl]
	events      atomic.Uint64
	shutdownErr error
	audioStore  audioPolicyStore
}

func loadManagedState(store managedstate.Store, install string) (managedstate.CurrentGeneration, managedstate.Snapshot, error) {
	current, state, err := managedstate.ReadCommitted(store, install)
	if err != nil {
		return current, state, err
	}
	r, err := managedstate.ReadRecord(store, current.TransactionID, install)
	if err != nil || r.Phase != managedstate.Completed || r.FailureCode != "" ||
		r.ManifestSHA256 != current.ManifestSHA256 || r.Candidate != current.Generation ||
		r.DenyRevision != state.History.DenyRevision || r.SourceDigest != state.Receipt.SourceDigest {
		return current, state, managedstate.ErrRecovery
	}
	return current, state, nil
}

func runServiceManager(loc installationLocator) error {
	m := &serviceManager{loc: loc, epoch: manageipc.NewID()}
	runner := winservice.NewWinlogonWorkerRunner(loc.Worker.Path, []string{"managed-worker", "--service-epoch", m.epoch}, filepath.Dir(loc.Worker.Path))
	runner.Managed = true
	return winservice.RunWindowsService(defaultServiceName, winservice.Service{
		Prepare: m.prepare, Finish: m.finish,
		Supervisor:      winservice.Supervisor{Runner: runner, BeforeStart: m.beforeStart, OnStart: m.bindWorker, OnExit: m.workerExited},
		OnSessionChange: m.invalidate, OnPowerEvent: m.invalidate,
	})
}

func (m *serviceManager) prepare() error {
	store, err := openMachineStore(m.loc)
	if err != nil {
		return err
	}
	m.store = store
	journal, err := winservice.OpenRunJournal(store)
	if err != nil {
		return err
	}
	m.journal = journal
	previous, err := journal.ReadRunState()
	if err != nil || previous.Dirty {
		return winservice.ErrRunState
	}
	current, state, err := loadManagedState(store, m.loc.ID)
	// Only the public projection is needed by this supervisor.
	clear(state.Identity)
	clear(state.Signal)
	state.Identity, state.Signal = nil, nil
	if err != nil {
		return err
	}
	m.state = state
	m.writer, err = openServiceWriter(store, current, state)
	if err != nil {
		return err
	}
	m.pinned, err = pinImage(m.loc.Worker)
	if err == nil && hostAudioBaselineReady(m.loc) && migrateManagedHostAudio(store, current) == nil {
		m.audioStore = managedHostAudioStore(m.store, m.loc)
	}
	return err
}

func (m *serviceManager) finish() error {
	err := m.shutdownErr
	if m.pinned != 0 {
		err = errors.Join(err, windows.CloseHandle(m.pinned))
	}
	if m.journal != nil {
		err = errors.Join(err, m.journal.Close())
	}
	if m.store != nil {
		err = errors.Join(err, m.store.Close())
	}
	return err
}

func (m *serviceManager) beforeStart(ctx context.Context) error {
	if m.shutdownErr != nil {
		return m.shutdownErr
	}
	// Receiving svc.Running on the Go channel precedes SetServiceStatus.
	// The child must see this very process as the running SCM service.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if b, err := managerBinding(m.loc); err == nil {
			if b.PID != windows.GetCurrentProcessId() {
				return winmanage.ErrIdentity
			}
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (m *serviceManager) invalidate(uint32) {
	m.events.Add(1)
	m.console.Invalidate()
	if w := m.active.Load(); w != nil {
		w.gate.Invalidate()
		w.cancel()
	}
}

func (m *serviceManager) bindWorker(ctx context.Context, process winservice.WorkerProcess) error {
	observed := m.events.Load()
	pid := process.ExitOutcome()
	user, err := winservice.ActiveConsoleUser()
	if err != nil || ctx.Err() != nil || m.active.Load() != nil || pid.PID == 0 || pid.State != winservice.ExitUnconfirmed || pid.FailureCode != "" || m.shutdownErr != nil {
		return winmanage.ErrIdentity
	}
	if !currentMatches(m.store, m.writer.latest.Load().Current) {
		return managedstate.ErrConflict
	}
	issuer, err := winservice.NewLeaseIssuer(m.journal, m.epoch, pid.WorkerEpoch, pid.ProcessCreated, windows.DurationSinceBoot)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &workerControl{serviceEpoch: m.epoch, worker: pid, user: user, consoleEpoch: m.console.Update(user),
		writer: m.writer, state: m.state, cancel: cancel, issuer: issuer, stop: process.Stop}
	// Stop cancels the dedicated heartbeat pump, which sends the final
	// restriction on its authenticated connection or forces an EOF fence.
	w.gate = newRevocationBarrier(m.writer.latest.Load().Floor, windows.DurationSinceBoot, issuer.Stop, nil)
	if !w.gate.BindWorker(m.epoch, pid.WorkerEpoch) {
		issuer.Stop()
		cancel()
		return winmanage.ErrIdentity
	}
	m.bindAudio(ctx, w, observed, nil)
	m.active.Store(w)
	if observed != m.events.Load() || w.consoleEpoch == 0 {
		w.gate.Invalidate()
		return winmanage.ErrIdentity
	}
	w.serve(ctx, m.loc, &m.console)
	return nil
}

func (m *serviceManager) bindAudio(ctx context.Context, w *workerControl, observed uint64, a *workbenchAuthority) {
	user, pid := w.user, w.worker
	w.audio = newAudioAuthority(ctx, user.UserSID, pid.WorkerEpoch, m.audioStore, func() bool {
		s := w.gate.Snapshot()
		return ctx.Err() == nil && w.gate.Persisted() && s.State == executionDisabled && s.Scope == 0 && s.Session == "" &&
			s.WorkerEpoch == pid.WorkerEpoch && s.Lease.ValidAt(windows.DurationSinceBoot()) &&
			(a == nil || a.workerReady(s, windows.DurationSinceBoot())) &&
			!m.writer.latest.Load().BlockSharing && m.events.Load() == observed
	}, func(r hostAudioPolicyRecord) bool {
		return consumeHostAudioMigration(user, r)
	})
	// Both an administrator and a one-shot migration must exclude new
	// sessions, active owners and concurrent installation changes. Neither
	// the emergency listener nor the heartbeat pump takes these locks.
	w.audio.admit = func() (func(), error) {
		if !w.admission.TryLock() {
			return nil, manageipc.ErrBusy
		}
		check := func() error {
			login, err := winservice.ActiveConsoleUser()
			if err != nil || login != user || w.activity != nil || !w.audio.allowed() ||
				!currentMatches(m.store, m.writer.latest.Load().Current) {
				return manageipc.ErrAccessDenied
			}
			return nil
		}
		fence, err := m.store.BeginMaintenance(nil, check, check)
		if err != nil {
			w.admission.Unlock()
			return nil, manageipc.ErrAccessDenied
		}
		if a != nil {
			a.activity.Add(1)
		}
		return func() {
			if a != nil {
				defer a.activity.Add(1)
			}
			if fence.Close() != nil {
				w.gate.Invalidate()
				w.cancel()
			}
			w.admission.Unlock()
		}, nil
	}
}

func (m *serviceManager) workerExited(out winservice.WorkerExitOutcome) {
	w := m.active.Swap(nil)
	if w == nil {
		return
	}
	w.gate.Invalidate()
	w.cancel()
	m.console.Invalidate()
	w.join.Wait()
	w.audio.join.Wait()
	w.admission.Lock()
	defer w.admission.Unlock()
	s := w.gate.Snapshot()
	// A standby worker has never received desktop authority. Once any
	// session is admitted, only exact resource receipts can release S0.
	clean := out.Err() == nil && (s.Session == "" || s.Receipts.Complete())
	if clean && w.activity != nil {
		clean = w.activity.Close() == nil
		if clean {
			w.activity = nil
		}
	}
	current, state, err := loadManagedState(m.store, m.loc.ID)
	defer clear(state.Identity)
	defer clear(state.Signal)
	latest := m.writer.latest.Load()
	valid := err == nil && current == latest.Current
	if valid {
		reopened, e := openServiceWriter(m.store, current, state)
		valid = e == nil && reopened.latest.Load().Floor == s.GrantDenyFloor
	}
	m.shutdownErr = w.issuer.ClearDirty(winservice.LeaseCleanupProof{Exit: out,
		RevocationsPersisted: w.gate.Persisted(), NoUnknownWriter: out.Err() == nil,
		LeasesReleased: w.activity == nil, RecoveryComplete: clean, CurrentValid: valid})
}
