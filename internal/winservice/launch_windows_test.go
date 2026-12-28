//go:build windows

package winservice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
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
		getExitCodeProcess: func(proc windows.Handle, code *uint32) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if _, ok := f.openHandles[proc]; !ok {
				return errors.New("exit queried after close")
			}
			*code = uint32(f.terminated)
			return nil
		},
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
	if !proc.(cleanExitWorker).CleanExit() || env.stopSignaled != 1 || env.terminated != 0 {
		t.Fatalf("stopSignaled=%d terminated=%d", env.stopSignaled, env.terminated)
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
		if proc.(cleanExitWorker).CleanExit() {
			t.Fatal("forced termination marked clean")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after Terminate")
	}
	if env.stopSignaled != 1 || env.terminated != 1 {
		t.Fatalf("stopSignaled=%d terminated=%d", env.stopSignaled, env.terminated)
	}
	env.assertNoLeaks(t)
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
