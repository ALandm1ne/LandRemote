package managedstate

import (
	"errors"
	"io/fs"
	"time"
)

type Decision string

const (
	RecoveryRequired Decision = "RecoveryRequired"
	UpgradeRequired  Decision = "UpgradeRequired"
	RecoverDenials   Decision = "RecoverDenials"
	ResumeOrUndo     Decision = "ResumeOrUndo"
	RepairLocator    Decision = "RepairLocator"
	ReconcileCommit  Decision = "ReconcileCommit"
	RepairService    Decision = "RepairService"
	AwaitWorker      Decision = "ManagementReady"
	RetireLegacy     Decision = "RetireLegacy"
	VerifyOffline    Decision = "VerifyOffline"
	Finalize         Decision = "Finalize"
	Ready            Decision = "Ready"
)

// RecoveryFacts come from the verified installation locator, root and SCM.
// False/zero is deliberately insufficient to grant execution.
type RecoveryFacts struct {
	TrustedRoot, TrustedObjects, MarkerPresent, Conflict bool
	Layout, ReaderFloor                                  uint32
	GenerationFloor, DenyFloor                           uint64
	VersionTooOld, ExitConfirmed, PendingDeny, Unclean   bool
	ServiceVerified, WorkerConfirmed, RetirementVerified bool
	StoppedIntent                                        bool
}

// ResumeApproved needs a separate, live authorization check under a regained
// maintenance fence. Even a valid intent cannot select a candidate by itself.
// Verify(Approved) must authenticate the approval and its original scope.
func ResumeApproved(store Store, install, tx string, f RecoveryFacts, e Evidence, now time.Time) (*Migration, error) {
	if e == nil || now.IsZero() || Recover(store, install, tx, f) != ResumeOrUndo {
		return nil, ErrRecovery
	}
	r, err := ReadRecord(store, tx, install)
	if err != nil || r.Phase.index() < FenceRecorded.index() || r.Phase.index() >= Committed.index() ||
		r.FailureCode != "" || now.Unix() >= r.ApprovalExpiry {
		return nil, ErrReview
	}
	if err = e.Verify(r, Approved); err != nil {
		return nil, err
	}
	if err = e.Verify(r, r.Phase); err != nil {
		return nil, err
	}
	var src *LegacySource
	if legacyRelease(r.SourceFormat) {
		source, err := e.Source()
		if err != nil {
			return nil, err
		}
		if source.Release != r.SourceFormat {
			return nil, ErrChanged
		}
		src = &source
	}
	m, err := loadCandidate(store, r, src)
	if err != nil {
		return nil, err
	}
	if r.Phase.index() >= CandidateStaged.index() {
		// A staged generation must already exist and match the approved source.
		// Recompute its manifest from the approved bytes without restaging.
		raw, err := generationBytes(r, m.state, nil)
		if err != nil || digest(raw) != r.ManifestSHA256 {
			return nil, ErrRecovery
		}
		if _, err = readGeneration(store, r.pointer()); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Recover is a read-only decision. It never enumerates generations or
// promotes a candidate. tx is empty only if there is no outstanding journal.
func Recover(store Store, install, tx string, f RecoveryFacts) Decision {
	if !validID(install) || !f.TrustedRoot || !f.TrustedObjects || f.Conflict ||
		f.Layout < LayoutVersion || f.ReaderFloor < MinimumReader {
		return RecoveryRequired
	}
	raw, err := store.ReadCurrent()
	absent := errors.Is(err, fs.ErrNotExist)
	if err != nil && !absent {
		return RecoveryRequired
	}
	var c CurrentGeneration
	if !absent {
		c, err = DecodeCurrent(raw, install)
		if err != nil {
			return RecoveryRequired
		}
		// An omitted active journal is not positive evidence of completion.
		// CURRENT names the exact transaction that must account for its bytes.
		if tx == "" {
			tx = c.TransactionID
		}
	}
	var r MigrationRecord
	if tx != "" {
		r, err = ReadRecord(store, tx, install)
		if err != nil || r.FailureCode != "" || r.Phase == Approved {
			return RecoveryRequired
		}
	}
	if f.ReaderFloor > MinimumReader || f.Layout > LayoutVersion || f.VersionTooOld {
		return UpgradeRequired
	}
	if !f.ExitConfirmed {
		return RecoveryRequired
	}
	if f.PendingDeny || f.Unclean {
		return RecoverDenials
	}
	if absent {
		if f.MarkerPresent && tx != "" && r.Candidate == 1 && r.Phase.index() < Committed.index() {
			return ResumeOrUndo
		}
		return RecoveryRequired
	}
	s, err := readGeneration(store, c)
	if err != nil {
		if errors.Is(err, ErrUpgrade) {
			return UpgradeRequired
		}
		return RecoveryRequired
	}
	if c.Generation < f.GenerationFloor || s.History.DenyRevision < f.DenyFloor {
		return RecoveryRequired
	}
	if !f.MarkerPresent {
		return RepairLocator
	}
	if r.Phase.index() < Committed.index() && digest(raw) == r.PreviousCurrentSHA256 && c.Generation == r.Candidate-1 {
		return ResumeOrUndo
	}
	if r.Phase.index() < CommitIntent.index() || verifyCommit(store, r) != nil {
		return RecoveryRequired
	}
	if r.Phase == CommitIntent {
		return ReconcileCommit
	}
	if r.PreviousService.Installed && !r.PreviousService.WasRunning {
		f.StoppedIntent = true
	}
	if !f.ServiceVerified {
		return RepairService
	}
	if !f.StoppedIntent && !f.WorkerConfirmed {
		return AwaitWorker
	}
	if !f.RetirementVerified {
		return RetireLegacy
	}
	if f.StoppedIntent {
		return VerifyOffline
	}
	if r.Phase != Completed {
		return Finalize
	}
	return Ready
}

// ContinueCommitted resumes the post-commit phases without reopening any
// retired source. It cannot be used to start a worker or undo a publish.
func ContinueCommitted(store Store, install, tx string, f RecoveryFacts) (*Migration, error) {
	switch Recover(store, install, tx, f) {
	case RepairService, AwaitWorker, RetireLegacy, VerifyOffline, Finalize:
	default:
		return nil, ErrRecovery
	}
	r, err := ReadRecord(store, tx, install)
	if err != nil || r.Phase.index() < Committed.index() || r.Phase == Completed || verifyCommit(store, r) != nil {
		return nil, ErrRecovery
	}
	return &Migration{store: store, record: r}, nil
}

// Reconcile records an already-published candidate under the recovered
// maintenance fence. No code here can perform a new publish.
func Reconcile(store Store, install, tx string, f RecoveryFacts) (MigrationRecord, error) {
	if Recover(store, install, tx, f) != ReconcileCommit {
		return MigrationRecord{}, ErrRecovery
	}
	r, err := ReadRecord(store, tx, install)
	if err != nil || r.Phase != CommitIntent || verifyCommit(store, r) != nil {
		return MigrationRecord{}, ErrRecovery
	}
	r.Phase = Committed
	if err := saveRecord(store, r); err != nil {
		return MigrationRecord{}, err
	}
	return r, nil
}
