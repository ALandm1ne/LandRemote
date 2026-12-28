package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"math"
	"reflect"
	"testing"
	"time"

	"landremote/internal/hostaccess"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winservice"
)

func testExecutionGrant() ExecutionSnapshot {
	return ExecutionSnapshot{
		Actor: "actor", Session: "session", Peer: "peer", ServiceEpoch: "service", WorkerEpoch: "worker",
		ConsoleEpoch: 1, DesktopEpoch: 2, Desktop: hostaccess.UserDesktop,
		PolicyRevision: 3, SharingRevision: 4, PeerRevision: 5, GrantRevision: 6, GrantDenyFloor: 7,
		Paired: true, Control: true, Login: true, Sharing: true, State: executionEnabled,
		Lease: winservice.WorkerLease{ServiceEpoch: "service", WorkerEpoch: "worker", IssuedAt: time.Second, Deadline: 2 * time.Second},
	}
}

func checkExecution(t *testing.T, b *revocationBarrier, want bool) {
	t.Helper()
	for _, action := range []executionAction{executeInput, executeSAS, executeDisplay, executeSharing, executeFilePublish, executeVideo} {
		if b.Allows(action) != want {
			t.Fatalf("action %d: want enabled=%t", action, want)
		}
	}
}

func TestExecutionSnapshotFailClosedOnLeaseExpiry(t *testing.T) {
	s := testExecutionGrant()
	now := s.Lease.Deadline - time.Nanosecond
	b := newRevocationBarrier(s.GrantDenyFloor, func() time.Duration { return now }, nil, nil)
	checkExecution(t, b, false)
	if !b.Publish(s) || b.Allows(255) {
		t.Fatal("invalid first publication or accepted unknown action")
	}
	s.Control = false
	copy := b.Snapshot()
	copy.Paired = false
	checkExecution(t, b, true)
	now++
	checkExecution(t, b, false)
	next := b.Snapshot()
	next.Lease.IssuedAt, next.Lease.Deadline = now, now+time.Second
	if b.Publish(next) {
		t.Fatal("late heartbeat resurrected expired grant")
	}
}

func TestExecutionSnapshotBindingAndObservation(t *testing.T) {
	now := time.Second
	clock := func() time.Duration { return now }
	s := testExecutionGrant()
	b := newRevocationBarrier(7, clock, nil, nil)
	for _, change := range []func(*ExecutionSnapshot){
		func(s *ExecutionSnapshot) { s.Actor = "" },
		func(s *ExecutionSnapshot) { s.Session = "" },
		func(s *ExecutionSnapshot) { s.ServiceEpoch = "other" },
		func(s *ExecutionSnapshot) { s.WorkerEpoch = "other" },
		func(s *ExecutionSnapshot) { s.ConsoleEpoch = 0 },
		func(s *ExecutionSnapshot) { s.DesktopEpoch = 0 },
		func(s *ExecutionSnapshot) { s.Desktop = hostaccess.Unknown },
		func(s *ExecutionSnapshot) { s.PolicyRevision = 0 },
		func(s *ExecutionSnapshot) { s.SharingRevision = 0 },
		func(s *ExecutionSnapshot) { s.PeerRevision = 0 },
		func(s *ExecutionSnapshot) { s.GrantRevision = 0 },
		func(s *ExecutionSnapshot) { s.GrantDenyFloor-- },
		func(s *ExecutionSnapshot) { s.Lease.Deadline++ },
		func(s *ExecutionSnapshot) { s.State = executionRevoking },
	} {
		bad := s
		change(&bad)
		if b.Publish(bad) {
			t.Fatalf("accepted incomplete snapshot %+v", bad)
		}
	}
	if !b.Publish(s) || b.Publish(s) {
		t.Fatal("initial snapshot or replay decision incorrect")
	}
	now += 250 * time.Millisecond
	s.Lease.IssuedAt, s.Lease.Deadline = now, now+time.Second
	other := s
	other.Peer = "replacement"
	if b.Publish(other) || !b.Publish(s) {
		t.Fatal("heartbeat did not preserve binding")
	}
	b.Invalidate()
	checkExecution(t, b, false)
	if b.Publish(s) || b.Snapshot().GrantDenyFloor != 7 {
		t.Fatal("observation loss reopened admission or changed policy")
	}
}

func TestRevocationBarrierMonotonicFloor(t *testing.T) {
	s := testExecutionGrant()
	stop := make(chan uint64, 2)
	wake := make(chan ExecutionSnapshot, 2)
	var b *revocationBarrier
	b = newRevocationBarrier(7, func() time.Duration { return time.Second },
		func() { stop <- b.Snapshot().GrantDenyFloor },
		func(s ExecutionSnapshot) { wake <- s })
	if !b.Publish(s) {
		t.Fatal("missing initial grant")
	}
	writeStarted, unblock := make(chan struct{}), make(chan struct{})
	failed := errors.New("disk full")
	result := make(chan error, 1)
	go func() {
		result <- b.Restrict(revokeControl, func(s ExecutionSnapshot) error {
			close(writeStarted)
			<-unblock
			return failed
		})
	}()
	<-writeStarted
	if <-stop != 8 || (<-wake).State != executionRevoking || b.Persisted() || b.Publish(s) {
		t.Fatal("persistence preceded revocation or renewed old grant")
	}
	checkExecution(t, b, false)

	// A later emergency must advance the floor even while storage is blocked.
	second := make(chan error, 1)
	go func() {
		second <- b.Restrict(revokePair, func(s ExecutionSnapshot) error {
			if s.GrantDenyFloor != 9 || s.Paired {
				return errors.New("lost concurrent pair restriction")
			}
			return nil
		})
	}()
	select {
	case update := <-wake:
		if update.GrantDenyFloor != 9 || update.Paired || <-stop != 9 {
			t.Fatal("second emergency did not revoke pairing immediately")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("emergency blocked on persistence")
	}
	close(unblock)
	if !errors.Is(<-result, failed) || <-second != nil || b.Persisted() {
		t.Fatal("later write erased uncertain persistence")
	}
	s.GrantDenyFloor = 10
	if b.Publish(s) {
		t.Fatal("failed persistence reopened admission")
	}

	r := ReleaseReceipts{InputNeutral: true, LockKeysRestored: true, AgentsExited: true, CheckpointsPaused: true}
	if b.Acknowledge("other", 9, r) || b.Acknowledge("worker", 8, r) || b.Snapshot().Receipts != (ReleaseReceipts{}) {
		t.Fatal("accepted stale cleanup")
	}
	if b.Acknowledge("worker", 9, r) || b.Snapshot().State != executionRevoking {
		t.Fatal("partial release accepted")
	}
	r = ReleaseReceipts{DisplayReadback: true}
	done := make(chan struct{})
	r.ObserveAudioDone(done)
	if b.Acknowledge("worker", 9, r) || b.Snapshot().Receipts.AudioDone {
		t.Fatal("audio cancellation counted as Done")
	}
	close(done)
	r.ObserveAudioDone(done)
	if !b.Acknowledge("worker", 9, r) || b.Snapshot().State != executionDisabled || b.Persisted() {
		t.Fatal("cleanup and durable policy were conflated")
	}
}

func TestRevocationBarrierRemoteFloor(t *testing.T) {
	b := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	if !b.Publish(testExecutionGrant()) {
		t.Fatal("missing grant")
	}
	b.ApplyDenial(15, revokePair)
	checkExecution(t, b, false)
	b.Acknowledge("worker", 15, ReleaseReceipts{InputNeutral: true})
	b.ApplyDenial(12, revokeControl)
	b.ApplyDenial(15, revokePair)
	s := b.Snapshot()
	if s.Paired || s.GrantDenyFloor != 15 || !s.Receipts.InputNeutral || s.State != executionRevoking {
		t.Fatal("replayed denial regressed local floor or discarded cleanup")
	}
	b.ApplyDenial(18, revokeLogin)
	if s = b.Snapshot(); s.Paired || s.GrantDenyFloor != 18 || s.Receipts.InputNeutral {
		t.Fatal("new restriction inherited stale receipt or revived pairing")
	}
}

func TestRevocationBarrierBeforeAuthorization(t *testing.T) {
	b := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	if err := b.Restrict(revokeLogin, func(s ExecutionSnapshot) error {
		if s.GrantDenyFloor != 8 || s.State != executionDisabled {
			t.Fatal("denial before worker start lost floor")
		}
		return nil
	}); err != nil || !b.Persisted() || b.Publish(testExecutionGrant()) {
		t.Fatal("stale first authorization accepted")
	}
	b = newRevocationBarrier(math.MaxUint64, nil, nil, nil)
	if b.Restrict(revokePair, nil) == nil || b.Persisted() || b.Snapshot().GrantDenyFloor != math.MaxUint64 {
		t.Fatal("deny revision wrapped")
	}
}

func TestRevocationBarrierBoundWorker(t *testing.T) {
	b := newRevocationBarrier(7, func() time.Duration { return time.Second }, nil, nil)
	if b.BindWorker("", "worker") || !b.BindWorker("service", "worker") ||
		b.BindWorker("service", "other") || b.BindWorker("other", "worker") {
		t.Fatal("did not pin exactly one worker and service")
	}
	checkExecution(t, b, false)
	wrong := testExecutionGrant()
	wrong.WorkerEpoch, wrong.Lease.WorkerEpoch = "other", "other"
	if b.Publish(wrong) {
		t.Fatal("authorized unbound worker")
	}
	b.ApplyDenial(9, revokeControl)
	s := b.Snapshot()
	if s.WorkerEpoch != "worker" || s.State != executionRevoking || s.GrantDenyFloor != 9 ||
		b.BindWorker("service", "other") || b.Publish(testExecutionGrant()) {
		t.Fatal("denial during startup lost bound epoch")
	}
}

func TestExecutionSnapshotStandby(t *testing.T) {
	now := time.Second
	b := newRevocationBarrier(0, func() time.Duration { return now }, nil, nil)
	b.BindWorker("service", "worker")
	s := testExecutionGrant()
	standby := b.Snapshot()
	standby.Lease, standby.GrantDenyFloor = s.Lease, 12
	if !b.PublishStandby(standby) || b.Snapshot().GrantDenyFloor != 12 {
		t.Fatal("standby did not advance floor")
	}
	checkExecution(t, b, false)
	now += 250 * time.Millisecond
	s.Lease.IssuedAt, s.Lease.Deadline = now, now+time.Second
	standby.Lease, standby.Control = s.Lease, true
	if b.PublishStandby(standby) || b.Publish(s) {
		t.Fatal("accepted standby authority or stale first grant")
	}
	s.GrantDenyFloor = 12
	if !b.Publish(s) {
		t.Fatal("current first grant rejected")
	}
}

// Exercise the actual service writer and replay ledger, substituting only
// the protected object store so each persistence boundary can be interrupted.
type denyJournalFixture struct {
	current, record           []byte
	id                        string
	writes                    int
	failCommit, corruptIntent bool
}

func (d *denyJournalFixture) ReadCurrent() ([]byte, error) { return bytes.Clone(d.current), nil }

func (d *denyJournalFixture) ReadTransaction(id string) ([]byte, error) {
	if d.record == nil || id != d.id {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(d.record), nil
}

func (d *denyJournalFixture) RecordTransaction(id string, data []byte) error {
	d.writes++
	if d.failCommit && d.writes == 3 {
		return fs.ErrPermission
	}
	d.id, d.record = id, bytes.Clone(data)
	if d.corruptIntent && d.writes == 2 {
		d.record = append(d.record, 0)
	}
	return nil
}

func TestRevocationBarrierJournalRestartAndReplay(t *testing.T) {
	for _, scenario := range []string{"committed", "crash-after-intent", "bad-intent-readback"} {
		t.Run(scenario, func(t *testing.T) {
			c := managedstate.CurrentGeneration{Schema: managedstate.Schema, InstallationID: manageipc.NewID(),
				Generation: 1, ManifestSHA256: manageipc.NewNonce(), TransactionID: manageipc.NewID()}
			state := managedstate.Snapshot{
				History: managedstate.HistoryDocument{DenyRevision: 7},
				Policy: managedstate.PolicyDocument{Schema: managedstate.Schema, Revision: 1, Policies: map[string]managedstate.PolicyRow{
					managedstate.ControllerPolicy: {UnattendedLogin: true},
				}},
			}
			current, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			store := &denyJournalFixture{current: current, failCommit: scenario == "crash-after-intent", corruptIntent: scenario == "bad-intent-readback"}
			if _, err := openServiceWriter(store, c, state); err == nil {
				t.Fatal("missing journal treated as fresh install")
			}
			if err := initializeDenials(store, c, state); err != nil {
				t.Fatal(err)
			}
			w, err := openServiceWriter(store, c, state)
			if err != nil {
				t.Fatal(err)
			}
			rule, _ := manageipc.Lookup(manageipc.Emergency, manageipc.ToServer, "policy.revoke")
			cmd := manageipc.Command{Rule: rule, Body: manageipc.Empty{}, Request: manageipc.Request{
				Operation: rule.Operation, OperationID: manageipc.NewID(),
			}}
			binding := manageipc.Binding{Caller: "operator", Target: c.InstallationID}
			attempt, prior, err := w.replay.Begin(cmd, binding, 7, time.Now())
			if err != nil || attempt == nil || prior != nil {
				t.Fatalf("initial operation: %v", err)
			}
			clock := func() time.Duration { return time.Second }
			b := newRevocationBarrier(w.latest.Load().Floor, clock, nil, nil)
			if !b.Publish(testExecutionGrant()) {
				t.Fatal("missing grant")
			}
			err = b.Restrict(revokeControl, func(s ExecutionSnapshot) error {
				return w.restrict(attempt, cmd, s, nil)
			})
			checkExecution(t, b, false)
			restarted, restartErr := openServiceWriter(store, c, state)
			if scenario != "committed" {
				if err == nil || restartErr == nil || b.Persisted() || b.Snapshot().GrantDenyFloor != 8 {
					t.Fatalf("uncertain deny reopened: persist=%v restart=%v", err, restartErr)
				}
				if scenario == "crash-after-intent" {
					var intent denyJournal
					if json.Unmarshal(store.record, &intent) != nil || intent.Pending != cmd.Request.OperationID ||
						intent.PendingScope != revokeControl || intent.Floor != 8 {
						t.Fatal("missing durable intent for offline review")
					}
				}
				return
			}
			if err != nil || restartErr != nil || !b.Persisted() || store.writes != 3 {
				t.Fatalf("persist=%v restart=%v writes=%d", err, restartErr, store.writes)
			}
			d := restarted.latest.Load()
			row := d.Policy.Policies[managedstate.ControllerPolicy]
			if d.Floor != 8 || d.Pending != "" || !row.Revoked || row.UnattendedLogin || row.LastRevocation != cmd.Request.OperationID ||
				newRevocationBarrier(d.Floor, clock, nil, nil).Publish(testExecutionGrant()) {
				t.Fatal("restart lost floor or effective denial")
			}
			next, receipt, err := restarted.replay.Begin(cmd, binding, d.Floor, time.Now())
			if err != nil || next != nil || receipt == nil || receipt.Revision != d.Floor || receipt.Generation != c.Generation || receipt.Code != "ok" {
				t.Fatal("committed retry lost its receipt")
			}
			binding.Caller = "different-operator"
			if _, _, err := restarted.replay.Begin(cmd, binding, d.Floor, time.Now()); !errors.Is(err, manageipc.ErrAccessDenied) {
				t.Fatal("another actor reused the receipt")
			}
			for _, change := range []func(*denyJournal){
				func(x *denyJournal) { x.Floor-- },
				func(x *denyJournal) { x.Policy = state.Policy },
				func(x *denyJournal) { x.Receipts = nil },
				func(x *denyJournal) { x.Receipts[0].Generation++ },
			} {
				bad := *d
				bad.Receipts = append([]manageipc.Receipt(nil), d.Receipts...)
				change(&bad)
				if err := bad.persist(store); err != nil {
					t.Fatal(err)
				}
				if _, err := openServiceWriter(store, c, state); err == nil {
					t.Fatal("restart accepted a denial inconsistent with its receipts")
				}
			}
			if err := d.persist(store); err != nil {
				t.Fatal(err)
			}
			store.current = nil
			if _, err := openServiceWriter(store, c, state); err == nil {
				t.Fatal("journal reopened without authoritative CURRENT")
			}
		})
	}
}

func TestRevocationBarrierRepairCarryForward(t *testing.T) {
	for _, scenario := range []string{"approved", "missing", "pending", "changed-journal", "changed-state", "nonadjacent", "wrong-current", "failed-readback"} {
		t.Run(scenario, func(t *testing.T) {
			prior := managedstate.CurrentGeneration{Schema: managedstate.Schema, InstallationID: manageipc.NewID(),
				Generation: 3, ManifestSHA256: manageipc.NewNonce(), TransactionID: manageipc.NewID()}
			before := managedstate.Snapshot{
				Receipt: managedstate.Receipt{SourceDigest: manageipc.NewNonce(), TransactionID: prior.TransactionID},
				History: managedstate.HistoryDocument{DenyRevision: 7},
				Peers:   managedstate.PeerDocument{Peers: map[string]managedstate.Peer{"peer": {DeviceID: "peer"}}},
				Policy: managedstate.PolicyDocument{Schema: managedstate.Schema, Revision: 1,
					Policies: map[string]managedstate.PolicyRow{managedstate.ControllerPolicy: {UnattendedLogin: true}}},
			}
			op := manageipc.NewID()
			d := denyJournal{
				Current: prior, Floor: 10, BlockSharing: true, BlockedPeers: map[string]bool{"peer": true}, Key: [32]byte{42},
				Policy: managedstate.PolicyDocument{Schema: managedstate.Schema, Revision: 2,
					Policies: map[string]managedstate.PolicyRow{managedstate.ControllerPolicy: {Revoked: true, LastRevocation: op}}},
				Receipts: []manageipc.Receipt{{
					Binding: manageipc.Binding{Caller: "operator", Target: prior.InstallationID}, OperationID: op,
					Operation: "policy.revoke", Channel: manageipc.Emergency, Digest: manageipc.NewNonce(),
					Code: "ok", Generation: prior.Generation, Revision: 10, CommittedAt: time.Now().UnixMilli(),
				}},
			}
			raw, err := json.Marshal(prior)
			if err != nil {
				t.Fatal(err)
			}
			store := &denyJournalFixture{current: raw}
			if err := d.persist(store); err != nil {
				t.Fatal(err)
			}
			w, err := openServiceWriter(store, prior, before)
			if err != nil {
				t.Fatal(err)
			}
			next := prior
			next.Generation++
			next.TransactionID, next.ManifestSHA256 = manageipc.NewID(), manageipc.NewNonce()
			after := before
			after.Receipt.TransactionID = next.TransactionID
			switch scenario {
			case "missing":
				store.record = nil
			case "pending", "changed-journal":
				if scenario == "pending" {
					d.Pending = manageipc.NewID()
				} else {
					d.Floor++
				}
				if err := d.persist(store); err != nil {
					t.Fatal(err)
				}
			case "changed-state":
				after.Policy.Revision++
			case "nonadjacent":
				next.Generation++
			case "failed-readback":
				store.corruptIntent = true
			}
			if scenario != "wrong-current" {
				store.current, err = json.Marshal(next)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := openServiceWriter(store, next, after); err == nil {
					t.Fatal("interrupted repair silently selected predecessor denials")
				}
			}
			r := managedstate.MigrationRecord{InstallationID: next.InstallationID, TransactionID: next.TransactionID,
				Phase: managedstate.Committed, SourceFormat: "managed-v2", SourceDigest: before.Receipt.SourceDigest,
				Candidate: next.Generation, ManifestSHA256: next.ManifestSHA256, DenyRevision: before.History.DenyRevision}
			writes := store.writes
			err = w.carryRepairDenials(r, before, next, after)
			if scenario != "approved" {
				if err == nil || scenario != "failed-readback" && store.writes != writes {
					t.Fatalf("untrusted repair advanced denials: writes=%d err=%v", store.writes-writes, err)
				}
				if _, err := openServiceWriter(store, next, after); err == nil {
					t.Fatal("failed repair reopened authorization")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := openServiceWriter(store, next, after)
			d.Current = next
			if err != nil || !reflect.DeepEqual(*reopened.latest.Load(), d) {
				t.Fatalf("repair changed a restriction, floor, replay key or receipt: %v", err)
			}
		})
	}
}

func TestManagedPeerDenialsSurviveRestart(t *testing.T) {
	c := managedstate.CurrentGeneration{Schema: managedstate.Schema, InstallationID: manageipc.NewID(),
		Generation: 1, ManifestSHA256: manageipc.NewNonce(), TransactionID: manageipc.NewID()}
	state := managedstate.Snapshot{
		History: managedstate.HistoryDocument{DenyRevision: 7},
		Policy: managedstate.PolicyDocument{Schema: managedstate.Schema, Revision: 1,
			Policies: map[string]managedstate.PolicyRow{managedstate.ControllerPolicy: {Revoked: true}}},
	}
	first, second := manageipc.NewNonce(), manageipc.NewNonce()
	state.Peers.Peers = map[string]managedstate.Peer{first: {DeviceID: first}, second: {DeviceID: second}}
	current, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	store := &denyJournalFixture{current: current}
	if err := initializeDenials(store, c, state); err != nil {
		t.Fatal(err)
	}
	for i, op := range []string{"peers.revoke", "peers.revoke-all"} {
		w, err := openServiceWriter(store, c, state)
		if err != nil {
			t.Fatal(err)
		}
		rule, _ := manageipc.Lookup(manageipc.Emergency, manageipc.ToServer, op)
		cmd := manageipc.Command{Rule: rule, Body: manageipc.Empty{}, Request: manageipc.Request{
			Operation: op, OperationID: manageipc.NewID(),
		}}
		if i == 0 {
			cmd.Body = manageipc.PeerTarget{DeviceID: first}
		}
		floor := w.latest.Load().Floor
		attempt, _, err := w.replay.Begin(cmd, manageipc.Binding{Caller: "operator", Target: c.InstallationID}, floor, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := w.restrict(attempt, cmd, ExecutionSnapshot{Scope: revokePair, GrantDenyFloor: floor + 1}, &state); err != nil {
			t.Fatal(err)
		}
		restarted, err := openServiceWriter(store, c, state)
		if err != nil {
			t.Fatal(err)
		}
		blocked := restarted.latest.Load().BlockedPeers
		if !blocked[first] || blocked[second] != (i == 1) {
			t.Fatal("wrong peers after restart", op)
		}
	}
}
