//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func canonicalWorkbenchDir(dir string) (string, error) {
	p, err := canonicalStorePath(filepath.Join(dir, "device-key.json"))
	return filepath.Dir(p), err
}
func workbenchPipe(dir string) (string, error) {
	p, err := canonicalWorkbenchDir(dir)
	if err != nil {
		return "", err
	}
	return `\\.\pipe\LandRemote-workbench-v1-` + stateHash(p), nil
}

// FILE_APPEND_DATA aliases FILE_CREATE_PIPE_INSTANCE (0x4). Never include it,
// even indirectly via GENERIC_WRITE. Byte-stream writes need FILE_WRITE_DATA.
const workbenchAccess = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA

type pipeVerifier func(windows.Handle) bool

func processUser(pid uint32) (*windows.Tokenuser, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err = windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return nil, err
	}
	defer tok.Close()
	return tok.GetTokenUser()
}

func consoleClient(h windows.Handle) bool {
	var pid, session uint32
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || windows.ProcessIdToSessionId(pid, &session) != nil || session == ^uint32(0) || session == 0 || session != windows.WTSGetActiveConsoleSessionId() {
		return false
	}
	user, err := processUser(pid)
	if err != nil {
		return false
	}
	var tok windows.Token
	if windows.WTSQueryUserToken(session, &tok) != nil {
		return false
	}
	defer tok.Close()
	active, err := tok.GetTokenUser()
	return err == nil && active.User.Sid.Equals(user.User.Sid) && session == windows.WTSGetActiveConsoleSessionId()
}

func systemServer(h windows.Handle) bool {
	var pid uint32
	if windows.GetNamedPipeServerProcessId(h, &pid) != nil {
		return false
	}
	user, err := processUser(pid)
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}

// A medium-integrity verifier needs to read the SYSTEM worker's identity.
// Grant only the two query rights on this process and its private primary
// token. Never grant process memory, handle duplication or impersonation.
func allowWorkerIdentityQuery() error {
	iu, err := windows.CreateWellKnownSid(windows.WinInteractiveSid)
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(iu)
	grant := func(h windows.Handle, rights windows.ACCESS_MASK) error {
		sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return err
		}
		old, _, err := sd.DACL()
		if err != nil || old == nil {
			return err
		}
		acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
			AccessPermissions: rights, AccessMode: windows.GRANT_ACCESS,
			Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(iu)},
		}}, old)
		if err != nil {
			return err
		}
		return windows.SetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	}
	proc := windows.CurrentProcess()
	var token windows.Token
	if err = windows.OpenProcessToken(proc, windows.READ_CONTROL|windows.WRITE_DAC|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return errors.New("workbench worker requires SYSTEM")
	}
	if err = grant(windows.Handle(token), windows.TOKEN_QUERY); err != nil {
		return err
	}
	return grant(proc, windows.PROCESS_QUERY_LIMITED_INFORMATION)
}

func workbenchDial(dir string, verify pipeVerifier) workbenchDialer {
	return func(ctx context.Context) (workbenchConn, error) {
		name, err := workbenchPipe(dir)
		if err != nil {
			return nil, err
		}
		c, err := winio.DialPipeAccess(ctx, name, workbenchAccess)
		if err != nil {
			return nil, err
		}
		fd, ok := c.(interface{ Fd() uintptr })
		if !ok || !verify(windows.Handle(fd.Fd())) {
			c.Close()
			return nil, errors.New("untrusted workbench server")
		}
		return c, nil
	}
}

func serveWorkerWorkbench(r *residentRun, dir string) (func(), error) {
	if err := allowWorkerIdentityQuery(); err != nil {
		return nil, fmt.Errorf("enable worker identity verification: %w", err)
	}
	return listenWorkbench(r.ctx, dir, r, nil)
}

// A test verifier also grants the test process SID server rights, so tests
// need neither SYSTEM nor a logged-in console. Production always passes nil.
func listenWorkbench(parent context.Context, dir string, r *residentRun, verify pipeVerifier) (func(), error) {
	name, err := workbenchPipe(dir)
	if err != nil {
		return nil, err
	}
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	acl := fmt.Sprintf("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;0x%x;;;IU)", workbenchAccess)
	if verify == nil {
		verify = consoleClient
		acl = "O:SY" + acl + "S:(ML;;NW;;;ME)"
	} else {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return nil, err
		}
		acl += "(A;;GA;;;" + user.User.Sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	create := func(flags uint32) (windows.Handle, error) {
		return windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|flags, windows.PIPE_REJECT_REMOTE_CLIENTS, windows.PIPE_UNLIMITED_INSTANCES, 65536, 65536, 0, &sa)
	}
	first, err := create(windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	wg.Add(1)
	go func() {
		defer wg.Done()
		h := first
		defer func() { windows.CloseHandle(h) }()
		for ctx.Err() == nil {
			err := connectWorkbench(ctx, h)
			if ctx.Err() != nil {
				return
			}
			// Keep at least one server handle alive across accepts.
			next, createErr := create(0)
			if createErr != nil {
				return
			}
			conn := h
			h = next
			if err != nil {
				windows.CloseHandle(conn)
				continue
			}
			select {
			case slots <- struct{}{}:
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					if !verify(conn) {
						windows.CloseHandle(conn)
						return
					}
					f := os.NewFile(uintptr(conn), name)
					defer f.Close()
					serveWorkbenchConn(ctx, f, r, func() bool { return verify(conn) })
				}()
			default:
				windows.CloseHandle(conn)
			}
		}
	}()
	return func() { cancel(); wg.Wait() }, nil
}

func connectWorkbench(ctx context.Context, h windows.Handle) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)
	ov := windows.Overlapped{HEvent: ev}
	err = windows.ConnectNamedPipe(h, &ov)
	if err == windows.ERROR_PIPE_CONNECTED {
		return nil
	}
	if err != windows.ERROR_IO_PENDING {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { windows.CancelIoEx(h, &ov); close(done) })
	var n uint32
	err = windows.GetOverlappedResult(h, &ov, &n, true)
	if !stop() {
		<-done
	}
	return err
}
