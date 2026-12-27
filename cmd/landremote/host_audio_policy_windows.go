package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
	"landremote/internal/wininput"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
)

var errHostConsole = errors.New("audio: unverified local console")

// All login facts must come from one primary token. Copy the SIDs before
// releasing the token and never expose them in diagnostics or signaling.
func hostAudioLogin(token windows.Token, session uint32) (hostConsoleIdentity, error) {
	var id hostConsoleIdentity
	var size uint32
	if err := windows.GetTokenInformation(token, windows.TokenSessionId, (*byte)(unsafe.Pointer(&id.SessionID)), 4, &size); err != nil ||
		size != 4 || session == 0 || session == ^uint32(0) || id.SessionID != session {
		return hostConsoleIdentity{}, errHostConsole
	}
	// TOKEN_STATISTICS, identical fixed layout on 32- and 64-bit Windows.
	var stats struct {
		ID, Auth                                            windows.LUID
		Expiry                                              int64
		Type, Level, Charged, Available, Groups, Privileges uint32
		Modified                                            windows.LUID
	}
	const bytes = uint32(unsafe.Sizeof(stats))
	if err := windows.GetTokenInformation(token, windows.TokenStatistics, (*byte)(unsafe.Pointer(&stats)), bytes, &size); err != nil ||
		size != bytes || stats.Type != windows.TokenPrimary || stats.Auth == (windows.LUID{}) {
		return hostConsoleIdentity{}, errHostConsole
	}
	id.AuthenticationID = uint64(uint32(stats.Auth.HighPart))<<32 | uint64(stats.Auth.LowPart)
	user, err := token.GetTokenUser()
	if err != nil || !user.User.Sid.IsValid() || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) ||
		user.User.Sid.IsWellKnown(windows.WinAnonymousSid) {
		return hostConsoleIdentity{}, errHostConsole
	}
	id.UserSID = user.User.Sid.String()
	groups, err := token.GetTokenGroups()
	if err != nil {
		return hostConsoleIdentity{}, errHostConsole
	}
	interactive := false
	for _, group := range groups.AllGroups() {
		enabled := group.Attributes&windows.SE_GROUP_ENABLED != 0 && group.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0
		switch {
		case group.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID:
			if !enabled || id.LogonSID != "" || !group.Sid.IsWellKnown(windows.WinLogonIdsSid) {
				return hostConsoleIdentity{}, errHostConsole
			}
			id.LogonSID = group.Sid.String()
		case group.Sid.IsWellKnown(windows.WinInteractiveSid):
			interactive = enabled
		case group.Sid.IsWellKnown(windows.WinRemoteLogonIdSid), group.Sid.IsWellKnown(windows.WinNetworkSid):
			return hostConsoleIdentity{}, errHostConsole
		}
	}
	if !interactive || id.UserSID == "" || id.LogonSID == "" {
		return hostConsoleIdentity{}, errHostConsole
	}
	return id, nil
}

// A resident or CLI started with Run As may have a perfectly valid
// interactive token in somebody else's session. Require the shell's login.
func hostAudioShellLogin(id hostConsoleIdentity) bool {
	var pid uint32
	hwnd := windows.GetShellWindow()
	if tid, _ := windows.GetWindowThreadProcessId(hwnd, &pid); tid == 0 || pid == 0 {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	shell, err := hostAudioLogin(token, id.SessionID)
	return err == nil && shell == id && windows.GetShellWindow() == hwnd
}

func singleAudioConsole(session uint32, entries []windows.WTS_SESSION_INFO) bool {
	if session == 0 || session == ^uint32(0) {
		return false
	}
	found := false
	for _, entry := range entries {
		switch {
		case entry.SessionID == session:
			if found || entry.State != windows.WTSActive {
				return false
			}
			found = true
		case entry.SessionID == 0, entry.State == windows.WTSListen:
			// Session 0 services and listeners are not interactive logins.
		default:
			// Includes disconnected, shadow and unclassified sessions.
			return false
		}
	}
	return found
}

func hostAudioLocalSession(session uint32) bool {
	var entries *windows.WTS_SESSION_INFO
	var count uint32
	if windows.WTSEnumerateSessions(0, 0, 1, &entries, &count) != nil || entries == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(entries)))
	if !singleAudioConsole(session, unsafe.Slice(entries, count)) || !audioSessionActive(session) {
		return false
	}
	const wtsClientProtocolType = 16
	var protocol *uint16
	var size uint32
	ok, _, _ := audioQuerySession.Call(0, uintptr(session), wtsClientProtocolType,
		uintptr(unsafe.Pointer(&protocol)), uintptr(unsafe.Pointer(&size)))
	if protocol == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(protocol)))
	return ok != 0 && size == 2 && *protocol == 0 // WTS_PROTOCOL_TYPE_CONSOLE
}

// WTS may filter the session list for ordinary users. Independently reject
// any process outside the services and target sessions. Reuse a bounded
// scratch buffer for the observer, retaining no process data between checks.
var hostAudioProcesses struct {
	sync.Mutex
	buf []byte
}

func hostAudioWorkerCreated(session, pid uint32) uint64 {
	p := &hostAudioProcesses
	p.Lock()
	defer p.Unlock()
	if len(p.buf) == 0 {
		p.buf = make([]byte, 1<<20)
	}
	for {
		var size uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&p.buf[0]), uint32(len(p.buf)), &size)
		if err == windows.STATUS_INFO_LENGTH_MISMATCH && len(p.buf) < 32<<20 {
			clear(p.buf)
			p.buf = make([]byte, 2*len(p.buf))
			continue
		}
		defer clear(p.buf)
		if err != nil || size > uint32(len(p.buf)) {
			return 0
		}
		return audioProcessSession(p.buf[:size], session, pid)
	}
}

func audioProcessSession(buf []byte, session, pid uint32) uint64 {
	const header = uint32(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{}))
	var created uint64
	services := false
	for len(buf) >= int(header) {
		entry := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[0]))
		if entry.SessionID != 0 && entry.SessionID != session {
			return 0
		}
		services = services || entry.SessionID == 0
		if entry.UniqueProcessID == uintptr(pid) {
			if entry.SessionID != session || entry.CreateTime <= 0 || created != 0 {
				return 0
			}
			created = uint64(entry.CreateTime)
		}
		next := entry.NextEntryOffset
		if next == 0 && services {
			return created
		}
		if next < header || next > uint32(len(buf)) || next%uint32(unsafe.Alignof(*entry)) != 0 {
			return 0
		}
		buf = buf[next:]
	}
	return 0
}

func readHostConsole() (hostConsoleIdentity, error) {
	session := windows.WTSGetActiveConsoleSessionId()
	if session == 0 || session == ^uint32(0) {
		return hostConsoleIdentity{}, errHostConsole
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return hostConsoleIdentity{}, errHostConsole
	}
	system := user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
	if system {
		// Never derive the interactive identity from the service's token.
		if windows.WTSQueryUserToken(session, &token) != nil {
			return hostConsoleIdentity{}, errHostConsole
		}
		defer token.Close()
	}
	id, err := hostAudioLogin(token, session)
	if err != nil || (!system && !hostAudioShellLogin(id)) {
		return hostConsoleIdentity{}, errHostConsole
	}
	// Session 0 cannot prove the target desktop. Only a worker actually
	// running in the verified physical session can attest WinSta0\Default.
	id.WorkerID = windows.GetCurrentProcessId()
	id.WorkerCreated = hostAudioWorkerCreated(session, id.WorkerID)
	if id.WorkerCreated == 0 || !hostAudioLocalSession(session) || !interactiveWindowStation() ||
		!wininput.OrdinaryDesktopActive() || windows.WTSGetActiveConsoleSessionId() != session {
		return hostConsoleIdentity{}, errHostConsole
	}
	return id, nil
}

// Over-the-shoulder administrators cannot choose another account's file.
// UAC split tokens may have different LUIDs. Verify the linked primary token
// of the OS-pinned caller against this exact interactive login in that case.
func audioAdminMatches(c winmanage.Caller, u winmanage.ConsoleUser) bool {
	if !c.AdminEnabled || !c.Elevated || c.UserSID != u.UserSID || c.SessionID != u.SessionID || c.AuthID == 0 {
		return false
	}
	if c.LogonSID == u.LogonSID && c.AuthID == u.AuthID {
		return true
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, c.PID)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(p)
	var t windows.Token
	var start, end, kernel, user windows.Filetime
	if windows.GetProcessTimes(p, &start, &end, &kernel, &user) != nil || uint64(start.HighDateTime)<<32|uint64(start.LowDateTime) != c.ProcessCreated ||
		windows.OpenProcessToken(p, windows.TOKEN_QUERY, &t) != nil {
		return false
	}
	defer t.Close()
	linked, err := t.GetLinkedToken()
	if err != nil {
		return false
	}
	defer linked.Close()
	id, err := hostAudioLogin(linked, u.SessionID)
	return err == nil && id.UserSID == u.UserSID && id.LogonSID == u.LogonSID && id.AuthenticationID == u.AuthID
}

// Emergency WELCOME always binds the current worker, including before Qt's
// first status poll. Obtain that routing hint on the emergency listener itself.
// This exchange carries only a nonce and public installation ID. Re-dial via
// winmanage for the full two-sided identity checks before sending any command.
func emergencyEpoch(ctx context.Context, cfg winmanage.ClientConfig) (string, error) {
	name, err := cfg.Endpoint.Name()
	if err != nil {
		return "", err
	}
	c, err := winio.DialPipeAccessImpLevel(ctx, name, winmanage.ClientAccess, winio.PipeImpLevelIdentification)
	if err != nil {
		return "", err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	fd, ok := c.(interface{ Fd() uintptr })
	var pid uint32
	if !ok || windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &pid) != nil || pid != cfg.Server.PID {
		return "", winmanage.ErrIdentity
	}
	hello := manageipc.NewHello(manageipc.Emergency, cfg.Endpoint.InstallationID, "")
	if err := manageipc.WriteHello(c, hello); err != nil {
		return "", err
	}
	w, err := manageipc.ReadWelcome(c)
	if err != nil || !manageipc.ValidID(w.WorkerEpoch) {
		return "", winmanage.ErrIdentity
	}
	if _, err = manageipc.NewSession(hello, w, false); err != nil {
		return "", err
	}
	return w.WorkerEpoch, nil
}

func managedAudioExchange(ctx context.Context, loc installationLocator, q hostAudioRequest) (hostAudioStatus, error) {
	none := unavailableAudio()
	if !q.valid() {
		return none, manageipc.ErrInvalidFrame
	}
	login, err := winservice.CurrentConsoleUser()
	if err != nil {
		return none, err
	}
	server, err := managerBinding(loc)
	if err != nil {
		return none, err
	}
	var console winmanage.Console
	console.Update(login)
	defer console.Invalidate()
	cfg := winmanage.ClientConfig{Endpoint: winmanage.Endpoint{InstallationID: loc.ID, Channel: manageipc.Control}, Server: server,
		ServiceName: defaultServiceName, Console: &console}
	req := manageipc.Request{Operation: "audio.status"}
	switch q.Op {
	case audioStopOp:
		cfg.Endpoint.Channel = manageipc.Emergency
		req.Operation, req.OperationID = "audio.stop", q.RequestID
		cfg.WorkerEpoch, err = emergencyEpoch(ctx, cfg)
		if err != nil {
			return none, err
		}
	case audioApplyOp:
		cfg.Endpoint.Channel = manageipc.Admin
		req.Operation, req.OperationID = "audio.apply", q.RequestID
		generation, _ := audioGeneration(q.ExpectedGeneration)
		req.IfRevision = &generation
		req.Body, err = json.Marshal(manageipc.AudioChoice{Worker: q.WorkerInstance, Mode: q.Intent, Consent: new(uint32(q.Consent))})
		if err != nil {
			return none, err
		}
	}
	c, err := winmanage.Dial(ctx, cfg)
	if err != nil {
		return none, err
	}
	defer c.Close()
	r, err := c.Invoke(ctx, req)
	if err != nil {
		return none, err
	}
	return readAudioProjection(r)
}

func requestManagedAudio(ctx context.Context, loc installationLocator, q hostAudioRequest) (hostAudioStatus, error) {
	if q.Op != audioApplyOp {
		return managedAudioExchange(ctx, loc, q)
	}
	s, err := managedAudioExchange(ctx, loc, audioQuery())
	if err != nil || !s.CanElevate || q.Intent != "endpoint" || !q.valid() {
		return s, manageipc.ErrAccessDenied
	}
	if q.WorkerInstance != s.WorkerInstance || q.ExpectedGeneration != s.Generation {
		return s, manageipc.ErrConflict
	}
	pin, err := pinImage(loc.Offline)
	if err != nil {
		return s, err
	}
	defer windows.CloseHandle(pin)
	if err = waitAudioApproval(ctx, loc.Offline.Path, q); err != nil {
		return unavailableAudio(), err
	}
	// Never report the snapshot from before the UAC prompt as its result.
	s, err = managedAudioExchange(ctx, loc, audioQuery())
	if err != nil {
		return unavailableAudio(), err
	}
	if s.WorkerInstance != q.WorkerInstance || s.Generation == q.ExpectedGeneration || s.Configured != q.Intent || !s.Saved {
		return s, manageipc.ErrConflict
	}
	return s, nil
}

// Wait on the exact ShellExecuteEx child. A separate stop invocation can
// advance the generation at any time, including during the UAC prompt.
func waitAudioApproval(ctx context.Context, path string, q hostAudioRequest) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(1) {
		return err
	}
	defer windows.CoUninitialize()
	var si struct {
		Size, Mask                        uint32
		Window                            windows.Handle
		Verb, File, Parameters, Directory *uint16
		Show                              int32
		Instance                          windows.Handle
		IDList                            uintptr
		Class                             *uint16
		ClassKey                          windows.Handle
		HotKey                            uint32
		Icon, Process                     windows.Handle
	}
	const noCloseProcess, noAsync, noUI = 0x40, 0x100, 0x400
	si.Size, si.Mask, si.Show = uint32(unsafe.Sizeof(si)), noCloseProcess|noAsync|noUI, windows.SW_HIDE
	si.Verb, _ = windows.UTF16PtrFromString("runas")
	si.File, _ = windows.UTF16PtrFromString(path)
	si.Directory, _ = windows.UTF16PtrFromString(filepath.Dir(path))
	// Public correlation data only. No argument can assert consent.
	started := strconv.FormatInt(int64(windows.DurationSinceBoot()), 10)
	si.Parameters, _ = windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{"host-audio-approve", q.RequestID, q.ExpectedGeneration, q.WorkerInstance, started}))
	execute := windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")
	ok, _, _ := execute.Call(uintptr(unsafe.Pointer(&si)))
	if ok == 0 || si.Process == 0 {
		return manageipc.ErrAccessDenied
	}
	defer windows.CloseHandle(si.Process)
	for ctx.Err() == nil {
		state, err := windows.WaitForSingleObject(si.Process, 100)
		if err != nil {
			return err
		}
		if state == uint32(windows.WAIT_TIMEOUT) {
			continue
		}
		var code uint32
		if state != windows.WAIT_OBJECT_0 || windows.GetExitCodeProcess(si.Process, &code) != nil || code != 0 {
			return manageipc.ErrAccessDenied
		}
		return nil
	}
	return ctx.Err()
}

func confirmEndpoint() bool {
	title, _ := windows.UTF16PtrFromString("LandRemote · 本机声音共享")
	text, _ := windows.UTF16PtrFromString("允许远程连接共享本机默认播放设备的声音吗？默认设备会随系统设置变化。")
	answer, err := windows.MessageBox(0, text, title, windows.MB_YESNO|windows.MB_ICONWARNING|windows.MB_DEFBUTTON2|windows.MB_SETFOREGROUND)
	return err == nil && answer == 6 // IDYES
}

func approveManagedAudio(ctx context.Context, loc installationLocator, args []string) error {
	if len(args) != 4 || !windows.GetCurrentProcessToken().IsElevated() {
		return errHostAudioDenied
	}
	q := hostAudioRequest{Version: 1, Op: audioApplyOp, Intent: "endpoint", RequestID: args[0], ExpectedGeneration: args[1], WorkerInstance: args[2]}
	started, err := strconv.ParseInt(args[3], 10, 64)
	current := func() bool {
		age := windows.DurationSinceBoot() - time.Duration(started)
		return started > 0 && age >= 0 && age < 50*time.Second && wininput.OrdinaryDesktopActive()
	}
	if err != nil || !q.valid() || !current() || !confirmEndpoint() || !current() {
		return errHostAudioDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = managedAudioExchange(ctx, loc, q)
	return err
}

func audioMaintenanceReady(ctx context.Context) bool {
	p, loc := probeWindowsStartup([]string{"host-audio-control"})
	switch DetectManagedMode(p) {
	case Standalone:
		return localHostAudio.Load() == nil
	case ManagedClient, Maintenance:
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		s, err := managedAudioExchange(ctx, loc, audioQuery())
		return err == nil && s.Capable && s.Saved && s.Applied && s.Revoked && s.State == "off" && s.Configured == "off"
	}
	return false
}

// Unmanaged capture is opt-in for one foreground run. A session-local,
// deny-only event lets a separate Qt emergency process also fence that
// run. The event can never grant access or attest native shutdown.
const standaloneAudioStop = `Local\LandRemote-StopHostAudio-v1`

func standaloneAudioControl(_ context.Context, q hostAudioRequest) (hostAudioStatus, error) {
	s := unavailableAudio()
	s.Reason = "未托管，需在本机为本次运行确认共享"
	if q.Op != audioStopOp {
		return s, errHostAudioDenied
	}
	name, _ := windows.UTF16PtrFromString(standaloneAudioStop)
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, name)
	if err != nil {
		return s, err
	}
	defer windows.CloseHandle(h)
	if err := windows.SetEvent(h); err != nil {
		return s, err
	}
	s.Reason = "已请求停止本次共享，未确认主机关闭"
	return s, manageipc.ErrPending
}

func confirmRunAudio(ctx context.Context) (func(), error) {
	if _, err := audioInstallationLocator(); !errors.Is(err, errAudioUnmanaged) {
		return nil, errHostAudioDenied
	}
	id, err := readHostConsole()
	if err != nil || !id.valid() || isSystemSession(id.SessionID) {
		return nil, errHostAudioDenied
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + id.LogonSID + ")")
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	name, _ := windows.UTF16PtrFromString(standaloneAudioStop)
	event, err := windows.CreateEvent(&sa, 1, 0, name)
	if err != nil {
		if event != 0 {
			_ = windows.CloseHandle(event)
		}
		return nil, errHostAudioDenied
	}
	live := func() bool {
		state, err := windows.WaitForSingleObject(event, 0)
		return ctx.Err() == nil && err == nil && state == uint32(windows.WAIT_TIMEOUT)
	}
	r := newHostAudioRuntime(id, live)
	if !confirmEndpoint() {
		windows.CloseHandle(event)
		return nil, errHostAudioDenied
	}
	fresh, err := readHostConsole()
	if err != nil || fresh != id || !live() || !localHostAudio.CompareAndSwap(nil, r) {
		windows.CloseHandle(event)
		return nil, errHostAudioDenied
	}
	_, _ = r.receive(manageipc.AudioSnapshot{Revision: 1, Generation: new(uint64(1)), Mode: "endpoint"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.close()
		for live() {
			if result, err := windows.WaitForSingleObject(event, 50); err != nil || result != uint32(windows.WAIT_TIMEOUT) {
				break
			}
		}
	}()
	return func() { _ = windows.SetEvent(event); <-done; _ = windows.CloseHandle(event) }, nil
}
