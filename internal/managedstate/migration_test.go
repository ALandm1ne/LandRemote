package managedstate

import (
	"bytes"
	"errors"
	"io/fs"
	"testing"
	"time"
)

// memoryStore models a durable device. A restart keeps only its byte slices.
// Faults can fall before or after the atomic pointer change.
type memoryStore struct {
	objects, manifests, records map[string][]byte
	current                     []byte
	fail                        string
	publications                int
}

func newStore() *memoryStore {
	return &memoryStore{objects: map[string][]byte{}, manifests: map[string][]byte{}, records: map[string][]byte{}}
}

func get(b []byte) ([]byte, error) {
	if b == nil {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(b), nil
}
func (s *memoryStore) ReadCurrent() ([]byte, error)             { return get(s.current) }
func (s *memoryStore) ReadObject(k string) ([]byte, error)      { return get(s.objects[k]) }
func (s *memoryStore) ReadManifest(k string) ([]byte, error)    { return get(s.manifests[k]) }
func (s *memoryStore) ReadTransaction(k string) ([]byte, error) { return get(s.records[k]) }
func (s *memoryStore) StageObject(k string, b []byte) error {
	s.objects[k] = bytes.Clone(b)
	if s.fail == "object" {
		s.objects[k][0] ^= 1
	}
	return nil
}
func (s *memoryStore) StageManifest(k string, b []byte) error {
	s.manifests[k] = bytes.Clone(b)
	if s.fail == "manifest" {
		s.manifests[k][0] ^= 1
	}
	return nil
}
func (s *memoryStore) PublishCurrent(prev, b []byte) error {
	if !bytes.Equal(prev, s.current) {
		return ErrConflict
	}
	if s.fail == "publish" {
		return fs.ErrPermission
	}
	s.current = bytes.Clone(b)
	s.publications++
	if s.fail == "readback" {
		return fs.ErrPermission
	}
	return nil
}
func (s *memoryStore) RecordTransaction(k string, b []byte) error {
	if s.fail == "journal" {
		return fs.ErrPermission
	}
	s.records[k] = bytes.Clone(b)
	return nil
}

type witness struct {
	src     LegacySource
	blocked Phase
}

func (w witness) Verify(_ MigrationRecord, p Phase) error {
	if p == w.blocked {
		return ErrRecovery
	}
	return nil
}
func (w witness) Source() (LegacySource, error) { return w.src, nil }

var testNow = time.Unix(1830000000, 0)

func prepare(t *testing.T, db *memoryStore, src LegacySource) *Migration {
	t.Helper()
	hash, err := src.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r := MigrationRecord{Schema: 2, InstallationID: fakeID(200), TransactionID: fakeID(db.publications + 10),
		Candidate: 1, Phase: Approved, SourceFormat: src.Release, SourceDigest: hash, DenyRevision: 1,
		ApprovalID: fakeID(100), ApproverBinding: "test-account", ApprovedScope: "migration", TargetVersion: "0.2.2",
		ApprovalExpiry: testNow.Unix() + 900}
	if db.current != nil {
		c, old, err := ReadCommitted(db, r.InstallationID)
		if err != nil {
			t.Fatal(err)
		}
		r.Candidate = c.Generation + 1
		r.PreviousCurrentSHA256 = digest(db.current)
		r.DenyRevision = old.History.DenyRevision
	}
	m, err := Begin(db, r, src, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func advanceTo(t *testing.T, m *Migration, src LegacySource, stop Phase) {
	t.Helper()
	for m.Record().Phase != stop {
		if err := m.Advance(witness{src: src}, testNow); err != nil {
			t.Fatalf("%s -> %s: %v", m.Record().Phase, stop, err)
		}
	}
}

func verified() RecoveryFacts {
	return RecoveryFacts{TrustedRoot: true, TrustedObjects: true, MarkerPresent: true, Layout: 2, ReaderFloor: 2, ExitConfirmed: true,
		ServiceVerified: true, WorkerConfirmed: true, RetirementVerified: true}
}

func TestMigrationCrashEveryPhase(t *testing.T) {
	stops := []Phase{"Approved", "FenceRecorded", "SCMStartBlocked", "AdmissionBlocked", "OldWorkerExited",
		"SourcePinned", "SnapshotValidated", "CandidateStaged", "CommitIntent", "Committed", "ServiceBound", "ManagementReady", "LegacyRetired", "Completed"}
	for i, stop := range stops {
		t.Run(string(stop), func(t *testing.T) {
			db := newStore()
			src := testSource(t, "v021")
			m := prepare(t, db, src)
			advanceTo(t, m, src, stop)
			r := m.Record()
			if stop != phases[i] || db.publications > 1 || (db.current != nil) != (i >= 9) {
				t.Fatal("wrong commit boundary", stop)
			}
			if i > 0 {
				durable, err := ReadRecord(db, r.TransactionID, r.InstallationID)
				if err != nil || durable != r {
					t.Fatal("did not persist phase", err)
				}
			}
			want := ResumeOrUndo
			switch {
			case i == 0:
				want = RecoveryRequired
			case i == 13:
				want = Ready
			case i >= 9:
				want = Finalize
			}
			if got := Recover(db, r.InstallationID, r.TransactionID, verified()); got != want {
				t.Fatal(got, want)
			}
			if want == ResumeOrUndo {
				denied := witness{src: src, blocked: Approved}
				if _, err := ResumeApproved(db, r.InstallationID, r.TransactionID, verified(), denied, testNow); err == nil {
					t.Fatal("restored without renewed verification")
				}
				granted := witness{src: src}
				if _, err := ResumeApproved(db, r.InstallationID, r.TransactionID, verified(), granted, testNow.Add(time.Hour)); !errors.Is(err, ErrReview) {
					t.Fatal("expired approval")
				}
				next, err := ResumeApproved(db, r.InstallationID, r.TransactionID, verified(), granted, testNow)
				if err != nil || db.publications != 0 {
					t.Fatal("resume published", err)
				}
				advanceTo(t, next, src, Completed)
				if db.publications != 1 {
					t.Fatal("expected one publish after resume")
				}
			}
			if i >= 9 {
				_, s, err := ReadCommitted(db, r.InstallationID)
				if err != nil || s.Policy.Policies[ControllerPolicy].UnattendedLogin || !bytes.Equal(s.Identity, src.Files[deviceKey].Data) {
					t.Fatal("incorrect committed state", err)
				}
			}
		})
	}
	for _, fault := range []string{"object", "manifest", "publish", "readback", "journal"} {
		t.Run(fault, func(t *testing.T) {
			db := newStore()
			src := testSource(t, "v020")
			m := prepare(t, db, src)
			stop := CommitIntent
			if fault == "object" || fault == "manifest" {
				stop = SnapshotValidated
			}
			advanceTo(t, m, src, stop)
			db.fail = fault
			if err := m.Advance(witness{src: src}, testNow); err == nil {
				t.Fatal("fault ignored")
			}
			db.fail = ""
			r := m.Record()
			if fault == "journal" || fault == "readback" {
				if got := Recover(db, r.InstallationID, "", verified()); got != ReconcileCommit {
					t.Fatal("omitted journal", got)
				}
				if got := Recover(db, r.InstallationID, r.TransactionID, verified()); got != ReconcileCommit {
					t.Fatal(got)
				}
				repaired, err := Reconcile(db, r.InstallationID, r.TransactionID, verified())
				if err != nil || repaired.Phase != Committed || db.publications != 1 {
					t.Fatal("reconciliation", err)
				}
				if _, err := Reconcile(db, r.InstallationID, r.TransactionID, verified()); err == nil {
					t.Fatal("stale reconciliation")
				}
				resumed, err := ContinueCommitted(db, r.InstallationID, r.TransactionID, verified())
				if err != nil {
					t.Fatal(err)
				}
				advanceTo(t, resumed, LegacySource{}, Completed)
				if db.publications != 1 || Recover(db, r.InstallationID, "", verified()) != Ready {
					t.Fatal("bad resume")
				}
			} else if db.current != nil {
				t.Fatal("bad candidate published")
			}
		})
	}
}

func TestMigrationSecondSaveAndRollback(t *testing.T) {
	db := newStore()
	src := testSource(t, "v020")
	m := prepare(t, db, src)
	advanceTo(t, m, src, Completed)
	r := m.Record()
	first := bytes.Clone(db.current)
	_, s, err := ReadCommitted(db, r.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a protected service policy save between two installer runs.
	no := false
	s.Policy, err = s.Policy.Change(1, &no, nil, "new-denial")
	if err != nil {
		t.Fatal(err)
	}
	s.History.DenyRevision++
	r.TransactionID = fakeID(99)
	r.Candidate = 2
	s.Receipt.TransactionID = r.TransactionID
	c, err := stage(db, r, s)
	if err != nil {
		t.Fatal(err)
	}
	b, err := encode(c)
	if err != nil || db.PublishCurrent(first, b) != nil {
		t.Fatal(err)
	}
	r.PreviousCurrentSHA256 = digest(first)
	r.ManifestSHA256 = c.ManifestSHA256
	r.DenyRevision = s.History.DenyRevision
	if err := saveRecord(db, r); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if i == 0 {
			m = prepare(t, db, src)
		} else {
			// The legacy private key is no longer on disk.
			src = LegacySource{}
			r.SourceFormat = "managed-v2"
			r.Phase = Approved
			r.PreviousCurrentSHA256 = digest(db.current)
			r.ManifestSHA256 = ""
			r.Candidate++
			r.TransactionID = fakeID(i + 200)
			m, err = BeginRepair(db, r, testNow)
			if err != nil {
				t.Fatal(err)
			}
		}
		advanceTo(t, m, src, CommitIntent)
		r = m.Record()
		if got := Recover(db, r.InstallationID, r.TransactionID, verified()); got != ResumeOrUndo {
			t.Fatal("intent granted access", got)
		}
		if _, err := Reconcile(db, r.InstallationID, r.TransactionID, verified()); err == nil {
			t.Fatal("promoted stale candidate")
		}
		advanceTo(t, m, src, Completed)
		c, got, err := ReadCommitted(db, r.InstallationID)
		if err != nil || c.Generation != uint64(i+3) || got.Policy.Revision != 2 || got.History.DenyRevision != 2 ||
			got.Policy.Policies[ControllerPolicy] != s.Policy.Policies[ControllerPolicy] || got.CheckFloor(s) != nil {
			t.Fatal("repair reset revision or revived policy", err)
		}
	}
	if db.PublishCurrent(first, b) == nil {
		t.Fatal("stale CAS")
	}
	db.current = first
	f := verified()
	f.GenerationFloor = r.Candidate
	f.DenyFloor = r.DenyRevision
	if got := Recover(db, r.InstallationID, "", f); got != RecoveryRequired {
		t.Fatal("rolled back protected floor", got)
	}
	if got := Recover(db, r.InstallationID, r.TransactionID, verified()); got != RecoveryRequired {
		t.Fatal("accepted rollback", got)
	}
	_, stale, err := ReadCommitted(db, r.InstallationID)
	if err != nil || !errors.Is(stale.CheckFloor(s), ErrFloor) {
		t.Fatal("forgot explicit denial")
	}
}

func TestMigrationRecoveryPrecedence(t *testing.T) {
	db := newStore()
	src := testSource(t, "v021")
	m := prepare(t, db, src)
	advanceTo(t, m, src, Completed)
	r := m.Record()
	check := func(f RecoveryFacts, want Decision) {
		t.Helper()
		if got := Recover(db, r.InstallationID, r.TransactionID, f); got != want {
			t.Fatal(got, want)
		}
	}
	f := verified()
	f.ReaderFloor = 3
	f.Conflict = true
	check(f, RecoveryRequired)
	f.Conflict = false
	f.ExitConfirmed = false
	check(f, UpgradeRequired)
	f.ReaderFloor = 2
	f.PendingDeny = true
	check(f, RecoveryRequired)
	f.ExitConfirmed = true
	check(f, RecoverDenials)
	f = verified()
	f.ServiceVerified = false
	f.MarkerPresent = false
	check(f, RepairLocator)
	f.MarkerPresent = true
	check(f, RepairService)
	f.ServiceVerified = true
	f.WorkerConfirmed = false
	check(f, AwaitWorker)
	f.StoppedIntent = true
	f.RetirementVerified = false
	check(f, RetireLegacy)
	f.RetirementVerified = true
	check(f, VerifyOffline)
	db.manifests[r.ManifestSHA256][0] ^= 1
	check(verified(), RecoveryRequired)
	db.current = []byte("broken")
	check(verified(), RecoveryRequired)
}

func TestMigrationRejectsChangedSourceAndIntent(t *testing.T) {
	src := testSource(t, "v021")
	db := newStore()
	m := prepare(t, db, src)
	r := m.Record()
	r.PreviousService = ServiceIntent{Installed: true, WasRunning: true, AccountClass: "LocalSystem", StartType: "disabled",
		FailureConfigHash: digest(nil), RecoveryPolicyID: "none", ImageIdentity: FileIdentity{12, fakeID(21)}, LegacyStateRef: "state", LegacyJournalRef: "journal"}
	if _, err := Begin(db, r, src, testNow); err == nil {
		t.Fatal("running + disabled")
	}
	r.PreviousService.WasRunning = false
	if _, err := Begin(db, r, src, testNow); err != nil {
		t.Fatal(err)
	}
	r.PreviousService.AccountClass = "custom"
	if _, err := Begin(db, r, src, testNow); err == nil {
		t.Fatal("unsupported service account")
	}
	if _, err := Begin(db, m.Record(), src, testNow.Add(time.Hour)); err == nil {
		t.Fatal("expired")
	}
	advanceTo(t, m, src, CommitIntent)
	f := src.Files[pairingPolicy]
	f.Identity.FileID = fakeID(10)
	src.Files[pairingPolicy] = f
	if err := m.Advance(witness{src: src}, testNow); !errors.Is(err, ErrChanged) || db.current != nil {
		t.Fatal(err)
	}
	if err := m.Advance(witness{src: src}, testNow); !errors.Is(err, ErrRecovery) {
		t.Fatal("continued failed instance")
	}
}
