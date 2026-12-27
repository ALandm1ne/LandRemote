package winmanage

import (
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Image is the file identity from the protected installation manifest.
// Only this trusted path may be opened, never a path supplied by a peer.
type Image struct {
	Path         string
	VolumeSerial uint32
	FileIndex    uint64
}

type Binding struct {
	InstallationID            string
	Class                     ProcessClass
	PID, ParentPID, SessionID uint32
	ProcessCreated            uint64
	Image                     Image
}

type process struct {
	h     windows.Handle
	facts Caller
	name  string
}

var (
	kernel32        = windows.NewLazySystemDLL("kernel32.dll")
	clientSessionID = kernel32.NewProc("GetNamedPipeClientSessionId")
	serverSessionID = kernel32.NewProc("GetNamedPipeServerSessionId")
)

func pipeSession(fn *windows.LazyProc, h windows.Handle) (uint32, error) {
	var id uint32
	ok, _, err := fn.Call(uintptr(h), uintptr(unsafe.Pointer(&id)))
	if ok == 0 {
		return 0, err
	}
	return id, nil
}

// Both ends must agree with the OS, including our own side of the pipe.
func pipePeer(h windows.Handle, server bool) (pid, session uint32, err error) {
	var cp, sp, local uint32
	if err = windows.GetNamedPipeClientProcessId(h, &cp); err != nil {
		return
	}
	if err = windows.GetNamedPipeServerProcessId(h, &sp); err != nil {
		return
	}
	cs, err := pipeSession(clientSessionID, h)
	if err != nil {
		return
	}
	ss, err := pipeSession(serverSessionID, h)
	if err != nil {
		return
	}
	me := windows.GetCurrentProcessId()
	if err = windows.ProcessIdToSessionId(me, &local); err != nil {
		return
	}
	if server {
		if me == cp && local == cs {
			return sp, ss, nil
		}
	} else if me == sp && local == ss {
		return cp, cs, nil
	}
	return 0, 0, ErrIdentity
}

func processFacts(h windows.Handle) (Caller, string, error) {
	var basic windows.PROCESS_BASIC_INFORMATION
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&basic), uint32(unsafe.Sizeof(basic)), nil); err != nil {
		return Caller{}, "", err
	}
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &start, &exit, &kernel, &user); err != nil {
		return Caller{}, "", err
	}
	if basic.ExitStatus != windows.STATUS_PENDING || exit != (windows.Filetime{}) {
		return Caller{}, "", ErrIdentity
	}
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return Caller{}, "", err
	}
	var token windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token); err != nil {
		return Caller{}, "", err
	}
	defer token.Close()
	c, err := tokenFacts(token, false)
	if err != nil {
		return Caller{}, "", err
	}
	c.PID = uint32(basic.UniqueProcessId)
	c.ParentPID = uint32(basic.InheritedFromUniqueProcessId)
	c.ProcessCreated = uint64(start.HighDateTime)<<32 | uint64(start.LowDateTime)
	return c, windows.UTF16ToString(buf[:n]), nil
}

func pinPeer(h windows.Handle, server bool) (*process, error) {
	pid, session, err := pipePeer(h, server)
	if err != nil {
		return nil, err
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	facts, name, err := processFacts(p)
	if err != nil || facts.PID != pid || facts.SessionID != session {
		windows.CloseHandle(p)
		if err != nil {
			return nil, err
		}
		return nil, ErrIdentity
	}
	return &process{p, facts, name}, nil
}

func (p *process) close() { _ = windows.CloseHandle(p.h) }

func (p *process) verify(h windows.Handle, server bool, expected Binding, endpoint Endpoint, lease consoleLease) (Caller, error) {
	pid, sid, err := pipePeer(h, server)
	if err != nil {
		return Caller{}, err
	}
	c, name, err := processFacts(p.h)
	if err != nil {
		return Caller{}, err
	}
	if c != p.facts || name != p.name || pid != c.PID || sid != c.SessionID ||
		expected.InstallationID != endpoint.InstallationID || expected.PID != pid ||
		expected.SessionID != sid || expected.ParentPID != c.ParentPID || expected.ProcessCreated != c.ProcessCreated ||
		!expected.Image.matches(name) {
		return Caller{}, ErrIdentity
	}
	c.ProcessClass = expected.Class
	c.ConsoleEpoch = lease.epoch
	if !c.allowed(endpoint.Channel, server, lease) || lease.epoch != 0 && !lease.current() {
		return Caller{}, ErrIdentity
	}
	return c, nil
}

func (p *process) sameToken(c Caller) bool {
	c.PID, c.ParentPID, c.ProcessCreated = p.facts.PID, p.facts.ParentPID, p.facts.ProcessCreated
	return c == p.facts
}

func (img Image) matches(actual string) bool {
	if !strings.EqualFold(img.Path, actual) || img.FileIndex == 0 || !filepath.IsAbs(img.Path) ||
		len(filepath.VolumeName(img.Path)) != 2 || filepath.Clean(img.Path) != img.Path {
		return false
	}
	path, err := windows.UTF16PtrFromString(img.Path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil {
		return false
	}
	return info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0 &&
		info.NumberOfLinks == 1 && info.VolumeSerialNumber == img.VolumeSerial &&
		uint64(info.FileIndexHigh)<<32|uint64(info.FileIndexLow) == img.FileIndex
}

// runningPID is called on both sides of opening and pinning the service.
// The SCM name comes from the protected locator, not HELLO.
func runningPID(service string) (uint32, error) {
	if service == "" {
		return 0, ErrIdentity
	}
	name, err := windows.UTF16PtrFromString(service)
	if err != nil {
		return 0, err
	}
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, err
	}
	defer windows.CloseServiceHandle(m)
	s, err := windows.OpenService(m, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, err
	}
	defer windows.CloseServiceHandle(s)
	var st windows.SERVICE_STATUS_PROCESS
	var needed uint32
	err = windows.QueryServiceStatusEx(s, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&st)), uint32(unsafe.Sizeof(st)), &needed)
	if err != nil {
		return 0, err
	}
	if st.CurrentState != windows.SERVICE_RUNNING || st.ProcessId == 0 {
		return 0, ErrIdentity
	}
	return st.ProcessId, nil
}
