package main

import (
	"errors"
	"io/fs"
	"reflect"
	"time"

	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

// C10 owns the reviewed preflight, installer exclusive, retirement and all
// external effects. Only the protected plan supplies paths or attestations.
// Each invocation advances at most one phase, under a newly verified fence.
type offlinePlan struct {
	Record   managedstate.MigrationRecord
	Facts    managedstate.RecoveryFacts
	Domains  []winsecurestore.LegacyDomain
	Sources  map[string]pinnedSource
	Verified map[managedstate.Phase]bool
}
type pinnedSource struct {
	Parent, File   winsecurestore.FileIdentity
	ReviewedSHA256 string
}

func readOfflinePlan(install, tx string) (offlinePlan, error) {
	var plan offlinePlan
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey+`\Private`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return plan, err
	}
	defer k.Close()
	if !protectedInstallKey(k, true) || readAnchorValue(k, "Maintenance", &plan) != nil ||
		plan.Record.InstallationID != install || plan.Record.TransactionID != tx || tx == denialID(install) ||
		plan.Record.Phase != managedstate.Approved || !plan.Verified[managedstate.Approved] {
		return offlinePlan{}, managedstate.ErrReview
	}
	return plan, nil
}

type offlineEvidence struct {
	plan  offlinePlan
	fence *winsecurestore.Maintenance
}

func (e *offlineEvidence) verifyFence() error {
	approved := e.plan.Record
	plan, err := readOfflinePlan(approved.InstallationID, approved.TransactionID)
	if err != nil || !reflect.DeepEqual(e.plan, plan) {
		return managedstate.ErrChanged
	}
	f := plan.Facts
	if !f.TrustedRoot || !f.TrustedObjects || !f.MarkerPresent || f.Conflict || !f.ExitConfirmed ||
		f.Layout != managedstate.LayoutVersion || f.ReaderFloor != managedstate.MinimumReader || f.VersionTooOld || f.Unclean || f.PendingDeny {
		return managedstate.ErrRecovery
	}
	status, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil || status.Installed && status.State != "stopped" {
		return winsecurestore.ErrBusy
	}
	return nil
}

func (e *offlineEvidence) Verify(r managedstate.MigrationRecord, phase managedstate.Phase) error {
	// The manifest is computed from the pinned source during staging.
	r.Phase, r.ManifestSHA256 = managedstate.Approved, ""
	if e.fence == nil || r != e.plan.Record || !e.plan.Verified[phase] {
		return managedstate.ErrReview
	}
	return e.verifyFence()
}

func (e *offlineEvidence) Source() (managedstate.LegacySource, error) {
	s := managedstate.LegacySource{Release: e.plan.Record.SourceFormat, Files: make(map[string]managedstate.SourceFile)}
	if e.fence == nil || len(e.plan.Sources) == 0 {
		return s, managedstate.ErrReview
	}
	for name, pin := range e.plan.Sources {
		f, err := e.fence.ReadLegacy(pin.Parent, name, pin.File)
		if err != nil {
			return s, err
		}
		f.ReviewedSHA256 = pin.ReviewedSHA256
		s.Files[name] = f
	}
	return s, nil
}

func advanceOfflineMigration(store *winsecurestore.Store, e *offlineEvidence) (phase managedstate.Phase, err error) {
	r := e.plan.Record
	if err := e.Verify(r, managedstate.Approved); err != nil {
		return "", err
	}
	if r.Candidate > 1 && r.SourceFormat != "managed-v2" {
		return "", managedstate.ErrReview
	}
	var m *managedstate.Migration
	now := time.Now()
	if _, err = store.ReadTransaction(r.TransactionID); errors.Is(err, fs.ErrNotExist) {
		if r.SourceFormat == "managed-v2" {
			m, err = managedstate.BeginRepair(store, r, now)
		} else {
			src, readErr := e.Source()
			if readErr != nil {
				return "", readErr
			}
			m, err = managedstate.Begin(store, r, src, now)
		}
	} else if err == nil {
		switch managedstate.Recover(store, r.InstallationID, r.TransactionID, e.plan.Facts) {
		case managedstate.ResumeOrUndo:
			m, err = managedstate.ResumeApproved(store, r.InstallationID, r.TransactionID, e.plan.Facts, e, now)
		default:
			m, err = managedstate.ContinueCommitted(store, r.InstallationID, r.TransactionID, e.plan.Facts)
		}
	}
	if err != nil {
		return "", err
	}
	if m.Record().Phase == managedstate.CommitIntent && !e.plan.Verified[managedstate.Committed] {
		return "", managedstate.ErrReview
	}
	// An existing generation always has both activation records. Pin the
	// exclusive run handle until the phase and denial readbacks finish.
	var previous managedstate.Snapshot
	var writer *serviceStateWriter
	published := false
	switch m.Record().Phase {
	case managedstate.Committed, managedstate.ServiceBound, managedstate.ManagementReady, managedstate.LegacyRetired:
		published = true
	}
	if r.Candidate > 1 || published {
		var journal *winservice.RunJournal
		journal, err = winservice.OpenRunJournal(store)
		if err != nil {
			return "", err
		}
		defer func() { err = errors.Join(err, journal.Close()) }()
		var run winservice.RunState
		run, err = journal.ReadRunState()
		if err != nil || run.Dirty {
			return "", errors.Join(winservice.ErrRunState, err)
		}
		var c managedstate.CurrentGeneration
		if published {
			c, previous, err = managedstate.ReadCommitted(store, r.InstallationID)
			if err == nil && (c.Generation != r.Candidate || c.TransactionID != r.TransactionID) {
				return "", managedstate.ErrChanged
			}
		} else {
			c, previous, err = loadManagedState(store, r.InstallationID)
			if err == nil && c.Generation != r.Candidate-1 {
				return "", managedstate.ErrChanged
			}
		}
		defer clear(previous.Identity)
		defer clear(previous.Signal)
		if err != nil {
			return "", err
		}
		writer, err = openServiceWriter(store, c, previous)
		if err != nil {
			return "", err
		}
	}
	if err = m.Advance(e, time.Now()); err != nil {
		return "", err
	}
	phase = m.Record().Phase
	if phase == managedstate.Committed {
		c, s, err := managedstate.ReadCommitted(store, r.InstallationID)
		defer clear(s.Identity)
		defer clear(s.Signal)
		if err != nil {
			return "", err
		}
		if r.Candidate > 1 {
			if err := e.Verify(m.Record(), phase); err != nil {
				return "", err
			}
			if err := writer.carryRepairDenials(m.Record(), previous, c, s); err != nil {
				return "", err
			}
			return phase, nil
		}
		// Never manufacture a clean marker during normal service startup.
		if err = initializeDenials(store, c, s); err != nil {
			return "", err
		}
		j, err := winservice.CreateRunJournal(store)
		if err != nil {
			return "", err
		}
		if err = j.Close(); err != nil {
			return "", err
		}
	}
	return phase, nil
}
