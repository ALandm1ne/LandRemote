//go:build windows

package winservice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
)

const (
	winlogonExeName        = "winlogon.exe"
	workerDesktopName      = `winsta0\default`
	stopEventPrefix        = `Global\LandRemote-WorkerStop-`
	localSystemOnlySDDL    = "D:P(A;;GA;;;SY)"
	defaultStopEventFlag   = "--stop-event"
	invalidConsoleSession  = ^uint32(0)
	workerCreateFlagsBase  = windows.CREATE_NO_WINDOW
	workerCreateFlagsEnv   = windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT
	winlogonTokenAccess    = windows.TOKEN_DUPLICATE | windows.TOKEN_QUERY | windows.TOKEN_ASSIGN_PRIMARY
	winlogonProcessAccess  = windows.PROCESS_QUERY_INFORMATION
	stopEventOpenSyncRight = windows.SYNCHRONIZE
)

type winlogonOps struct {
	consoleSessionID    func() uint32
	activeConsoleUser   func() (winmanage.ConsoleUser, error)
	findWinlogonPID     func(sessionID uint32) (uint32, error)
	openProcess         func(access uint32, inherit bool, pid uint32) (windows.Handle, error)
	openProcessToken    func(proc windows.Handle, access uint32, token *windows.Token) error
	duplicateTokenEx    func(existing windows.Token, access uint32, sa *windows.SecurityAttributes, impLevel uint32, tokenType uint32, dup *windows.Token) error
	setTokenSessionID   func(token windows.Token, sessionID uint32) error
	createStopEvent     func(name string) (windows.Handle, error)
	signalEvent         func(event windows.Handle) error
	createEnvironment   func(token windows.Token) (*uint16, error)
	destroyEnvironment  func(env *uint16) error
	createProcessAsUser func(token windows.Token, appName, cmdLine, desktop, workDir string, env *uint16, flags uint32) (proc, thread windows.Handle, err error)
	processIdentity     func(proc windows.Handle) (pid uint32, created uint64, err error)
	exitCode            func(proc windows.Handle, code *uint32) error
	createJob           func() (windows.Handle, error)
	assignJob           func(job, proc windows.Handle) error
	resumeThread        func(thread windows.Handle) (uint32, error)
	waitProcess         func(proc windows.Handle) error
	terminateProcess    func(proc windows.Handle, exitCode uint32) error
	closeHandle         func(h windows.Handle) error
	closeToken          func(t windows.Token) error
	randomEventName     func() (string, error)
}

func defaultWinlogonOps() winlogonOps {
	userenv := windows.NewLazySystemDLL("userenv.dll")
	createEnvProc := userenv.NewProc("CreateEnvironmentBlock")
	destroyEnvProc := userenv.NewProc("DestroyEnvironmentBlock")
	return winlogonOps{
		consoleSessionID:  windows.WTSGetActiveConsoleSessionId,
		activeConsoleUser: ActiveConsoleUser,
		findWinlogonPID:   findSessionWinlogonPID,
		openProcess:       windows.OpenProcess,
		openProcessToken:  windows.OpenProcessToken,
		duplicateTokenEx:  windows.DuplicateTokenEx,
		setTokenSessionID: func(token windows.Token, sessionID uint32) error {
			return windows.SetTokenInformation(
				token,
				windows.TokenSessionId,
				(*byte)(unsafe.Pointer(&sessionID)),
				uint32(unsafe.Sizeof(sessionID)),
			)
		},
		createStopEvent: createSystemOnlyStopEvent,
		signalEvent:     windows.SetEvent,
		createEnvironment: func(token windows.Token) (*uint16, error) {
			if err := createEnvProc.Find(); err != nil {
				return nil, err
			}
			var block *uint16
			ok, _, err := createEnvProc.Call(uintptr(unsafe.Pointer(&block)), uintptr(token), 0)
			if ok == 0 {
				if err != nil && err != windows.ERROR_SUCCESS {
					return nil, err
				}
				return nil, errors.New("CreateEnvironmentBlock failed")
			}
			return block, nil
		},
		destroyEnvironment: func(env *uint16) error {
			if env == nil {
				return nil
			}
			if err := destroyEnvProc.Find(); err != nil {
				return err
			}
			ok, _, err := destroyEnvProc.Call(uintptr(unsafe.Pointer(env)))
			if ok == 0 {
				if err != nil && err != windows.ERROR_SUCCESS {
					return err
				}
				return errors.New("DestroyEnvironmentBlock failed")
			}
			return nil
		},
		createProcessAsUser: createWinlogonProcessAsUser,
		processIdentity:     workerProcessIdentity,
		exitCode:            windows.GetExitCodeProcess,
		createJob:           createWorkerJob,
		assignJob:           windows.AssignProcessToJobObject,
		resumeThread:        windows.ResumeThread,
		waitProcess: func(proc windows.Handle) error {
			event, err := windows.WaitForSingleObject(proc, windows.INFINITE)
			if err != nil {
				return err
			}
			if event != windows.WAIT_OBJECT_0 {
				return fmt.Errorf("unexpected process wait status %d", event)
			}
			return nil
		},
		terminateProcess: windows.TerminateProcess,
		closeHandle:      windows.CloseHandle,
		closeToken:       func(t windows.Token) error { return t.Close() },
		randomEventName:  newStopEventName,
	}
}

// WinlogonWorkerRunner launches the console Session 1 worker as SYSTEM using
// the active session's winlogon.exe primary token (never setting TokenUIAccess)
// and coordinates graceful shutdown via a SYSTEM-only named event.
type WinlogonWorkerRunner struct {
	Executable    string
	Args          []string
	WorkingDir    string
	StopEventFlag string // defaults to "--stop-event"; set "-" to omit
	Managed       bool   // bind a fresh epoch and contain the worker in a private job
	ops           winlogonOps
}

var _ WorkerRunner = (*WinlogonWorkerRunner)(nil)

func NewWinlogonWorkerRunner(executable string, args []string, workingDir string) *WinlogonWorkerRunner {
	copied := append([]string(nil), args...)
	return &WinlogonWorkerRunner{
		Executable:    executable,
		Args:          copied,
		WorkingDir:    workingDir,
		StopEventFlag: defaultStopEventFlag,
		ops:           defaultWinlogonOps(),
	}
}

func (r *WinlogonWorkerRunner) runnerOps() winlogonOps {
	if r != nil && r.ops.consoleSessionID != nil {
		return r.ops
	}
	return defaultWinlogonOps()
}

func (r *WinlogonWorkerRunner) ConsoleSessionID() uint32 {
	if r == nil {
		return invalidConsoleSession
	}
	if r.Managed {
		user, err := r.runnerOps().activeConsoleUser()
		if err != nil {
			return invalidConsoleSession
		}
		return user.SessionID
	}
	return r.runnerOps().consoleSessionID()
}

func (r *WinlogonWorkerRunner) StartWorker(ctx context.Context, sessionID uint32) (WorkerProcess, error) {
	if r == nil {
		return nil, errors.New("nil worker runner")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	exe := strings.TrimSpace(r.Executable)
	if exe == "" {
		return nil, errors.New("empty worker executable path")
	}
	if sessionID == 0 || sessionID == invalidConsoleSession {
		return nil, fmt.Errorf("invalid console session id %d", sessionID)
	}
	ops := r.runnerOps()
	var login winmanage.ConsoleUser
	if r.Managed {
		var err error
		login, err = ops.activeConsoleUser()
		if err != nil || login.SessionID != sessionID {
			return nil, winmanage.ErrIdentity
		}
	}

	winlogonPID, err := ops.findWinlogonPID(sessionID)
	if err != nil {
		return nil, fmt.Errorf("find %s in session %d: %w", winlogonExeName, sessionID, err)
	}
	procHandle, err := ops.openProcess(winlogonProcessAccess, false, winlogonPID)
	if err != nil {
		return nil, fmt.Errorf("open %s process %d: %w", winlogonExeName, winlogonPID, err)
	}
	defer func() { _ = ops.closeHandle(procHandle) }()

	var procToken windows.Token
	if err := ops.openProcessToken(procHandle, winlogonTokenAccess, &procToken); err != nil {
		return nil, fmt.Errorf("open %s token: %w", winlogonExeName, err)
	}
	defer func() { _ = ops.closeToken(procToken) }()

	var primaryToken windows.Token
	if err := ops.duplicateTokenEx(
		procToken,
		windows.MAXIMUM_ALLOWED,
		nil,
		windows.SecurityImpersonation,
		windows.TokenPrimary,
		&primaryToken,
	); err != nil {
		return nil, fmt.Errorf("duplicate primary token: %w", err)
	}
	defer func() { _ = ops.closeToken(primaryToken) }()

	if err := ops.setTokenSessionID(primaryToken, sessionID); err != nil {
		return nil, fmt.Errorf("set token session %d: %w", sessionID, err)
	}

	var stopEvent windows.Handle
	epoch := manageipc.NewID()
	argv := make([]string, 0, 1+len(r.Args)+2)
	argv = append(argv, exe)
	argv = append(argv, r.Args...)
	if r.Managed {
		argv = append(argv, "--worker-epoch", epoch)
	}
	stopFlag := r.StopEventFlag
	if stopFlag == "" {
		stopFlag = defaultStopEventFlag
	}
	if stopFlag != "-" {
		eventName, err := ops.randomEventName()
		if err != nil {
			return nil, fmt.Errorf("generate stop event name: %w", err)
		}
		stopEvent, err = ops.createStopEvent(eventName)
		if err != nil {
			return nil, fmt.Errorf("create worker stop event: %w", err)
		}
		argv = append(argv, stopFlag, eventName)
	}
	closeStopEvent := true
	defer func() {
		if closeStopEvent && stopEvent != 0 {
			_ = ops.closeHandle(stopEvent)
		}
	}()

	var envBlock *uint16
	flags := uint32(workerCreateFlagsBase)
	if ops.createEnvironment != nil {
		if env, envErr := ops.createEnvironment(primaryToken); envErr == nil && env != nil {
			envBlock = env
			flags = workerCreateFlagsEnv
			defer func() {
				if ops.destroyEnvironment != nil {
					_ = ops.destroyEnvironment(envBlock)
				}
			}()
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var job windows.Handle
	if r.Managed {
		job, err = ops.createJob()
		if err != nil {
			return nil, fmt.Errorf("create worker job: %w", err)
		}
		flags |= windows.CREATE_SUSPENDED
	}
	cmdLine := windows.ComposeCommandLine(argv)
	workerProc, workerThread, err := ops.createProcessAsUser(
		primaryToken,
		exe,
		cmdLine,
		workerDesktopName,
		r.WorkingDir,
		envBlock,
		flags,
	)
	if err != nil {
		if job != 0 {
			_ = ops.closeHandle(job)
		}
		return nil, fmt.Errorf("create worker process in session %d: %w", sessionID, err)
	}
	if workerThread != 0 {
		defer ops.closeHandle(workerThread)
	}
	closeStopEvent = false
	pid, created, err := ops.processIdentity(workerProc)
	p := &winWorkerProcess{
		ops:       ops,
		proc:      workerProc,
		stopEvent: stopEvent,
		job:       job,
		outcome:   WorkerExitOutcome{WorkerEpoch: epoch, ProcessCreated: created, PID: pid},
		done:      make(chan struct{}),
		failed:    make(chan struct{}),
	}
	if err == nil && (pid == 0 || created == 0) {
		err = errors.New("missing worker process identity")
	}
	if err == nil && r.Managed {
		err = ops.assignJob(job, workerProc)
		if err == nil {
			if current, e := ops.activeConsoleUser(); e != nil || current != login {
				err = winmanage.ErrIdentity
			}
		}
		if err == nil && ctx != nil {
			err = ctx.Err()
		}
		if err == nil {
			var previous uint32
			previous, err = ops.resumeThread(workerThread)
			if err == nil && previous != 1 {
				err = fmt.Errorf("unexpected worker thread suspend count %d", previous)
			}
		}
	}
	go p.watch()
	if err != nil {
		// Return the pin even on a post-create error. The supervisor must
		// account for this process instead of retrying a normal launch.
		return p, errors.Join(fmt.Errorf("bind worker process: %w", err), p.Terminate())
	}
	return p, nil
}

type winWorkerProcess struct {
	ops        winlogonOps
	mu         sync.Mutex
	proc       windows.Handle
	stopEvent  windows.Handle
	job        windows.Handle
	closed     bool
	terminated bool
	outcome    WorkerExitOutcome
	done       chan struct{}
	failed     chan struct{}
}

func (p *winWorkerProcess) Done() <-chan struct{}       { return p.done }
func (p *winWorkerProcess) WaitFailed() <-chan struct{} { return p.failed }
func (p *winWorkerProcess) ExitOutcome() WorkerExitOutcome {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outcome
}

func (p *winWorkerProcess) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if p.stopEvent == 0 {
		return errors.New("worker stop event unavailable")
	}
	return p.ops.signalEvent(p.stopEvent)
}

func (p *winWorkerProcess) Terminate() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.proc == 0 {
		return nil
	}
	if err := p.ops.terminateProcess(p.proc, 1); err != nil {
		return err
	}
	p.terminated = true
	return nil
}

func (p *winWorkerProcess) watch() {
	err := p.ops.waitProcess(p.proc)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var code uint32
	switch {
	case err != nil:
		p.outcome = p.outcome.unconfirmed("worker-wait-failed", err)
		if p.stopEvent != 0 {
			_ = p.ops.signalEvent(p.stopEvent)
		}
	case p.terminated:
		p.outcome.FailureCode = "worker-terminated"
	case p.ops.exitCode(p.proc, &code) != nil:
		p.outcome.FailureCode = "worker-exit-code-unknown"
	case code != 0:
		p.outcome.FailureCode = "worker-exit-nonzero"
	}
	for _, h := range []windows.Handle{p.stopEvent, p.job, p.proc} {
		if h != 0 {
			if closeErr := p.ops.closeHandle(h); closeErr != nil && p.outcome.FailureCode == "" {
				p.outcome.FailureCode = "worker-close-failed"
			}
		}
	}
	p.proc, p.stopEvent, p.job = 0, 0, 0
	if err != nil {
		close(p.failed)
		return
	}
	if p.outcome.FailureCode != "" {
		p.outcome.State, p.outcome.Cleanup = ForcedExited, CleanupRequired
	} else {
		p.outcome.State, p.outcome.Cleanup = CleanExited, CleanupCompleted
	}
	close(p.done)
}

func newStopEventName() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return stopEventPrefix + hex.EncodeToString(raw[:]), nil
}

func securityAttributesFromSDDL(sddl string) (*windows.SecurityAttributes, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

func createSystemOnlyStopEvent(name string) (windows.Handle, error) {
	sa, err := securityAttributesFromSDDL(localSystemOnlySDDL)
	if err != nil {
		return 0, err
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateEvent(sa, 1, 0, namePtr)
	if err != nil {
		return 0, err
	}
	return h, nil
}

func findSessionWinlogonPID(sessionID uint32) (uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return 0, err
	}
	for {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), winlogonExeName) {
			var sid uint32
			if windows.ProcessIdToSessionId(entry.ProcessID, &sid) == nil && sid == sessionID {
				return entry.ProcessID, nil
			}
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return 0, fmt.Errorf("%s not found in session %d", winlogonExeName, sessionID)
			}
			return 0, err
		}
	}
}

func createWinlogonProcessAsUser(
	token windows.Token,
	appName, cmdLine, desktop, workDir string,
	env *uint16,
	flags uint32,
) (windows.Handle, windows.Handle, error) {
	appPtr, err := windows.UTF16PtrFromString(appName)
	if err != nil {
		return 0, 0, err
	}
	cmdPtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		return 0, 0, err
	}
	deskPtr, err := windows.UTF16PtrFromString(desktop)
	if err != nil {
		return 0, 0, err
	}
	var dirPtr *uint16
	if strings.TrimSpace(workDir) != "" {
		dirPtr, err = windows.UTF16PtrFromString(workDir)
		if err != nil {
			return 0, 0, err
		}
	}
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Desktop = deskPtr
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(
		token,
		appPtr,
		cmdPtr,
		nil,
		nil,
		false, // Never leak Session 0 handles into Session 1.
		flags,
		env,
		dirPtr,
		&si,
		&pi,
	); err != nil {
		return 0, 0, err
	}
	return pi.Process, pi.Thread, nil
}

// WatchStopEvent opens a Session 0 graceful-stop event and invokes onSignal
// when it is signaled. The returned cleanup releases handles and joins the
// watcher goroutine so normal exits leave no blocked OS threads.
func WatchStopEvent(name string, onSignal func()) (func(), error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return func() {}, nil
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	stopHandle, err := windows.OpenEvent(stopEventOpenSyncRight, false, namePtr)
	if err != nil {
		return nil, fmt.Errorf("open stop event: %w", err)
	}
	cancelHandle, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(stopHandle)
		return nil, fmt.Errorf("create local stop cancel event: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer windows.CloseHandle(stopHandle)
		defer windows.CloseHandle(cancelHandle)
		ev, err := windows.WaitForMultipleObjects([]windows.Handle{stopHandle, cancelHandle}, false, windows.INFINITE)
		if err == nil && ev == windows.WAIT_OBJECT_0 && onSignal != nil {
			onSignal()
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = windows.SetEvent(cancelHandle)
			<-done
		})
	}, nil
}
