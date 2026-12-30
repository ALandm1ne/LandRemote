package winupdate

import (
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"landremote/internal/managedstate"
)

const healthValue = "ServiceUpdateHealth"

type serviceHealth struct {
	Checkpoint, Version string
	PID                 uint32
	Started             int64
}

func (h serviceHealth) matches(l serviceLedger, pid uint32, start int64) bool {
	return l.Phase == "recovering" && l.SetupExit != nil && *l.SetupExit == 0 &&
		h.Checkpoint == l.Digest && h.Version == l.Target && pid != 0 && h.PID == pid && start > 0 && h.Started == start
}

// ReportServiceHealth is called by the authenticated manager after the new
// worker and display have both reported readiness. It takes no admission
// lease, talks to no client, and is independent of the update catalog.
func ReportServiceHealth(running string) error {
	if running == "" || running != ServiceUpdateBuild || !systemSession() {
		return ErrServiceUnsupported
	}
	k, err := privateUpdateKey()
	if err != nil {
		return err
	}
	defer k.Close()
	chain, err := readServiceLedger(k)
	if err != nil || len(chain) == 0 {
		return err
	}
	l := chain[len(chain)-1]
	if l.Phase != "recovering" {
		return nil
	}
	pid := windows.GetCurrentProcessId()
	start, err := processStart(windows.CurrentProcess())
	if err != nil {
		return err
	}
	proof := serviceHealth{l.Digest, running, pid, start}
	if !proof.matches(l, pid, start) {
		return managedstate.ErrRecovery
	}
	loc, err := activeLocator()
	dir, e := installDirectory(running)
	if err != nil || e != nil || loc.ID != l.Installation || !strings.EqualFold(loc.Manager.Path, filepath.Join(dir, "landremote-service.exe")) ||
		checkManager(pid, loc) != nil {
		return managedstate.ErrRecovery
	}
	b, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	if err = k.SetBinaryValue(healthValue, b); err != nil {
		return err
	}
	return flushKey(k)
}

// The manager reports a new, operation-bound proof through the private key.
// Neither SCM Running nor an older healthy worker suffices for success.
func waitServiceHealth(k registry.Key, l serviceLedger, s *mgr.Service, loc installationLocator, until time.Time) error {
	status, err := s.Query()
	if err != nil || status.State != svc.Running || status.ProcessId == 0 {
		return managedstate.ErrRecovery
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, status.ProcessId)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	start, err := processStart(h)
	if err != nil || !observeHelper(h, loc.Manager.Path, start) {
		return managedstate.ErrRecovery
	}
	for time.Until(until) > 0 {
		var proof serviceHealth
		if readAnchor(k, healthValue, &proof) == nil && proof.matches(l, status.ProcessId, start) {
			if now, e := s.Query(); e != nil || now.State != svc.Running || now.ProcessId != status.ProcessId ||
				!observeHelper(h, loc.Manager.Path, start) {
				return managedstate.ErrRecovery
			}
			return nil
		}
		event, e := windows.WaitForSingleObject(h, 200)
		if e != nil || event != uint32(windows.WAIT_TIMEOUT) {
			return errors.Join(e, managedstate.ErrRecovery)
		}
	}
	return managedstate.ErrRecovery
}
