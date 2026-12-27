package main

import (
	"errors"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/wininput"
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
