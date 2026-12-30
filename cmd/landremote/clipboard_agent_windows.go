package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
	"landremote/internal/winclipboard"
	"landremote/internal/winservice"
)

const agentPipePrefix = `\\.\pipe\LandRemote-Clipboard-`
const systemUserSID = "S-1-5-18"

func newNativeWatcher(o winclipboard.Options) (sessionWatcher, error) {
	if !o.LazyFiles || runtime.GOARCH != "amd64" {
		return winclipboard.NewWatcher(o)
	}
	// Watcher owns the listener, local HDROP revalidation and text/PNG.
	// Its built-in file publisher has no VirtualHooks option. Run the
	// MTA-backed virtual object on its own STA, with one publisher per grant.
	ole := windows.NewLazySystemDLL("ole32.dll")
	set, check := ole.NewProc("OleSetClipboard"), ole.NewProc("OleIsCurrentClipboard")
	owner := trayUser.NewProc("GetClipboardOwner")
	w := &nativeFileWatcher{
		allowed: func() bool {
			return o.Allowed() && o.AllowedKind(clipboardwire.KindText) && o.AllowedKind(clipboardwire.KindFileList)
		},
		set:   func(p uintptr) uint32 { hr, _, _ := set.Call(p); return uint32(hr) },
		check: func(p uintptr) uint32 { hr, _, _ := check.Call(p); return uint32(hr) },
	}
	w.owner = func() uintptr {
		h, _, _ := owner.Call()
		var pid uint32
		if tid, _ := windows.GetWindowThreadProcessId(windows.HWND(h), &pid); tid != 0 && tid == w.thread.Load() && pid == windows.GetCurrentProcessId() {
			return h
		}
		return 0
	}
	invalidate := o.InvalidateFiles
	o.InvalidateFiles = func() {
		// A delayed render can advance the sequence. Suppress only our
		// own OLE thread's notification, including during OleSetClipboard.
		if w.owner() != 0 && w.allowed() {
			return
		}
		if invalidate != nil {
			invalidate()
		}
	}
	listener, err := winclipboard.NewWatcher(o)
	if err != nil {
		return nil, err
	}
	w.Watcher, w.sequence = listener, listener.FileSequence
	w.start()
	return w, nil
}

type nativeFileWatcher struct {
	*winclipboard.Watcher
	allowed    func() bool
	sequence   func() uint32
	owner      func() uintptr
	set, check func(uintptr) uint32
	thread     atomic.Uint32
	ctx        context.Context
	stop       context.CancelFunc
	jobs       chan func()
	done       chan struct{}
	retire     func() // publisher STA only
	expired    func() bool
	epoch      atomic.Uint64
}

var _ publicationWatcher = (*nativeFileWatcher)(nil)

func (w *nativeFileWatcher) start() {
	w.ctx, w.stop = context.WithCancel(context.Background())
	w.jobs, w.done = make(chan func(), 1), make(chan struct{})
	go w.pump()
}

func (w *nativeFileWatcher) Close() error {
	w.stop()
	err := w.Watcher.Close()
	select {
	case <-w.done:
		return err
	case <-time.After(2 * time.Second):
		return errors.Join(err, context.DeadlineExceeded)
	}
}

// Only the publisher thread holds an IDataObject reference. The listener
// and the ordered IPC reader stay free to resolve ownership and serve reads.
func (w *nativeFileWatcher) pump() {
	defer close(w.done)
	// Start an apartment only when there is an actual virtual file offer.
	var first func()
	select {
	case first = <-w.jobs:
	case <-w.ctx.Done():
		return
	}
	runtime.LockOSThread() // dispose of the Win32 message queue on exit
	ole := windows.NewLazySystemDLL("ole32.dll")
	if hr, _, _ := ole.NewProc("OleInitialize").Call(0); int32(hr) < 0 {
		return
	}
	defer ole.NewProc("OleUninitialize").Call()
	w.thread.Store(windows.GetCurrentThreadId())
	defer w.thread.Store(0)
	defer w.release()
	wait := trayUser.NewProc("MsgWaitForMultipleObjectsEx")
	peek := trayUser.NewProc("PeekMessageW")
	dispatch := trayUser.NewProc("DispatchMessageW")
	var msg trayMsg
	first()
	first = nil
	nextCheck := time.Now()
	for w.ctx.Err() == nil {
		if w.expired != nil && time.Now().After(nextCheck) {
			nextCheck = time.Now().Add(time.Second)
			if w.expired() {
				w.release()
			}
		}
		select {
		case job := <-w.jobs:
			job()
		default:
			status, _, _ := wait.Call(0, 0, 25, 0x04ff, 4) // QS_ALLINPUT | MWMO_INPUTAVAILABLE
			if status == uintptr(windows.WAIT_TIMEOUT) {
				continue
			}
			if status != 0 {
				return
			}
			if ok, _, _ := peek.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1); ok != 0 {
				if msg.Message == 0x12 { // WM_QUIT
					return
				}
				dispatch.Call(uintptr(unsafe.Pointer(&msg)))
			}
		}
	}
}

func (w *nativeFileWatcher) release() {
	if w.retire != nil {
		w.retire()
		w.retire, w.expired = nil, nil
	}
}

func (w *nativeFileWatcher) InstallRemoteFilesResult(m *winclipboard.DelayedFileOfferManager, id clipboardwire.Ref, expected uint32) (winclipboard.InstallResult, error) {
	result := winclipboard.InstallResult{PublishEpoch: w.epoch.Add(1), Outcome: winclipboard.InstallUnchanged}
	event := diag.Event{Stage: diag.PublicationQueued, PublishRev: result.PublishEpoch, Operation: id.UpdateID, GrantRev: id.Generation}
	event.ParentSequence = diag.Record(event)
	var state atomic.Uint32 // queued, entered native call, abandoned
	var owner atomic.Uintptr
	allowed := func() bool {
		h := owner.Load()
		return state.Load() != 2 && w.ctx.Err() == nil && w.allowed() && (h == 0 || h == w.owner())
	}
	var published winclipboard.InstallResult
	var err error
	done := make(chan struct{})
	job := func() {
		defer close(done)
		published = result
		if !allowed() || expected == 0 || w.sequence() != expected {
			err = winclipboard.ErrNoUpdate
			return
		}
		var v *winclipboard.VirtualObject
		v, err = winclipboard.NewVirtualObject(m, id, winclipboard.VirtualHooks{
			MTA: true,
			Authorize: func(access winclipboard.VirtualAccess) bool {
				return allowed() && (access == winclipboard.VirtualProbe || owner.Load() != 0)
			},
		})
		if err != nil {
			return
		}
		if !allowed() || w.sequence() != expected || !state.CompareAndSwap(0, 1) {
			v.Close()
			err = winclipboard.ErrNoUpdate
			return
		}
		event.Stage = diag.PublicationNativeStarted
		diag.Record(event)
		published.HRESULT = w.set(v.Pointer())
		event.Stage, event.HRESULT = diag.PublicationNativeReturned, published.HRESULT
		diag.Record(event)
		if published.HRESULT == uint32(windows.CLIPBRD_E_CANT_OPEN) {
			// No ownership change. Leave the previous object and lease live.
			v.Close()
			err = clipboardwire.ErrFileBusy
			return
		}
		w.release()
		published.Outcome = winclipboard.InstallUnknown
		h := w.owner()
		var hr uint32
		for _, delay := range []time.Duration{0, 10, 20} {
			time.Sleep(delay * time.Millisecond)
			hr = w.check(v.Pointer())
			event.Stage, event.HRESULT = diag.PublicationReconciled, hr
			diag.Record(event)
			if int32(hr) >= 0 {
				break
			}
		}
		published.Sequence = w.sequence()
		published.OwnerCurrent = hr == 0 && h != 0 && w.owner() == h
		if int32(published.HRESULT) < 0 || !published.OwnerCurrent || published.Sequence == 0 || !allowed() {
			if hr == 1 {
				published.Outcome = winclipboard.InstallReplaced
			} else if hr == 0 {
				published.Outcome = winclipboard.InstallPartial
			}
			v.Close()
			err = winclipboard.ErrNoUpdate
			return
		}
		owner.Store(h)
		deadline := time.Now().Add(clipboardwire.MaxFileOfferTTL)
		w.expired = func() bool {
			// A zero HWND or a busy COM call alone is insufficient evidence.
			return time.Now().After(deadline) || !w.allowed() || w.owner() != h && w.check(v.Pointer()) == 1
		}
		w.retire = func() {
			m.RevokeRemote(id)
			v.Close()
			event.Stage = diag.PublicationRetired
			diag.Record(event)
		}
		published.Outcome = winclipboard.InstallPublished
		event.Stage = diag.PublicationCommitted
		diag.Record(event)
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case w.jobs <- job:
		select {
		case <-done:
			return published, err
		case <-w.done:
		case <-w.ctx.Done():
		case <-timer.C:
		}
	case <-w.done:
	case <-w.ctx.Done():
	case <-timer.C:
	}
	if state.Swap(2) == 1 {
		// An in-flight OleSetClipboard may have changed ownership.
		result.Outcome = winclipboard.InstallUnknown
	}
	return result, winclipboard.ErrPaused
}

func nativeClipboard(ctx context.Context, o winclipboard.Options, v2 bool, send clipboardSend) (sessionWatcher, error) {
	t, err := winservice.CurrentClipboardToken()
	if err != nil || t.SessionID == 0 || t.SessionID != windows.WTSGetActiveConsoleSessionId() || !interactiveWindowStation() {
		return nil, errAgent
	}
	if t.IsInteractiveMedium() {
		return openEndpoint(ctx, newNativeWatcher, o, v2, send)
	}
	if t.UserSID != systemUserSID || t.Integrity != winservice.IntegritySystem || !t.Primary || t.UIAccess {
		return nil, errAgent
	}
	return launchClipboardProxy(ctx, t.SessionID, o, v2, send)
}

func agentLogon(session uint32) (user, logon string, err error) {
	var token windows.Token
	if windows.WTSQueryUserToken(session, &token) != nil {
		return "", "", errAgent
	}
	defer token.Close()
	u, err := token.GetTokenUser()
	if err != nil {
		return "", "", errAgent
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return "", "", errAgent
	}
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID && g.Attributes&windows.SE_GROUP_ENABLED != 0 && g.Sid.IsValid() {
			return u.User.Sid.String(), g.Sid.String(), nil
		}
	}
	return "", "", errAgent
}

func createAgentPipe(name, logon string) (windows.Handle, error) {
	// Grant data and attribute access, never FILE_CREATE_PIPE_INSTANCE.
	return createLocalClipboardPipe(name, "O:SYD:P(A;;GA;;;SY)(A;;0x12019b;;;"+logon+")")
}

func createLocalClipboardPipe(name, descriptor string) (windows.Handle, error) {
	sd, err := windows.SecurityDescriptorFromString(descriptor)
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	return windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 256<<10, 256<<10, 0, &sa)
}

func connectAgent(ctx context.Context, h windows.Handle, process windows.Handle) error {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	ov := windows.Overlapped{HEvent: event}
	switch err = windows.ConnectNamedPipe(h, &ov); err {
	case nil, windows.ERROR_PIPE_CONNECTED:
		return nil
	case windows.ERROR_IO_PENDING:
	default:
		return err
	}
	var n uint32
	for ctx.Err() == nil {
		status, err := windows.WaitForMultipleObjects([]windows.Handle{event, process}, false, 50)
		if err != nil {
			break
		}
		if status == windows.WAIT_OBJECT_0 {
			return windows.GetOverlappedResult(h, &ov, &n, true)
		}
		if status != uint32(windows.WAIT_TIMEOUT) {
			break
		}
	}
	_ = windows.CancelIoEx(h, &ov)
	_ = windows.GetOverlappedResult(h, &ov, &n, true)
	return errAgent
}

func authenticateAgent(a *winservice.ClipboardAgent, user string, session, pid uint32, verify func(uint32) error) error {
	if pid == 0 || pid != a.PID || user == "" || user != a.UserSID || a.SessionID != session || session == 0 || verify(pid) != nil {
		return errAgent
	}
	return nil
}

// The original CreateProcessAsUser handle pins the authenticated child and
// grants SYNCHRONIZE and PROCESS_TERMINATE. Never reopen by a recyclable PID.
func waitClipboardAgentExit(process windows.Handle, grace time.Duration) error {
	defer windows.CloseHandle(process)
	if status, err := windows.WaitForSingleObject(process, uint32(grace/time.Millisecond)); err == nil && status == windows.WAIT_OBJECT_0 {
		return nil
	}
	// TerminateProcess is asynchronous and can race a natural exit. Only
	// the signaled process handle establishes that the image is released.
	_ = windows.TerminateProcess(process, 1)
	if status, err := windows.WaitForSingleObject(process, 1000); err == nil && status == windows.WAIT_OBJECT_0 {
		return nil
	}
	return errAgentExit
}

// The child runs the same pinned image as the worker. Only the authenticated
// start record can opt the child into virtual files. Missing means Slice 3.
type clipboardAgentStart struct {
	agentConfig
	LazyFiles bool
	Trace     uint64
}

func launchClipboardProxy(ctx context.Context, session uint32, o winclipboard.Options, v2 bool, send clipboardSend) (sessionWatcher, error) {
	user, logon, err := agentLogon(session)
	if err != nil {
		return nil, errAgent
	}
	var nonce [24]byte
	rand.Read(nonce[:])
	name := agentPipePrefix + hex.EncodeToString(nonce[:])
	h, err := createAgentPipe(name, logon)
	if err != nil {
		return nil, errAgent
	}
	var p *agentPipe
	var a *winservice.ClipboardAgent
	success := false
	defer func() {
		if success {
			return // the proxy owns both handles
		}
		if p != nil {
			_ = p.Close()
		} else {
			_ = windows.CloseHandle(h)
		}
		if a != nil {
			_ = recordClipboardAgentExit(ctx, waitClipboardAgentExit(a.Handle, 0))
		}
	}()
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	a, err = winservice.LaunchClipboardAgent(name)
	if err != nil || connectAgent(startup, h, a.Handle) != nil {
		return nil, errAgent
	}
	var pid uint32
	// VerifyProcess inspects the pinned image path, console, user, Primary
	// token, exact Medium IL, elevation, UIAccess and process liveness.
	trace := diag.NewTrace()
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || authenticateAgent(a, user, session, pid, a.VerifyProcess) != nil {
		diag.Record(diag.Event{Trace: trace, Stage: diag.AgentAuthFailed, GrantRev: o.Generation})
		return nil, errAgent
	}
	p = &agentPipe{agentStream: os.NewFile(uintptr(h), "clipboard IPC"), trace: trace}
	deadline, _ := startup.Deadline()
	if p.SetReadDeadline(deadline) != nil || p.challenge() != nil {
		diag.Record(diag.Event{Trace: trace, Stage: diag.AgentAuthFailed, GrantRev: o.Generation})
		return nil, errAgent
	}
	// A limited process handle lets the child verify the image and monitor
	// parent liveness without opening an elevated token or inheriting handles.
	var parent windows.Handle
	self := windows.CurrentProcess()
	limited, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getpid()))
	if err != nil {
		return nil, errAgent
	}
	defer windows.CloseHandle(limited)
	if windows.DuplicateHandle(self, limited, a.Handle, &parent, 0, false, windows.DUPLICATE_SAME_ACCESS) != nil {
		return nil, errAgent
	}
	cfg := clipboardAgentStart{
		agentConfig: agentConfig{Origin: o.Origin, Generation: o.Generation, V2: v2,
			Clipboard: o.AllowedKind(clipboardwire.KindText), Files: o.AllowedKind(clipboardwire.KindFileList), ParentHandle: uintptr(parent)},
		LazyFiles: o.LazyFiles && v2 && o.AllowedKind(clipboardwire.KindFileList) && o.AllowedKind(clipboardwire.KindText),
		Trace:     trace,
	}
	b, _ := json.Marshal(cfg)
	if p.write(agentStart, b) != nil {
		return nil, errAgent
	}
	if _, err = p.expect(agentReady); err != nil || p.SetReadDeadline(time.Time{}) != nil || startup.Err() != nil {
		return nil, errAgent
	}
	proxy := &agentProxy{
		agentPipe: p, ctx: ctx, done: make(chan struct{}),
		lazyFiles: cfg.LazyFiles,
		waitExit:  func() error { return waitClipboardAgentExit(a.Handle, 3*time.Second) },
	}
	success = true
	diag.Record(diag.Event{Trace: trace, Stage: diag.AgentStarted, GrantRev: o.Generation})
	go proxy.receive(o, v2, func(ctx context.Context, b []byte) error {
		// The parent first observes a Medium IL file copy at the first
		// descriptor fragment. Count it once, regardless of group size.
		if cfg.LazyFiles && o.LocalFileCopy != nil && clipboardwire.StartsFileOffer(b) {
			o.LocalFileCopy()
		}
		return send(ctx, b)
	})
	return proxy, nil
}

func clipboardAgentCommand(ctx context.Context, args []string) error {
	return runClipboardAgent(ctx, args, winservice.CheckClipboardAgentSelf)
}

func dialClipboardPipe(name string) (windows.Handle, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, errAgent
	}
	return windows.CreateFile(path, windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
}

func runClipboardAgent(ctx context.Context, args []string, check func() error) error {
	if check() != nil || len(args) != 2 || args[0] != "--pipe" || !strings.HasPrefix(args[1], agentPipePrefix) {
		return errAgent
	}
	nonce, err := hex.DecodeString(strings.TrimPrefix(args[1], agentPipePrefix))
	if err != nil || len(nonce) != 24 || !interactiveWindowStation() {
		return errAgent
	}
	h, err := dialClipboardPipe(args[1])
	if err != nil {
		return errAgent
	}
	p := &agentPipe{agentStream: os.NewFile(uintptr(h), "clipboard IPC")}
	defer p.Close()
	// The SYSTEM worker explicitly owns the first, local-only instance.
	// Do not reply to a challenge until the kernel has identified our parent.
	var pid, session uint32
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return errAgent
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsWellKnown(windows.WinLocalSystemSid) ||
		windows.GetNamedPipeServerProcessId(h, &pid) != nil || pid == 0 || int(pid) != os.Getppid() ||
		windows.ProcessIdToSessionId(pid, &session) != nil || session != windows.WTSGetActiveConsoleSessionId() {
		return errAgent
	}
	if p.SetReadDeadline(time.Now().Add(5*time.Second)) != nil {
		return errAgent
	}
	challenge, err := p.expect(agentChallenge)
	if err != nil || p.write(agentHello, challenge) != nil {
		return errAgent
	}
	data, err := p.expect(agentStart)
	var cfg clipboardAgentStart
	if err != nil || json.Unmarshal(data, &cfg) != nil || p.SetReadDeadline(time.Time{}) != nil {
		return errAgent
	}
	parent := windows.Handle(cfg.ParentHandle)
	if parent == 0 {
		return errAgent
	}
	defer windows.CloseHandle(parent)
	id, err := windows.GetProcessId(parent)
	var image [32768]uint16
	n := uint32(len(image))
	exe, exeErr := os.Executable()
	if err != nil || id != pid || exeErr != nil || windows.QueryFullProcessImageName(parent, 0, &image[0], &n) != nil ||
		!strings.EqualFold(filepath.Clean(windows.UTF16ToString(image[:n])), filepath.Clean(exe)) || check() != nil {
		return errAgent
	}
	ctx, cancel := context.WithCancel(ctx)
	desktop := func() bool {
		return interactiveWindowStation() && residentDesktopState() == hostOrdinaryDesktop
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			status, e := windows.WaitForSingleObject(parent, 100)
			if e != nil || status != uint32(windows.WAIT_TIMEOUT) || !desktop() {
				cancel()
				return
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return cfg.serve(ctx, p, newNativeWatcher, desktop)
}

func (cfg clipboardAgentStart) serve(ctx context.Context, p *agentPipe, watch clipboardWatch, desktop func() bool) error {
	p.trace = cfg.Trace
	if cfg.LazyFiles {
		if !cfg.V2 || !cfg.Clipboard || !cfg.Files {
			return errAgent
		}
		ctx = context.WithValue(ctx, agentLazyFilesKey{}, true)
	}
	return serveClipboardAgent(ctx, p, cfg.agentConfig, watch, desktop)
}
