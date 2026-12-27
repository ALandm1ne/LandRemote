package winmanage

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

type ProcessClass string

const (
	ServiceProcess      ProcessClass = "service"
	ConsoleProcess      ProcessClass = "interactive"
	ApprovalProcess     ProcessClass = "approval"
	WorkerProcess       ProcessClass = "worker"
	ViewerProcess       ProcessClass = "viewer"
	MaintenanceProcess  ProcessClass = "maintenance"
	systemSID                        = "S-1-5-18"
	mediumRID                        = 0x2000
	highRID                          = 0x3000
	systemRID                        = 0x4000
	tokenIsAppContainer              = 29
)

// Caller contains OS evidence. ProcessClass is bound by local installation
// policy after the pinned process and its image have been verified.
type Caller struct {
	UserSID        string
	LogonSID       string
	AuthID         uint64
	SessionID      uint32
	PID            uint32
	ParentPID      uint32
	ProcessCreated uint64
	IntegrityRID   uint32
	Elevated       bool
	AdminEnabled   bool
	Restricted     bool
	AppContainer   bool
	UIAccess       bool
	Interactive    bool
	Network        bool
	Anonymous      bool
	ProcessClass   ProcessClass
	ConsoleEpoch   uint64
}

func (c Caller) system() bool {
	return c.UserSID == systemSID && c.IntegrityRID >= systemRID
}

func (c Caller) allowed(channel manageipc.Channel, server bool, lease consoleLease) bool {
	if !channel.Valid() || c.PID == 0 || c.ProcessCreated == 0 || c.UserSID == "" || c.AuthID == 0 ||
		c.Restricted || c.AppContainer || c.UIAccess || c.Network || c.Anonymous ||
		c.IntegrityRID < mediumRID || c.SessionID == UnknownConsole || c.ConsoleEpoch != lease.epoch {
		return false
	}
	if server {
		if channel == manageipc.View {
			return lease.valid() && c.system() && c.ProcessClass == WorkerProcess && c.SessionID == lease.SessionID
		}
		return c.system() && c.SessionID == 0 && c.ProcessClass == ServiceProcess
	}
	if channel == manageipc.Maint && c.system() {
		return c.ProcessClass == MaintenanceProcess && c.SessionID == 0
	}
	if !lease.valid() || c.SessionID != lease.SessionID {
		return false
	}
	if channel == manageipc.Worker {
		return c.ProcessClass == WorkerProcess && c.system()
	}
	if c.system() || !c.Interactive || c.LogonSID == "" {
		return false
	}
	switch channel {
	case manageipc.Admin, manageipc.Maint:
		// Over-the-shoulder elevation can have a distinct account and LUID.
		return c.AdminEnabled && c.Elevated && c.IntegrityRID >= highRID &&
			(channel == manageipc.Admin && c.ProcessClass == ApprovalProcess ||
				channel == manageipc.Maint && c.ProcessClass == MaintenanceProcess)
	case manageipc.Control, manageipc.Emergency, manageipc.View:
		return c.UserSID == lease.UserSID && c.LogonSID == lease.LogonSID && c.AuthID == lease.AuthID &&
			(channel == manageipc.View && c.ProcessClass == ViewerProcess ||
				channel != manageipc.View && c.ProcessClass == ConsoleProcess)
	}
	return false
}

func queryToken[T any](token windows.Token, class uint32, v *T) error {
	var n uint32
	size := uint32(unsafe.Sizeof(*v))
	if err := windows.GetTokenInformation(token, class, (*byte)(unsafe.Pointer(v)), size, &n); err != nil {
		return err
	}
	if n != size {
		return ErrIdentity
	}
	return nil
}

// TOKEN_STATISTICS. The authentication LUID is independent of token ID,
// which changes when Windows creates the Identification token.
type tokenStats struct {
	ID, Auth                                            windows.LUID
	Expiry                                              int64
	Type, Level, Charged, Available, Groups, Privileges uint32
	Modified                                            windows.LUID
}

func tokenFacts(token windows.Token, identification bool) (Caller, error) {
	var c Caller
	var stats tokenStats
	if err := queryToken(token, windows.TokenStatistics, &stats); err != nil {
		return c, err
	}
	if identification {
		if stats.Type != windows.TokenImpersonation || stats.Level != windows.SecurityIdentification {
			return c, ErrIdentity
		}
	} else if stats.Type != windows.TokenPrimary {
		return c, ErrIdentity
	}
	c.AuthID = uint64(uint32(stats.Auth.HighPart))<<32 | uint64(stats.Auth.LowPart)
	user, err := token.GetTokenUser()
	if err != nil {
		return c, err
	}
	c.UserSID = user.User.Sid.String()
	c.Anonymous = user.User.Sid.IsWellKnown(windows.WinAnonymousSid)
	groups, err := token.GetTokenGroups()
	if err != nil {
		return c, err
	}
	for _, g := range groups.AllGroups() {
		enabled := g.Attributes&windows.SE_GROUP_ENABLED != 0 && g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0
		switch {
		case g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID:
			if c.LogonSID != "" || !g.Sid.IsWellKnown(windows.WinLogonIdsSid) {
				return c, ErrIdentity
			}
			c.LogonSID = g.Sid.String()
		case g.Attributes&windows.SE_GROUP_INTEGRITY != 0:
			// Parse the canonical label rather than retaining a pointer into
			// the variable-length token groups buffer across a syscall.
			label, ok := strings.CutPrefix(g.Sid.String(), "S-1-16-")
			rid, err := strconv.ParseUint(label, 10, 32)
			if !ok || err != nil || c.IntegrityRID != 0 {
				return c, ErrIdentity
			}
			c.IntegrityRID = uint32(rid)
		case g.Sid.IsWellKnown(windows.WinInteractiveSid):
			c.Interactive = enabled
		case g.Sid.IsWellKnown(windows.WinNetworkSid), g.Sid.IsWellKnown(windows.WinRemoteLogonIdSid):
			c.Network = true
		case g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
			c.AdminEnabled = enabled
		}
	}
	if err = queryToken(token, windows.TokenSessionId, &c.SessionID); err != nil {
		return c, err
	}
	var elevated, app, ui uint32
	if err = queryToken(token, windows.TokenElevation, &elevated); err != nil {
		return c, err
	}
	if err = queryToken(token, tokenIsAppContainer, &app); err != nil {
		return c, err
	}
	if err = queryToken(token, windows.TokenUIAccess, &ui); err != nil {
		return c, err
	}
	c.Elevated, c.AppContainer, c.UIAccess = elevated != 0, app != 0, ui != 0
	// Query the restricting SID count directly. UAC filtering alone is
	// not a restriction and grants no administrator capability.
	var restricted windows.Tokengroups
	var n uint32
	err = windows.GetTokenInformation(token, windows.TokenRestrictedSids, (*byte)(unsafe.Pointer(&restricted)), uint32(unsafe.Sizeof(restricted)), &n)
	if err != nil && err != windows.ERROR_INSUFFICIENT_BUFFER {
		return c, err
	}
	c.Restricted = err != nil || restricted.GroupCount != 0
	return c, nil
}

var impersonate = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

// Only run after the complete, bounded HELLO. No callbacks, file or pipe
// I/O, or goroutine dispatch occur while the temporary token is installed.
func identify(h windows.Handle) (Caller, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if ok, _, err := impersonate.Call(uintptr(h)); ok == 0 {
		return Caller{}, err
	}
	defer func() {
		if windows.RevertToSelf() != nil {
			// Never release a contaminated thread to Go. No clean-exit
			// acknowledgement can be sent, so supervision must fence it.
			os.Exit(125)
		}
	}()
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token); err != nil {
		return Caller{}, err
	}
	defer token.Close()
	return tokenFacts(token, true)
}
