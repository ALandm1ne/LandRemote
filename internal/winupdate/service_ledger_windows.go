package winupdate

import (
	"encoding/json/v2"
	"errors"

	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
)

// Keep one bounded, checksummed chain per operation in a single protected
// machine value. UpdateIntent remains the installer's one-use capability;
// only this ledger is authoritative about completion and crash recovery.
const ledgerValue = "ServiceUpdateLedger"

type serviceLedger struct {
	Installation, Operation, Running, Target, Candidate, BeforeSHA, AfterSHA string
	Before                                                                   serviceSnapshot
	Executor                                                                 uint32
	ProcessStart                                                             int64
	Job                                                                      uint64
	Revision                                                                 int
	Previous, Phase, Digest, Receipt                                         string
	RemoteOperation, RemoteSubject                                           string
	InstallerSHA                                                             string
	SetupExit                                                                *uint32
	SetupPID                                                                 uint32
	SetupStart                                                               int64
}

func validServiceSubject(receipt, operationID, subjectDigest string) bool {
	if receipt != "" {
		return manageipc.ValidNonce(receipt) && operationID == "" && subjectDigest == ""
	}
	return manageipc.ValidID(operationID) && manageipc.ValidNonce(subjectDigest)
}

func (l serviceLedger) checksum() string {
	l.Digest = ""
	b, _ := json.Marshal(l, json.Deterministic(true))
	return serviceDigest(b)
}

func transition(from, to string) bool {
	switch to {
	case "reserved":
		return from == ""
	case "drained":
		return from == "reserved"
	case "committed":
		return from == "drained"
	case "fencing":
		return from == "committed"
	case "stopping":
		return from == "fencing"
	case "installing":
		return from == "stopping"
	case "setup_started":
		return from == "installing"
	case "recovering":
		return from == "setup_started"
	case "ready", "reboot_required":
		return from == "recovering"
	case "aborted":
		return from == "reserved" || from == "drained" || from == "committed"
	case "failed":
		return from == "fencing" || from == "stopping" || from == "recovering"
	case "repair_required":
		return from != "" && !terminalPhase(from)
	default:
		return false
	}
}

func terminalPhase(phase string) bool {
	switch phase {
	case "ready", "reboot_required", "repair_required", "aborted", "failed":
		return true
	}
	return false
}

func (l serviceLedger) follows(prior serviceLedger) bool {
	if !transition(prior.Phase, l.Phase) || l.Revision != prior.Revision+1 || l.Previous != prior.Digest || l.Digest != l.checksum() ||
		!manageipc.ValidID(l.Installation) || !manageipc.ValidID(l.Operation) || l.Executor == 0 || l.ProcessStart <= 0 ||
		!validHex(l.Candidate, 32) || !validHex(l.BeforeSHA, 32) || !validHex(l.AfterSHA, 32) || CheckServiceUpgrade(l.Running, l.Target) != nil ||
		!validHex(l.InstallerSHA, 32) || !validServiceSubject(l.Receipt, l.RemoteOperation, l.RemoteSubject) {
		return false
	}
	if l.Phase == "ready" && (l.SetupExit == nil || *l.SetupExit != 0) || l.Phase == "reboot_required" && (l.SetupExit == nil || *l.SetupExit != 3010) {
		return false
	}
	if prior.Revision == 0 {
		return l.SetupExit == nil && l.SetupPID == 0 && l.SetupStart == 0
	}
	if l.Phase == "setup_started" {
		if l.SetupPID == 0 || l.SetupStart <= 0 {
			return false
		}
		l.SetupPID, l.SetupStart = 0, 0
	}
	if l.Phase == "recovering" && l.SetupExit == nil {
		return false
	}
	if prior.SetupExit != nil && (l.SetupExit == nil || *l.SetupExit != *prior.SetupExit) {
		return false
	}
	if prior.SetupExit == nil && l.SetupExit != nil && l.Phase != "recovering" {
		return false
	}
	prior.Revision, l.Revision = 0, 0
	prior.Previous, l.Previous = "", ""
	prior.Phase, l.Phase = "", ""
	prior.Digest, l.Digest = "", ""
	prior.SetupExit, l.SetupExit = nil, nil
	return l == prior
}

func readServiceLedger(k registry.Key) ([]serviceLedger, error) {
	var chain []serviceLedger
	if _, _, err := k.GetValue(ledgerValue, nil); errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if readAnchor(k, ledgerValue, &chain) != nil || len(chain) == 0 || len(chain) > 16 {
		return nil, managedstate.ErrRecovery
	}
	var last serviceLedger
	for _, r := range chain {
		if !r.follows(last) {
			return nil, managedstate.ErrRecovery
		}
		last = r
	}
	return chain, nil
}

func loadServiceLedger(k registry.Key, op string) (serviceLedger, error) {
	chain, err := readServiceLedger(k)
	if err != nil || len(chain) == 0 || chain[len(chain)-1].Operation != op {
		return serviceLedger{}, managedstate.ErrRecovery
	}
	return chain[len(chain)-1], nil
}

func checkPreviousLedger(k registry.Key) error {
	chain, err := readServiceLedger(k)
	if err != nil || len(chain) == 0 {
		return err
	}
	switch chain[len(chain)-1].Phase {
	case "ready", "failed", "aborted":
		return nil
	default:
		return managedstate.ErrRecovery
	}
}

func (l *serviceLedger) record(k registry.Key, phase string) error {
	// Commit runs in the manager, abort and recovery in separate helpers.
	// Serialize compare-and-append independently of the longer install lease.
	store, err := boundStore(l.Installation)
	if err != nil {
		return err
	}
	defer store.Close()
	lease, err := store.Exclusive(winsecurestore.UpdateLock)
	if err != nil {
		return err
	}
	defer lease.Close()
	chain, err := readServiceLedger(k)
	if err != nil {
		return err
	}
	var previous serviceLedger
	if len(chain) > 0 {
		previous = chain[len(chain)-1]
		if phase == "reserved" && l.Operation != previous.Operation && l.Installation == previous.Installation && checkPreviousLedger(k) == nil {
			// Keep the previous complete checkpoint when rotating operations.
			old, err := json.Marshal(chain)
			if err != nil {
				return err
			}
			if err = k.SetBinaryValue(ledgerValue+"Previous", old); err != nil {
				return err
			}
			if err = flushKey(k); err != nil {
				return err
			}
			chain = nil
			previous = serviceLedger{}
		}
	}
	n := *l
	n.Revision++
	n.Previous, n.Phase = n.Digest, phase
	n.Digest = n.checksum()
	if !n.follows(previous) {
		return managedstate.ErrConflict
	}
	b, err := json.Marshal(append(chain, n))
	if err != nil || len(b) > 64<<10 {
		return managedstate.ErrRecovery
	}
	// Persist the unclaimed replacement receipt before exposing a remote
	// commit. A lost commit cannot enable it without a matching ready chain.
	if phase == "committed" && n.RemoteOperation != "" {
		if err = armServiceResume(k, n); err != nil {
			return err
		}
	}
	if err = k.SetBinaryValue(ledgerValue, b); err != nil {
		return err
	}
	if err = flushKey(k); err != nil {
		return err
	}
	check, err := loadServiceLedger(k, l.Operation)
	if err != nil || check.Digest != n.Digest {
		return managedstate.ErrRecovery
	}
	*l = n
	return publishServiceResult(k, n)
}
