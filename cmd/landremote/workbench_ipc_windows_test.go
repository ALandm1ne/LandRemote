//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
	"landremote/internal/winclipboard"
	"landremote/internal/winservice"
)

func TestManagedWorkerReadyRequiresAckAndFreshAdmission(t *testing.T) {
	a := newWorkbenchAuthority(&workerControl{}, nil)
	before := a.activity.Load()
	service, worker := manageipc.NewID(), manageipc.NewID()
	lease := winservice.WorkerLease{ServiceEpoch: service, WorkerEpoch: worker, IssuedAt: time.Second, Deadline: 2 * time.Second}
	s := ExecutionSnapshot{ServiceEpoch: service, WorkerEpoch: worker, Lease: lease}
	now := time.Second + winservice.WorkerLeaseInterval
	if a.workerReady(s, now) {
		t.Fatal("unacknowledged standby was reported ready")
	}
	a.acked.Store(&lease)
	s.Lease.IssuedAt, s.Lease.Deadline = now, now+time.Second
	if !a.workerReady(s, now) || a.workerReady(s, lease.Deadline) {
		t.Fatal("an in-flight heartbeat changed the acknowledged deadline")
	}
	s.WorkerEpoch = manageipc.NewID()
	s.Lease.WorkerEpoch = s.WorkerEpoch
	if a.workerReady(s, now) {
		t.Fatal("an ACK survived a Worker epoch change")
	}
	next := newWorkbenchAuthority(&workerControl{}, nil)
	if next.activity.Load() <= before || next.workerReady(s, now) {
		t.Fatal("Worker restart revived an idle maintenance permit")
	}
}

func TestManagedViewerTicketPipe(t *testing.T) {
	var created, end, k, u windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &end, &k, &u); err != nil {
		t.Fatal(err)
	}
	worker := winservice.WorkerExitOutcome{WorkerEpoch: manageipc.NewID(), PID: windows.GetCurrentProcessId(), ProcessCreated: uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)}
	reused := worker
	reused.ProcessCreated++
	if _, _, closePipe, err := createViewerTicketPipe(t.Context(), reused); err == nil {
		closePipe()
		t.Fatal("reused worker PID accepted")
	}
	for _, name := range []string{"delivered", "cancel", "reject"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			handle, receive, closePipe, err := createViewerTicketPipe(ctx, worker)
			if err != nil {
				t.Fatal(err)
			}
			defer closePipe()
			ticket := manageipc.NewNonce()
			switch name {
			case "cancel":
				cancel()
				if _, err := receive(); err == nil {
					t.Fatal("cancelled delivery accepted")
				}
				_ = deliverViewerTicket(handle, "")
			case "reject":
				if deliverViewerTicket(handle, "untrusted") == nil {
					t.Fatal("invalid nonce written")
				}
				if _, err := receive(); err == nil {
					t.Fatal("rejection treated as a ticket")
				}
			default:
				if err := deliverViewerTicket(handle, ticket); err != nil {
					t.Fatal(err)
				}
				got, err := receive()
				if err != nil || got != ticket {
					t.Fatal("ticket delivery failed", err)
				}
				if _, err := receive(); err == nil {
					t.Fatal("ticket replayed")
				}
			}
		})
	}
}

func TestMaintenanceClipboardAgentProcessExit(t *testing.T) {
	const child = "LANDREMOTE_TEST_CLIPBOARD_EXIT"
	if os.Getenv(child) == "1" {
		// Model an agent that stays alive until the parent closes the pipe.
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	for _, tc := range []struct {
		name     string
		grace    time.Duration
		exitCode int
	}{{"normal", 5 * time.Second, 0}, {"stuck", 25 * time.Millisecond, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceClipboardAgentProcessExit$")
			cmd.Env = append(os.Environ(), child+"=1")
			pipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = pipe.Close()
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			pid := uint32(cmd.Process.Pid)
			observer, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(observer)
			process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			if tc.exitCode == 0 {
				_ = pipe.Close()
			}
			if err := waitClipboardAgentExit(process, tc.grace); err != nil {
				t.Fatal(err)
			}
			if id, _ := windows.GetProcessId(process); id == pid {
				_ = windows.CloseHandle(process)
				t.Error("retained child handle")
			}
			if status, err := windows.WaitForSingleObject(observer, 0); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatal("returned before process exit", status, err)
			}
			_ = cmd.Wait()
			if got := cmd.ProcessState.ExitCode(); got != tc.exitCode {
				t.Fatalf("exit code %d, want %d", got, tc.exitCode)
			}
		})
	}
}

func TestMaintenanceClipboardProxyWaitsForExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx, exitErr := trackClipboardAgentExits(ctx)
	p, _ := agentPair(t)
	waiting, resume := make(chan struct{}), make(chan struct{})
	proxy := &agentProxy{agentPipe: p, ctx: ctx, done: make(chan struct{}), waitExit: func() error {
		close(waiting)
		select {
		case <-resume:
		case <-ctx.Done():
		}
		return errAgentExit
	}}
	go proxy.receive(winclipboard.Options{}, false, nil)
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- proxy.Close() }()
	}
	simAwait(t, ctx, waiting)
	select {
	case <-proxy.Done():
		t.Fatal("Done signaled before process wait completed")
	case <-closed:
		t.Fatal("Close returned before process wait completed")
	default:
	}
	close(resume)
	for range 2 {
		if err := simAwait(t, ctx, closed); !errors.Is(err, errAgentExit) {
			t.Fatal("missing exit failure", err)
		}
	}
	_ = recordClipboardAgentExit(ctx, nil)
	if !errors.Is(exitErr(), errAgentExit) {
		t.Fatal("a later successful exit masked the unverified child")
	}
}

type workbenchTestSignal struct {
	*testSignal
	send func(string, rendezvous.Envelope) error
}

func (s *workbenchTestSignal) SendRelay(to string, e rendezvous.Envelope) error {
	if s.send != nil {
		return s.send(to, e)
	}
	return s.testSignal.SendRelay(to, e)
}

type workbenchFixture struct {
	dir    string
	r      *residentRun
	peer   *rendezvous.Identity
	signal *workbenchTestSignal
	dial   workbenchDialer
}

func testPipeUser(windows.Handle) bool { return true }
func newWorkbenchFixture(t *testing.T) *workbenchFixture {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store := openPeerStore(dir)
	if err = store.Upsert(rendezvous.PeerRecord{DeviceID: peer.DeviceID, PubKey: base64.StdEncoding.EncodeToString(peer.Public), Role: rendezvous.RoleHost, Label: "paired"}); err != nil {
		t.Fatal(err)
	}
	signal := &workbenchTestSignal{testSignal: newTestSignal()}
	router := newSignalRouter(ctx, signal)
	go router.Run(ctx)
	d := newHostDaemon(id, store, router.host)
	d.status.Busy = true
	d.status.SessionState = hostOrdinaryDesktop
	d.observedAt = time.Now()
	tr := newPeerStatusTracker(id, store, router.status)
	tr.rows[peer.DeviceID] = PeerStatus{ID: peer.DeviceID, Label: "paired", PresenceKnown: true, Online: true, expires: time.Now().Add(time.Minute), HostStatusPayload: rendezvous.HostStatusPayload{UpdatedAt: 1, Ready: true, SessionState: hostOrdinaryDesktop}}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ack := <-tr.reloadRequest:
				tr.mu.Lock()
				p := tr.rows[peer.DeviceID]
				p.Label = "refreshed"
				tr.rows[peer.DeviceID] = p
				tr.mu.Unlock()
				ack <- nil
			case cmd := <-d.commands:
				switch cmd.kind {
				case hostSetPolicy:
					d.configuredControl.Store(cmd.allow)
					d.blockControl.Store(!cmd.allow)
				case hostDisconnect:
					d.mu.Lock()
					d.status.Busy = false
					d.mu.Unlock()
				default:
					cmd.reply <- errors.New("unexpected command")
					continue
				}
				cmd.reply <- nil
			}
		}
	}()
	r := &residentRun{dir: dir, reloadCh: make(chan struct{}), host: d, tracker: tr, router: router, client: &rendezvous.Client{}, ctx: ctx}
	return &workbenchFixture{dir, r, peer, signal, workbenchDial(dir, testPipeUser)}
}
func (f *workbenchFixture) listen(t *testing.T, verify pipeVerifier) func() {
	t.Helper()
	stop, err := listenWorkbench(t.Context(), f.dir, f.r, verify)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return stop
}
func (f *workbenchFixture) waitReleased(t *testing.T) {
	sharingWait(t, "route release", func() bool { f.r.router.mu.Lock(); defer f.r.router.mu.Unlock(); return f.r.router.viewer == nil })
}
func TestWorkbenchAuthentication(t *testing.T) {
	f := newWorkbenchFixture(t)
	if workbenchAccess&windows.FILE_APPEND_DATA != 0 {
		t.Fatal("client can create pipe instances")
	}
	stop := f.listen(t, func(windows.Handle) bool { return false })
	if workerActivity(t.Context(), f.dial) != sessionUnknown {
		t.Fatal("unauthorized client received state")
	}
	stop()
	f.listen(t, testPipeUser)
	if u, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && !u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		if workerActivity(t.Context(), workbenchDial(f.dir, systemServer)) != sessionUnknown {
			t.Fatal("accepted a non-SYSTEM pipe owner")
		}
	}
	if stop, err := listenWorkbench(t.Context(), f.dir, f.r, testPipeUser); err == nil {
		stop()
		t.Fatal("second listener acquired pipe")
	}
	bad := workbenchDial(f.dir, func(windows.Handle) bool { return false })
	if workerActivity(t.Context(), bad) != sessionUnknown {
		t.Fatal("untrusted server accepted")
	}
	if workerActivity(t.Context(), f.dial) != sessionActive {
		t.Fatal("authorized client denied")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := waitWorker(ctx, f.dial); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"sas", "set-control", "quit", "send-files"} {
		if _, c, err := requestWorkbench(ctx, f.dial, workbenchRequest{Op: op}); err == nil {
			c.Close()
			t.Fatal(op)
		}
	}
}

func TestWorkbenchIPCMaintenanceAuthorization(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Authorized at accept, no longer the console user after sending the request.
	var calls atomic.Int32
	stop := f.listen(t, func(windows.Handle) bool { return calls.Add(1) == 1 })
	w := &workbenchBackend{ctx: ctx, dial: f.dial}
	if s, err := w.beginMaintenance(); err == nil || s.State != "failed" || f.r.host.MaintenanceStatus().Active {
		t.Fatal("changed console identity accepted", s, err)
	}
	stop()
	f.listen(t, testPipeUser)
	badServer := &workbenchBackend{ctx: ctx, dial: workbenchDial(f.dir, func(windows.Handle) bool { return false })}
	if _, err := badServer.beginMaintenance(); err == nil {
		t.Fatal("untrusted worker accepted")
	}
	for _, extra := range []string{"Peer", "Allowed", "Installer", "URL", "Command", "Reason"} {
		c, err := f.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var value any = "unexpected"
		if extra == "Allowed" {
			value = true
		}
		if err := writeWorkbench(c, map[string]any{"Version": 1, "Op": "begin-maintenance", extra: value}); err != nil {
			c.Close()
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		var reply workbenchReply
		err = readWorkbench(c, &reply, 1<<20)
		c.Close()
		if err == nil || f.r.host.MaintenanceStatus().Active {
			t.Fatal("unexpected maintenance argument accepted", extra)
		}
	}
}

func TestWorkbenchIPCMaintenanceV2CompareAndBegin(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	w := &workbenchBackend{ctx: ctx, dial: f.dial}
	id := newMaintenanceID()
	_, original, err := f.r.maintenanceStatusV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a console change between accepting the pipe and reading Begin.
	var verified atomic.Int32
	stop := f.listen(t, func(windows.Handle) bool { return verified.Add(1) == 1 })
	if _, err := w.beginMaintenanceV2(ctx, id, original); err == nil || verified.Load() != 2 || f.r.host.MaintenanceStatus().Active {
		t.Fatal("unauthenticated v2 begin", err)
	}
	stop()
	f.listen(t, testPipeUser)
	_, a, err := w.maintenanceStatusV2(ctx)
	if err != nil || a.WorkerID != original.WorkerID || a.ActivityRevision != original.ActivityRevision {
		t.Fatal("invalid starting snapshot", a, err)
	}
	other := a
	other.WorkerID = operationID()
	if _, err := w.beginMaintenanceV2(ctx, id, other); !errors.Is(err, errActivityChanged) {
		t.Fatal("accepted stale worker", err)
	}
	f.r.host.setInboundState("reconnecting")
	if _, err := w.beginMaintenanceV2(ctx, id, a); !errors.Is(err, errActivityChanged) || f.r.host.MaintenanceStatus().Active {
		t.Fatal("stale revision disconnected session", err)
	}
	_, a, err = w.maintenanceStatusV2(ctx)
	if err != nil || a.InboundState != "reconnecting" || a.ActivityRevision <= original.ActivityRevision {
		t.Fatal("lost inbound revision", a, err)
	}
	s, err := w.beginMaintenanceV2(ctx, id, a)
	if err != nil || !s.Active || s.ID != id || s.State != "draining" {
		t.Fatal("failed to begin current round", s, err)
	}
	if repeat, err := w.beginMaintenanceV2(ctx, id, a); err != nil || repeat != s {
		t.Fatal("begin was not idempotent", repeat, err)
	}
	if w.abortMaintenanceV2(ctx, newMaintenanceID()).State == "idle" || w.abortMaintenance().State == "idle" ||
		f.r.host.MaintenanceStatus() != s {
		t.Fatal("foreign or legacy abort ended bound maintenance")
	}
	if got := w.abortMaintenanceV2(ctx, id); got.Active || got.State != "idle" {
		t.Fatal("failed to abort the matching round", got)
	}
}

func TestWorkbenchIPCMaintenance(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	d := f.r.host
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	d.lanIP = loopEndpoint(t).IP.String()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	policy := tempPolicy(t)
	go d.Run(ctx, PairedVideoHostConfig{Source: "pattern", Policy: policy, OnSessionState: func(string) {
		once.Do(func() {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
	}})
	defer func() { cancel(); <-d.done }()
	stop := f.listen(t, testPipeUser)
	sharingWait(t, "initial readiness", func() bool { return d.Snapshot().Ready })
	w := &workbenchBackend{ctx: ctx, dial: f.dial}
	m := initTrayModel(ctx, residentOptions{dir: f.dir}, d.id, w)
	defer m.close()
	if s := m.MaintenanceStatus(); s.State != "idle" || s.Active {
		t.Fatal(s)
	}
	// Keep a foreign route reserved. Its owner must still be able to send BYE.
	route, release, err := f.r.router.openViewer(ctx, f.peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	s, err := m.BeginMaintenance("update_maintenance")
	if err != nil || !s.Active || s.State != "draining" || d.Snapshot().Ready {
		t.Fatal(s, err)
	}
	simAwait(t, ctx, entered)
	if again, err := m.BeginMaintenance("update_maintenance"); err != nil || again != s {
		t.Fatal("duplicate begin", again, err)
	}
	if got, a, err := w.maintenanceStatus(); err != nil || got != s || a.Busy || !a.SessionBusy || a.OutboundState == "" || a.CanStopOutbound {
		t.Fatal("blocked host or misattributed viewer", got, a, err)
	}
	if err := route.SendRelay(f.peer.DeviceID, rendezvous.Envelope{Kind: rendezvous.KindOffer}); !errors.Is(err, errUpdateMaintenanceActive) {
		t.Fatal("reconnect accepted", err)
	}
	if err := route.SendRelay(f.peer.DeviceID, rendezvous.Envelope{Kind: rendezvous.KindBye}); err != nil {
		t.Fatal("close blocked", err)
	}
	release()
	if _, unlock, err := openWorkbenchSignal(ctx, f.dial, f.peer.DeviceID, cancel); err == nil {
		unlock()
		t.Fatal("new route during maintenance")
	}
	close(resume)
	sharingWait(t, "IPC drain", func() bool { return m.MaintenanceStatus().State == "drained" })
	if s, a, err := w.maintenanceStatus(); err != nil || !s.Active || !s.DisplayRestored || !s.LeaseReleased ||
		a.Busy || a.SessionBusy || a.ActiveSessions != 0 || d.Snapshot().Ready {
		t.Fatal(s, a, err)
	}
	if s, err := m.BeginMaintenance("update_maintenance"); err != nil || s.State != "drained" {
		t.Fatal(s, err)
	}
	if s := m.AbortMaintenance(); s.Active || s.State != "idle" {
		t.Fatal(s)
	}
	sharingWait(t, "readiness after abort", func() bool { return d.Snapshot().Ready })
	if _, unlock, err := f.r.router.openViewer(ctx, f.peer.DeviceID); err != nil {
		t.Fatal("stuck route gate", err)
	} else {
		unlock()
	}
	stop()
	if s := m.MaintenanceStatus(); s.State != "failed" || s.Error == "" {
		t.Fatal("stale observation after worker loss", s)
	}
}

func TestTrayModelMaintenanceOutbound(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	m := initTrayModel(ctx, residentOptions{dir: f.dir}, f.r.host.id, nil)
	m.r = f.r
	m.r.ctx = ctx
	defer func() { cancel(); m.workers.Wait() }()
	config := make(chan PairedVideoControllerConfig, 1)
	unwind, finish := make(chan struct{}), make(chan struct{})
	m.runController = func(view context.Context, cfg PairedVideoControllerConfig) error {
		config <- cfg
		<-view.Done()
		close(unwind)
		select {
		case <-finish:
		case <-ctx.Done():
		}
		return nil
	}
	if code := m.view(f.peer.DeviceID, "auto"); code != "ok" {
		t.Fatal(code)
	}
	cfg := simAwait(t, ctx, config)
	check := func(phase string, super bool) {
		t.Helper()
		a, err := m.SessionActivity()
		if err != nil || !a.Busy || !a.CanDisconnectInbound || !a.SessionBusy || a.OutboundState != phase ||
			a.CanStopOutbound != (phase != "") || a.SuperScreenActive != super {
			t.Fatal(phase, a, err)
		}
	}
	check("connecting", false)
	cfg.OnConnected(1, videoPath{}, "desktop")
	cfg.OnDisplayState(displayWireState{SuperScreenActive: true})
	check("connected", true)
	cfg.OnTearDown("link_lost")
	check("reconnecting", true)
	m.mu.Lock()
	done := m.viewer.done
	m.mu.Unlock()
	if _, err := m.BeginMaintenance("update_maintenance"); err != nil {
		t.Fatal(err)
	}
	simAwait(t, ctx, unwind)
	short, end := context.WithCancel(ctx)
	end()
	if err := m.StopOutbound(short); !errors.Is(err, context.Canceled) {
		t.Fatal("stop returned before controller finished", err)
	}
	assertGuard(t, f.dir, sessionActive)
	close(finish)
	simAwait(t, ctx, done)
	assertGuard(t, f.dir, sessionIdle)
	if err := m.StopOutbound(ctx); err != nil {
		t.Fatal(err)
	}
	check("", false)
	if code := m.view(f.peer.DeviceID, "auto"); code != "viewer-unavailable" {
		t.Fatal("admitted viewer during maintenance", code)
	}
	if s := m.AbortMaintenance(); s.State != "idle" {
		t.Fatal(s)
	}
}

func TestTrayModelMaintenanceUnknownOwner(t *testing.T) {
	var m *trayModel
	if _, err := m.SessionActivity(); !errors.Is(err, errMaintenanceOwner) {
		t.Fatal(err)
	}
	if _, err := m.BeginMaintenance("update_maintenance"); !errors.Is(err, errMaintenanceOwner) {
		t.Fatal(err)
	}
	if m.MaintenanceStatus().State != "failed" || m.AbortMaintenance().State != "failed" || m.StopOutbound(t.Context()) == nil {
		t.Fatal("assumed ownership of an unrelated resident")
	}
}

func TestWorkbenchPolicyWriterLimitedAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	name, err := windows.UTF16PtrFromString(`Global\LandRemotePolicyWriter-` + stateHash(path))
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;0x100001;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateMutex(&sa, false, name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	unlock, err := lockStore(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestWorkbenchStalledViewerDoesNotBlockHost(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	peer := f.peer.DeviceID
	v, release, err := f.r.router.reserveViewer(ctx, peer, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err = v.SendRelay(peer, rendezvous.Envelope{Kind: rendezvous.KindHello, SessionID: "viewer"}); err != nil {
		t.Fatal(err)
	}
	for range cap(v.in) + 1 {
		select {
		case f.signal.in <- rendezvous.RelayMessage{From: peer, Envelope: rendezvous.Envelope{Kind: rendezvous.KindReady, SessionID: "viewer"}}:
		case <-ctx.Done():
			t.Fatal("router stalled")
		}
	}
	f.signal.in <- rendezvous.RelayMessage{From: peer, Envelope: rendezvous.Envelope{Kind: rendezvous.KindHello, SessionID: "incoming"}}
	if simAwait(t, ctx, f.r.router.host.in).Envelope.SessionID != "incoming" || v.ctx.Err() == nil {
		t.Fatal("viewer backpressured host")
	}
}

func TestWorkbenchViewerRelayRetry(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	attempt := 0
	f.signal.send = func(to string, e rendezvous.Envelope) error {
		attempt++
		switch attempt {
		case 1:
			// Exceed both the old 2.5s ack and 4s heartbeat read deadlines.
			select {
			case <-time.After(4500 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		case 2:
			return errors.New("temporary signaling failure")
		}
		return f.signal.testSignal.SendRelay(to, e)
	}
	f.listen(t, testPipeUser)
	peer := f.peer.DeviceID
	v, release, err := openWorkbenchSignal(ctx, f.dial, peer, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i, want := range []error{nil, errRelaySend, nil} {
		hello, err := rendezvous.SignEnvelope(f.r.host.id, peer, rendezvous.KindHello, "session", 1, 0, struct{}{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := v.SendRelay(peer, hello); !errors.Is(err, want) {
			t.Fatalf("send %d: got %v, want %v", i+1, err, want)
		}
		if want == nil && simAwait(t, ctx, f.signal.out).Envelope.Sig != hello.Sig {
			t.Fatal("unexpected relay")
		}
	}
}

func TestWorkbenchViewer(t *testing.T) {
	f := newWorkbenchFixture(t)
	stop := f.listen(t, testPipeUser)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	peer := f.peer.DeviceID
	open := func(id string) (signalTransport, func(), error) {
		child, end := context.WithCancel(ctx)
		v, release, err := openWorkbenchSignal(child, f.dial, id, end)
		if err != nil {
			end()
		}
		return v, release, err
	}
	if _, _, err := open(peer[:8]); err == nil {
		t.Fatal("prefix accepted")
	}
	v, release, err := open(peer)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = open(peer); err == nil {
		t.Fatal("second viewer")
	}
	if !v.Connected() || !v.PeerOnline(peer) || v.WaitConnected(ctx) != nil {
		t.Fatal("presence")
	}
	hello, err := rendezvous.SignEnvelope(f.r.host.id, peer, rendezvous.KindHello, "session", 1, 0, struct{}{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if v.SendRelay("wrong", hello) == nil {
		t.Fatal("unrestricted relay")
	}
	if err = v.SendRelay(peer, hello); err != nil {
		t.Fatal(err)
	}
	if simAwait(t, ctx, f.signal.out).Envelope.Sig != hello.Sig {
		t.Fatal("relay changed")
	}
	f.signal.in <- rendezvous.RelayMessage{From: peer, Envelope: rendezvous.Envelope{Kind: rendezvous.KindReady, SessionID: "session"}}
	if simAwait(t, ctx, v.Incoming()).Envelope.Kind != rendezvous.KindReady {
		t.Fatal("missing answer")
	}
	release()
	f.waitReleased(t)
	child, end := context.WithCancel(ctx)
	_, release, err = openWorkbenchSignal(child, f.dial, peer, end)
	if err != nil {
		t.Fatal(err)
	}
	end()
	f.waitReleased(t)
	release()
	v, release, err = open(peer)
	if err != nil {
		t.Fatal(err)
	}
	invalid, _ := rendezvous.SignEnvelope(f.r.host.id, peer, rendezvous.KindHostStatus, "session", 1, 0, struct{}{}, time.Now())
	if v.SendRelay(peer, invalid) == nil {
		t.Fatal("host traffic relayed")
	}
	release()
	f.waitReleased(t)
	if _, err = f.r.host.store.SetRevoked(peer, true, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err = open(peer); err == nil {
		t.Fatal("revoked peer accepted")
	}
	rec, err := f.r.host.store.Get(peer)
	if err != nil {
		t.Fatal(err)
	}
	rec.Role = rendezvous.RoleController
	if err = f.r.host.store.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	if _, _, err = open(peer); err == nil {
		t.Fatal("controller peer accepted as host")
	}
	stop()
}
func TestWorkbenchServiceController(t *testing.T) {
	f := newWorkbenchFixture(t)
	ctx := t.Context()
	b := newServiceBridge(ctx, residentOptions{dir: f.dir}, f.dial)
	defer b.Close()
	b.serviceStatus = func() (bool, bool) { return true, true }
	b.model.qtViewers = false
	peer := f.peer.DeviceID
	started := make(chan bool, 2)
	b.model.runController = func(ctx context.Context, cfg PairedVideoControllerConfig) error {
		cfg.OnViewerWindow(func(context.Context) bool { return true })
		cfg.OnConnected(1, videoPath{}, "desktop")
		started <- cfg.Identity.DeviceID == f.r.host.id.DeviceID && cfg.DisplayConfig.SuperScreenOnConnect
		<-ctx.Done()
		return nil
	}
	call := func(op string) desktopReply {
		media := defaultPeerMediaConfig()
		media.BitrateMbps = 14
		mode := "off"
		if op == "set-control" {
			mode = "allowed"
		}
		return b.handle(ctx, desktopRequest{Op: op, DeviceID: peer, Enabled: true, Mode: mode, MediaPrefs: media})
	}
	unavailable := func(r desktopReply) {
		t.Helper()
		if r.Mode != "service-controller" || r.ControllerAvailable || r.HostManageable || r.HostObservable || len(r.Devices) != 0 || r.CanDisconnect || r.ControlPolicy != "unavailable" {
			t.Fatal(r)
		}
	}
	unavailable(call("snapshot"))
	activeID := strings.Repeat("ab", 32)
	f.r.host.mu.Lock()
	f.r.host.activePeerID = activeID
	f.r.host.mu.Unlock()
	stop := f.listen(t, testPipeUser)
	if r := call("snapshot"); !r.OK || !r.ServiceRunning || !r.ControllerAvailable || !r.HostManageable || !r.HostObservable || !r.CanDisconnect || r.Host == "" || len(r.Devices) != 1 || r.Devices[0].Phase != "ready" {
		t.Fatal(r)
	}
	if b.worker.latest.ActivePeerID != activeID {
		t.Fatal("worker snapshot lost the full inbound peer ID")
	}
	if r := call("refresh"); !r.OK || r.Devices[0].Name != "refreshed" {
		t.Fatal(r)
	}
	for _, op := range []string{"set-control", "set-host-clipboard-allowed", "set-super-screen-on-connect", "set-media-prefs", "set-clipboard-sync", "set-file-transfer"} {
		if r := call(op); !r.OK {
			t.Fatal(op, r)
		}
	}
	r := call("snapshot")
	p := r.Devices[0]
	if r.ControlPolicy != "allowed" || !r.HostClipboardAllowed || !p.SuperScreenOnConnect || p.MediaPrefs.BitrateMbps != 14 || p.ClipboardSync || p.FileTransfer {
		t.Fatal(r)
	}
	start := func() {
		t.Helper()
		if r := call("start"); !r.OK {
			t.Fatal(r)
		}
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if !simAwait(t, wait, started) {
			t.Fatal("viewer context")
		}
	}
	start()
	if r := call("reveal"); !r.OK || r.Devices[0].Phase != "connected" {
		t.Fatal(r)
	}
	if r := call("disconnect"); !r.OK || r.CanDisconnect || r.Devices[0].Phase != "connected" {
		t.Fatal(r)
	}
	if r := call("disconnect"); r.OK || r.Code != "not-controlled" || !r.ControllerAvailable {
		t.Fatal(r)
	}
	if r := call("stop-viewer"); !r.OK || r.Devices[0].Phase != "ready" {
		t.Fatal(r)
	}
	f.waitReleased(t)
	start()
	stop()
	f.waitReleased(t)
	sharingWait(t, "cancel on worker exit", func() bool { b.model.mu.Lock(); defer b.model.mu.Unlock(); return b.model.viewer == nil })
	unavailable(call("snapshot"))
	f.listen(t, testPipeUser)
	if r := call("refresh"); !r.ControllerAvailable || r.Devices[0].Phase != "ready" {
		t.Fatal(r)
	}
	if b.model.r != nil {
		t.Fatal("started another resident")
	}
	if !call("quit").OK {
		t.Fatal("quit")
	}
	b.Close()
	if workerActivity(ctx, f.dial) != sessionIdle {
		t.Fatal("worker stopped")
	}
}

func TestWorkbenchServiceOwnership(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	info := winservice.ServiceStatusInfo{Installed: true, State: "start-pending", BinaryPath: windows.ComposeCommandLine([]string{"test.exe", "service-run", "--state-dir", dir})}
	if !matchingWorker(info, strings.ToUpper(dir)) || matchingWorker(info, t.TempDir()) {
		t.Fatal("state mismatch")
	}
	info.State = "stopped"
	if matchingWorker(info, dir) {
		t.Fatal("stopped worker")
	}
	prior := desktopWorker
	defer func() { desktopWorker = prior }()
	desktopWorker = func(dir string) workbenchDialer { return workbenchDial(dir, testPipeUser) }
	var out strings.Builder
	if err := runDesktopBridge(t.Context(), residentOptions{dir: dir}, io.NopCloser(strings.NewReader(`{"v":1,"op":"snapshot"}`)), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"mode":"service-controller"`) {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "device-key.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created key")
	}
}

func TestWorkbenchWorkerOperations(t *testing.T) {
	for _, op := range []string{"reload-worker", "reset-identity", "repair-firewall"} {
		t.Run(op, func(t *testing.T) {
			f := newWorkbenchFixture(t)
			w := &workbenchBackend{dial: f.dial}
			var verified, repairs atomic.Int32
			f.r.repairFirewall = func(context.Context) desktopReply {
				repairs.Add(1)
				return desktopReply{Code: "ok", Firewall: &firewallHealth{OK: true, Status: "ok", Summary: "fixture"}}
			}
			ctx := t.Context()
			stop := f.listen(t, func(windows.Handle) bool { return verified.Add(1) == 1 })
			if w.operate(ctx, op).Code != "service-unavailable" || verified.Load() != 2 {
				t.Fatal("console switch accepted")
			}
			stop()
			f.listen(t, testPipeUser)
			for key, value := range map[string]any{"Peer": "", "Allowed": nil, "MaintenanceID": "", "Path": "other"} {
				c, err := f.dial(ctx)
				if err != nil {
					t.Fatal(err)
				}
				_ = c.SetDeadline(time.Now().Add(time.Second))
				if err := writeWorkbench(c, map[string]any{"Version": 1, "Op": op, key: value}); err != nil {
					c.Close()
					t.Fatal(err)
				}
				var reply workbenchReply
				err = readWorkbench(c, &reply, 1<<20)
				c.Close()
				if err == nil {
					t.Fatal("unexpected argument accepted", key)
				}
			}
			if op == "repair-firewall" {
				got := w.operate(ctx, op)
				if got.Code != "ok" || got.Firewall == nil || got.Firewall.Summary != "fixture" || repairs.Load() != 1 || f.r.stopped() {
					t.Fatal("worker repair failed")
				}
				return
			}
			if w.operate(ctx, op).Code != "busy" {
				t.Fatal("busy host")
			}
			f.r.host.mu.Lock()
			f.r.host.status.Busy = false
			f.r.host.mu.Unlock()
			if _, err := f.r.beginMaintenance(); err != nil {
				t.Fatal(err)
			}
			if w.operate(ctx, op).Code != "busy" {
				t.Fatal("maintenance active")
			}
			f.r.abortMaintenance()
			for _, lock := range []func(string) (func(), error){acquireSessionLease, acquireMaintenanceAdmissionLock} {
				release, err := lock(f.dir)
				if err != nil {
					t.Fatal(err)
				}
				got := w.operate(ctx, op)
				release()
				if got.Code != "busy" || f.r.stopped() {
					t.Fatal("admission bypassed", got.Code)
				}
			}
			writeWorkerStartupError(f.dir, errSignalConfig)
			if got := w.operate(ctx, op); got.Code != "ok" {
				t.Fatal(got.Code)
			}
			select {
			case <-f.r.reloadCh:
			case <-time.After(time.Second):
				t.Fatal("no clean exit")
			}
			id, err := rendezvous.LoadExistingIdentity(f.dir)
			if err != nil || (id.DeviceID != f.r.host.id.DeviceID) != (op == "reset-identity") {
				t.Fatal("unexpected identity", err)
			}
			peers, err := openPeerStore(f.dir).List()
			_, failed := readWorkerStartupError(f.dir)
			if err != nil || (len(peers) == 0) != (op == "reset-identity") || failed != (op == "reload-worker") {
				t.Fatal("unexpected cleanup", err)
			}
		})
	}
}

func livePairWorker(t *testing.T, url, pin string) (*residentRun, *desktopBridge) {
	t.Helper()
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{Identity: id, URL: url, CertPin: pin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	wait, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err = client.WaitConnected(wait); err != nil {
		t.Fatal(err)
	}
	store := openPeerStore(dir)
	router := newSignalRouter(ctx, client)
	router.dir = dir
	d := newHostDaemon(id, store, router.host)
	tracker := newPeerStatusTracker(id, store, router.status)
	r := &residentRun{dir: dir, ctx: ctx, cancel: cancel, reloadCh: make(chan struct{}), host: d, router: router, client: client, tracker: tracker}
	r.workers.Go(func() { router.Run(ctx) })
	r.workers.Go(func() {
		if err := tracker.Run(ctx); err != nil {
			t.Error(err)
		}
	})
	r.workers.Go(func() {
		if err := d.Run(ctx, PairedVideoHostConfig{Source: "pattern", Policy: policyForStateDir(dir)}); err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	})
	t.Cleanup(r.close)
	shutdown, err := listenWorkbench(ctx, dir, r, testPipeUser)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shutdown)
	b := newServiceBridge(ctx, residentOptions{dir: dir}, workbenchDial(dir, testPipeUser))
	t.Cleanup(b.Close)
	if s := pairRPC(t, b, "snapshot", nil).PairState; !s.ServiceManaged || !s.CanPairServer {
		t.Fatalf("live capability %+v", s)
	}
	return r, b
}

func TestWorkbenchServerPairLive(t *testing.T) {
	url, pin, srv, stop := startLocalRendezvous(t, "")
	t.Cleanup(stop)
	host, b := livePairWorker(t, url, pin)
	ctrl, other := livePairWorker(t, url, pin)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tryBusy := func() {
		t.Helper()
		f := streamWorkbenchPair(ctx, b.worker.dial, desktopPairRequest{Role: "host"}, func(workbenchPairFrame) { t.Error("admitted concurrent host") })
		if f.Phase != "failed" || !strings.Contains(f.Error, "会话") {
			t.Fatalf("busy: %+v", f)
		}
	}
	lease, err := acquireSessionLease(host.dir)
	if err != nil {
		t.Fatal(err)
	}
	tryBusy()
	lease()
	if _, err := host.beginMaintenance(); err != nil {
		t.Fatal(err)
	}
	tryBusy()
	host.abortMaintenance()
	sharingWait(t, "maintenance release", func() bool {
		host.host.mu.RLock()
		defer host.host.mu.RUnlock()
		return !host.host.recovering && host.host.recoveryID == ""
	})
	begin := func() string {
		t.Helper()
		if reply := pairRPC(t, b, "start-pair", map[string]any{"transport": "signal_server", "role": "host", "label": "Studio"}); !reply.OK {
			t.Fatal(reply.Message)
		}
		s := pairPhase(t, b, "waiting").PairState
		if s.Code == "" || s.ExpiresInSec <= 0 {
			t.Fatal("missing code")
		}
		return s.Code
	}
	begin()
	tryBusy()
	if _, err := host.beginMaintenance(); err == nil {
		t.Fatal("maintenance admitted")
	}
	if _, _, err := host.router.openViewer(ctx, ctrl.host.id.DeviceID); err == nil {
		t.Fatal("viewer admitted")
	}
	var inbound func()
	if err := host.host.reserveInbound(host.dir, &inbound); err == nil {
		inbound()
		t.Fatal("inbound admitted")
	}
	for _, op := range []string{"reload-worker", "reset-identity"} {
		if got := b.worker.operate(ctx, op); got.Code != "busy" {
			t.Fatal(op, got.Code)
		}
	}
	// A quiet stream outlives the short workbench handshake.
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(workbenchTimeout + 100*time.Millisecond):
	}
	if !pairRPC(t, b, "snapshot", nil).PairState.Active {
		t.Fatal("stream ended at handshake timeout")
	}
	pairRPC(t, b, "cancel-pair", nil)
	pairPhase(t, b, "cancelled")
	sharingWait(t, "worker released reservation", func() bool {
		s, code := workerSnapshot(ctx, b.worker.dial, workbenchRequest{Op: "snapshot"})
		return code == "ok" && !s.SessionBusy && s.CanPairServer
	})
	if host.stopped() || !host.client.Connected() || srv.OnlineCount() != 2 {
		t.Fatal("cancel stopped host")
	}
	if peers, err := host.host.store.List(); err != nil || len(peers) != 0 {
		t.Fatal("cancel committed a peer")
	}
	pairRPC(t, b, "reset-pair", nil)
	code := begin()
	if reply := pairRPC(t, other, "start-pair", map[string]any{"transport": "signal_server", "role": "controller", "code": code, "label": "Laptop"}); !reply.OK {
		t.Fatal(reply.Message)
	}
	h, c := pairPhase(t, b, "paired").PairState, pairPhase(t, other, "paired").PairState
	if h.SAS != c.SAS || len(h.SAS) != 6 || h.PeerName != "Laptop" || c.PeerName != "Studio" || h.Code != "" || c.Code != "" {
		t.Fatal("incorrect service pair result")
	}
	for _, r := range []*residentRun{host, ctrl} {
		peers, err := r.host.store.List()
		if err != nil || len(peers) != 1 || r.stopped() || !r.client.Connected() {
			t.Fatal("pair commit or worker lost", err)
		}
		if r == ctrl {
			sharingWait(t, "tracker refresh", func() bool {
				rows, _ := r.tracker.Snapshot()
				return len(rows) == 1 && rows[0].ID == host.host.id.DeviceID
			})
		} else {
			sharingWait(t, "controller presence", func() bool { return r.client.PeerOnline(ctrl.host.id.DeviceID) })
		}
	}
	// Three attempts already used by the two hosts and one controller.
	for range 7 {
		if _, err := defaultPairClient(ctrl.client).PairController(ctx, code, ""); err == nil || errors.Is(err, rendezvous.ErrPairRateLimited) {
			t.Fatal("unexpected join", err)
		}
	}
	pairRPC(t, b, "reset-pair", nil)
	if reply := pairRPC(t, b, "start-pair", map[string]any{"transport": "signal_server", "role": "host"}); !reply.OK {
		t.Fatal(reply.Message)
	}
	if s := pairPhase(t, b, "failed").PairState; s.Error != "配对请求过于频繁，请稍后再试。" || s.Code != "" {
		t.Fatal("rate-limit projection", s.Error)
	}
}

func TestWorkbenchBidirectionalServerPair(t *testing.T) {
	url, pin, _, stop := startLocalRendezvous(t, "")
	t.Cleanup(stop)
	left, opener := livePairWorker(t, url, pin)
	right, joiner := livePairWorker(t, url, pin)
	if r := pairRPC(t, opener, "start-pair", map[string]any{"role": "both", "transport": "signal_server", "label": "Desktop"}); !r.OK {
		t.Fatal(r.Message)
	}
	code := pairPhase(t, opener, "waiting").PairState.Code
	if r := pairRPC(t, joiner, "start-pair", map[string]any{"role": "both", "transport": "signal_server", "code": code, "label": "Laptop"}); !r.OK {
		t.Fatal(r.Message)
	}
	a := pairPhase(t, opener, "paired").PairState
	b := pairPhase(t, joiner, "paired").PairState
	if a.SAS != b.SAS || len(a.SAS) != 6 || a.PeerName != "Laptop" || b.PeerName != "Desktop" {
		t.Fatal("mismatched bidirectional result")
	}
	for local, remote := range map[*residentRun]*residentRun{left: right, right: left} {
		rec, _, err := local.host.store.CheckAllowed(remote.host.id.DeviceID)
		if err != nil || rec.Role != rendezvous.RoleBoth {
			t.Fatal("missing both role", err)
		}
		sharingWait(t, "bidirectional host watch", func() bool {
			rows, _ := local.tracker.Snapshot()
			return len(rows) == 1 && rows[0].ID == rec.DeviceID && local.client.PeerOnline(rec.DeviceID)
		})
	}
}

func TestWorkbenchServerPairAuthorization(t *testing.T) {
	f := newWorkbenchFixture(t)
	var calls atomic.Int32
	stop := f.listen(t, func(windows.Handle) bool { return calls.Add(1) == 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got := streamWorkbenchPair(ctx, f.dial, desktopPairRequest{Role: "host"}, nil)
	if got.Error != "配对需要当前登录用户授权。" || calls.Load() != 2 {
		t.Fatal("console switch", got)
	}
	stop()
	f.listen(t, testPipeUser)
	for _, bad := range []map[string]any{
		{"Role": "host", "Code": ""}, {"Role": "host", "Peer": ""}, {"Role": "host", "URL": "wss://example.invalid"},
		{"Role": "host", "Label": strings.Repeat("字", 65)}, {"Role": "host", "Label": "a\nb"}, {"Role": "controller", "Code": "bad"}, {"Role": "other"},
	} {
		bad["Version"], bad["Op"] = 1, "server-pair"
		conn, err := f.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(workbenchTimeout))
		if err := writeWorkbench(conn, bad); err != nil {
			t.Fatal(err)
		}
		var reply workbenchPairFrame
		err = readWorkbench(conn, &reply, 1024)
		conn.Close()
		if err == nil {
			t.Fatalf("accepted unexpected fields: %v", bad)
		}
	}
}

func TestWorkbenchServerPairRejectsManagedDomain(t *testing.T) {
	f := newWorkbenchFixture(t)
	old := probeInvocation
	defer func() { probeInvocation = old }()
	probeInvocation = func([]string) (ModeProbe, managedDispatch) {
		return ModeProbe{Role: clientRole, Anchor: present, Service: present, ServiceRunning: true, InstallationID: "managed", ServiceInstallationID: "managed", ProtectedAnchor: true, SupportedImage: true}, nil
	}
	stop := f.listen(t, testPipeUser)
	defer stop()
	frame := streamWorkbenchPair(t.Context(), f.dial, desktopPairRequest{Role: "host"}, nil)
	if frame.Error != "配对需要当前登录用户授权。" || f.r.stopped() {
		t.Fatal("legacy pair crossed managed boundary", frame)
	}
}

func TestWorkbenchServerPairRechecksIdentity(t *testing.T) {
	url, pin, _, stop := startLocalRendezvous(t, "")
	t.Cleanup(stop)
	host, b := livePairWorker(t, url, pin)
	ctrl, _ := livePairWorker(t, url, pin)
	if reply := pairRPC(t, b, "start-pair", map[string]any{"transport": "signal_server", "role": "host"}); !reply.OK {
		t.Fatal(reply.Message)
	}
	s := pairPhase(t, b, "waiting").PairState
	if _, err := rendezvous.ReplaceIdentity(host.dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := defaultPairClient(ctrl.client).PairController(ctx, s.Code, ""); err != nil {
		t.Fatal(err)
	}
	if frame := pairPhase(t, b, "failed").PairState; !strings.Contains(frame.Error, "身份已更改") {
		t.Fatal(frame.Error)
	}
	if peers, err := host.host.store.List(); err != nil || len(peers) != 0 {
		t.Fatal("stale identity committed a pairing")
	}
}
