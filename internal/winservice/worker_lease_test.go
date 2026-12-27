package winservice

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/winsecurestore"
)

const (
	leaseService = "11111111111111111111111111111111"
	leaseWorker  = "22222222222222222222222222222222"
)

type memoryRunState struct {
	state         RunState
	reads, writes int
	readErrorAt   int
	writeError    error
	omitWrite     bool
}

func (s *memoryRunState) ReadRunState() (RunState, error) {
	s.reads++
	if s.reads == s.readErrorAt {
		return RunState{}, fs.ErrPermission
	}
	return s.state, nil
}

func (s *memoryRunState) WriteRunState(state RunState) error {
	s.writes++
	if !s.omitWrite && s.writeError == nil {
		s.state = state
	}
	return s.writeError
}

func testLeaseIssuer(t *testing.T, now func() time.Duration) (*LeaseIssuer, *memoryRunState) {
	t.Helper()
	store := &memoryRunState{}
	issuer, err := NewLeaseIssuer(store, leaseService, leaseWorker, 42, now)
	want := RunState{ServiceEpoch: leaseService, WorkerEpoch: leaseWorker, ProcessCreated: 42, Dirty: true}
	if err != nil || store.state != want || store.writes != 1 || store.reads != 2 {
		t.Fatalf("authorization before durable dirty readback: %+v %v", store, err)
	}
	t.Cleanup(issuer.Stop)
	return issuer, store
}

func TestWorkerLeaseExpiry(t *testing.T) {
	now := 10 * time.Second
	clock := func() time.Duration { return now }
	for _, s := range []memoryRunState{
		{readErrorAt: 1}, {readErrorAt: 2}, {writeError: fs.ErrPermission}, {omitWrite: true},
		{state: RunState{Dirty: true}}, {state: RunState{WorkerEpoch: leaseWorker}},
	} {
		if issuer, err := NewLeaseIssuer(&s, leaseService, leaseWorker, 42, clock); err == nil || issuer != nil {
			t.Fatalf("authorized with uncertain prior run or lost dirty write: %+v", s)
		}
	}

	issuer, store := testLeaseIssuer(t, clock)
	first, err := issuer.Issue()
	if err != nil || first.IssuedAt != now || first.Deadline != now+time.Second || !first.ValidAt(now) {
		t.Fatal("invalid first issuance", first, err)
	}
	encoded, err := json.Marshal(first)
	var decoded WorkerLease
	if err != nil || !strings.Contains(string(encoded), `"deadline_ns":"11000000000"`) ||
		json.Unmarshal(encoded, &decoded) != nil || first != decoded {
		t.Fatalf("absolute deadline changed on wire: %s %v", encoded, err)
	}
	now += 250 * time.Millisecond
	next, err := issuer.Issue()
	if err != nil || !next.Renews(first, now) || first.Renews(next, now) || next.Renews(next, now) {
		t.Fatal("renewal ordering", next, err)
	}
	// Delivery after 900 ms leaves exactly 100 ms, even if the receiver
	// has just resumed. A late heartbeat cannot resurrect its predecessor.
	now += 900 * time.Millisecond
	if next.Renews(first, now) || !next.ValidAt(now) || !next.ValidAt(now+99*time.Millisecond) ||
		next.ValidAt(now+100*time.Millisecond) || next.ValidAt(next.IssuedAt-1) {
		t.Fatal("late heartbeat extended its deadline")
	}
	now = next.Deadline
	if _, err := issuer.Issue(); !errors.Is(err, ErrLeaseStopped) || !store.state.Dirty || store.writes != 1 || store.reads != 2 {
		t.Fatalf("expired issuer renewed or touched storage: %+v %v", store, err)
	}
	next.Deadline++
	if next.ValidAt(now) {
		t.Fatal("accepted an oversized lease")
	}

	for _, jump := range []time.Duration{-1, time.Nanosecond, math.MaxInt64} {
		now = time.Second
		i, _ := testLeaseIssuer(t, clock)
		if _, err := i.Issue(); err != nil {
			t.Fatal(err)
		}
		now = jump
		if _, err := i.Issue(); !errors.Is(err, ErrLeaseStopped) {
			t.Fatalf("renewal across invalid clock transition to %s: %v", now, err)
		}
	}
}

func TestWorkerLeaseExpiryHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		issuer, store := testLeaseIssuer(t, func() time.Duration { return time.Since(start) })
		delivered := make(chan WorkerLease)
		done := make(chan error, 1)
		go func() {
			done <- issuer.Heartbeats(t.Context(), func(ctx context.Context, l WorkerLease) error {
				delivered <- l
				if l.IssuedAt == time.Second {
					<-ctx.Done() // Blocked control writes must observe revocation.
					return ctx.Err()
				}
				return nil
			})
		}()
		for n := range 5 {
			l := <-delivered
			if l.IssuedAt != time.Duration(n)*250*time.Millisecond || l.Deadline != l.IssuedAt+time.Second {
				t.Fatal("heartbeat cadence", n, l)
			}
		}
		issuer.Stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("blocked write did not stop", err)
		}
		if _, err := issuer.Issue(); !errors.Is(err, ErrLeaseStopped) || !store.state.Dirty {
			t.Fatal("renewal after revocation", err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		issuer, store := testLeaseIssuer(t, func() time.Duration { return time.Since(start) })
		err := issuer.Heartbeats(t.Context(), func(ctx context.Context, _ WorkerLease) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second || !store.state.Dirty {
			t.Fatal("stalled control write survived its lease", err)
		}
	})
}

func TestWorkerLeaseExpiryDirtyProof(t *testing.T) {
	issuer, store := testLeaseIssuer(t, func() time.Duration { return time.Second })
	proof := LeaseCleanupProof{
		Exit:                 WorkerExitOutcome{State: ForcedExited, WorkerEpoch: leaseWorker, ProcessCreated: 42, Cleanup: CleanupRequired},
		RevocationsPersisted: true, NoUnknownWriter: true, LeasesReleased: true, RecoveryComplete: true, CurrentValid: true,
	}
	for n, remove := range []func(*LeaseCleanupProof){
		func(p *LeaseCleanupProof) { p.Exit.State = ExitUnconfirmed },
		func(p *LeaseCleanupProof) { p.Exit.ProcessCreated++ },
		func(p *LeaseCleanupProof) { p.Exit.WorkerEpoch = "other" },
		func(p *LeaseCleanupProof) { p.RevocationsPersisted = false },
		func(p *LeaseCleanupProof) { p.NoUnknownWriter = false },
		func(p *LeaseCleanupProof) { p.LeasesReleased = false },
		func(p *LeaseCleanupProof) { p.RecoveryComplete = false },
		func(p *LeaseCleanupProof) { p.CurrentValid = false },
	} {
		partial := proof
		remove(&partial)
		if err := issuer.ClearDirty(partial); !errors.Is(err, ErrRunState) || store.writes != 1 || !store.state.Dirty {
			t.Fatalf("cleared without proof %d: %+v %v", n, store, err)
		}
	}
	store.state.ProcessCreated++
	if err := issuer.ClearDirty(proof); !errors.Is(err, ErrRunState) || store.writes != 1 {
		t.Fatal("cleared another worker's dirty marker", err)
	}
	store.state.ProcessCreated--
	store.omitWrite = true
	if err := issuer.ClearDirty(proof); !errors.Is(err, ErrRunState) || !store.state.Dirty {
		t.Fatal("lost clean write passed readback", err)
	}
	store.omitWrite = false
	if err := issuer.ClearDirty(proof); err != nil || store.state.Dirty {
		t.Fatal("complete proof rejected", err)
	}
}

type reconnectProbe struct {
	events []string
	x1     bool
}

func (p *reconnectProbe) TryReconnect(check func() error) error {
	p.events = append(p.events, "try S1")
	if p.x1 {
		return winsecurestore.ErrBusy
	}
	err := check()
	p.events = append(p.events, "release S1")
	return err
}

func (p *reconnectProbe) Close() error {
	p.events = append(p.events, "release S0")
	return nil
}

func TestReconnectAdmissionTryOnly(t *testing.T) {
	for _, tc := range []struct {
		x1                      bool
		recheck, drain, wantErr error
		want                    []string
	}{
		{true, nil, nil, winsecurestore.ErrBusy, []string{"try S1", "fence", "drain", "release S0"}},
		{true, nil, fs.ErrInvalid, fs.ErrInvalid, []string{"try S1", "fence", "drain"}},
		{false, fs.ErrPermission, nil, fs.ErrPermission, []string{"try S1", "recheck", "release S1", "fence", "drain", "release S0"}},
		{false, nil, nil, nil, []string{"try S1", "recheck", "release S1"}},
	} {
		active := &reconnectProbe{x1: tc.x1}
		err := ReconnectAdmissionTryOnly(active, func() error {
			active.events = append(active.events, "recheck")
			return tc.recheck
		}, func() {
			active.events = append(active.events, "fence")
		}, func() error {
			active.events = append(active.events, "drain")
			return tc.drain
		})
		if !errors.Is(err, tc.wantErr) || !slices.Equal(active.events, tc.want) {
			t.Fatalf("got %v (%v), want %v (%v)", active.events, err, tc.want, tc.wantErr)
		}
	}
}
