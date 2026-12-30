package winupdate

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
	"landremote/internal/winmanage"
	"landremote/internal/winservice"
)

const serviceResultValue = "ServiceUpdateResult"

// This projection exists only for the original user's UI. It has no authority
// over Setup, recovery, release selection, or the next update. No command
// line, process identity, login identity, task name or private ID is exposed.
type serviceResult struct {
	Schema         int
	Receipt, Phase string
	Exit           *uint32
	QtSHA256       string
	QtSize         int64
}

func (p serviceResult) valid() bool {
	if p.Schema != 1 || !validHex(p.Receipt, 32) || !terminalPhase(p.Phase) {
		return false
	}
	if p.Phase == "ready" {
		return p.Exit != nil && *p.Exit == 0 && validHex(p.QtSHA256, 32) && p.QtSize > 0 && p.QtSize <= releasesig.MaxB2InstallerSize
	}
	if p.QtSHA256 != "" || p.QtSize != 0 {
		return false
	}
	switch p.Phase {
	case "reboot_required":
		return p.Exit != nil && *p.Exit == 3010
	case "aborted", "failed":
		return p.Exit == nil
	}
	return p.Phase == "repair_required"
}

func publishServiceResult(private registry.Key, l serviceLedger) error {
	if l.Receipt == "" || !terminalPhase(l.Phase) {
		return nil
	}
	p := serviceResult{Schema: 1, Receipt: l.Receipt, Phase: l.Phase, Exit: l.SetupExit}
	if l.Phase == "ready" {
		inv, raw, err := installedInventory(private, l.Target)
		if err != nil || serviceDigest(raw) != l.AfterSHA {
			return managedstate.ErrRecovery
		}
		for _, file := range inv.Files {
			if file.Path == "landremote-qt.exe" {
				p.QtSHA256, p.QtSize = file.SHA256, int64(*file.Size)
			}
		}
	}
	if !p.valid() {
		return managedstate.ErrRecovery
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key, registry.READ|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	if !protectedObject(windows.Handle(key), windows.SE_REGISTRY_KEY, windows.KEY_READ) {
		return managedstate.ErrRecovery
	}
	if err = key.SetBinaryValue(serviceResultValue, b); err != nil {
		return err
	}
	return flushKey(key)
}

func readServiceResult(receipt string) (serviceResult, bool, error) {
	var r serviceResult
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, b2Key, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return r, false, err
	}
	defer key.Close()
	if !protectedObject(windows.Handle(key), windows.SE_REGISTRY_KEY, windows.KEY_READ) {
		return r, false, managedstate.ErrRecovery
	}
	if _, _, err = key.GetValue(serviceResultValue, nil); errors.Is(err, registry.ErrNotExist) {
		return r, false, nil
	}
	if readAnchor(key, serviceResultValue, &r) != nil || !r.valid() {
		return serviceResult{}, false, managedstate.ErrRecovery
	}
	return r, r.Receipt == receipt, nil
}

func BeginServiceWatch(ctx context.Context, req TransactionRequest) (*ServiceWatch, error) {
	h, err := beginWatcher(ctx, req, true)
	if err != nil {
		return nil, err
	}
	if err = exchange(ctx, h.conn, message{ProtocolVersion: ProtocolVersionV2}, "watch_ready", 90*time.Second); err != nil {
		h.conn.Close()
		return nil, err
	}
	return &ServiceWatch{conn: h.conn}, nil
}

func watchServiceUpdate(c net.Conn, req TransactionRequest) (err error) {
	if req.Managed == nil || req.B2Evidence == nil {
		return managedstate.ErrRecovery
	}
	target := releasesig.CanonicalVersion(req.TargetVersion)
	if CheckServiceUpgrade(ServiceUpdateBuild, target) != nil {
		return managedstate.ErrFloor
	}
	loc, err := activeLocator()
	if err != nil || loc.ID != req.Managed.InstallationID || !strings.EqualFold(loc.Client.Path, filepath.Join(req.InstallDir, "landremote.exe")) {
		return managedstate.ErrRecovery
	}
	original, err := winservice.CurrentConsoleUser()
	if err != nil {
		return err
	}
	desktop := make(processSet)
	defer desktop.close()
	if err = desktop.addB2(req.WatchPIDs, req.InstallDir); err != nil {
		return err
	}
	// A bridge without a Qt parent must never create an interactive window.
	hasQt := false
	for pid, h := range desktop {
		var name [32768]uint16
		n := uint32(len(name))
		if err = windows.QueryFullProcessImageName(h, 0, &name[0], &n); err != nil {
			return err
		}
		path := windows.UTF16ToString(name[:n])
		if pid == uint32(os.Getppid()) {
			if !strings.EqualFold(path, loc.Client.Path) {
				return managedstate.ErrRecovery
			}
		} else if strings.EqualFold(path, filepath.Join(req.InstallDir, req.QtExeName)) && !hasQt {
			hasQt = true
		} else {
			return managedstate.ErrRecovery
		}
	}
	receipt := serviceReceipt(loc.ID, req.TransactionID, target, req.Managed.ReleaseBundleID, serviceDigest(req.B2Evidence.Signature))
	if _, exists, e := readServiceResult(receipt); e != nil || exists {
		return managedstate.ErrRecovery
	}
	release, err := lockResultOwner(req.TransactionID)
	if err != nil {
		return err
	}
	defer release()
	result := InstallResult{Outcome: "unknown", ServiceRequired: true}
	// Before telling the caller it can send confirmation, persist a pending
	// decision. Loss of this pipe after readiness is not proof of an abort.
	if err = persistResult(req, "commit_pending", result); err != nil {
		return err
	}
	observe := false
	defer func() {
		if !observe {
			err = errors.Join(err, discardPreparing(req))
		}
	}()
	if err = c.SetDeadline(time.Now().Add(16 * time.Minute)); err != nil {
		return err
	}
	if err = send(c, message{Kind: "watch_ready", ProtocolVersion: ProtocolVersionV2}); err != nil {
		return err
	}
	action, readErr := receive(c)
	valid := readErr == nil && action.ProtocolVersion == ProtocolVersionV2
	if valid && action.Kind == "abort" {
		return send(c, message{Kind: "aborted", ProtocolVersion: ProtocolVersionV2})
	}
	observe = true
	confirmed := valid && action.Kind == "observe"
	var recordErr, ackErr error
	if confirmed {
		recordErr = persistResult(req, "committed", result)
	}
	if confirmed || valid && action.Kind == "uncertain" {
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		ackErr = send(c, message{Kind: "observing", ProtocolVersion: ProtocolVersionV2})
	}
	c.Close()
	if confirmed {
		if err = desktop.wait(serviceDesktopBudget); err != nil {
			return errors.Join(recordErr, ackErr, err, persistResult(req, "install_done", result))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		p, match, e := readServiceResult(receipt)
		if e != nil {
			return errors.Join(recordErr, ackErr, e, persistResult(req, "install_done", result))
		}
		if match {
			return errors.Join(recordErr, ackErr, finishServiceWatch(ctx, req, p, original, confirmed && hasQt))
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), persistResult(req, "install_done", result))
		case <-ticker.C:
		}
	}
}

// The installer's exit status and the new service's readiness are independent.
// In particular a reboot outcome must not unlock relaunch.
func (p serviceResult) installResult() InstallResult {
	r := InstallResult{Outcome: "unknown", ServiceRequired: true}
	if !p.valid() || p.Exit == nil {
		return r
	}
	r.ExitCode = p.Exit
	switch *p.Exit {
	case 0, 3010:
		r.RebootRequired = *p.Exit == 3010
		r.Outcome = "recovery_failed"
	default:
		r.Outcome = "setup_failed"
	}
	return r
}

func sameLogin(want winmanage.ConsoleUser) bool {
	actual, err := winservice.CurrentConsoleUser()
	return err == nil && actual == want && mediumToken(windows.GetCurrentProcessToken())
}

func qtAlreadyRunning(user winmanage.ConsoleUser) (bool, error) {
	// Keep in sync with DesktopInstance::start's production domain.
	id := serviceDigest([]byte(fmt.Sprintf("LandRemote.Desktop.v1|%s|%d|production", user.UserSID, user.SessionID)))
	name, err := windows.UTF16PtrFromString("Local\\LandRemote.Desktop.SingleInstance." + id)
	if err != nil {
		return false, err
	}
	h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	windows.CloseHandle(h)
	return true, nil
}

func finishServiceWatch(ctx context.Context, req TransactionRequest, p serviceResult, original winmanage.ConsoleUser, hasQt bool) error {
	r := p.installResult()
	if !p.valid() || p.Phase != "ready" {
		return persistResult(req, "install_done", r)
	}
	loc, err := activeLocator()
	dir, e := installDirectory(releasesig.CanonicalVersion(req.TargetVersion))
	if err != nil || e != nil || loc.ID != req.Managed.InstallationID || !strings.EqualFold(loc.Client.Path, filepath.Join(dir, "landremote.exe")) {
		return errors.Join(managedstate.ErrRecovery, persistResult(req, "install_done", r))
	}
	if !sameLogin(original) {
		return persistResult(req, "login_pending", InstallResult{Outcome: "unknown", ServiceRequired: true})
	}
	probe, cancel := context.WithTimeout(ctx, recoveryTimeout)
	defer cancel()
	if err = waitB2Worker(probe, req); err != nil {
		return errors.Join(err, persistResult(req, "install_done", r))
	}
	qt := filepath.Join(dir, req.QtExeName)
	image, err := stageOpenSource(qt)
	if err != nil {
		return errors.Join(err, persistResult(req, "install_done", r))
	}
	defer image.Close()
	h := windows.Handle(image.Fd())
	if _, err = serviceIdentity(h); err != nil || !protectedObject(h, windows.SE_FILE_OBJECT, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) ||
		checkFileDigest(ctx, image, p.QtSize, p.QtSHA256) != nil {
		return errors.Join(managedstate.ErrRecovery, persistResult(req, "install_done", r))
	}
	if !sameLogin(original) {
		return persistResult(req, "login_pending", InstallResult{Outcome: "unknown", ServiceRequired: true})
	}
	r.ServiceRestored, r.WorkerReady, r.Outcome = true, true, "installed"
	if err = persistResult(req, "install_done", r); err != nil || !hasQt {
		return err
	}
	if running, err := qtAlreadyRunning(original); err != nil || running {
		return err
	}
	if now, err := activeLocator(); err != nil || now != loc || !sameLogin(original) {
		return managedstate.ErrRecovery
	}
	return relaunchQt(qt)
}
