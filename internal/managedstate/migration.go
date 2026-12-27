package managedstate

import (
	"bytes"
	"errors"
	"io/fs"
	"slices"
	"time"
)

type Phase string

const (
	Approved          Phase = "Approved"
	FenceRecorded     Phase = "FenceRecorded"
	SCMStartBlocked   Phase = "SCMStartBlocked"
	AdmissionBlocked  Phase = "AdmissionBlocked"
	OldWorkerExited   Phase = "OldWorkerExited"
	SourcePinned      Phase = "SourcePinned"
	SnapshotValidated Phase = "SnapshotValidated"
	CandidateStaged   Phase = "CandidateStaged"
	CommitIntent      Phase = "CommitIntent"
	Committed         Phase = "Committed"
	ServiceBound      Phase = "ServiceBound"
	ManagementReady   Phase = "ManagementReady"
	LegacyRetired     Phase = "LegacyRetired"
	Completed         Phase = "Completed"
)

var phases = [...]Phase{Approved, FenceRecorded, SCMStartBlocked, AdmissionBlocked, OldWorkerExited,
	SourcePinned, SnapshotValidated, CandidateStaged, CommitIntent, Committed, ServiceBound, ManagementReady, LegacyRetired, Completed}

func (p Phase) index() int { return slices.Index(phases[:], p) }

// Evidence is implemented by the privileged maintenance coordinator. Verify
// must recheck the signed preflight binding, fencing, actual external effects,
// and (for a stopped service) offline readiness. It may never infer exit or
// drainage from elapsed time. Source returns a fresh read of the pinned set.
type Evidence interface {
	Verify(MigrationRecord, Phase) error
	Source() (LegacySource, error)
}

// Migration is owned by one fenced writer. On any failure discard this
// instance and recover by observing CURRENT and the protected transaction.
type Migration struct {
	store    Store
	record   MigrationRecord
	previous []byte
	state    Snapshot
	failed   bool
}

func (m *Migration) Record() MigrationRecord { return m.record }

// Begin consumes an already authorized preflight. It performs no writes.
// A repair uses the protected state unchanged. Re-importing legacy bytes
// over a newer generation would reset revisions and can resurrect a denial.
func Begin(store Store, r MigrationRecord, src LegacySource, now time.Time) (*Migration, error) {
	if src.Release != r.SourceFormat || !legacyRelease(src.Release) {
		return nil, ErrInvalid
	}
	return prepareMigration(store, r, &src, now)
}

// BeginRepair is for an installation whose legacy sources are already retired.
// Bind to the reviewed CURRENT bytes and the original import receipt. A repair
// is never permitted to discover an alternate source or provision an identity.
func BeginRepair(store Store, r MigrationRecord, now time.Time) (*Migration, error) {
	if r.SourceFormat != "managed-v2" || r.Candidate < 2 {
		return nil, ErrInvalid
	}
	return prepareMigration(store, r, nil, now)
}

func prepareMigration(store Store, r MigrationRecord, src *LegacySource, now time.Time) (*Migration, error) {
	if err := r.PreviousService.validate(); err != nil {
		return nil, err
	}
	if r.Phase != Approved || !r.valid() || r.FailureCode != "" || now.IsZero() || r.ApprovalExpiry <= now.Unix() {
		return nil, ErrInvalid
	}
	if _, err := store.ReadTransaction(r.TransactionID); !errors.Is(err, fs.ErrNotExist) {
		return nil, ErrConflict
	}
	return loadCandidate(store, r, src)
}

func loadCandidate(store Store, r MigrationRecord, src *LegacySource) (*Migration, error) {
	var s Snapshot
	if src != nil {
		imported, err := ImportLegacy(*src)
		if err != nil {
			return nil, err
		}
		if imported.Receipt.SourceDigest != r.SourceDigest {
			return nil, ErrChanged
		}
		s = imported
	}
	previous, err := store.ReadCurrent()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if r.Candidate != 1 || r.PreviousCurrentSHA256 != "" {
			return nil, ErrRecovery
		}
		previous = nil
	case err != nil:
		return nil, err
	default:
		if digest(previous) != r.PreviousCurrentSHA256 {
			return nil, ErrConflict
		}
		c, err := DecodeCurrent(previous, r.InstallationID)
		if err != nil {
			return nil, err
		}
		n, err := next(c.Generation)
		if err != nil {
			return nil, err
		}
		if n != r.Candidate {
			return nil, ErrConflict
		}
		old, err := readGeneration(store, c)
		if err != nil {
			return nil, err
		}
		prior, err := ReadRecord(store, c.TransactionID, r.InstallationID)
		if err != nil || prior.Phase != Completed || prior.FailureCode != "" || prior.pointer() != c ||
			old.History.DenyRevision != prior.DenyRevision || old.Receipt.SourceDigest != prior.SourceDigest {
			return nil, ErrRecovery
		}
		if (src != nil && old.DeviceID != s.DeviceID) || old.Receipt.SourceDigest != r.SourceDigest {
			return nil, ErrChanged
		}
		s = old
	}
	if s.History.DenyRevision != r.DenyRevision {
		return nil, ErrFloor
	}
	s.Receipt.TransactionID = r.TransactionID
	return &Migration{store: store, record: r, previous: previous, state: s}, nil
}

func (m *Migration) checkSource(e Evidence) error {
	if m.record.SourceFormat == "managed-v2" {
		raw, err := m.store.ReadCurrent()
		if err != nil || !bytes.Equal(m.previous, raw) {
			return ErrChanged
		}
		_, s, err := ReadCommitted(m.store, m.record.InstallationID)
		if err != nil {
			return err
		}
		return s.CheckFloor(m.state)
	}
	source, err := e.Source()
	if err != nil {
		return err
	}
	hash, err := source.Digest()
	if err != nil {
		return err
	}
	if hash != m.record.SourceDigest {
		return ErrChanged
	}
	return nil
}

func (r MigrationRecord) pointer() CurrentGeneration {
	return CurrentGeneration{Schema, r.InstallationID, r.Candidate, r.ManifestSHA256, r.TransactionID}
}

func verifyCommit(store Store, r MigrationRecord) error {
	c, s, err := ReadCommitted(store, r.InstallationID)
	if err != nil {
		return err
	}
	if c != r.pointer() || s.History.DenyRevision != r.DenyRevision || s.Receipt.SourceDigest != r.SourceDigest {
		return ErrRecovery
	}
	return nil
}

// Advance performs exactly one durable transition. The caller arranges
// external SCM and process effects under the fence before attesting to them.
func (m *Migration) Advance(e Evidence, now time.Time) (err error) {
	r := m.record
	if m.failed || r.Phase == Completed || e == nil {
		return ErrRecovery
	}
	defer func() {
		if err != nil {
			m.failed = true
		}
	}()
	if r.Phase.index() < Committed.index() && (now.IsZero() || now.Unix() >= r.ApprovalExpiry) {
		return ErrReview
	}
	if r.Phase != Approved {
		durable, err := ReadRecord(m.store, r.TransactionID, r.InstallationID)
		if err != nil || durable != r {
			return ErrRecovery
		}
	} else if _, err := m.store.ReadTransaction(r.TransactionID); !errors.Is(err, fs.ErrNotExist) {
		return ErrConflict
	}
	if err = e.Verify(r, r.Phase); err != nil {
		return err
	}
	target := phases[r.Phase.index()+1]
	if target.index() >= SnapshotValidated.index() && target.index() <= Committed.index() {
		if err = m.checkSource(e); err != nil {
			return err
		}
	}
	switch target {
	case CandidateStaged:
		c, err := stage(m.store, r, m.state)
		if err != nil {
			return err
		}
		r.ManifestSHA256 = c.ManifestSHA256
	case CommitIntent, Committed:
		s, err := readGeneration(m.store, r.pointer())
		if err != nil {
			return err
		}
		if err = s.CheckFloor(m.state); err != nil {
			return err
		}
		if target == Committed {
			raw, err := encode(r.pointer())
			if err != nil {
				return err
			}
			if err = m.store.PublishCurrent(bytes.Clone(m.previous), raw); err != nil {
				return err
			}
		}
	}
	if target.index() >= Committed.index() {
		if err = verifyCommit(m.store, r); err != nil {
			return err
		}
	}
	r.Phase = target
	if err = e.Verify(r, target); err != nil {
		return err
	}
	if err = saveRecord(m.store, r); err != nil {
		return err
	}
	m.record = r
	return nil
}
