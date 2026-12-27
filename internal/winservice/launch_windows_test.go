//go:build windows

package winservice

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
)

type fakeWinlogonEnv struct {
	mu              sync.Mutex
	consoleID       uint32
	winlogonPIDs    map[uint32]uint32
	openHandles     map[windows.Handle]string
	openTokens      map[windows.Token]string
	nextHandle      windows.Handle
	nextToken       windows.Token
	setSessionCalls []uint32
	lastDesktop     string
	lastCmdLine     string
	lastFlags       uint32
	lastWorkDir     string
	envAllocated    int
	envDestroyed    int
	stopSignaled    int
	terminated      int
	failAt          string
	waitCh          chan struct{}
	createEventName string
	autoExitOnStop  bool
	autoExitOnTerm  bool
}

func newFakeWinlogonEnv() *fakeWinlogonEnv {
	return &fakeWinlogonEnv{
		consoleID:      1,
		winlogonPIDs:   map[uint32]uint32{1: 600, 2: 700},
		openHandles:    make(map[windows.Handle]string),
		openTokens:     make(map[windows.Token]string),
		nextHandle:     100,
		nextToken:      500,
		waitCh:         make(chan struct{}),
		autoExitOnStop: true,
		autoExitOnTerm: true,
	}
}

func (f *fakeWinlogonEnv) allocHandle(kind string) windows.Handle {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextHandle++
	f.openHandles[f.nextHandle] = kind
	return f.nextHandle
}

func (f *fakeWinlogonEnv) allocToken(kind string) windows.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextToken++
	f.openTokens[f.nextToken] = kind
	return f.nextToken
}

func (f *fakeWinlogonEnv) releaseExit() {
	f.mu.Lock()
	ch := f.waitCh
	f.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (f *fakeWinlogonEnv) ops() winlogonOps {
	errInjected := errors.New("injected failure")
	return winlogonOps{
		activeConsoleUser: func() (winmanage.ConsoleUser, error) {
			return winmanage.ConsoleUser{SessionID: 1, UserSID: "user", LogonSID: "logon", AuthID: 1}, nil
		},
		consoleSessionID: func() uint32 {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.consoleID
		},
		findWinlogonPID: func(sessionID uint32) (uint32, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failAt == "find" {
				return 0, errInjected
			}
			pid, ok := f.winlogonPIDs[sessionID]
			if !ok {
				return 0, errors.New("winlogon not found")
			}
			return pid, nil
		},
		openProcess: func(access uint32, inherit bool, pid uint32) (windows.Handle, error) {
			if inherit || access != winlogonProcessAccess {
				return 0, errors.New("unexpected OpenProcess arguments")
			}
			if f.failAt == "openProcess" {
				return 0, errInjected
			}
			return f.allocHandle("winlogon-proc"), nil
		},
		openProcessToken: func(proc windows.Handle, access uint32, token *windows.Token) error {
			if access != winlogonTokenAccess {
				return errors.New("unexpected token access")
			}
			if f.failAt == "openToken" {
				return errInjected
			}
			*token = f.allocToken("winlogon-token")
			return nil
		},
		duplicateTokenEx: func(existing windows.Token, access uint32, sa *windows.SecurityAttributes, impLevel uint32, tokenType uint32, dup *windows.Token) error {
			if impLevel != windows.SecurityImpersonation || tokenType != windows.TokenPrimary || sa != nil {
				return errors.New("unexpected DuplicateTokenEx arguments")
			}
			if f.failAt == "dupToken" {
				return errInjected
			}
			*dup = f.allocToken("primary-token")
			return nil
		},
		setTokenSessionID: func(token windows.Token, sessionID uint32) error {
			f.mu.Lock()
			f.setSessionCalls = append(f.setSessionCalls, sessionID)
			f.mu.Unlock()
			if f.failAt == "setSession" {
				return errInjected
			}
			return nil
		},
		randomEventName: func() (string, error) {
			return stopEventPrefix + "0123456789abcdef", nil
		},
		createStopEvent: func(name string) (windows.Handle, error) {
			f.mu.Lock()
			f.createEventName = name
			f.mu.Unlock()
			if f.failAt == "createEvent" {
				return 0, errInjected
			}
			return f.allocHandle("stop-event"), nil
		},
		signalEvent: func(event windows.Handle) error {
			f.mu.Lock()
			if _, ok := f.openHandles[event]; !ok {
				f.mu.Unlock()
				return errors.New("signaled closed stop event")
			}
			f.stopSignaled++
			auto := f.autoExitOnStop
			f.mu.Unlock()
			if auto {
				f.releaseExit()
			}
			return nil
		},
		createEnvironment: func(token windows.Token) (*uint16, error) {
			f.mu.Lock()
			f.envAllocated++
			f.mu.Unlock()
			var dummy uint16
			return &dummy, nil
		},
		destroyEnvironment: func(env *uint16) error {
			if env != nil {
				f.mu.Lock()
				f.envDestroyed++
				f.mu.Unlock()
			}
			return nil
		},
		createProcessAsUser: func(token windows.Token, appName, cmdLine, desktop, workDir string, env *uint16, flags uint32) (windows.Handle, windows.Handle, error) {
			f.mu.Lock()
			f.lastDesktop = desktop
			f.lastCmdLine = cmdLine
			f.lastFlags = flags
			f.lastWorkDir = workDir
			f.mu.Unlock()
			if f.failAt == "createProcess" {
				return 0, 0, errInjected
			}
			return f.allocHandle("worker-proc"), f.allocHandle("worker-thread"), nil
		},
		processIdentity: func(proc windows.Handle) (uint32, uint64, error) {
			return 101, 42, nil
		},
		exitCode: func(proc windows.Handle, code *uint32) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if _, ok := f.openHandles[proc]; !ok {
				return errors.New("exit queried after close")
			}
			*code = uint32(f.terminated)
			return nil
		},
		createJob:    func() (windows.Handle, error) { return f.allocHandle("worker-job"), nil },
		assignJob:    func(job, proc windows.Handle) error { return nil },
		resumeThread: func(thread windows.Handle) (uint32, error) { return 1, nil },
		waitProcess: func(proc windows.Handle) error {
			f.mu.Lock()
			ch := f.waitCh
			f.mu.Unlock()
			<-ch
			return nil
		},
		terminateProcess: func(proc windows.Handle, exitCode uint32) error {
			f.mu.Lock()
			if _, ok := f.openHandles[proc]; !ok {
				f.mu.Unlock()
				return errors.New("terminated closed process handle")
			}
			f.terminated++
			auto := f.autoExitOnTerm
			f.mu.Unlock()
			if auto {
				f.releaseExit()
			}
			return nil
		},
		closeHandle: func(h windows.Handle) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.openHandles, h)
			return nil
		},
		closeToken: func(tok windows.Token) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.openTokens, tok)
			return nil
		},
	}
}

func (f *fakeWinlogonEnv) assertNoLeaks(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.openHandles) != 0 {
		t.Fatalf("leaked handles: %v", f.openHandles)
	}
	if len(f.openTokens) != 0 {
		t.Fatalf("leaked tokens: %v", f.openTokens)
	}
	if f.envAllocated != f.envDestroyed {
		t.Fatalf("env leak allocated=%d destroyed=%d", f.envAllocated, f.envDestroyed)
	}
}

func TestWinlogonWorkerRunnerLaunchAndGracefulStop(t *testing.T) {
	env := newFakeWinlogonEnv()
	r := &WinlogonWorkerRunner{
		Executable: `C:\Program Files\LandRemote\landremote.exe`,
		Args:       []string{"host-daemon", "--state-dir", `C:\ProgramData\LandRemote`},
		WorkingDir: `C:\ProgramData\LandRemote`,
		ops:        env.ops(),
	}
	if got := r.ConsoleSessionID(); got != 1 {
		t.Fatalf("ConsoleSessionID = %d, want 1", got)
	}
	proc, err := r.StartWorker(context.Background(), 1)
	if err != nil {
		t.Fatalf("StartWorker: %v", err)
	}
	if env.lastDesktop != workerDesktopName {
		t.Fatalf("desktop = %q, want %q", env.lastDesktop, workerDesktopName)
	}
	if env.lastFlags != workerCreateFlagsEnv {
		t.Fatalf("flags = 0x%x, want 0x%x", env.lastFlags, workerCreateFlagsEnv)
	}
	if !strings.Contains(env.lastCmdLine, "--stop-event") || !strings.Contains(env.lastCmdLine, env.createEventName) {
		t.Fatalf("command line missing stop event: %s", env.lastCmdLine)
	}
	if len(env.setSessionCalls) != 1 || env.setSessionCalls[0] != 1 {
		t.Fatalf("setSessionCalls = %v", env.setSessionCalls)
	}

	if err := proc.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after graceful stop")
	}
	if env.stopSignaled != 1 || env.terminated != 0 {
		t.Fatalf("stopSignaled=%d terminated=%d", env.stopSignaled, env.terminated)
	}
	if out := proc.ExitOutcome(); !out.Confirmed() || out.State != CleanExited || out.Cleanup != CleanupCompleted || out.Err() != nil {
		t.Fatalf("graceful exit = %+v", out)
	}
	// Post-exit Stop/Terminate must be idempotent no-ops.
	if err := proc.Stop(); err != nil {
		t.Fatalf("post-exit Stop: %v", err)
	}
	if err := proc.Terminate(); err != nil {
		t.Fatalf("post-exit Terminate: %v", err)
	}
	env.assertNoLeaks(t)
}

func TestWinlogonWorkerRunnerTerminateFallback(t *testing.T) {
	env := newFakeWinlogonEnv()
	env.autoExitOnStop = false
	r := &WinlogonWorkerRunner{
		Executable: `C:\LandRemote\landremote.exe`,
		Args:       []string{"host-daemon"},
		ops:        env.ops(),
	}
	proc, err := r.StartWorker(context.Background(), 2)
	if err != nil {
		t.Fatalf("StartWorker: %v", err)
	}
	if err := proc.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := proc.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after Terminate")
	}
	if env.stopSignaled != 1 || env.terminated != 1 {
		t.Fatalf("stopSignaled=%d terminated=%d", env.stopSignaled, env.terminated)
	}
	if out := proc.ExitOutcome(); !out.Confirmed() || out.State != ForcedExited || out.Cleanup != CleanupRequired || out.FailureCode == "" {
		t.Fatalf("forced exit = %+v", out)
	}
	env.assertNoLeaks(t)
}

func TestWorkerExitUnconfirmedWindowsWait(t *testing.T) {
	env := newFakeWinlogonEnv()
	ops := env.ops()
	waitErr := errors.New("wait failed")
	ops.waitProcess = func(h windows.Handle) error {
		<-env.waitCh
		env.mu.Lock()
		defer env.mu.Unlock()
		if env.openHandles[h] != "worker-proc" {
			return errors.New("wait on wrong handle")
		}
		return waitErr
	}
	r := &WinlogonWorkerRunner{Executable: "worker.exe", Args: []string{"managed-worker"}, Managed: true, ops: ops}
	var p WorkerProcess
	var out WorkerExitOutcome
	s := Supervisor{
		Runner: r,
		OnStart: func(_ context.Context, worker WorkerProcess) error {
			if p != nil {
				return errors.New("unexpected second worker")
			}
			p = worker
			env.releaseExit()
			return nil
		},
		OnExit: func(o WorkerExitOutcome) { out = o },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := s.Run(ctx, nil); !errors.Is(err, waitErr) || !errors.Is(err, ErrWorkerExitUnconfirmed) {
		t.Fatalf("wait result = %v", err)
	}
	receive(t, p.WaitFailed())
	select {
	case <-p.Done():
		t.Fatal("failed wait announced exit")
	default:
	}
	if out.State != ExitUnconfirmed || out.Confirmed() || out.PID != 101 || out.ProcessCreated != 42 ||
		out.FailureCode != "worker-wait-failed" || !errors.Is(out.Err(), waitErr) || !errors.Is(out.Err(), ErrWorkerExitUnconfirmed) {
		t.Fatalf("outcome = %+v, err = %v", out, out.Err())
	}
	if len(out.WorkerEpoch) != 32 || !strings.Contains(env.lastCmdLine, "--worker-epoch "+out.WorkerEpoch) ||
		env.lastFlags&windows.CREATE_SUSPENDED == 0 {
		t.Fatalf("missing suspended epoch binding: %s", env.lastCmdLine)
	}
	env.assertNoLeaks(t)
}

func TestWorkerLoginChangeDuringLaunch(t *testing.T) {
	env := newFakeWinlogonEnv()
	ops := env.ops()
	login := winmanage.ConsoleUser{SessionID: 1, UserSID: "user", LogonSID: "logon", AuthID: 1}
	ops.activeConsoleUser = func() (winmanage.ConsoleUser, error) { return login, nil }
	ops.assignJob = func(job, proc windows.Handle) error {
		login.AuthID++
		return nil
	}
	ops.resumeThread = func(windows.Handle) (uint32, error) {
		t.Fatal("worker resumed after a same-session login change")
		return 0, nil
	}
	r := &WinlogonWorkerRunner{Executable: "worker.exe", Managed: true, ops: ops}
	var out WorkerExitOutcome
	s := Supervisor{Runner: r, OnExit: func(o WorkerExitOutcome) { out = o }}
	if err := s.Run(t.Context(), nil); !errors.Is(err, winmanage.ErrIdentity) || out.State != ForcedExited || !out.Confirmed() {
		t.Fatalf("result=%v outcome=%+v", err, out)
	}
	env.assertNoLeaks(t)
}

func TestWorkerExitUnconfirmedOnPendingTermination(t *testing.T) {
	env := newFakeWinlogonEnv()
	env.autoExitOnTerm = false
	r := &WinlogonWorkerRunner{Executable: "worker.exe", Managed: true, ops: env.ops()}
	p, err := r.StartWorker(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Terminate(); err != nil || p.ExitOutcome().Confirmed() {
		t.Fatal("termination request treated as proof", err)
	}
	select {
	case <-p.Done():
		t.Fatal("termination announced exit")
	default:
	}
	env.releaseExit()
	receive(t, p.Done())
	if out := p.ExitOutcome(); out.State != ForcedExited || !out.Confirmed() {
		t.Fatalf("forced exit = %+v", out)
	}
	env.assertNoLeaks(t)
}

func TestWorkerExitPinnedProcess(t *testing.T) {
	// Exercise the kernel wait, job, and process timestamps without requiring
	// a SYSTEM token or interacting with the user's console session.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		t.Fatal(err)
	}
	args, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{exe, "-test.run=^$"}))
	if err != nil {
		t.Fatal(err)
	}
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcess(app, args, nil, nil, false, windows.CREATE_SUSPENDED|windows.CREATE_NO_WINDOW, nil, nil, &si, &pi); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pi.Thread)
	p := &winWorkerProcess{ops: defaultWinlogonOps(), proc: pi.Process, done: make(chan struct{}), failed: make(chan struct{})}
	watching := false
	defer func() {
		_ = p.Terminate()
		if !watching {
			_ = windows.CloseHandle(pi.Process)
			if p.job != 0 {
				_ = windows.CloseHandle(p.job)
			}
		}
	}()
	pid, created, err := workerProcessIdentity(pi.Process)
	if err != nil || pid != pi.ProcessId || created == 0 {
		t.Fatalf("pid=%d created=%d err=%v", pid, created, err)
	}
	p.outcome = WorkerExitOutcome{PID: pid, ProcessCreated: created, WorkerEpoch: manageipc.NewID()}
	p.job, err = createWorkerJob()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.AssignProcessToJobObject(p.job, pi.Process); err != nil {
		t.Fatal(err)
	}
	watching = true
	go p.watch()
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
		if out := p.ExitOutcome(); out.Err() != nil || out.ProcessCreated != created || out.PID != pid {
			t.Fatalf("kernel exit proof = %+v", out)
		}
	case <-p.WaitFailed():
		t.Fatal(p.ExitOutcome().Err())
	case <-time.After(10 * time.Second):
		t.Fatal("child exit did not complete")
	}
}

func TestWinlogonWorkerRunnerErrorCleanupZeroLeaks(t *testing.T) {
	for _, stage := range []string{"find", "openProcess", "openToken", "dupToken", "setSession", "createEvent", "createProcess"} {
		t.Run(stage, func(t *testing.T) {
			env := newFakeWinlogonEnv()
			env.failAt = stage
			r := &WinlogonWorkerRunner{
				Executable: `C:\LandRemote\landremote.exe`,
				ops:        env.ops(),
			}
			if _, err := r.StartWorker(context.Background(), 1); err == nil {
				t.Fatalf("expected failure at %s", stage)
			}
			env.assertNoLeaks(t)
		})
	}
	env := newFakeWinlogonEnv()
	r := &WinlogonWorkerRunner{Executable: `C:\LandRemote\landremote.exe`, ops: env.ops()}
	for _, badSession := range []uint32{0, invalidConsoleSession} {
		if _, err := r.StartWorker(context.Background(), badSession); err == nil {
			t.Fatalf("accepted invalid session %d", badSession)
		}
	}
	env.assertNoLeaks(t)
}

func TestWatchStopEventLocalSignalingAndCleanup(t *testing.T) {
	// Exercise WatchStopEvent with an anonymous-session-local event (no Global\
	// privilege required) to confirm clean wait + cancel teardown.
	name := `Local\LandRemote-TestStopEvent-` + strings.TrimPrefix(func() string {
		s, err := newStopEventName()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}(), stopEventPrefix)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := windows.CreateEvent(nil, 1, 0, namePtr)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(ev)

	signaled := make(chan struct{}, 1)
	stopWatch, err := WatchStopEvent(name, func() {
		signaled <- struct{}{}
	})
	if err != nil {
		t.Fatalf("WatchStopEvent: %v", err)
	}
	defer stopWatch()
	if err := windows.SetEvent(ev); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signaled:
	case <-time.After(2 * time.Second):
		t.Fatal("stop event signal not delivered")
	}
}
