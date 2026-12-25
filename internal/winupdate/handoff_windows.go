package winupdate

import (
	"context"
	"encoding/hex"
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
)

const (
	drainTimeout    = 5 * time.Minute
	recoveryTimeout = 25 * time.Second
)

var releaseVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?(\+[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?$`)

func validHex(s string, n int) bool {
	if len(s) != 2*n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// GetFinalPathNameByHandle (used by canonicalWorkbenchDir) returns extended
// paths. Use the drive spelling for the lock and Inno, but pass the exact
// original --state-dir back to Qt.
func statePath(dir string) string {
	return strings.TrimPrefix(dir, `\\?\`)
}

func validateRequest(r TransactionRequest) error {
	if !validHex(r.ExpectedSHA256, 32) || len(r.TargetVersion) > 128 || !releaseVersion.MatchString(r.TargetVersion) {
		return errors.New("invalid release version or SHA-256")
	}
	for _, p := range []string{r.InstallDir, statePath(r.StateDir), r.InstallerPath, r.HelperSourcePath} {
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

// BeginTransaction starts a detached medium-integrity watcher. The caller
// must wait for WaitElevationReady before requesting any disconnections.
// ctx bounds startup only. Closing the bridge before commit cancels the update.
func BeginTransaction(ctx context.Context, req TransactionRequest) (*TransactionHandle, error) {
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
	if !strings.EqualFold(filepath.Dir(self), req.InstallDir) {
		return nil, errors.New("install directory differs from bridge directory")
	}
	if req.QtExeName == "" {
		req.QtExeName = "landremote-qt.exe"
	}
	req.WatchPIDs = slices.Clone(req.WatchPIDs)
	pid := windows.GetCurrentProcessId()
	if !slices.Contains(req.WatchPIDs, pid) {
		req.WatchPIDs = append(req.WatchPIDs, pid)
	}
	if err = validateRequest(req); err != nil {
		return nil, err
	}
	qt, err := stageOpenSource(filepath.Join(req.InstallDir, req.QtExeName))
	if err != nil {
		return nil, fmt.Errorf("validate Qt executable: %w", err)
	}
	qt.Close()
	c, err := launchWatcher(ctx, req, sid)
	if err != nil {
		return nil, err
	}
	return &TransactionHandle{conn: c}, nil
}

func readTicket(r io.Reader) (ticket, error) {
	var t ticket
	err := json.NewDecoder(io.LimitReader(r, 4096)).Decode(&t)
	return t, err
}

// RunHelper is the entry point of the copied landremote-update executable.
// The only public command-line data is a mode and, for runas, a pipe name.
func RunHelper(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	leaf := filepath.Base(dir)
	if !strings.EqualFold(filepath.Base(exe), helperName) || !strings.HasPrefix(leaf, helperPrefix) ||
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
	elevated := len(args) == 3 && args[0] == "elevated-apply" && args[1] == "--pipe"
	switch {
	case len(args) == 1 && args[0] == "user-watch":
		sid, err = interactiveUser()
		if err != nil {
			return err
		}
		defer cleanupHelper(exe)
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
	c, err := dialParent(t, elevated)
	if err != nil {
		return err
	}
	defer c.Close()
	start, err := receive(c)
	if err != nil {
		return err
	}
	if start.Kind != "start" || start.Request == nil {
		return errors.New("missing update request")
	}
	req := *start.Request
	if err = validateRequest(req); err == nil {
		err = outsideInstall(req.InstallDir, pins)
	}
	if err == nil {
		if elevated {
			return applyUpdate(c, req, t.OpID, productionOps())
		}
		// Only this process owns the original user's logon token.
		var admin net.Conn
		admin, err = launchElevated(exe, sid, t.OpID, req)
		if err == nil {
			defer admin.Close()
			return watchUpdate(c, admin, req, relaunchQt)
		}
	}
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	send(c, failure(err))
	return err
}

type launcher func(string, ...string) error

func watchUpdate(bridge, admin net.Conn, req TransactionRequest, launch launcher) error {
	bridge.SetDeadline(time.Now().Add(drainTimeout))
	admin.SetDeadline(time.Now().Add(drainTimeout))
	reply, err := receive(admin)
	if err == nil {
		err = reply.expect("elevation_ready")
	}
	if err != nil {
		send(bridge, failure(err))
		return err
	}
	// Pin the original desktop here too. A crash between commit and
	// desktop exit must not race Qt's still-live single-instance mutex.
	// Other users' processes are watched by the administrator only.
	desktop := make(processSet)
	defer desktop.close()
	for _, pid := range req.WatchPIDs {
		_ = desktop.add([]uint32{pid})
	}
	bridge.SetDeadline(time.Now().Add(drainTimeout))
	admin.SetDeadline(time.Now().Add(drainTimeout + 20*time.Second))
	if err = send(bridge, reply); err != nil {
		return err
	}
	action, err := receive(bridge)
	if err != nil {
		return err
	}
	expected := "aborted"
	if action.Kind == "commit" {
		expected = "handoff_committed"
	} else if action.Kind != "abort" {
		return errors.New("unexpected update decision")
	}
	if err = send(admin, action); err == nil {
		reply, err = receive(admin)
		if err == nil {
			err = reply.expect(expected)
		}
	}
	if err != nil {
		send(bridge, failure(err))
		return err
	}
	ackErr := send(bridge, reply)
	if action.Kind == "abort" {
		return ackErr
	}
	// The elevated process has committed. Even if the bridge has already
	// exited, keep watching Setup and bring Qt back on any subsequent error.
	bridge.Close()
	admin.SetDeadline(time.Now().Add(7 * time.Minute))
	exitDeadline := time.Now().Add(15 * time.Second)
	result := awaitInstall(admin, req)
	if remaining := time.Until(exitDeadline); result != nil && remaining > 0 {
		result = errors.Join(result, desktop.wait(remaining))
	}
	var args []string
	if req.CustomStateDir {
		args = []string{"--state-dir", req.StateDir}
	}
	return errors.Join(ackErr, result, launch(filepath.Join(req.InstallDir, req.QtExeName), args...))
}

func awaitInstall(admin net.Conn, req TransactionRequest) error {
	for {
		m, err := receive(admin)
		if err != nil {
			return fmt.Errorf("elevated update supervisor exited: %w", err)
		}
		switch m.Kind {
		case "probe_worker":
			if m.TimeoutMS <= 0 || m.TimeoutMS > recoveryTimeout.Milliseconds() {
				return errors.New("invalid worker probe timeout")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(m.TimeoutMS)*time.Millisecond)
			err = waitWorker(ctx, req.InstallDir, m.StateDir)
			cancel()
			if err = send(admin, message{Kind: "worker_status", Success: err == nil}); err != nil {
				return err
			}
		case "install_done":
			if !m.Success {
				return fmt.Errorf("update failed: %s", m.Detail)
			}
			return nil
		default:
			return errors.New("unexpected update completion message")
		}
	}
}
