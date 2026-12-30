package winupdate

import (
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

const (
	resumeValue = "ServiceUpdateResume"
	resumeLimit = 10 * time.Minute
)

// This private receipt is armed under UpdateLock before the remote commit.
// Its checksum covers the commit (including its immutable original subject),
// the fixed boot-relative budget and the one permitted replacement session.
type serviceResume struct {
	Commit, Replacement, Digest string
	StartedMS                   int64
}

func (r serviceResume) checksum() string {
	r.Digest = ""
	b, _ := json.Marshal(r, json.Deterministic(true))
	return serviceDigest(b)
}

func (r serviceResume) save(k registry.Key) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = k.SetBinaryValue(resumeValue, b); err != nil {
		return err
	}
	if err = flushKey(k); err != nil {
		return err
	}
	var observed serviceResume
	if readAnchor(k, resumeValue, &observed) != nil || observed != r {
		return managedstate.ErrRecovery
	}
	return nil
}

func armServiceResume(k registry.Key, l serviceLedger) error {
	r := serviceResume{Commit: l.Digest, StartedMS: windows.DurationSinceBoot().Milliseconds()}
	if r.StartedMS <= 0 {
		return managedstate.ErrRecovery
	}
	r.Digest = r.checksum()
	return r.save(k)
}

// Only readServiceLedger's current, verified chain is eligible. Never query
// archived transactions, issue a fresh receipt on a read, or extend a retry.
func (r serviceResume) claim(chain []serviceLedger, install, op, subject, running, session string, nowMS int64) (serviceResume, bool) {
	if len(chain) < 3 || r.StartedMS <= 0 || nowMS < r.StartedMS || nowMS-r.StartedMS >= resumeLimit.Milliseconds() ||
		!manageipc.ValidNonce(r.Commit) || r.Digest != r.checksum() || !manageipc.ValidID(install) ||
		!manageipc.ValidID(op) || !manageipc.ValidNonce(subject) || !manageipc.ValidID(session) {
		return serviceResume{}, false
	}
	l := chain[len(chain)-1]
	if l.Phase != "ready" || l.SetupExit == nil || *l.SetupExit != 0 || l.Receipt != "" ||
		l.Installation != install || l.RemoteOperation != op || l.Target != running ||
		subtle.ConstantTimeCompare([]byte(l.RemoteSubject), []byte(subject)) != 1 {
		return serviceResume{}, false
	}
	for _, checkpoint := range chain {
		if checkpoint.Phase == "committed" && checkpoint.Digest == r.Commit {
			sid := serviceDigest([]byte("landremote-update-resume-v1\x00" + r.Commit + "\x00" + session))
			if r.Replacement != "" && r.Replacement != sid {
				return serviceResume{}, false
			}
			r.Replacement = sid
			r.Digest = r.checksum()
			return r, true
		}
	}
	return serviceResume{}, false
}

// Require the active SYSTEM worker of the same SCM process that proved this
// installation healthy. A manager restart, login switch or an old image
// cannot be used to retrieve a previous operation's result.
func serviceResumeWorker(loc installationLocator, running string, proof serviceHealth, recovering serviceLedger) bool {
	dir, err := installDirectory(running)
	if err != nil || !strings.EqualFold(loc.Worker.Path, filepath.Join(dir, "landremote.exe")) ||
		!strings.EqualFold(loc.Manager.Path, filepath.Join(dir, "landremote-service.exe")) ||
		!systemWorker(windows.CurrentProcess(), dir) {
		return false
	}
	s, err := serviceSCM()
	if err != nil {
		return false
	}
	defer s.Close()
	status, err := s.Query()
	if err != nil || status.State != svc.Running || status.ProcessId == 0 || status.ProcessId != uint32(os.Getppid()) {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, status.ProcessId)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	start, err := processStart(h)
	if err != nil || !proof.matches(recovering, status.ProcessId, start) || !observeHelper(h, loc.Manager.Path, start) {
		return false
	}
	snapshot, err := snapshotService()
	if err != nil || checkManagedService(snapshot, loc) != nil {
		return false
	}
	user, err := winservice.ActiveConsoleUser()
	var id uint32
	return err == nil && windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &id) == nil && id == user.SessionID && id != 0
}

// ServiceResumeAllowed is for the authenticated managed worker after fresh
// pairing and login checks. A true result authorizes only an update-related
// replacement Hello, never reuse of the previous control or transport grants.
func ServiceResumeAllowed(installationID, operationID, subjectDigest, running, sessionID string) bool {
	if running == "" || running != ServiceUpdateBuild || !manageipc.ValidID(installationID) ||
		!manageipc.ValidID(operationID) || !manageipc.ValidNonce(subjectDigest) || !manageipc.ValidID(sessionID) ||
		len(os.Args) != 8 || os.Args[1] != "managed-worker" {
		return false
	}
	store, err := boundStore(installationID)
	if err != nil {
		return false
	}
	defer store.Close()
	install, err := store.Exclusive(winsecurestore.InstallLock)
	if err != nil {
		return false
	}
	defer install.Close()
	lock, err := store.Exclusive(winsecurestore.UpdateLock)
	if err != nil {
		return false
	}
	defer lock.Close()
	k, err := privateUpdateKey()
	if err != nil {
		return false
	}
	defer k.Close()
	if _, _, err = k.GetValue("UpdateIntent", nil); !errors.Is(err, registry.ErrNotExist) {
		return false
	}
	chain, err := readServiceLedger(k)
	var receipt serviceResume
	if err != nil || len(chain) < 3 || readAnchor(k, resumeValue, &receipt) != nil {
		return false
	}
	next, ok := receipt.claim(chain, installationID, operationID, subjectDigest, running, sessionID, windows.DurationSinceBoot().Milliseconds())
	if !ok {
		return false
	}
	loc, err := activeLocator()
	var inventory string
	var proof serviceHealth
	if err != nil || loc.ID != installationID || readAnchor(k, "UpdateInventorySHA256", &inventory) != nil ||
		inventory != chain[len(chain)-1].AfterSHA || readAnchor(k, healthValue, &proof) != nil ||
		!serviceResumeWorker(loc, running, proof, chain[len(chain)-2]) {
		return false
	}
	if _, err = checkVersionFloor(store, installationID, running, true); err != nil {
		return false
	}
	// A previous write may have succeeded while its flush failed. Require
	// durability before acknowledging even a matching retry.
	if next != receipt && next.save(k) != nil || next == receipt && flushKey(k) != nil {
		return false
	}
	now := windows.DurationSinceBoot().Milliseconds()
	return now >= next.StartedMS && now-next.StartedMS < resumeLimit.Milliseconds()
}
