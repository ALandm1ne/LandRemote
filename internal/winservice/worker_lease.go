package winservice

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
)

const (
	WorkerLeaseInterval = 250 * time.Millisecond
	WorkerLeaseMaxAge   = time.Second
)

var (
	ErrLeaseStopped = errors.New("worker lease renewal stopped")
	ErrRunState     = errors.New("worker run state requires recovery")
)

// WorkerLease is an immutable part of the authenticated execution snapshot.
// Both processes use the same boot-relative clock (windows.DurationSinceBoot).
// The receiver must never add a TTL to the time it received the message.
type WorkerLease struct {
	ServiceEpoch, WorkerEpoch string
	IssuedAt, Deadline        time.Duration
}

// JSON v2 has no default encoding for time.Duration. Keep boot ticks as
// decimal nanoseconds with explicit units and reject missing fields.
type leaseWire struct {
	ServiceEpoch string `json:"service_epoch"`
	WorkerEpoch  string `json:"worker_epoch"`
	IssuedAt     *int64 `json:"issued_at_ns,string"`
	Deadline     *int64 `json:"deadline_ns,string"`
}

func (l WorkerLease) MarshalJSON() ([]byte, error) {
	start, end := int64(l.IssuedAt), int64(l.Deadline)
	return json.Marshal(leaseWire{l.ServiceEpoch, l.WorkerEpoch, &start, &end})
}

func (l *WorkerLease) UnmarshalJSON(data []byte) error {
	var w leaseWire
	if err := json.Unmarshal(data, &w, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if w.IssuedAt == nil || w.Deadline == nil || !manageipc.ValidID(w.ServiceEpoch) || !manageipc.ValidID(w.WorkerEpoch) {
		return fs.ErrInvalid
	}
	next := WorkerLease{w.ServiceEpoch, w.WorkerEpoch, time.Duration(*w.IssuedAt), time.Duration(*w.Deadline)}
	if !next.ValidAt(next.IssuedAt) {
		return fs.ErrInvalid
	}
	*l = next
	return nil
}

func (l WorkerLease) ValidAt(now time.Duration) bool {
	return l.ServiceEpoch != "" && l.WorkerEpoch != "" &&
		l.IssuedAt >= 0 && l.IssuedAt <= now && now < l.Deadline &&
		l.Deadline-l.IssuedAt <= WorkerLeaseMaxAge
}

// Renews forbids replay and reviving a locally expired execution grant.
func (l WorkerLease) Renews(previous WorkerLease, now time.Duration) bool {
	return l.ServiceEpoch == previous.ServiceEpoch && l.WorkerEpoch == previous.WorkerEpoch &&
		l.IssuedAt > previous.IssuedAt && previous.ValidAt(now) && l.ValidAt(now)
}

type RunState struct {
	ServiceEpoch   string `json:"service_epoch"`
	WorkerEpoch    string `json:"worker_epoch"`
	ProcessCreated uint64 `json:"process_created,string"`
	Dirty          bool   `json:"dirty"`
}

// RunStateStore belongs to the service's exclusive state writer. Missing,
// invalid or unreadable records must return an error, never an implied clean run.
type RunStateStore interface {
	ReadRunState() (RunState, error)
	WriteRunState(RunState) error
}

type LeaseCleanupProof struct {
	Exit                 WorkerExitOutcome
	RevocationsPersisted bool
	NoUnknownWriter      bool
	LeasesReleased       bool
	RecoveryComplete     bool
	CurrentValid         bool
}

// LeaseIssuer belongs to one pinned process. Stopping it is irreversible.
// The renewal path never acquires a storage lock or calls the state writer.
type LeaseIssuer struct {
	store RunStateStore
	run   RunState
	now   func() time.Duration
	live  context.Context
	stop  context.CancelFunc
	pump  atomic.Bool
	mu    sync.Mutex
	last  WorkerLease
}

func persistRunState(store RunStateStore, want RunState) error {
	if err := store.WriteRunState(want); err != nil {
		return err
	}
	got, err := store.ReadRunState()
	if err != nil || got != want {
		return errors.Join(ErrRunState, err)
	}
	return nil
}

// NewLeaseIssuer must complete before the first authorization is published.
// Recovery of an earlier dirty run is a separate, supervised operation.
func NewLeaseIssuer(store RunStateStore, serviceEpoch, workerEpoch string, processCreated uint64, now func() time.Duration) (*LeaseIssuer, error) {
	if store == nil || now == nil || !manageipc.ValidID(serviceEpoch) || !manageipc.ValidID(workerEpoch) || processCreated == 0 {
		return nil, fs.ErrInvalid
	}
	old, err := store.ReadRunState()
	if err != nil || old.Dirty || old.WorkerEpoch == workerEpoch {
		return nil, errors.Join(ErrRunState, err)
	}
	run := RunState{ServiceEpoch: serviceEpoch, WorkerEpoch: workerEpoch, ProcessCreated: processCreated, Dirty: true}
	if err := persistRunState(store, run); err != nil {
		return nil, err
	}
	live, stop := context.WithCancel(context.Background())
	return &LeaseIssuer{store: store, run: run, now: now, live: live, stop: stop}, nil
}

func (i *LeaseIssuer) Stop() {
	if i != nil && i.stop != nil {
		i.stop()
	}
}

func (i *LeaseIssuer) Issue() (WorkerLease, error) {
	if i == nil || i.live == nil {
		return WorkerLease{}, ErrLeaseStopped
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.now()
	lease := WorkerLease{ServiceEpoch: i.run.ServiceEpoch, WorkerEpoch: i.run.WorkerEpoch,
		IssuedAt: now, Deadline: now + WorkerLeaseMaxAge}
	// Fail closed on clock rollback, duration overflow, suspension past the
	// old deadline, or an explicit revocation during issuance.
	if !lease.ValidAt(now) || (i.last != (WorkerLease{}) && !i.last.ValidAt(now)) {
		i.Stop()
	}
	if i.live.Err() != nil {
		return WorkerLease{}, ErrLeaseStopped
	}
	i.last = lease
	return lease, nil
}

// Heartbeats runs on the dedicated control pump, independent of policy writes
// and media. send must respect cancellation and use the issued absolute deadline.
func (i *LeaseIssuer) Heartbeats(ctx context.Context, send func(context.Context, WorkerLease) error) error {
	if i == nil || i.live == nil || send == nil || !i.pump.CompareAndSwap(false, true) {
		return fs.ErrInvalid
	}
	defer i.pump.Store(false)
	defer i.Stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	unregister := context.AfterFunc(i.live, cancel)
	defer unregister()
	ticker := time.NewTicker(WorkerLeaseInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lease, err := i.Issue()
		if err != nil {
			return err
		}
		now := i.now()
		if i.live.Err() != nil || !lease.ValidAt(now) {
			return ErrLeaseStopped
		}
		write, release := context.WithTimeout(ctx, lease.Deadline-now)
		err = send(write, lease)
		release()
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ClearDirty is called by the single state writer after the control pump has
// joined. Lease expiry alone proves neither process exit nor device cleanup.
func (i *LeaseIssuer) ClearDirty(p LeaseCleanupProof) error {
	i.Stop()
	if i == nil || i.live == nil || i.pump.Load() || !p.Exit.Confirmed() ||
		p.Exit.WorkerEpoch != i.run.WorkerEpoch || p.Exit.ProcessCreated != i.run.ProcessCreated ||
		!p.RevocationsPersisted || !p.NoUnknownWriter || !p.LeasesReleased || !p.RecoveryComplete || !p.CurrentValid {
		return ErrRunState
	}
	got, err := i.store.ReadRunState()
	if err != nil || got != i.run {
		return errors.Join(ErrRunState, err)
	}
	got.Dirty = false
	return persistRunState(i.store, got)
}

type reconnectActivity interface {
	TryReconnect(check func() error) error
	Close() error
}

var _ reconnectActivity = (*winsecurestore.Activity)(nil)

// ReconnectAdmissionTryOnly runs on the owner of an existing S0 activity.
// Activity.TryReconnect uses LOCKFILE_FAIL_IMMEDIATELY for S1. The recheck
// verifies the maintenance epoch and new grant under S1 without waiting.
// A failed drain leaves S0 held for the owner to release after recovery.
func ReconnectAdmissionTryOnly(active reconnectActivity, recheck func() error, fence func(), drain func() error) error {
	if active == nil || recheck == nil || fence == nil || drain == nil {
		if fence != nil {
			fence()
		}
		return fs.ErrInvalid
	}
	err := active.TryReconnect(recheck)
	if err == nil {
		return nil
	}
	fence()
	if cleanupErr := drain(); cleanupErr != nil {
		return errors.Join(err, cleanupErr)
	}
	return errors.Join(err, active.Close())
}
