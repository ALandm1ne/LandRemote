package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/winclipboard"
	"landremote/internal/winservice"
)

const agentPipePrefix = `\\.\pipe\LandRemote-Clipboard-`
const systemUserSID = "S-1-5-18"

func newNativeWatcher(o winclipboard.Options) (sessionWatcher, error) {
	return winclipboard.NewWatcher(o)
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
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || authenticateAgent(a, user, session, pid, a.VerifyProcess) != nil {
		return nil, errAgent
	}
	p = &agentPipe{agentStream: os.NewFile(uintptr(h), "clipboard IPC")}
	deadline, _ := startup.Deadline()
	if p.SetReadDeadline(deadline) != nil || p.challenge() != nil {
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
		waitExit: func() error { return waitClipboardAgentExit(a.Handle, 3*time.Second) },
	}
	success = true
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			status, e := windows.WaitForSingleObject(parent, 100)
			if e != nil || status != uint32(windows.WAIT_TIMEOUT) {
				cancel()
				return
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return cfg.serve(ctx, p, newNativeWatcher, func() bool {
		return interactiveWindowStation() && residentDesktopState() == hostOrdinaryDesktop
	})
}

func (cfg clipboardAgentStart) serve(ctx context.Context, p *agentPipe, watch clipboardWatch, desktop func() bool) error {
	if cfg.LazyFiles {
		if !cfg.V2 || !cfg.Clipboard || !cfg.Files {
			return errAgent
		}
		ctx = context.WithValue(ctx, agentLazyFilesKey{}, true)
	}
	return serveClipboardAgent(ctx, p, cfg.agentConfig, watch, desktop)
}
