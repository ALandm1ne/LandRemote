package winservice

import (
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/winmanage"
)

var querySession = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// WTSINFOEXW starts with Level and the 8-byte aligned WTSINFOEX_LEVEL_W
// union. Only the common level-one prefix is needed on supported Windows.
type sessionInfoPrefix struct {
	Level, Padding, SessionID, State, Flags uint32
}

func (info *sessionInfoPrefix) unlocked(id uint32) bool {
	const wtsSessionStateUnlock = 1
	return info != nil && info.Level == 1 && info.SessionID == id &&
		info.State == windows.WTSActive && info.Flags == wtsSessionStateUnlock
}

func checkConsole(id uint32) error {
	if id == 0 || id == invalidConsoleSession || windows.WTSGetActiveConsoleSessionId() != id {
		return winmanage.ErrIdentity
	}
	const wtsSessionInfoEx = 25
	var header *sessionInfoPrefix
	var size uint32
	ok, _, err := querySession.Call(0, uintptr(id), wtsSessionInfoEx,
		uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return err
	}
	if header != nil {
		defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(header)))
	}
	if uintptr(size) < unsafe.Sizeof(*header) || !header.unlocked(id) {
		return winmanage.ErrIdentity
	}
	return nil
}

// ActiveConsoleUser is the service-side login observation. Session ID alone
// can be reused and does not prove either an unlocked desktop or a login.
func ActiveConsoleUser() (winmanage.ConsoleUser, error) {
	id := windows.WTSGetActiveConsoleSessionId()
	if err := checkConsole(id); err != nil {
		return winmanage.ConsoleUser{}, err
	}
	var token windows.Token
	if err := windows.WTSQueryUserToken(id, &token); err != nil {
		return winmanage.ConsoleUser{}, err
	}
	defer token.Close()
	return consoleTokenUser(id, token)
}

// CurrentConsoleUser uses the caller's own token. A medium-integrity client
// has no reason to open another user's token or query a SYSTEM worker.
func CurrentConsoleUser() (winmanage.ConsoleUser, error) {
	return consoleTokenUser(windows.WTSGetActiveConsoleSessionId(), windows.GetCurrentProcessToken())
}

func consoleTokenUser(id uint32, token windows.Token) (winmanage.ConsoleUser, error) {
	var none winmanage.ConsoleUser
	info, err := inspectClipboardToken(token)
	if err != nil {
		return none, err
	}
	if !info.Primary || !info.Interactive || info.UIAccess || info.Integrity < IntegrityMedium ||
		info.UserSID == systemSID || info.SessionID != id {
		return none, winmanage.ErrIdentity
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return none, err
	}
	var logon string
	for _, g := range groups.AllGroups() {
		if g.Sid.IsWellKnown(windows.WinNetworkSid) || g.Sid.IsWellKnown(windows.WinRemoteLogonIdSid) {
			return none, winmanage.ErrIdentity
		}
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			if logon != "" || !g.Sid.IsWellKnown(windows.WinLogonIdsSid) {
				return none, winmanage.ErrIdentity
			}
			logon = g.Sid.String()
		}
	}
	var stats struct { // TOKEN_STATISTICS
		ID, Auth                                            windows.LUID
		Expiry                                              int64
		Type, Level, Charged, Available, Groups, Privileges uint32
		Modified                                            windows.LUID
	}
	var n uint32
	size := uint32(unsafe.Sizeof(stats))
	if err := windows.GetTokenInformation(token, windows.TokenStatistics, (*byte)(unsafe.Pointer(&stats)), size, &n); err != nil {
		return none, err
	}
	auth := uint64(uint32(stats.Auth.HighPart))<<32 | uint64(stats.Auth.LowPart)
	if n != size || auth == 0 || logon == "" {
		return none, winmanage.ErrIdentity
	}
	if err := checkConsole(id); err != nil {
		return none, err
	}
	return winmanage.ConsoleUser{SessionID: id, UserSID: info.UserSID, LogonSID: logon, AuthID: auth}, nil
}
