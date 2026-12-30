package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
)

func init() {
	// The offline image is also the pinned approval executable. Validate that
	// image before the W2 bootstrap handles the invocation as an SCM entry.
	baseProbe := processProbe
	processProbe = func(args []string) (ModeProbe, installationLocator) {
		if len(args) == 2 && args[0] == "admin-approval" && manageipc.ValidID(args[1]) {
			probe, loc := baseProbe([]string{"service-recover"})
			if probe.Role == offlineRole && probe.Anchor == present && probe.SupportedImage {
				probe.Role = clientRole
			}
			return probe, loc
		}
		return baseProbe(args)
	}
	probeInvocation = func(args []string) (ModeProbe, managedDispatch) {
		p, loc := processProbe(args)
		return p, func(ctx context.Context, mode ManagedMode, args []string, out io.Writer) error {
			return runManagedInvocation(ctx, p, loc, mode, args, out)
		}
	}
	// W2 terminates failed startup during package initialization. Only the
	// inherited status/quit loop can run in a closed desktop, with no backend.
	if len(startupArgs) == 1 && startupArgs[0] == "desktop-bridge" {
		p, _ := processProbe(startupArgs)
		if mode := DetectManagedMode(p); p.Role == clientRole && mode != Standalone && mode != ManagedClient && mode != Maintenance {
			if serveManagedBridge(context.Background(), blockedBridge(mode), os.Stdin, os.Stdout) != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
}

func serveManagedBridge(ctx context.Context, b *desktopBridge, in io.ReadCloser, out io.Writer) error {
	defer b.Close()
	return serveDesktopRequests(ctx, in, out, func(q desktopRequest) desktopReply { return b.handle(ctx, q) })
}

func runManagedInvocation(ctx context.Context, p ModeProbe, loc installationLocator, mode ManagedMode, args []string, out io.Writer) error {
	if p.Role == workerRole && mode == ManagedWorker {
		if err := runManagedViewWorker(ctx, loc, args); err != nil {
			return errors.New(managedStartupFailure(err))
		}
		return nil
	}
	if p.Role == managerRole && mode == Maintenance && loc.State == "active" {
		svc, err := winservice.IsWindowsService()
		if err != nil || !svc || !isSystemSession(0) {
			return errManagedUnavailable
		}
		if err = runWorkbenchManager(loc); err != nil {
			return errors.New(managedStartupFailure(err))
		}
		return nil
	}
	audioCommand := len(args) == 1 && args[0] == "host-audio-control" || len(args) == 5 && args[0] == "host-audio-approve"
	if p.Role != clientRole || audioCommand || len(args) == 1 && args[0] == "service-status" {
		if mode != ManagedWorker && mode != Maintenance && mode != ManagedClient {
			return errManagedUnavailable
		}
		if err := dispatchManagedStartup(ctx, mode, p.Role, loc, args, out); err != nil {
			return errors.New(managedStartupFailure(err))
		}
		return nil
	}
	desktop := len(args) == 1 && args[0] == "desktop-bridge"
	if mode != ManagedClient || !manageipc.ValidID(loc.ID) || loc.ID != p.InstallationID {
		if desktop {
			b := blockedBridge(mode)
			b.installed = mode == Maintenance && p.ProtectedAnchor && p.SupportedImage && manageipc.ValidID(loc.ID) && loc.ID == p.InstallationID
			return serveManagedBridge(ctx, b, os.Stdin, out)
		}
		switch mode {
		case RecoveryRequired:
			return managedstate.ErrRecovery
		case UpgradeRequired:
			return managedstate.ErrUpgrade
		}
		return errManagedUnavailable
	}
	if len(args) == 2 && args[0] == "admin-approval" {
		return approveElevated(ctx, loc, args[1])
	}
	m := &managedBackend{ctx: ctx, mode: mode, installationID: loc.ID}
	m.exchange = func(ctx context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		return exchangeWithBinding(ctx, loc, ch, q, m.emergency.Load())
	}
	m.dialViewer = func(ctx context.Context, r manageipc.Reply) (managedViewConnection, error) {
		return dialManagedView(ctx, loc, r)
	}
	m.openUpdate = func(ctx context.Context, r serviceUpdateRoute, intent serviceInstallIntent) (updateTransaction, error) {
		return dialServiceUpdate(ctx, loc, r, intent)
	}
	m.elevate = func(id string) error { return launchApproval(loc, id) }
	if !desktop {
		return m.cli(ctx, args, out)
	}
	dir, pin, err := managedPreferences(loc.ID)
	if err != nil {
		return serveManagedBridge(ctx, blockedBridge(RecoveryRequired), os.Stdin, out)
	}
	defer pin.Close()
	return serveManagedBridge(ctx, newManagedBridge(ctx, m, dir), os.Stdin, out)
}

func managedPreferences(install string) (string, *os.File, error) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || !manageipc.ValidID(install) || checkCacheVolume(base) != nil {
		return "", nil, errUnsafeCache
	}
	dir := filepath.Join(base, "LandRemote-B2-"+install)
	if err = createPrivateUpdateDir(dir); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return "", nil, err
	}
	pin, err := cacheDirectory(dir, true)
	return dir, pin, err
}

func exchangeWithManager(ctx context.Context, loc installationLocator, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
	return exchangeWithBinding(ctx, loc, ch, q, nil)
}

func exchangeWithBinding(ctx context.Context, loc installationLocator, ch manageipc.Channel, q manageipc.Request, binding *emergencyBinding) (manageipc.Reply, error) {
	var none manageipc.Reply
	user, err := winservice.CurrentConsoleUser()
	if err != nil {
		return none, err
	}
	server, err := managerBinding(loc)
	if err != nil {
		return none, err
	}
	var console winmanage.Console
	console.Update(user)
	defer console.Invalidate()
	cfg := winmanage.ClientConfig{Endpoint: winmanage.Endpoint{Channel: ch, InstallationID: loc.ID}, Server: server, ServiceName: defaultServiceName, Console: &console, ServiceEpoch: q.ServiceEpoch}
	if ch == manageipc.Emergency && binding != nil {
		// The ordinary observation already identifies the Worker. Revocation
		// must not queue behind a saturated control endpoint.
		cfg.WorkerEpoch, cfg.ServiceEpoch = binding.worker, binding.service
	} else if ch == manageipc.Emergency {
		// A fresh CLI invocation lacks an authenticated observation.
		r, e := exchangeWithManager(ctx, loc, manageipc.Control, manageipc.Request{Operation: "service.status"})
		if e != nil || r.Code != "ok" || len(r.Body.Page) < 1 || !manageipc.ValidID(r.Body.Page[0].ID) {
			return none, errManagedUnavailable
		}
		cfg.WorkerEpoch, cfg.ServiceEpoch = r.Body.Page[0].ID, r.ServiceEpoch
	}
	conn, err := winmanage.Dial(ctx, cfg)
	if err != nil {
		return none, err
	}
	defer conn.Close()
	return conn.Invoke(ctx, q)
}

func launchApproval(loc installationLocator, id string) error {
	if !manageipc.ValidID(id) {
		return manageipc.ErrInvalidFrame
	}
	h, err := pinImage(loc.Offline)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	// The reference is public and carries no authority. No diff, digest,
	// secret, route credential or bearer token enters the command line.
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(loc.Offline.Path)
	params, _ := windows.UTF16PtrFromString("admin-approval " + id)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(loc.Offline.Path))
	return windows.ShellExecute(0, verb, file, params, dir, windows.SW_SHOWNORMAL)
}

func approveElevated(parent context.Context, loc installationLocator, id string) error {
	if !manageipc.ValidID(id) || !windows.GetCurrentProcessToken().IsElevated() {
		return manageipc.ErrAccessDenied
	}
	ctx, stop := context.WithTimeout(parent, approvalLifetime)
	defer stop()
	body, _ := json.Marshal(manageipc.Reference{ID: id})
	r, err := exchangeWithManager(ctx, loc, manageipc.Admin, manageipc.Request{Operation: "approval.inspect", Body: body})
	if err != nil || r.Code != "ok" || r.Body.ApprovalID != id || !cacheHex(r.Body.Digest, 64) || r.Revision == 0 || len(r.Body.Page) != 1 {
		return manageipc.ErrAccessDenied
	}
	diff := r.Body.Page[0]
	if diff.Revision != r.Revision || diff.ID == "" || strings.ContainsAny(diff.ID+diff.Status, "\r\n\x00") {
		return manageipc.ErrAccessDenied
	}
	msg, err := windows.UTF16PtrFromString(fmt.Sprintf("请求主体 %s\n%s\n版本 %d\n\n是否批准此更改？", diff.ID, diff.Status, r.Revision))
	if err != nil {
		return manageipc.ErrAccessDenied
	}
	title, _ := windows.UTF16PtrFromString("LandRemote 管理员审批")
	answer, err := windows.MessageBox(0, msg, title, windows.MB_YESNO|windows.MB_DEFBUTTON2|windows.MB_ICONWARNING|windows.MB_SETFOREGROUND)
	const idYes = 6
	if err != nil || answer != idYes || ctx.Err() != nil {
		return manageipc.ErrAccessDenied
	}
	body, _ = json.Marshal(manageipc.Approval{ApprovalID: id, Digest: r.Body.Digest})
	result, err := exchangeWithManager(ctx, loc, manageipc.Admin, manageipc.Request{Operation: "approval.commit", OperationID: id, IfRevision: &r.Revision, ServiceEpoch: r.ServiceEpoch, Body: body})
	if err != nil || result.Code != "ok" || !result.Committed {
		return manageipc.ErrUnknown
	}
	return nil
}

func principalOf(c winmanage.Caller) approvalPrincipal {
	return approvalPrincipal{User: c.UserSID, Logon: c.LogonSID, Auth: c.AuthID, Session: c.SessionID, PID: c.PID, Created: c.ProcessCreated, Console: c.ConsoleEpoch, Admin: c.ProcessClass == winmanage.ApprovalProcess && c.AdminEnabled && c.Elevated}
}

func principalLive(p approvalPrincipal) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, p.PID)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var start, end, k, u windows.Filetime
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == uint32(windows.WAIT_TIMEOUT) && windows.GetProcessTimes(h, &start, &end, &k, &u) == nil && p.Created == uint64(start.HighDateTime)<<32|uint64(start.LowDateTime)
}

var peekViewerTicket = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// The Worker creates the Route and is the only process that can install
// its nonce. Pass a non-inheritable, write-only return handle to that
// process via its authenticated snapshot. No secret enters a snapshot,
// status projection, persisted operation, or process command line.
func createViewerTicketPipe(ctx context.Context, worker winservice.WorkerExitOutcome) (handle uint64, receive func() (string, error), closePipe func(), err error) {
	if ctx.Err() != nil || worker.State != winservice.ExitUnconfirmed || worker.FailureCode != "" ||
		!manageipc.ValidID(worker.WorkerEpoch) || worker.PID == 0 || worker.ProcessCreated == 0 {
		return 0, nil, nil, winmanage.ErrIdentity
	}
	process, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, worker.PID)
	if err != nil {
		return 0, nil, nil, err
	}
	defer windows.CloseHandle(process)
	var started, end, k, u windows.Filetime
	state, err := windows.WaitForSingleObject(process, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) || windows.GetProcessTimes(process, &started, &end, &k, &u) != nil ||
		worker.ProcessCreated != uint64(started.HighDateTime)<<32|uint64(started.LowDateTime) {
		return 0, nil, nil, winmanage.ErrIdentity
	}
	var reader, writer, remote windows.Handle
	if err = windows.CreatePipe(&reader, &writer, nil, 4096); err != nil {
		return 0, nil, nil, err
	}
	defer windows.CloseHandle(writer)
	if err = windows.DuplicateHandle(windows.CurrentProcess(), writer, process, &remote, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		windows.CloseHandle(reader)
		return 0, nil, nil, err
	}
	wait, cancel := context.WithTimeout(ctx, 4*time.Second)
	var mu sync.Mutex
	closePipe = func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		if reader != 0 {
			windows.CloseHandle(reader)
			reader = 0
		}
	}
	receive = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		defer cancel()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		var raw [64]byte
		defer clear(raw[:])
		for wait.Err() == nil && reader != 0 {
			// There is exactly one reader. Never enter synchronous ReadFile
			// until the complete fixed-size write is available.
			var n uint32
			ok, _, _ := peekViewerTicket.Call(uintptr(reader), 0, 0, 0, uintptr(unsafe.Pointer(&n)), 0)
			if ok == 0 || n > uint32(len(raw)) {
				return "", winmanage.ErrIdentity
			}
			if n == uint32(len(raw)) {
				if windows.ReadFile(reader, raw[:], &n, nil) != nil || n != uint32(len(raw)) || wait.Err() != nil || !manageipc.ValidNonce(string(raw[:])) {
					return "", winmanage.ErrIdentity
				}
				return string(raw[:]), nil
			}
			select {
			case <-wait.Done():
				return "", wait.Err()
			case <-tick.C:
			}
		}
		return "", winmanage.ErrIdentity
	}
	return uint64(remote), receive, closePipe, nil
}

func deliverViewerTicket(handle uint64, ticket string) error {
	h := windows.Handle(handle)
	if handle == 0 || uint64(h) != handle || h == windows.InvalidHandle {
		return winmanage.ErrIdentity
	}
	if kind, err := windows.GetFileType(h); err != nil || kind != windows.FILE_TYPE_PIPE {
		return winmanage.ErrIdentity
	}
	defer windows.CloseHandle(h)
	if !manageipc.ValidNonce(ticket) {
		return winmanage.ErrIdentity
	}
	raw := []byte(ticket)
	defer clear(raw)
	var n uint32
	if err := windows.WriteFile(h, raw, &n, nil); err != nil || n != uint32(len(raw)) {
		return winmanage.ErrIdentity
	}
	return nil
}
