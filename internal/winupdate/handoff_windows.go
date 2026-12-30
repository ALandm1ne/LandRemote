package winupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"landremote/internal/releasesig"
)

const (
	drainTimeout      = 5 * time.Minute
	recoveryTimeout   = 25 * time.Second
	desktopExitBudget = 40 * time.Second
	watcherBudget     = 7 * time.Minute
)

var releaseVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?(\+[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?$`)

// GetFinalPathNameByHandle (used by canonicalWorkbenchDir) returns extended
// paths. Use the drive spelling for the lock and Inno, but pass the exact
// original --state-dir back to Qt.
func statePath(dir string) string {
	return strings.TrimPrefix(dir, `\\?\`)
}

func validateRequest(r TransactionRequest) error {
	switch r.ProtocolVersion {
	case 0:
		if r.TransactionID != "" || r.ReleaseID != "" || r.MaintenanceID != "" || r.ResultPath != "" || len(r.StateDirs) > 0 {
			return errors.New("missing update protocol version")
		}
	case ProtocolVersionV2:
		if !validHex(r.TransactionID, 16) || !validHex(r.MaintenanceID, 16) || !validHex(r.ReleaseID, 32) ||
			(r.Managed == nil && len(r.StateDirs) < 1) || len(r.StateDirs) > 2 || !filepath.IsAbs(r.ResultPath) ||
			filepath.Base(r.ResultPath) != r.TransactionID+".bin" {
			return errors.New("invalid bound update transaction")
		}
	default:
		return errors.New("unsupported update protocol version")
	}
	if !validHex(r.ExpectedSHA256, 32) || len(r.TargetVersion) > 128 || !releaseVersion.MatchString(r.TargetVersion) {
		return errors.New("invalid release version or SHA-256")
	}
	if r.B2Evidence != nil || r.Managed != nil {
		if err := r.validateB2(); err != nil {
			return err
		}
	} else if strings.HasPrefix(strings.ToLower(filepath.Base(r.InstallerPath)), "landremote-b2-") {
		return errors.New("B2 installer requires signed B2 evidence")
	}
	paths := []string{r.InstallDir, r.InstallerPath, r.HelperSourcePath}
	if r.Managed == nil {
		paths = append(paths, statePath(r.StateDir))
	}
	for _, dir := range r.StateDirs {
		paths = append(paths, statePath(dir))
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) || len(filepath.VolumeName(p)) != 2 || filepath.Clean(p) != p ||
			strings.ContainsAny(p[2:], ":\x00") {
			return errors.New("update paths must be canonical absolute local paths")
		}
	}
	if !strings.EqualFold(r.HelperSourcePath, filepath.Join(r.InstallDir, helperName)) ||
		!filepath.IsLocal(r.QtExeName) || filepath.Base(r.QtExeName) != r.QtExeName ||
		!strings.EqualFold(filepath.Ext(r.QtExeName), ".exe") || strings.ContainsAny(r.QtExeName, "/:\\\x00") {
		return errors.New("invalid update helper or Qt executable")
	}
	if len(r.WatchPIDs) == 0 || len(r.WatchPIDs) > 64 {
		return errors.New("invalid update watch list")
	}
	if slices.Contains(r.WatchPIDs, 0) {
		return errors.New("invalid update watch PID")
	}
	return nil
}

// Check the complete label SID. Medium Plus/UIAccess must not be treated as
// the ordinary interactive token, even when the account SID matches.
func mediumToken(token windows.Token) bool {
	var label struct {
		windows.Tokenmandatorylabel
		data [8 + 15*4]byte // SID header and up to 15 subauthorities
	}
	var n, uiAccess uint32
	return !token.IsElevated() &&
		windows.GetTokenInformation(token, windows.TokenUIAccess, (*byte)(unsafe.Pointer(&uiAccess)), 4, &n) == nil &&
		n == 4 && uiAccess == 0 &&
		windows.GetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), uint32(unsafe.Sizeof(label)), &n) == nil &&
		label.Label.Sid != nil && label.Label.Sid.IsWellKnown(windows.WinMediumLabelSid)
}

func interactiveUser() (string, error) {
	group, err := windows.CreateWellKnownSid(windows.WinInteractiveSid)
	if err != nil {
		return "", err
	}
	member, err := windows.Token(0).IsMember(group)
	token := windows.GetCurrentProcessToken()
	var session uint32
	if err != nil || !member || !mediumToken(token) ||
		windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil || session == 0 || session == ^uint32(0) {
		return "", errors.New("update requires the original medium-integrity interactive user")
	}
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// InteractiveSession requires both the medium interactive token and a
// positively identified active console, including after the UAC prompt.
func InteractiveSession() (uint32, error) {
	if _, err := interactiveUser(); err != nil {
		return 0, err
	}
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil ||
		session == 0 || session == ^uint32(0) || session != windows.WTSGetActiveConsoleSessionId() {
		return 0, errors.New("active interactive session unconfirmed")
	}
	return session, nil
}

// BeginTransaction starts a detached medium-integrity watcher. The caller
// must wait for WaitElevationReady before requesting any disconnections.
// ctx bounds startup only. Closing the bridge before commit cancels the update.
func BeginTransaction(ctx context.Context, req TransactionRequest) (*TransactionHandle, error) {
	return beginWatcher(ctx, req, false)
}

func beginWatcher(ctx context.Context, req TransactionRequest, service bool) (*TransactionHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sid, err := interactiveUser()
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if service {
		if req.Managed == nil || req.B2Evidence == nil || !strings.EqualFold(filepath.Base(self), "landremote.exe") {
			return nil, errInvalidResult
		}
		req.InstallDir = filepath.Dir(self)
		req.HelperSourcePath = filepath.Join(req.InstallDir, helperName)
	}
	if !strings.EqualFold(filepath.Dir(self), req.InstallDir) {
		return nil, errors.New("install directory differs from bridge directory")
	}
	if req.QtExeName == "" {
		req.QtExeName = "landremote-qt.exe"
	}
	if req.ProtocolVersion == ProtocolVersionV2 {
		if _, err = InteractiveSession(); err != nil {
			return nil, err
		}
		path, e := ResultPath(req.TransactionID)
		if e != nil || req.ResultPath != "" && req.ResultPath != path {
			return nil, errInvalidResult
		}
		req.ResultPath = path
	}
	req.WatchPIDs = slices.Clone(req.WatchPIDs)
	pid := windows.GetCurrentProcessId()
	if !slices.Contains(req.WatchPIDs, pid) {
		req.WatchPIDs = append(req.WatchPIDs, pid)
	}
	if req.Managed != nil {
		m := *req.Managed
		m.WatchPIDs = slices.Clone(req.WatchPIDs)
		req.Managed = &m
	}
	if err = validateRequest(req); err != nil {
		return nil, err
	}
	if req.Managed == nil {
		// Repeat discovery at the last boundary before the unelevated
		// preflight may create any legacy lock object.
		if err = noManagedInstallation(); err != nil {
			return nil, err
		}
	}
	if req.ProtocolVersion == ProtocolVersionV2 && req.Managed == nil {
		pinned, e := pinDomains(req.StateDirs, true)
		if e != nil {
			return nil, e
		}
		defer pinned.close()
		req.LockIDs = pinned.identities()
	}
	qt, err := stageOpenSource(filepath.Join(req.InstallDir, req.QtExeName))
	if err != nil {
		return nil, fmt.Errorf("validate Qt executable: %w", err)
	}
	qt.Close()
	c, err := launchWatcherMode(ctx, req, sid, service)
	if err != nil {
		return nil, err
	}
	return &TransactionHandle{conn: c, version: req.ProtocolVersion}, nil
}

func readTicket(r io.Reader) (ticket, error) {
	var t ticket
	err := json.NewDecoder(io.LimitReader(r, 4096)).Decode(&t)
	return t, err
}

// RunHelper is the entry point of the copied landremote-update executable.
// The only public command-line data is a mode and, for runas, a pipe name.
func RunHelper(args []string) error {
	if len(args) > 0 && (args[0] == "service-apply" || args[0] == "service-recover") {
		return runServiceHelper(args)
	}
	if len(args) == 1 && args[0] == "--managed-protocol-version" {
		if _, err := releasesig.ParsePublicKeys(ReleasePublicKeys); err != nil {
			return err
		}
		_, err := fmt.Fprintln(os.Stdout, ManagedProtocolVersion)
		return err
	}
	if len(args) == 1 && args[0] == "--protocol-version" {
		_, err := fmt.Fprintln(os.Stdout, ProtocolVersionV2)
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	leaf := filepath.Base(dir)
	serviceWatch := len(args) == 1 && args[0] == "user-watch-service"
	b2 := serviceWatch || len(args) > 0 && (args[0] == "user-watch-b2" || args[0] == "elevated-b2")
	if b2 {
		guard, e := pinB2Helper(exe)
		if e != nil {
			return e
		}
		defer guard.close()
	} else if !strings.EqualFold(filepath.Base(exe), helperName) || !strings.HasPrefix(leaf, helperPrefix) ||
		!validHex(strings.TrimPrefix(leaf, helperPrefix), 16) {
		return errors.New("update supervisor must run from a private copy")
	}
	pins, err := stagePinDirectory(dir)
	if err != nil {
		return err
	}
	defer pins.close()
	var t ticket
	var sid string
	var c net.Conn
	elevated := len(args) == 3 && (args[0] == "elevated-apply" || args[0] == "elevated-b2") && args[1] == "--pipe"
	switch {
	case serviceWatch || len(args) == 1 && (args[0] == "user-watch" || args[0] == "user-watch-b2"):
		sid, err = interactiveUser()
		if err != nil {
			return err
		}
		if !b2 {
			defer cleanupHelper(exe)
		}
		t, err = readTicket(os.Stdin)
	case elevated:
		admins, e := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if e != nil {
			return e
		}
		member, e := windows.Token(0).IsMember(admins)
		if e != nil || !member || !windows.GetCurrentProcessToken().IsElevated() {
			return errors.New("elevated administrator required")
		}
		if b2 {
			c, t.OpID, err = dialB2Watcher(args[2])
			break
		}
		f, e := stageOpenSource(filepath.Join(dir, ticketName))
		if e != nil {
			return e
		}
		t, err = readTicket(f)
		f.Close()
		if t.Pipe != args[2] {
			return errors.New("elevation ticket mismatch")
		}
	default:
		return errors.New("invalid update helper arguments")
	}
	if err != nil {
		return err
	}
	if c == nil {
		c, err = dialParent(t, elevated)
	}
	if err != nil {
		return err
	}
	defer c.Close()
	start, err := receive(c)
	if err != nil {
		return err
	}
	if start.Request == nil || start.Kind != start.Request.startKind() || b2 != (start.Request.B2Evidence != nil) {
		return errors.New("missing update request")
	}
	req := *start.Request
	if err = validateRequest(req); err == nil {
		if b2 {
			if t.OpID != req.TransactionID {
				err = errors.New("B2 operation identity mismatch")
			} else {
				err = verifyB2Start(req, exe, elevated)
			}
		} else {
			if err = noManagedInstallation(); err == nil {
				err = outsideInstall(req.InstallDir, pins)
			}
		}
	}
	if err == nil && req.ProtocolVersion == ProtocolVersionV2 && req.Managed == nil && len(req.LockIDs) != len(req.StateDirs) {
		err = errors.New("missing maintenance preflight identities")
	}
	if err == nil {
		if serviceWatch {
			return watchServiceUpdate(c, req)
		}
		if elevated {
			return applyUpdate(c, req, t.OpID, productionOps())
		}
		if b2 {
			if linked, e := windows.GetCurrentProcessToken().GetLinkedToken(); e == nil {
				linked.Close()
			} else {
				path, e := privateCopy(req.InstallDir, sid, req.InstallerPath, filepath.Base(req.InstallerPath))
				if e != nil {
					return e
				}
				defer os.Remove(filepath.Dir(path))
				defer os.Remove(path)
				req.InstallerPath = path
			}
		}
		// Only this process owns the original user's logon token.
		if req.ProtocolVersion == ProtocolVersionV2 {
			release, e := lockResultOwner(req.TransactionID)
			if e != nil {
				send(c, failure(e))
				return e
			}
			defer release()
		}
		if err = persistResult(req, "preparing", InstallResult{Outcome: "unknown"}); err != nil {
			send(c, failure(err))
			return err
		}
		var admin net.Conn
		admin, err = launchElevated(exe, sid, t.OpID, req)
		if err == nil {
			defer admin.Close()
			_, err = watchUpdate(c, admin, req, relaunchQt)
			return err
		}
		err = errors.Join(err, discardPreparing(req))
	}
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	send(c, failure(err))
	return err
}

type launcher func(string, ...string) error

func watchUpdate(bridge, admin net.Conn, req TransactionRequest, launch launcher) (result InstallResult, err error) {
	result.Outcome = "unknown"
	precommit := true
	defer func() {
		if precommit {
			err = errors.Join(err, discardPreparing(req))
		}
	}()
	bridge.SetDeadline(time.Now().Add(drainTimeout))
	admin.SetDeadline(time.Now().Add(drainTimeout))
	reply, err := receive(admin)
	if err == nil {
		err = reply.expect("elevation_ready")
		if err == nil && reply.ProtocolVersion != req.ProtocolVersion {
			err = errors.New("incompatible elevated helper")
		}
	}
	if err != nil {
		send(bridge, failure(err))
		return result, err
	}
	result.ServiceRequired = reply.ServiceRequired
	// Pin the original desktop here too. A crash between commit and
	// desktop exit must not race Qt's still-live single-instance mutex.
	// Other users' processes are watched by the administrator only.
	desktop := make(processSet)
	defer desktop.close()
	if req.B2Evidence != nil {
		if err = desktop.addB2(req.WatchPIDs, req.InstallDir); err != nil {
			return result, err
		}
	} else {
		for _, pid := range req.WatchPIDs {
			_ = desktop.add([]uint32{pid})
		}
	}
	bridge.SetDeadline(time.Now().Add(drainTimeout))
	admin.SetDeadline(time.Now().Add(drainTimeout + 20*time.Second))
	if err = send(bridge, reply); err != nil {
		return result, err
	}
	action, err := receive(bridge)
	if err != nil {
		return result, err
	}
	if action.ProtocolVersion != req.ProtocolVersion {
		return result, errors.New("unexpected bridge protocol version")
	}
	expected := "aborted"
	if action.Kind == "commit" {
		expected = "handoff_committed"
		if err = persistResult(req, "commit_pending", result); err != nil {
			send(bridge, failure(err))
			return result, err
		}
		precommit = false
	} else if action.Kind != "abort" {
		return result, errors.New("unexpected update decision")
	}
	watchDeadline := time.Now().Add(watcherBudget)
	admin.SetDeadline(time.Now().Add(15 * time.Second))
	if err = send(admin, action); err == nil {
		reply, err = receive(admin)
		if err == nil {
			if reply.Kind == "error" {
				// The administrator rejected the request. If the desktop
				// missed that reply it still needs a terminal record.
				forwardErr := send(bridge, reply)
				if forwardErr == nil || precommit {
					precommit = true
					return result, reply.expect(expected)
				}
				bridge.Close()
				admin.Close()
				return result, errors.Join(forwardErr, finishUnacknowledged(admin, req, result, watchDeadline))
			}
			if reply.ProtocolVersion != req.ProtocolVersion {
				err = errors.New("unexpected elevated protocol version")
			} else {
				err = reply.expect(expected)
			}
		}
	}
	if err != nil {
		if !precommit {
			// No positive rejection. Signal ambiguity immediately, then
			// publish a terminal unknown only with all gates proven free.
			bridge.Close()
			admin.Close()
			err = errors.Join(err, finishUnacknowledged(admin, req, result, watchDeadline))
		}
		return result, err
	}
	if action.Kind == "abort" {
		return result, send(bridge, reply)
	}
	now := time.Now()
	watchCtx, cancel := context.WithDeadline(context.Background(), watchDeadline)
	defer cancel()
	admin.SetDeadline(watchDeadline)
	exitDeadline := now.Add(desktopExitBudget)
	if reply.ExitDeadline != 0 {
		exitDeadline = now.Add(min(desktopExitBudget, time.UnixMilli(reply.ExitDeadline).Sub(now)))
	}
	recordErr := persistResult(req, "committed", result)
	bridge.SetWriteDeadline(time.Now().Add(5 * time.Second))
	ackErr := send(bridge, reply)
	// The elevated process has committed. Even if the bridge has already
	// exited, keep watching Setup and bring Qt back on any subsequent error.
	bridge.Close()
	required := result.ServiceRequired
	result, err = awaitInstall(watchCtx, admin, req)
	result.ServiceRequired = required
	recordErr = errors.Join(recordErr, persistResult(req, "install_done", result))
	if err != nil {
		if exitErr := desktop.wait(max(0, time.Until(exitDeadline))); exitErr != nil {
			// A desktop that never received the handoff may still own its
			// single-instance mutex. Leave reconciliation to that desktop.
			return result, errors.Join(ackErr, recordErr, err, exitErr)
		}
	}
	var args []string
	if req.B2Evidence != nil {
		if err != nil || result.Outcome != "installed" || !result.ServiceRestored || !result.WorkerReady || result.RebootRequired {
			return result, errors.Join(ackErr, recordErr, err)
		}
		loc, e := activeLocator()
		if e != nil || req.Managed != nil && loc.ID != req.Managed.InstallationID {
			return result, errors.Join(ackErr, recordErr, errors.New("B2 relaunch unconfirmed"))
		}
		qt := filepath.Join(filepath.Dir(loc.Client.Path), req.QtExeName)
		image, e := stageOpenSource(qt)
		if e != nil {
			return result, e
		}
		defer image.Close()
		if !protectedObject(windows.Handle(image.Fd()), windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) {
			return result, errors.New("untrusted B2 Qt image")
		}
		return result, errors.Join(ackErr, recordErr, launch(qt))
	}
	if req.CustomStateDir {
		args = []string{"--state-dir", req.StateDir}
	}
	return result, errors.Join(ackErr, recordErr, err, launch(filepath.Join(req.InstallDir, req.QtExeName), args...))
}

func finishUnacknowledged(admin net.Conn, req TransactionRequest, result InstallResult, deadline time.Time) error {
	peer, ok := admin.(*elevatedPeer)
	if !ok || req.ProtocolVersion != ProtocolVersionV2 || len(req.StateDirs) == 0 {
		return nil
	}
	select {
	case <-peer.exited:
	case <-time.After(time.Until(deadline)):
		return nil // no terminal result while the administrator may still be applying
	}
	// Setup may still be releasing its lock after the administrator exits.
	// Retry transient contention only, within the original watch budget.
	until := time.Now().Add(2 * time.Second)
	if deadline.Before(until) {
		until = deadline
	}
	for delay := 25 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		unlock, err := LockResultRecovery(req.StateDirs)
		if err == nil {
			defer unlock()
			return persistResult(req, "install_done", result)
		}
		remaining := time.Until(until)
		if remaining <= 0 || !errors.Is(err, windows.ERROR_LOCK_VIOLATION) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		time.Sleep(min(delay, remaining))
	}
}

func awaitInstall(parent context.Context, admin net.Conn, req TransactionRequest) (InstallResult, error) {
	unknown := InstallResult{Outcome: "unknown"}
	for {
		m, err := receive(admin)
		if err != nil {
			return unknown, fmt.Errorf("elevated update supervisor exited: %w", err)
		}
		switch m.Kind {
		case "probe_worker":
			if m.TimeoutMS <= 0 || m.TimeoutMS > recoveryTimeout.Milliseconds() {
				return unknown, errors.New("invalid worker probe timeout")
			}
			ctx, cancel := context.WithTimeout(parent, time.Duration(m.TimeoutMS)*time.Millisecond)
			if req.B2Evidence != nil {
				err = waitB2Worker(ctx, req)
			} else {
				err = waitWorker(ctx, req.InstallDir, m.StateDir)
			}
			cancel()
			if err = send(admin, message{Kind: "worker_status", Success: err == nil}); err != nil {
				return unknown, err
			}
		case "install_done":
			if m.ProtocolVersion != req.ProtocolVersion {
				return unknown, errors.New("unexpected completion protocol")
			}
			result := InstallResult{ExitCode: m.ExitCode, RebootRequired: m.RebootRequired || m.ExitCode != nil && *m.ExitCode == 3010,
				ServiceRequired: m.ServiceRequired, ServiceRestored: m.ServiceRestored, WorkerReady: m.WorkerReady,
				Outcome: m.Outcome, Detail: m.Detail}
			if result.Outcome == "" {
				switch {
				case !m.Success:
					result.Outcome = "setup_failed"
				case result.RebootRequired:
					result.Outcome = "reboot_required"
				default:
					result.Outcome = "installed"
				}
			}
			if !m.Success {
				return result, fmt.Errorf("update failed: %s", m.Detail)
			}
			return result, nil
		default:
			return unknown, errors.New("unexpected update completion message")
		}
	}
}
