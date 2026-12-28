//go:build windows

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/winmanage"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

func canonicalWorkbenchDir(dir string) (string, error) {
	p, err := canonicalStorePath(filepath.Join(dir, "device-key.json"))
	return filepath.Dir(p), err
}
func workbenchPipe(dir string) (string, error) {
	p, err := canonicalWorkbenchDir(dir)
	if err != nil {
		return "", err
	}
	return `\\.\pipe\LandRemote-workbench-v1-` + stateHash(p), nil
}

// FILE_APPEND_DATA aliases FILE_CREATE_PIPE_INSTANCE (0x4). Never include it,
// even indirectly via GENERIC_WRITE. Byte-stream writes need FILE_WRITE_DATA.
const workbenchAccess = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA

type pipeVerifier func(windows.Handle) bool

func processUser(pid uint32) (*windows.Tokenuser, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err = windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return nil, err
	}
	defer tok.Close()
	return tok.GetTokenUser()
}

func consoleClient(h windows.Handle) bool {
	var pid, session uint32
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || windows.ProcessIdToSessionId(pid, &session) != nil || session == ^uint32(0) || session == 0 || session != windows.WTSGetActiveConsoleSessionId() {
		return false
	}
	user, err := processUser(pid)
	if err != nil {
		return false
	}
	var tok windows.Token
	if windows.WTSQueryUserToken(session, &tok) != nil {
		return false
	}
	defer tok.Close()
	active, err := tok.GetTokenUser()
	return err == nil && active.User.Sid.Equals(user.User.Sid) && session == windows.WTSGetActiveConsoleSessionId()
}

func systemServer(h windows.Handle) bool {
	var pid uint32
	if windows.GetNamedPipeServerProcessId(h, &pid) != nil {
		return false
	}
	user, err := processUser(pid)
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}

// A medium-integrity verifier needs to read the SYSTEM worker's identity.
// Grant only the two query rights on this process and its private primary
// token. Never grant process memory, handle duplication or impersonation.
func allowWorkerIdentityQuery() error {
	iu, err := windows.CreateWellKnownSid(windows.WinInteractiveSid)
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(iu)
	grant := func(h windows.Handle, rights windows.ACCESS_MASK) error {
		sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return err
		}
		old, _, err := sd.DACL()
		if err != nil || old == nil {
			return err
		}
		acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
			AccessPermissions: rights, AccessMode: windows.GRANT_ACCESS,
			Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(iu)},
		}}, old)
		if err != nil {
			return err
		}
		return windows.SetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	}
	proc := windows.CurrentProcess()
	var token windows.Token
	if err = windows.OpenProcessToken(proc, windows.READ_CONTROL|windows.WRITE_DAC|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return errors.New("workbench worker requires SYSTEM")
	}
	if err = grant(windows.Handle(token), windows.TOKEN_QUERY); err != nil {
		return err
	}
	return grant(proc, windows.PROCESS_QUERY_LIMITED_INFORMATION)
}

func workbenchDial(dir string, verify pipeVerifier) workbenchDialer {
	return func(ctx context.Context) (workbenchConn, error) {
		name, err := workbenchPipe(dir)
		if err != nil {
			return nil, err
		}
		c, err := winio.DialPipeAccess(ctx, name, workbenchAccess)
		if err != nil {
			return nil, err
		}
		fd, ok := c.(interface{ Fd() uintptr })
		if !ok || !verify(windows.Handle(fd.Fd())) {
			c.Close()
			return nil, errors.New("untrusted workbench server")
		}
		return c, nil
	}
}

func serveWorkerWorkbench(r *residentRun, dir string) (func(), error) {
	if err := allowWorkerIdentityQuery(); err != nil {
		return nil, fmt.Errorf("enable worker identity verification: %w", err)
	}
	return listenWorkbench(r.ctx, dir, r, nil)
}

// A test verifier also grants the test process SID server rights, so tests
// need neither SYSTEM nor a logged-in console. Production always passes nil.
func listenWorkbench(parent context.Context, dir string, r *residentRun, verify pipeVerifier) (func(), error) {
	name, err := workbenchPipe(dir)
	if err != nil {
		return nil, err
	}
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	acl := fmt.Sprintf("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x%x;;;IU)", workbenchAccess)
	if verify == nil {
		verify = consoleClient
		acl = "O:SY" + acl + "S:(ML;;NW;;;ME)"
	} else {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return nil, err
		}
		acl += "(A;;GA;;;" + user.User.Sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	create := func(flags uint32) (windows.Handle, error) {
		return windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|flags, windows.PIPE_REJECT_REMOTE_CLIENTS, windows.PIPE_UNLIMITED_INSTANCES, 65536, 65536, 0, &sa)
	}
	first, err := create(windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	wg.Add(1)
	go func() {
		defer wg.Done()
		h := first
		defer func() { windows.CloseHandle(h) }()
		for ctx.Err() == nil {
			err := connectWorkbench(ctx, h)
			if ctx.Err() != nil {
				return
			}
			// Keep at least one server handle alive across accepts.
			next, createErr := create(0)
			if createErr != nil {
				return
			}
			conn := h
			h = next
			if err != nil {
				windows.CloseHandle(conn)
				continue
			}
			select {
			case slots <- struct{}{}:
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					if !verify(conn) {
						windows.CloseHandle(conn)
						return
					}
					f := os.NewFile(uintptr(conn), name)
					defer f.Close()
					serveWorkbenchConn(ctx, f, r, func() bool { return verify(conn) })
				}()
			default:
				windows.CloseHandle(conn)
			}
		}
	}()
	return func() { cancel(); wg.Wait() }, nil
}

func connectWorkbench(ctx context.Context, h windows.Handle) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)
	ov := windows.Overlapped{HEvent: ev}
	err = windows.ConnectNamedPipe(h, &ov)
	if err == windows.ERROR_PIPE_CONNECTED {
		return nil
	}
	if err != windows.ERROR_IO_PENDING {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { windows.CancelIoEx(h, &ov); close(done) })
	var n uint32
	err = windows.GetOverlappedResult(h, &ov, &n, true)
	if !stop() {
		<-done
	}
	return err
}

// Use the W2 supervisor's verified prepare, heartbeat and exit proof with
// the workbench authorizer in place of the read-only control handler.
func runWorkbenchManager(loc installationLocator) error {
	m := &serviceManager{loc: loc, epoch: manageipc.NewID()}
	runner := winservice.NewWinlogonWorkerRunner(loc.Worker.Path, []string{"managed-worker", "--service-epoch", m.epoch}, filepath.Dir(loc.Worker.Path))
	runner.Managed = true
	return winservice.RunWindowsService(defaultServiceName, winservice.Service{
		Prepare: m.prepare, Finish: m.finish,
		Supervisor: winservice.Supervisor{Runner: runner, BeforeStart: m.beforeStart, OnStart: func(ctx context.Context, process winservice.WorkerProcess) error {
			return bindWorkbench(ctx, m, process)
		}, OnExit: m.workerExited},
		OnSessionChange: m.invalidate, OnPowerEvent: m.invalidate,
	})
}

func bindWorkbench(ctx context.Context, m *serviceManager, process winservice.WorkerProcess) error {
	observed := m.events.Load()
	pid := process.ExitOutcome()
	user, err := winservice.ActiveConsoleUser()
	if err != nil || ctx.Err() != nil || m.active.Load() != nil || pid.PID == 0 || pid.State != winservice.ExitUnconfirmed || pid.FailureCode != "" || m.shutdownErr != nil {
		return winmanage.ErrIdentity
	}
	current, state, err := loadManagedState(m.store, m.loc.ID)
	clear(state.Signal)
	clear(state.Identity)
	state.Signal, state.Identity = nil, nil
	if err != nil || current != m.writer.latest.Load().Current {
		return managedstate.ErrConflict
	}
	m.state = state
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
	m.active.Store(w)
	if observed != m.events.Load() || w.consoleEpoch == 0 {
		w.gate.Invalidate()
		return winmanage.ErrIdentity
	}
	authority := newWorkbenchAuthority(w, m.store)
	if err := authority.load(); err != nil {
		w.gate.Invalidate()
		cancel()
		return err
	}
	authority.pair.start = authority.startPairing
	authority.serveWorkbench(ctx, m.loc, &m.console)
	return nil
}

func (a *workbenchAuthority) serveWorkbench(ctx context.Context, loc installationLocator, console *winmanage.Console) {
	w := a.control
	var server winmanage.Server
	a.ctx = ctx
	a.client = loc.Client
	w.join.Go(func() { a.watchApproval(ctx) })
	for _, ch := range []manageipc.Channel{manageipc.Control, manageipc.Emergency, manageipc.Admin, manageipc.Worker} {
		cfg := winmanage.ServerConfig{Endpoint: winmanage.Endpoint{Channel: ch, InstallationID: loc.ID}, Console: console, ServiceEpoch: w.serviceEpoch}
		if ch == manageipc.Worker {
			cfg.WorkerEpoch, cfg.Endpoint.InstanceID, cfg.Persistent = w.worker.WorkerEpoch, w.worker.WorkerEpoch, true
		} else if ch == manageipc.Emergency {
			// Exact-session disconnects must also bind the WELCOME epoch.
			cfg.WorkerEpoch = w.worker.WorkerEpoch
		}
		cfg.Resolve = func(ctx context.Context, c winmanage.Caller) (winmanage.Binding, error) {
			b := winmanage.Binding{InstallationID: loc.ID, PID: c.PID, ParentPID: c.ParentPID, ProcessCreated: c.ProcessCreated, SessionID: w.user.SessionID}
			login, err := winservice.ActiveConsoleUser()
			if err != nil || login != w.user {
				w.gate.Invalidate()
				return b, winmanage.ErrIdentity
			}
			if err := ctx.Err(); err != nil {
				return b, err
			}
			switch ch {
			case manageipc.Worker:
				b.Class, b.Image = winmanage.WorkerProcess, loc.Worker
				b.PID, b.ParentPID, b.ProcessCreated = w.worker.PID, windows.GetCurrentProcessId(), w.worker.ProcessCreated
			case manageipc.Admin:
				b.Class, b.Image = winmanage.ApprovalProcess, loc.Offline
			case manageipc.Control, manageipc.Emergency:
				b.Class, b.Image = winmanage.ConsoleProcess, loc.Client
			default:
				return b, winmanage.ErrIdentity
			}
			return b, nil
		}
		w.join.Go(func() {
			_ = server.Serve(ctx, cfg, func(ctx context.Context, c *winmanage.Conn) {
				if ch == manageipc.Worker {
					a.controlViewPump(ctx, c)
					return
				}
				_ = c.Handle(ctx, a)
			})
			// Loss of any required listener (including emergency) is fatal.
			w.gate.Invalidate()
			w.cancel()
			_ = w.stop()
		})
	}
}

// Approval receipts are immutable objects selected by CURRENT. Publication
// and emergency persistence serialize, but a restriction fences immediately.
type workbenchAuthority struct {
	serviceDispatch
	ctx      context.Context
	client   winmanage.Image
	pair     managedPairService
	viewers  managedServiceViewers
	store    *winsecurestore.Store
	guard    ApprovalGuard
	writerMu sync.Mutex
	public   atomic.Pointer[managedstate.Snapshot]
	ledger   atomic.Pointer[workbenchLedger]
	activity *atomic.Uint64
	acked    atomic.Pointer[winservice.WorkerLease]
}

// One SCM process owns one service epoch. Rebinding its Worker must
// invalidate even a previously idle permit with no intervening session.
var workbenchActivity atomic.Uint64

func newWorkbenchAuthority(w *workerControl, store *winsecurestore.Store) *workbenchAuthority {
	a := &workbenchAuthority{serviceDispatch: serviceDispatch{w}, store: store, activity: &workbenchActivity}
	a.public.Store(&w.state)
	a.guard.now = time.Now
	a.activity.Add(1)
	return a
}

func (a *workbenchAuthority) workerReady(s ExecutionSnapshot, now time.Duration) bool {
	// A sent heartbeat cannot establish readiness. While the next heartbeat
	// is in flight the previous ACK is valid only until its own deadline.
	ack := a.acked.Load()
	return ack != nil && ack.ServiceEpoch == s.ServiceEpoch && ack.WorkerEpoch == s.WorkerEpoch &&
		ack.IssuedAt <= s.Lease.IssuedAt && ack.ValidAt(now) && s.Lease.ValidAt(now) &&
		s.Lease.ServiceEpoch == s.ServiceEpoch && s.Lease.WorkerEpoch == s.WorkerEpoch && s.Scope == 0
}

func (a *workbenchAuthority) load() error {
	l, err := loadWorkbenchLedger(a.store, a.control.writer.latest.Load().Current)
	if err != nil {
		return err
	}
	a.ledger.Store(l)
	return nil
}

func (a *workbenchAuthority) operator(user string) bool {
	d := a.control.writer.latest.Load()
	for _, r := range slices.Backward(a.ledger.Load().Records) {
		x := r.Ticket.Diff
		if x.Operation == "operators.set" && x.Target == user {
			return x.Install == d.Current.InstallationID && x.Generation < d.Current.Generation && x.Floor == d.Floor && x.After == "operator"
		}
	}
	return false
}

// Guard lifetimes follow both authenticated process instances. Invalidation
// closes the grant before releasing the supervisor's admission fence.
func (a *workbenchAuthority) watchApproval(ctx context.Context) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if t, ok := a.guard.current(); ok {
				a.guard.cancel(t.ID)
			}
			return
		case <-tick.C:
			a.watchViewer()
			t, ok := a.guard.current()
			if !ok {
				continue
			}
			if t.Diff.Operation == "pair.confirm" {
				if _, _, ok := a.pair.candidate(t.Requester, t.Diff.Target); !ok {
					a.guard.cancel(t.ID)
					continue
				}
			}
			if !principalLive(t.Requester) || t.Approver.valid() && !principalLive(t.Approver) ||
				a.control.gate.Snapshot().Scope != 0 || a.control.writer.latest.Load().Floor != t.Diff.Floor {
				a.guard.cancel(t.ID)
			}
		}
	}
}

func (a *workbenchAuthority) startPairing(parent context.Context, p approvalPrincipal, run func(context.Context, managedstate.Snapshot) error) (result error) {
	w := a.control
	if !w.admission.TryLock() {
		return manageipc.ErrBusy
	}
	defer w.admission.Unlock()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(a.ctx, cancel)
	defer stop()
	defer cancel()
	d := w.writer.latest.Load()
	check := func() error {
		s := w.gate.Snapshot()
		if a.ctx.Err() != nil || ctx.Err() != nil || !a.operator(p.User) || p.Console != w.consoleEpoch || p.User != w.user.UserSID ||
			p.Logon != w.user.LogonSID || p.Auth != w.user.AuthID || p.Session != w.user.SessionID || !principalLive(p) ||
			d != w.writer.latest.Load() || s.State != executionDisabled || s.Scope != 0 || s.Session != "" ||
			!a.workerReady(s, windows.DurationSinceBoot()) || !w.gate.Persisted() {
			return manageipc.ErrAccessDenied
		}
		return nil
	}
	if w.activity != nil {
		return manageipc.ErrBusy
	}
	lease, err := a.store.Admit(check, check)
	if err != nil {
		return err
	}
	w.activity = lease
	a.activity.Add(1)
	defer func() {
		if err := lease.Close(); err != nil {
			w.gate.Invalidate()
			result = errors.Join(result, err)
		} else {
			w.activity = nil
		}
		a.activity.Add(1)
	}()
	current, state, err := loadManagedState(a.store, d.Current.InstallationID)
	defer clear(state.Signal)
	defer clear(state.Identity)
	if err != nil || current != d.Current || check() != nil {
		return manageipc.ErrConflict
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if check() != nil {
					cancel()
					return
				}
			}
		}
	}()
	err = run(ctx, state)
	if err == nil {
		err = check()
	}
	cancel()
	<-done
	return err
}

func (a *workbenchAuthority) diff(q manageipc.ApprovalRequest, p approvalPrincipal) (approvalDiff, error) {
	w := a.control
	d := w.writer.latest.Load()
	state := a.public.Load()
	x := approvalDiff{Install: d.Current.InstallationID, Service: w.serviceEpoch, Worker: w.worker.WorkerEpoch, Generation: d.Current.Generation, Revision: a.ledger.Load().Revision, Floor: d.Floor, Operation: q.Operation, Target: q.Target}
	switch {
	case q.Operation == "pair.confirm" && a.operator(p.User):
		peer, sas, ok := a.pair.candidate(p, q.Target)
		if !ok || sas == "" || peer.IsRevoked() || peer.Role != rendezvous.RoleController || peer.DeviceID == state.DeviceID {
			return approvalDiff{}, manageipc.ErrAccessDenied
		}
		if _, err := peer.PublicKey(); err != nil {
			return approvalDiff{}, manageipc.ErrAccessDenied
		}
		if _, found := state.History.History[peer.DeviceID]; found {
			return approvalDiff{}, manageipc.ErrConflict
		}
		for _, record := range a.ledger.Load().Records {
			if record.Ticket.Diff.PeerID == peer.DeviceID {
				return approvalDiff{}, manageipc.ErrConflict
			}
		}
		x.Before, x.After = "unpaired", fmt.Sprintf("controller %s, SAS %s", peer.DeviceID, sas)
		x.PeerID, x.PublicKey, x.PairedAt, x.PeerEpoch = peer.DeviceID, peer.PubKey, peer.PairedAt, peer.RevokedEpoch
	case q.Operation == "operators.set" && q.Target == "current-user" && !a.operator(p.User):
		x.Target, x.Before, x.After = p.User, "console", "operator"
	case q.Operation == "policy.allow" && q.Target == managedstate.ControllerPolicy && d.Policy.Policies[q.Target].Revoked &&
		!state.Receipt.Policy.NeedsReview && state.Policy.Revision == d.Policy.Revision && state.Policy.Policies[q.Target] == d.Policy.Policies[q.Target]:
		for _, r := range d.Receipts {
			if r.Operation == "policy.revoke" {
				return approvalDiff{}, managedstate.ErrFloor
			}
		}
		x.Before, x.After = "read-only", "allow-control"
	default:
		return approvalDiff{}, manageipc.ErrAccessDenied
	}
	return x, nil
}

func (a *workbenchAuthority) pause() (func(), error) {
	w := a.control
	// A standby Worker is physically quiescent. Never display a sensitive
	// confirmation over a live session or presume a missing ACK is a drain.
	if !w.admission.TryLock() {
		return nil, manageipc.ErrBusy
	}
	check := func() error {
		s := w.gate.Snapshot()
		if w.activity != nil || s.State != executionDisabled || s.Session != "" || !a.workerReady(s, windows.DurationSinceBoot()) || !w.gate.Persisted() {
			return manageipc.ErrBusy
		}
		return nil
	}
	lease, err := a.store.Admit(check, check)
	if err != nil {
		w.admission.Unlock()
		return nil, err
	}
	a.activity.Add(1)
	return func() {
		if lease.Close() != nil {
			w.gate.Invalidate()
		}
		a.activity.Add(1)
		w.admission.Unlock()
	}, nil
}

func (a *workbenchAuthority) publish(ctx context.Context, t approvalTicket, id string) error {
	w := a.control
	d := w.writer.latest.Load()
	l := a.ledger.Load()
	if len(l.Records) >= 1024 || !manageipc.ValidID(id) || id != t.ID {
		return manageipc.ErrBusy
	}
	for _, r := range l.Records {
		if r.OperationID == id || r.Ticket.ID == t.ID {
			return manageipc.ErrOperationMismatch
		}
	}
	check := func() error {
		login, err := winservice.ActiveConsoleUser()
		s := w.gate.Snapshot()
		if err != nil || login != w.user || !principalLive(t.Requester) || !principalLive(t.Approver) || t.Requester.User != login.UserSID || t.Requester.Logon != login.LogonSID || t.Requester.Auth != login.AuthID ||
			t.Requester.Console != w.consoleEpoch || t.Requester.Session != login.SessionID || t.Approver.Session != login.SessionID || t.Approver.Console != w.consoleEpoch ||
			t.Diff.Generation != d.Current.Generation || t.Diff.Floor != d.Floor || t.Diff.Revision != l.Revision || t.Diff.Install != d.Current.InstallationID || t.Diff.Service != w.serviceEpoch || t.Diff.Worker != w.worker.WorkerEpoch ||
			!currentMatches(a.store, d.Current) || s.State != executionDisabled || s.Session != "" || !a.workerReady(s, windows.DurationSinceBoot()) ||
			w.writer.latest.Load() != d || a.ledger.Load() != l || !w.gate.Persisted() {
			return manageipc.ErrConflict
		}
		if ctx.Err() != nil || a.ctx.Err() != nil || !time.Now().Before(t.Expires) {
			return manageipc.ErrExpired
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	next := &workbenchLedger{Revision: l.Revision + 1, Records: append(slices.Clone(l.Records), approvalRecord{t, id})}
	data, err := json.Marshal(next, json.Deterministic(true))
	if err != nil || ctx.Err() != nil || !time.Now().Before(t.Expires) {
		return manageipc.ErrExpired
	}
	current, state, err := stageApprovedGeneration(a.store, d.Current, t, data)
	if err != nil {
		return err
	}
	a.writerMu.Lock()
	defer a.writerMu.Unlock()
	carried, err := commitApprovedGeneration(a.store, d, current, state, t, check)
	if err != nil {
		if errors.Is(err, managedstate.ErrRecovery) {
			w.gate.Invalidate()
		}
		return err
	}
	verified, err := loadWorkbenchLedger(a.store, current)
	if err != nil || verified.Revision != next.Revision || w.writer.latest.Load() != d {
		w.gate.Invalidate()
		return managedstate.ErrRecovery
	}
	a.public.Store(&state)
	w.writer.latest.Store(carried)
	a.ledger.Store(verified)
	a.activity.Add(1)
	return nil
}

func (a *workbenchAuthority) approvalStatus(p approvalPrincipal, id string) manageipc.Reply {
	if t, ok := a.guard.current(); ok && t.ID == id && p == t.Requester {
		return manageipc.Reply{Code: "ok", Phase: "approval-pending"}
	}
	for _, r := range slices.Backward(a.ledger.Load().Records) {
		if r.Ticket.ID == id && r.Ticket.Requester == p {
			return approvalReceipt(r.Ticket)
		}
	}
	return manageipc.Reply{Code: "result-unknown"}
}

func approvalReceipt(t approvalTicket) manageipc.Reply {
	return manageipc.Reply{Code: "ok", Phase: "committed", Committed: true, Applied: true, Generation: t.Diff.Generation + 1, Revision: t.Diff.Revision + 1}
}

func (a *workbenchAuthority) approvalReplay(p approvalPrincipal, cmd manageipc.Command) (manageipc.Reply, bool) {
	for _, entry := range slices.Backward(a.ledger.Load().Records) {
		if cmd.Request.OperationID != entry.OperationID {
			continue
		}
		t := entry.Ticket
		if p != t.Approver || cmd.Request.ServiceEpoch != t.Diff.Service {
			return manageipc.Reply{Code: "access-denied"}, true
		}
		q, ok := cmd.Body.(manageipc.Approval)
		if !ok || q.ApprovalID != t.ID || q.Digest != t.Digest || cmd.Request.IfRevision == nil || *cmd.Request.IfRevision != t.Diff.Revision {
			return manageipc.Reply{Code: "operation-mismatch"}, true
		}
		return approvalReceipt(t), true
	}
	return manageipc.Reply{}, false
}

// Fence first, then serialize persistence against a generation CAS. Neither
// the approval prompt nor the lifetime/admission locks block a restriction.
func (a *workbenchAuthority) restrict(c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	w := a.control
	scope := map[string]revocationScope{"policy.revoke": revokeControl, "policy.login.revoke": revokeLogin,
		"sharing.restrict": revokeSharing, "inbound.disconnect": revokeSession, "peers.revoke": revokePair, "peers.revoke-all": revokePair}[cmd.Request.Operation]
	if scope == 0 || cmd.Rule.Channel != manageipc.Emergency {
		return manageipc.Reply{Code: "access-denied"}
	}
	d := w.writer.latest.Load()
	actor := fmt.Sprintf("%s/%s/%d/%d/%d/%d", c.UserSID, c.LogonSID, c.AuthID, c.SessionID, c.PID, c.ProcessCreated)
	binding := manageipc.Binding{Caller: actor, Target: d.Current.InstallationID}
	attempt, prior, err := w.writer.replay.Begin(cmd, binding, d.Floor, time.Now())
	if prior != nil {
		return manageipc.Reply{Code: prior.Code, Generation: prior.Generation, Revision: prior.Revision, Committed: true}
	}
	if err != nil {
		if errors.Is(err, manageipc.ErrBusy) {
			_ = w.gate.Restrict(scope, nil)
		}
		return manageipc.Reply{Code: err.Error()}
	}
	r := manageipc.Reply{Code: "ok", Phase: "revoking"}
	err = w.gate.Restrict(scope, func(s ExecutionSnapshot) error {
		a.writerMu.Lock()
		defer a.writerMu.Unlock()
		r.Generation, r.Revision = w.writer.latest.Load().Current.Generation, s.GrantDenyFloor
		return w.writer.restrict(attempt, cmd, s, a.public.Load())
	})
	if err != nil {
		return manageipc.Reply{Code: "recovery-required", Phase: "revoking"}
	}
	s := w.gate.Snapshot()
	r.Committed = true
	r.Applied = s.WorkerEpoch == w.worker.WorkerEpoch && s.GrantDenyFloor == r.Revision && s.Receipts.Complete()
	if r.Applied {
		r.Phase = "disabled"
	}
	return r
}

func (a *workbenchAuthority) Authorize(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) (manageipc.Authorization, error) {
	w := a.control
	denied := manageipc.ErrAccessDenied
	var auth manageipc.Authorization
	// Reuse the authenticated C0 status check. The real operation is separately
	// checked below against the immutable registry and current target.
	switch cmd.Request.Operation {
	case "approval.inspect", "approval.commit":
		if ctx.Err() != nil || c.SessionID != w.user.SessionID || c.ConsoleEpoch != w.consoleEpoch || cmd.Request.ServiceEpoch != w.serviceEpoch || cmd.Rule.Channel != manageipc.Admin || !principalOf(c).Admin {
			return auth, denied
		}
		if cmd.Request.Operation == "approval.commit" {
			if prior, found := a.approvalReplay(principalOf(c), cmd); found {
				if prior.Code == "access-denied" {
					return auth, denied
				}
				auth.Caller, auth.State, auth.TargetVerified, auth.Approved = manageipc.CallerAdmin, manageipc.Ready, true, true
				return auth, cmd.Authorize(auth)
			}
		}
		t, ok := a.guard.current()
		if !ok || !principalLive(t.Requester) || w.gate.Snapshot().Scope != 0 || !w.gate.Persisted() {
			return auth, denied
		}
		auth.Caller, auth.State = manageipc.CallerAdmin, manageipc.Ready
		switch v := cmd.Body.(type) {
		case manageipc.Reference:
			auth.TargetVerified = v.ID == t.ID
		case manageipc.Approval:
			auth.TargetVerified = v.ApprovalID == t.ID && cmd.Request.OperationID == t.ID
			auth.Approved = principalOf(c) == t.Approver && t.Digest == v.Digest
		}
	case "approval.prepare", "operation.status", "peers.list", "inbound.list", "signal.get", "firewall.repair", "pair.begin", "pair.status", "pair.cancel", "pair.reset", "viewer.open", "viewer.close":
		q := cmd
		q.Request.Operation = "service.status"
		q.Rule, _ = manageipc.Lookup(manageipc.Control, manageipc.ToServer, q.Request.Operation)
		if cmd.Rule.Channel != manageipc.Control {
			return auth, denied
		}
		var err error
		if auth, err = a.serviceDispatch.Authorize(ctx, c, q); err != nil {
			return auth, err
		}
		if cmd.Rule.Caller == manageipc.CallerO && a.operator(c.UserSID) {
			auth.Caller = manageipc.CallerO
		}
		switch cmd.Request.Operation {
		case "viewer.open", "viewer.close":
			if !a.authorizeViewer(c, cmd) {
				return auth, denied
			}
			auth.TargetVerified, auth.Owner = true, true
		case "pair.begin", "pair.status", "pair.cancel", "pair.reset":
			if !a.pair.authorize(principalOf(c), cmd) || cmd.Request.Operation == "pair.status" && !a.operator(c.UserSID) {
				return auth, denied
			}
			auth.TargetVerified, auth.Owner = true, true
		}
		if v, ok := cmd.Body.(manageipc.Reference); ok && cmd.Request.Operation == "operation.status" {
			auth.Owner = a.approvalStatus(principalOf(c), v.ID).Code == "ok"
			auth.TargetVerified = auth.Owner
		}
	case "peers.revoke", "peers.revoke-all":
		q := cmd
		q.Request.Operation = "policy.revoke"
		q.Rule, _ = manageipc.Lookup(manageipc.Emergency, manageipc.ToServer, q.Request.Operation)
		if _, err := a.serviceDispatch.Authorize(ctx, c, q); err != nil || !a.operator(c.UserSID) {
			return auth, denied
		}
		target, ok := cmd.Body.(manageipc.PeerTarget)
		auth.Caller, auth.State = manageipc.CallerO, manageipc.Ready
		auth.TargetVerified = ok && matchesPairing(*a.public.Load(), target)
	default:
		return a.serviceDispatch.Authorize(ctx, c, cmd)
	}
	return auth, cmd.Authorize(auth)
}

func (a *workbenchAuthority) Execute(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	deny := manageipc.Reply{Code: "access-denied"}
	auth, err := a.Authorize(ctx, c, cmd)
	if err != nil {
		return deny
	}
	w := a.control
	p := principalOf(c)
	d := w.writer.latest.Load()
	r := manageipc.Reply{Code: "ok", Generation: d.Current.Generation, Revision: d.Floor, Phase: "management-ready"}
	switch cmd.Request.Operation {
	case "policy.revoke", "policy.login.revoke", "sharing.restrict", "inbound.disconnect", "peers.revoke", "peers.revoke-all":
		return a.restrict(c, cmd)
	case "viewer.open", "viewer.close":
		return a.viewerRequest(ctx, c, cmd)
	case "pair.begin", "pair.status", "pair.cancel", "pair.reset":
		return a.pair.execute(ctx, p, cmd)
	case "approval.prepare":
		diff, e := a.diff(cmd.Body.(manageipc.ApprovalRequest), p)
		if e != nil {
			return deny
		}
		t, e := a.guard.prepare(p, diff, a.pause)
		if e != nil {
			return manageipc.Reply{Code: "busy"}
		}
		r.Body.ApprovalID, r.Phase = t.ID, "approval-pending"
	case "approval.inspect":
		t, e := a.guard.inspect(cmd.Body.(manageipc.Reference).ID, p)
		if e != nil {
			return deny
		}
		r.Revision = t.Diff.Revision
		r.Body.ApprovalID, r.Body.Digest = t.ID, t.Digest
		r.Body.Page = []manageipc.Projection{{ID: t.Requester.User, Status: fmt.Sprintf("%s [%s] %s → %s", t.Diff.Operation, t.Diff.Target, t.Diff.Before, t.Diff.After), Revision: r.Revision}}
	case "approval.commit":
		if prior, found := a.approvalReplay(p, cmd); found {
			return prior
		}
		t, ok := a.guard.current()
		if !ok || cmd.Request.IfRevision == nil {
			return deny
		}
		target := t.Diff.Target
		if t.Diff.Operation == "operators.set" {
			target = "current-user"
		}
		diff, e := a.diff(manageipc.ApprovalRequest{Operation: t.Diff.Operation, Target: target}, t.Requester)
		if e != nil {
			return deny
		}
		e = a.guard.commit(cmd.Body.(manageipc.Approval), p, *cmd.Request.IfRevision, diff, func(ticket approvalTicket) error {
			if diff.Operation == "pair.confirm" {
				return a.pair.commit(t.Requester, target, func(peer rendezvous.PeerRecord) error {
					if peer.DeviceID != diff.PeerID || peer.PubKey != diff.PublicKey || peer.PairedAt != diff.PairedAt || peer.RevokedEpoch != diff.PeerEpoch || peer.IsRevoked() || peer.Role != rendezvous.RoleController {
						return manageipc.ErrConflict
					}
					return a.publish(ctx, ticket, cmd.Request.OperationID)
				})
			}
			return a.publish(ctx, ticket, cmd.Request.OperationID)
		})
		if e != nil {
			if errors.Is(e, managedstate.ErrRecovery) {
				return manageipc.Reply{Code: "recovery-required"}
			}
			return manageipc.Reply{Code: "conflict"}
		}
		return approvalReceipt(t)
	case "operation.status":
		return a.approvalStatus(p, cmd.Body.(manageipc.Reference).ID)
	case "service.status":
		r = a.serviceDispatch.Execute(ctx, c, cmd)
		if !a.workerReady(w.gate.Snapshot(), windows.DurationSinceBoot()) {
			r.Phase = "draining"
		}
		r.Body.Page = []manageipc.Projection{{ID: w.worker.WorkerEpoch, Status: r.Phase, Revision: d.Floor}}
		a.viewerStatus(c, &r)
	case "state.snapshot":
		r = a.serviceDispatch.Execute(ctx, c, cmd)
		if r.Code != "ok" {
			return r
		}
		s := w.gate.Snapshot()
		if !a.workerReady(s, windows.DurationSinceBoot()) {
			r.Phase = "draining"
			r.Body.Page[0].Status = "disabled"
		}
		r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: w.worker.WorkerEpoch, Status: "worker", Revision: r.Revision})
		if s.Session != "" {
			r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: s.Session, Status: "active", Revision: s.GrantRevision})
		}
	case "maintenance.status":
		r = a.serviceDispatch.Execute(ctx, c, cmd)
		status := "busy"
		if auth.State == manageipc.Ready && w.admission.TryLock() {
			s := w.gate.Snapshot()
			if s.State == executionDisabled && s.Session == "" && w.activity == nil && a.workerReady(s, windows.DurationSinceBoot()) {
				status = "idle"
				r.Committed, r.Applied, r.RuntimeReady = true, true, true
			}
			r.Body.Page = []manageipc.Projection{{ID: d.Current.InstallationID, Status: status, Revision: a.activity.Load()}}
			w.admission.Unlock()
		}
	case "inbound.list":
		if s := w.gate.Snapshot(); s.Session != "" {
			r.Body.Page = []manageipc.Projection{{ID: s.Session, Status: "active", Revision: s.GrantRevision}}
		}
	case "peers.list":
		return a.peers(d, cmd.Body.(manageipc.Page))
	case "firewall.repair":
		// The authenticated operator cannot supply a path or rule. Re-pin the
		// installed client image for the duration of this fixed repair.
		h, err := pinImage(a.client)
		if err != nil {
			return deny
		}
		defer windows.CloseHandle(h)
		if ctx.Err() != nil || withFirewallStore(func(store firewallStore) error {
			return setupFirewallWithStore(store, filepath.Dir(a.client.Path))
		}) != nil {
			return manageipc.Reply{Code: "unavailable"}
		}
	case "signal.get":
		r.Phase = "managed"
	default:
		return a.serviceDispatch.Execute(ctx, c, cmd)
	}
	return r
}

func (a *workbenchAuthority) peers(d *denyJournal, page manageipc.Page) manageipc.Reply {
	state := a.public.Load()
	r := manageipc.Reply{Code: "ok", Generation: d.Current.Generation, Revision: d.Floor}
	var ids []string
	for id, p := range state.Peers.Peers {
		h, ok := state.History.History[id]
		if ok && !h.ReviewRequired && !h.Deleted && h.RevokedEpoch == p.RevokedEpoch && p.Role == rendezvous.RoleHost && !p.Revoked && !d.BlockedPeers[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		if page.Cursor != "" {
			if id[:32] == page.Cursor {
				page.Cursor = ""
			}
			continue
		}
		p := state.Peers.Peers[id]
		allowed := false
		pub := rendezvous.PeerRecord{DeviceID: id, Role: p.Role, PubKey: p.PubKey, PairedAt: p.PairedAt, Label: p.Label, Revoked: &allowed, RevokedEpoch: p.RevokedEpoch}
		data, err := json.Marshal(pub)
		if err != nil || len(data) > 2048 {
			return manageipc.Reply{Code: "unavailable"}
		}
		if len(r.Body.Page) == 8 {
			r.Body.Next = r.Body.Page[7].ID[:32]
			break
		}
		r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: id, Status: string(data), Revision: state.Peers.Revision})
	}
	if page.Cursor != "" {
		return manageipc.Reply{Code: "conflict"}
	}
	return r
}

// Viewer Worker endpoint.

// A grant is carried only by the authenticated Worker's state.snapshot.
// In particular the token never appears in a projection, log or receipt.
type managedViewGrant struct {
	ID, Host            string
	Owner               approvalPrincipal
	Parent              uint32
	Current             managedstate.CurrentGeneration
	Floor, PairRevision uint64 `json:",string"`
	ReadOnly            bool
	BlockSharing        bool
	Expires             time.Time
}

type managedViewFrame struct {
	ExecutionSnapshot
	Viewer       *managedViewGrant `json:"viewer,omitempty"`
	TicketHandle uint64            `json:"viewer_ticket_handle,string,omitempty"`
	Stop         bool              `json:"viewer_stop,omitempty"`
}

type managedServiceViewers struct {
	active atomic.Pointer[managedServiceViewer]
}

type managedServiceViewer struct {
	grant                                             managedViewGrant
	writeHandle                                       atomic.Uint64
	published, connected, closing, released, terminal atomic.Bool
	done                                              chan struct{}
	closeFailed                                       bool // protected by w.admission
}

func (a *workbenchAuthority) viewerAllowed(q manageipc.ViewerTarget) bool {
	w := a.control
	d := w.writer.latest.Load()
	state := a.public.Load()
	p, paired := state.Peers.Peers[q.Host]
	h, found := state.History.History[q.Host]
	return q.Kind == "video" && (q.CapabilityHash == viewerCapabilityHash(false) || q.CapabilityHash == viewerCapabilityHash(true)) &&
		paired && found && p.Role == rendezvous.RoleHost && p.DeviceID == q.Host && h.DeviceID == q.Host && !p.Revoked &&
		!h.ReviewRequired && !h.Deleted && h.RevokedEpoch == p.RevokedEpoch && !d.BlockedPeers[q.Host]
}

func (a *workbenchAuthority) authorizeViewer(c winmanage.Caller, cmd manageipc.Command) bool {
	switch v := cmd.Body.(type) {
	case manageipc.ViewerTarget:
		return cmd.Request.Operation == "viewer.open" && a.operator(c.UserSID) && a.viewerAllowed(v)
	case manageipc.Reference:
		l := a.viewers.active.Load()
		return cmd.Request.Operation == "viewer.close" && l != nil && v.ID == l.grant.ID && principalOf(c) == l.grant.Owner
	}
	return false
}

func (a *workbenchAuthority) viewerRequest(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	w := a.control
	denied := manageipc.Reply{Code: "access-denied"}
	busy := manageipc.Reply{Code: "busy"}
	if ctx.Err() != nil || !a.authorizeViewer(c, cmd) {
		return denied
	}
	if cmd.Request.Operation == "viewer.close" {
		l := a.viewers.active.Load()
		if l == nil || l.grant.ID != cmd.Body.(manageipc.Reference).ID || l.grant.Owner != principalOf(c) {
			return denied
		}
		l.released.Store(true)
		l.closing.Store(true)
		select {
		case <-ctx.Done():
			return manageipc.Reply{Code: "result-unknown"}
		case <-l.done:
			return manageipc.Reply{Code: "ok"}
		}
	}
	if !w.admission.TryLock() {
		return busy
	}
	locked := true
	defer func() {
		if locked {
			w.admission.Unlock()
		}
	}()
	q := cmd.Body.(manageipc.ViewerTarget)
	d := w.writer.latest.Load()
	if w.activity != nil || a.viewers.active.Load() != nil {
		return busy
	}
	l := &managedServiceViewer{grant: managedViewGrant{ID: manageipc.NewID(), Host: q.Host, Owner: principalOf(c), Parent: c.ParentPID,
		Current: d.Current, Floor: d.Floor, PairRevision: a.public.Load().Peers.Revision, ReadOnly: q.CapabilityHash == viewerCapabilityHash(true),
		BlockSharing: d.BlockSharing, Expires: time.Now().Add(10 * time.Second)}, done: make(chan struct{})}
	check := func() error {
		s := w.gate.Snapshot()
		login, err := winservice.ActiveConsoleUser()
		if err != nil || login != w.user || ctx.Err() != nil || !l.grant.Owner.valid() || !principalLive(l.grant.Owner) ||
			!a.authorizeViewer(c, cmd) || d != w.writer.latest.Load() || !currentMatches(a.store, d.Current) ||
			s.State != executionDisabled || s.Session != "" || !a.workerReady(s, windows.DurationSinceBoot()) ||
			s.GrantDenyFloor != d.Floor || !w.gate.Persisted() {
			return manageipc.ErrAccessDenied
		}
		return nil
	}
	// Register while both bytes are held. Publish the ticket only after S1
	// has been released successfully and the generation is checked again.
	lease, err := a.store.Admit(check, func() error {
		if err := check(); err != nil {
			return err
		}
		if !a.viewers.active.CompareAndSwap(nil, l) {
			return manageipc.ErrBusy
		}
		a.activity.Add(1)
		return nil
	})
	if err != nil {
		if a.viewers.active.CompareAndSwap(l, nil) {
			a.activity.Add(1)
		}
		return busy
	}
	w.activity = lease
	handle, receive, closePipe, err := createViewerTicketPipe(ctx, w.worker)
	if err != nil {
		if lease.Close() != nil {
			w.gate.Invalidate()
			return denied
		}
		w.activity = nil
		a.viewers.active.CompareAndSwap(l, nil)
		a.activity.Add(1)
		return denied
	}
	defer closePipe()
	l.writeHandle.Store(handle)
	l.published.Store(true)
	locked = false
	w.admission.Unlock()
	// The Worker owns the only write end. Never wait for a pipe, the
	// Worker or an acknowledgement under admission or a model mutex.
	ticket, err := receive()
	if err != nil || !manageipc.ValidNonce(ticket) || check() != nil || l.closing.Load() ||
		a.viewers.active.Load() != l || !time.Now().Before(l.grant.Expires) {
		l.closing.Store(true)
		l.released.Store(true)
		return denied
	}
	r := manageipc.Reply{Code: "ok", Revision: d.Floor, Generation: d.Current.Generation}
	r.Body.RouteID, r.Body.RouteToken = l.grant.ID, ticket
	r.Body.Page = []manageipc.Projection{{ID: w.worker.WorkerEpoch, Status: strconv.FormatUint(uint64(w.worker.PID), 10), Revision: w.worker.ProcessCreated}}
	return r
}

func (a *workbenchAuthority) viewerStatus(c winmanage.Caller, r *manageipc.Reply) {
	l := a.viewers.active.Load()
	s := a.control.gate.Snapshot()
	if l != nil && l.grant.Owner == principalOf(c) && !l.closing.Load() && !l.terminal.Load() &&
		s.State == executionDisabled && a.workerReady(s, windows.DurationSinceBoot()) && s.GrantDenyFloor == l.grant.Floor && a.operator(c.UserSID) {
		r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: l.grant.ID, Status: "viewer", Revision: l.grant.Floor})
	}
}

// A denied query cannot prove process exit. Only an absent or reused PID,
// or a signaled process handle, can replace the owner's terminal receipt.
func viewerOwnerExited(p approvalPrincipal) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, p.PID)
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var start, end, k, u windows.Filetime
	if windows.GetProcessTimes(h, &start, &end, &k, &u) != nil {
		return false
	}
	if p.Created != uint64(start.HighDateTime)<<32|uint64(start.LowDateTime) {
		return true
	}
	status, err := windows.WaitForSingleObject(h, 0)
	return err == nil && status == windows.WAIT_OBJECT_0
}

// Never perform process or disk I/O on the heartbeat goroutine. EOF only
// fences the route. Release S0 after the sender AND Worker have drained.
func (a *workbenchAuthority) watchViewer() {
	l := a.viewers.active.Load()
	if l == nil {
		return
	}
	w := a.control
	d := w.writer.latest.Load()
	if !principalLive(l.grant.Owner) {
		if viewerOwnerExited(l.grant.Owner) {
			l.released.Store(true)
		}
		l.closing.Store(true)
	}
	if d.Current != l.grant.Current || d.Floor != l.grant.Floor || !a.operator(l.grant.Owner.User) ||
		!time.Now().Before(l.grant.Expires) && !l.connected.Load() || !w.gate.Persisted() {
		l.closing.Store(true)
	}
	if !l.terminal.Load() || !l.released.Load() || !w.admission.TryLock() {
		return
	}
	defer w.admission.Unlock()
	if a.viewers.active.Load() != l || l.closeFailed {
		return
	}
	if w.activity == nil || w.activity.Close() != nil {
		l.closeFailed = true
		w.gate.Invalidate()
		return
	}
	w.activity = nil
	a.viewers.active.Store(nil)
	a.activity.Add(1)
	close(l.done)
}

func (a *workbenchAuthority) controlViewPump(ctx context.Context, c *winmanage.Conn) {
	w := a.control
	defer w.gate.Invalidate()
	defer a.acked.Store(nil)
	// Heartbeats run independently of the policy writer. Cancellation of an
	// in-flight frame tears down the pipe and the worker fences on EOF.
	_ = w.issuer.Heartbeats(ctx, func(sendCtx context.Context, lease winservice.WorkerLease) error {
		s, ok := w.gate.heartbeat(lease)
		if !ok {
			return winservice.ErrLeaseStopped
		}
		frameData := managedViewFrame{ExecutionSnapshot: s}
		l := a.viewers.active.Load()
		if l != nil && l.published.Load() {
			if l.grant.Floor != s.GrantDenyFloor || s.State != executionDisabled || s.Scope != 0 || s.Session != "" {
				l.closing.Store(true)
			}
			frameData.Viewer = &l.grant
			frameData.Stop = l.closing.Load()
			frameData.TicketHandle = l.writeHandle.Swap(0)
		}
		raw, err := json.Marshal(frameData)
		if err != nil {
			return err
		}
		var index uint32
		frame := manageipc.Snapshot{Lease: manageipc.Lease{GrantRevision: &s.GrantRevision, DenyRevision: &s.GrantDenyFloor},
			SnapshotID: manageipc.NewID(), Index: &index, Count: 1, Data: raw}
		body, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		sendCtx, cancel := context.WithTimeout(sendCtx, lease.Deadline-windows.DurationSinceBoot())
		defer cancel()
		ack, err := c.Invoke(sendCtx, manageipc.Request{Operation: "state.snapshot", Body: body})
		if err != nil || ack.Code != "ok" || ack.Phase != frame.SnapshotID || ack.Revision != s.GrantDenyFloor {
			return winmanage.ErrIdentity
		}
		if frameData.Viewer != nil {
			if len(ack.Body.Page) != 1 || ack.Body.Page[0].ID != l.grant.ID || ack.Body.Page[0].Revision != s.GrantDenyFloor {
				return winmanage.ErrIdentity
			}
			switch ack.Body.Page[0].Status {
			case "connected":
				l.connected.Store(true)
			case "pending", "draining":
			case "unused", "drained":
				l.closing.Store(true)
				if ack.Body.Page[0].Status == "unused" && !l.connected.Load() && !time.Now().Before(l.grant.Expires) {
					l.released.Store(true)
				}
				l.terminal.Store(true)
			default:
				return winmanage.ErrIdentity
			}
		}
		a.acked.Store(&lease)
		return nil
	})
	s := w.gate.Snapshot()
	if s.Scope == 0 || s.Session == "" || ctx.Err() != nil {
		return
	}
	body, err := json.Marshal(manageipc.Lease{GrantRevision: &s.GrantRevision, DenyRevision: &s.GrantDenyFloor})
	if err != nil {
		return
	}
	ack, err := c.Invoke(ctx, manageipc.Request{Operation: "worker.restrict", OperationID: manageipc.NewID(), TargetSession: s.Session, Body: body})
	if err == nil && ack.Code == "ok" && ack.Revision == s.GrantDenyFloor {
		for _, r := range ack.Body.Page {
			if r.ID == s.Session && r.Revision == s.GrantDenyFloor {
				w.gate.Acknowledge(s.WorkerEpoch, r.Revision, ReleaseReceipts{
					InputNeutral: r.Status == "input-neutral", LockKeysRestored: r.Status == "lock-keys-restored",
					AgentsExited: r.Status == "agents-exited", CheckpointsPaused: r.Status == "checkpoints-paused",
					AudioDone: r.Status == "audio-done", DisplayReadback: r.Status == "display-readback",
				})
			}
		}
	}
}

func runManagedViewWorker(ctx context.Context, loc installationLocator, args []string) (result error) {
	const prefix = `Global\LandRemote-WorkerStop-`
	if len(args) != 7 || args[0] != "managed-worker" || args[1] != "--service-epoch" || args[3] != "--worker-epoch" ||
		!manageipc.ValidID(args[2]) || !manageipc.ValidID(args[4]) || args[5] != "--stop-event" ||
		!strings.HasPrefix(args[6], prefix) || !manageipc.ValidID(args[6][len(prefix):]) {
		return winmanage.ErrIdentity
	}
	id := windows.WTSGetActiveConsoleSessionId()
	if id == 0 || id == ^uint32(0) || !isSystemSession(id) {
		return winmanage.ErrIdentity
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop, err := winservice.WatchStopEvent(args[6], cancel)
	if err != nil {
		return err
	}
	defer stop()
	login, err := winservice.ActiveConsoleUser()
	if err != nil || login.SessionID != id {
		// The login changed while this idle process was being started.
		return nil
	}
	var console winmanage.Console
	console.Update(login)
	defer console.Invalidate()
	server, err := managerBinding(loc)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	cfg := winmanage.ClientConfig{Endpoint: winmanage.Endpoint{Channel: manageipc.Worker, InstallationID: loc.ID, InstanceID: args[4]},
		Console: &console, ServiceName: defaultServiceName, Server: server, ServiceEpoch: args[2], WorkerEpoch: args[4], Persistent: true}
	dialCtx, finish := context.WithTimeout(ctx, 15*time.Second)
	defer finish()
	var conn *winmanage.Conn
	for {
		conn, err = winmanage.Dial(dialCtx, cfg)
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			break
		}
		select {
		case <-dialCtx.Done():
			if ctx.Err() != nil {
				return nil
			}
			return dialCtx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer conn.Close()
	h := &workerEndpoint{service: args[2], epoch: args[4], userSID: login.UserSID, gate: newRevocationBarrier(0, windows.DurationSinceBoot, nil, nil)}
	if !h.gate.BindWorker(h.service, h.epoch) {
		return winmanage.ErrIdentity
	}
	defer h.gate.Invalidate()
	endpoint := &managedWorkerEndpoint{workerEndpoint: h, ctx: ctx, loc: loc, console: &console, login: login}
	defer func() {
		if endpoint.live != nil {
			endpoint.live.cancel()
			<-endpoint.live.done
			// An unexpected supervisor loss cannot stand in for a receipt.
			result = winservice.ErrRunState
		}
	}()
	for ctx.Err() == nil {
		current, err := winservice.ActiveConsoleUser()
		if err != nil || current != login {
			h.gate.Invalidate()
			if h.gate.Snapshot().Session == "" {
				return nil
			}
			return winmanage.ErrIdentity
		}
		window := winservice.WorkerLeaseMaxAge
		if h.last.WorkerEpoch != "" {
			window = h.last.Deadline - windows.DurationSinceBoot()
		}
		turn, done := context.WithTimeout(ctx, window)
		err = conn.Handle(turn, endpoint)
		done()
		if err != nil {
			h.gate.Invalidate()
			if ctx.Err() != nil || h.gate.Snapshot().Session == "" {
				return nil
			}
			return err
		}
	}
	return nil
}

// The control endpoint is single-threaded. View I/O, signing, storage and
// listener drain run independently of the boot-clock lease renewal.
type managedWorkerEndpoint struct {
	*workerEndpoint
	ctx     context.Context
	loc     installationLocator
	console *winmanage.Console
	login   winmanage.ConsoleUser
	live    *managedWorkerViewer
}

type managedWorkerViewer struct {
	grant     managedViewGrant
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	connected atomic.Bool
	clean     bool // read after done
}

func (h *managedWorkerEndpoint) Execute(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	deny := manageipc.Reply{Code: "access-denied"}
	if _, err := h.Authorize(ctx, c, cmd); err != nil {
		return deny
	}
	snapshot, ok := cmd.Body.(manageipc.Snapshot)
	if !ok {
		if h.live != nil {
			h.live.cancel()
		}
		return h.workerEndpoint.Execute(ctx, c, cmd)
	}
	var f managedViewFrame
	if json.Unmarshal(snapshot.Data, &f, json.RejectUnknownMembers(true)) != nil {
		return deny
	}
	// A fresh return handle is accepted only from the authenticated,
	// sequenced supervisor snapshot, and consumed exactly once.
	handle := f.TicketHandle
	defer func() {
		if handle != 0 {
			_ = deliverViewerTicket(handle, "")
		}
	}()
	raw, err := json.Marshal(f.ExecutionSnapshot)
	if err != nil {
		return deny
	}
	snapshot.Data = raw
	cmd.Body = snapshot
	r := h.workerEndpoint.Execute(ctx, c, cmd)
	if r.Code != "ok" {
		return r
	}
	if l := h.live; l != nil && (f.Viewer == nil || *f.Viewer != l.grant) {
		select {
		case <-l.done:
			if !l.clean {
				return deny
			}
			h.live = nil
		default:
			l.cancel()
			return deny
		}
	}
	if f.Viewer == nil {
		if handle != 0 || f.Stop {
			return deny
		}
		return r
	}
	g := *f.Viewer
	p := g.Owner
	if !manageipc.ValidID(g.ID) || !cacheHex(g.Host, 64) || !p.valid() || p.Admin || p.User != h.login.UserSID ||
		p.Auth != h.login.AuthID || p.Logon != h.login.LogonSID || p.Session != h.login.SessionID ||
		g.Current.InstallationID != h.loc.ID || g.Current.Generation == 0 || g.PairRevision == 0 ||
		!f.Stop && (g.Floor != f.GrantDenyFloor || f.State != executionDisabled || f.Scope != 0 || f.Session != "") {
		return deny
	}
	if h.live == nil {
		if handle == 0 {
			return deny
		}
		l := &managedWorkerViewer{grant: g, done: make(chan struct{})}
		l.ctx, l.cancel = context.WithCancel(h.ctx)
		h.live = l
		if f.Stop {
			l.cancel()
			l.clean = true
			close(l.done)
		} else {
			go h.serveView(l, handle)
			handle = 0
		}
	} else if handle != 0 {
		return deny
	}
	l := h.live
	status := "pending"
	if l.connected.Load() {
		status = "connected"
	}
	if f.Stop || !l.connected.Load() && !time.Now().Before(g.Expires) {
		l.cancel()
		status = "draining"
	}
	select {
	case <-l.done:
		if !l.clean {
			return deny
		}
		status = "unused"
		if l.connected.Load() {
			status = "drained"
		}
	default:
	}
	r.Body.Page = []manageipc.Projection{{ID: g.ID, Revision: r.Revision, Status: status}}
	return r
}

func (h *managedWorkerEndpoint) viewLive(l *managedWorkerViewer) bool {
	s := h.gate.Snapshot()
	return l.ctx.Err() == nil && s.Scope == 0 && s.Session == "" && s.State == executionDisabled &&
		s.GrantDenyFloor == l.grant.Floor && s.ServiceEpoch == h.service && s.WorkerEpoch == h.epoch &&
		s.Lease.ValidAt(windows.DurationSinceBoot())
}

func (h *managedWorkerEndpoint) serveView(l *managedWorkerViewer, handle uint64) {
	defer close(l.done)
	defer l.cancel()
	defer func() {
		if handle != 0 {
			_ = deliverViewerTicket(handle, "")
		}
	}()
	l.clean = true
	g := l.grant
	p := g.Owner
	endpoint := winmanage.Endpoint{Channel: manageipc.View, InstallationID: h.loc.ID, InstanceID: g.ID}
	binding := winmanage.Binding{Class: winmanage.ViewerProcess, InstallationID: h.loc.ID, PID: p.PID, ParentPID: g.Parent,
		SessionID: p.Session, ProcessCreated: p.Created, Image: h.loc.Client}
	if !h.viewLive(l) || !principalLive(p) || allowWorkerIdentityQuery() != nil {
		return
	}
	route, token, err := winmanage.NewRoute(endpoint, h.epoch, binding, g.Expires)
	if err != nil {
		return
	}
	err = deliverViewerTicket(handle, token)
	handle = 0
	if err != nil {
		return
	}
	cfg := winmanage.ServerConfig{Endpoint: endpoint, Route: route, Console: h.console, ServiceEpoch: h.service, WorkerEpoch: h.epoch, Persistent: true}
	cfg.Resolve = func(ctx context.Context, c winmanage.Caller) (winmanage.Binding, error) {
		login, e := winservice.ActiveConsoleUser()
		if e != nil || login != h.login || ctx.Err() != nil || !h.viewLive(l) ||
			c.PID != p.PID || c.ParentPID != g.Parent || c.ProcessCreated != p.Created ||
			c.UserSID != p.User || c.LogonSID != p.Logon || c.AuthID != p.Auth || c.SessionID != p.Session {
			return winmanage.Binding{}, winmanage.ErrIdentity
		}
		return binding, nil
	}
	var server winmanage.Server
	_ = server.Serve(l.ctx, cfg, func(ctx context.Context, c *winmanage.Conn) {
		defer l.cancel()
		l.connected.Store(true)
		l.clean = h.runViewer(ctx, l, c)
	})
}

type managedViewHandler struct {
	h      *managedWorkerEndpoint
	l      *managedWorkerViewer
	signal *trustedViewSignaling
}

func (v *managedViewHandler) Authorize(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) (manageipc.Authorization, error) {
	p := v.l.grant.Owner
	a := manageipc.Authorization{Caller: manageipc.CallerViewer, State: manageipc.Ready}
	if ctx.Err() != nil || c.ProcessClass != winmanage.ViewerProcess || cmd.Rule.Channel != manageipc.View || cmd.Rule.Direction != manageipc.ToServer ||
		cmd.Request.WorkerEpoch != v.h.epoch || cmd.Request.ServiceEpoch != v.h.service || c.PID != p.PID || c.ProcessCreated != p.Created ||
		c.UserSID != p.User || c.LogonSID != p.Logon || c.AuthID != p.Auth || c.SessionID != p.Session || !v.h.viewLive(v.l) {
		return a, manageipc.ErrAccessDenied
	}
	a.TargetVerified = true // winmanage also checks the typed RouteID against its authenticated endpoint.
	return a, cmd.Authorize(a)
}

func (v *managedViewHandler) Execute(ctx context.Context, c winmanage.Caller, cmd manageipc.Command) manageipc.Reply {
	if _, err := v.Authorize(ctx, c, cmd); err != nil {
		return manageipc.Reply{Code: "access-denied"}
	}
	r, err := v.signal.execute(ctx, cmd)
	if err != nil {
		v.l.cancel()
		return manageipc.Reply{Code: "access-denied"}
	}
	return r
}

// Only the authenticated SYSTEM Worker may resolve protected material. Its
// additional S0 covers the signaling client and any pending synchronous I/O.
func (h *managedWorkerEndpoint) runViewer(ctx context.Context, l *managedWorkerViewer, c *winmanage.Conn) (clean bool) {
	clean = true
	store, err := openMachineStore(h.loc)
	if err != nil {
		return
	}
	defer func() {
		if store.Close() != nil {
			clean = false
		}
	}()
	g := l.grant
	check := func() error {
		if !h.viewLive(l) || ctx.Err() != nil || !currentMatches(store, g.Current) {
			return manageipc.ErrAccessDenied
		}
		raw, err := store.ReadTransaction(denialID(h.loc.ID))
		if err != nil {
			return err
		}
		defer clear(raw)
		var d denyJournal
		if json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)) != nil || d.Current != g.Current || d.Floor != g.Floor || d.BlockSharing != g.BlockSharing ||
			d.Pending != "" || d.PendingScope != 0 || d.BlockedPeers == nil || d.BlockedPeers[g.Host] {
			return manageipc.ErrAccessDenied
		}
		return nil
	}
	lease, err := store.Admit(check, check)
	if err != nil {
		return
	}
	defer func() {
		if lease.Close() != nil {
			clean = false
		}
	}()
	cur, state, err := loadManagedState(store, h.loc.ID)
	defer clear(state.Identity)
	defer clear(state.Signal)
	if err != nil || cur != g.Current || state.Peers.Revision != g.PairRevision {
		return
	}
	peer, ok := state.Peers.Peers[g.Host]
	history, found := state.History.History[g.Host]
	if !ok || !found || peer.Role != rendezvous.RoleHost || peer.Revoked || history.Deleted || history.ReviewRequired ||
		history.RevokedEpoch != peer.RevokedEpoch {
		return
	}
	key, err := (rendezvous.PeerRecord{DeviceID: peer.DeviceID, PubKey: peer.PubKey}).PublicKey()
	if err != nil {
		return
	}
	id, err := rendezvous.DecodeStoredIdentity(state.Identity)
	if err != nil {
		return
	}
	defer clear(id.Private)
	profiles, err := managedProfiles(state.Signal)
	if err != nil {
		return
	}
	s := &trustedViewSignaling{id: id, host: g.Host, key: key, route: g.ID, readOnly: g.ReadOnly, guard: rendezvous.NewReplayGuard(), profile: peerProfile(profiles, g.Host),
		check: check, blockSharing: g.BlockSharing, reconnect: func() error { return lease.TryReconnect(check) }}
	if s.open(ctx) != nil {
		return
	}
	defer s.close()
	s.listen(ctx, l.cancel)
	v := &managedViewHandler{h: h, l: l, signal: s}
	for h.viewLive(l) && !s.ended && c.Handle(ctx, v) == nil {
	}
	return
}
