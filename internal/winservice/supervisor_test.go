package winservice

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type fakeWorker struct {
	done         chan struct{}
	graceful     bool
	crashed      bool
	stopErr      error
	stuck        bool
	stops, kills int
}

func (w *fakeWorker) Done() <-chan struct{}       { return w.done }
func (w *fakeWorker) WaitFailed() <-chan struct{} { return nil }
func (w *fakeWorker) ExitOutcome() WorkerExitOutcome {
	out := WorkerExitOutcome{WorkerEpoch: "0123456789abcdef0123456789abcdef", ProcessCreated: 42, PID: 101}
	select {
	case <-w.done:
		if w.kills != 0 {
			out.State, out.Cleanup, out.FailureCode = ForcedExited, CleanupRequired, "worker-terminated"
		} else if w.crashed {
			out.State, out.Cleanup, out.FailureCode = ForcedExited, CleanupRequired, "worker-exit-nonzero"
		} else {
			out.State, out.Cleanup = CleanExited, CleanupCompleted
		}
	default:
	}
	return out
}
func (w *fakeWorker) Stop() error {
	w.stops++
	if w.graceful {
		close(w.done)
	}
	return w.stopErr
}
func (w *fakeWorker) Terminate() error {
	w.kills++
	if !w.stuck {
		close(w.done)
	}
	return nil
}

func TestWorkerStopAllowsDisplayRecovery(t *testing.T) {
	for _, stopErr := range []error{nil, errors.New("stop event unavailable")} {
		synctest.Test(t, func(t *testing.T) {
			w := &fakeWorker{done: make(chan struct{}), stopErr: stopErr}
			s := Supervisor{Policy: DefaultRestartPolicy(), after: time.After}
			const recovery = 6500 * time.Millisecond
			start := time.Now()
			restored := time.AfterFunc(recovery, func() { close(w.done) })
			defer restored.Stop()
			if err := s.stop(w); err != nil || w.stops != 1 || w.kills != 0 || time.Since(start) != recovery {
				t.Fatalf("stop after %s: stops=%d kills=%d err=%v", time.Since(start), w.stops, w.kills, err)
			}
		})
	}
}

func TestWorkerTerminationConfirmationBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &fakeWorker{done: make(chan struct{}), stuck: true}
		s := Supervisor{Policy: DefaultRestartPolicy(), after: time.After}
		start := time.Now()
		err := s.stop(w)
		if err == nil || errors.Is(err, errWorkerForced) || w.kills != 1 || time.Since(start) != s.Policy.StopTimeout+terminationWait {
			t.Fatalf("unconfirmed exit after %s: kills=%d err=%v", time.Since(start), w.kills, err)
		}
	})
}

func TestWorkerStopTimeoutIsNotCleanShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &fakeRunner{starts: make(chan launch, 1)}
		r.id.Store(1)
		var reported error
		s := Supervisor{Runner: r, Report: func(err error) { reported = err }}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx, nil) }()
		w := (<-r.starts).w
		start := time.Now()
		cancel()
		err := <-done
		if !errors.Is(err, errWorkerForced) || reported != err || w.stops != 1 || w.kills != 1 || time.Since(start) != DefaultRestartPolicy().StopTimeout {
			t.Fatalf("shutdown after %s: stops=%d kills=%d err=%v", time.Since(start), w.stops, w.kills, err)
		}
	})
}

type launch struct {
	id uint32
	w  *fakeWorker
}
type fakeRunner struct {
	id       atomic.Uint32
	graceful bool
	starts   chan launch
	probes   chan uint32
	fail     atomic.Bool
}

func (r *fakeRunner) ConsoleSessionID() uint32 {
	id := r.id.Load()
	if r.probes != nil {
		r.probes <- id
	}
	return id
}
func (r *fakeRunner) StartWorker(_ context.Context, id uint32) (WorkerProcess, error) {
	if r.fail.Load() {
		return nil, errors.New("start failed")
	}
	w := &fakeWorker{done: make(chan struct{}), graceful: r.graceful}
	r.starts <- launch{id, w}
	return w, nil
}

type alarm struct {
	delay time.Duration
	fire  chan time.Time
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not advance")
	}
	var zero T
	return zero
}

func TestConsoleReplacementAndShutdown(t *testing.T) {
	r := &fakeRunner{starts: make(chan launch, 4), probes: make(chan uint32, 8)}
	r.id.Store(1)
	events := make(chan struct{})
	alarms := make(chan alarm, 8)
	var recovered bool
	s := Supervisor{Runner: r, VerifyRecovery: func(_ context.Context, out WorkerExitOutcome) error {
		recovered = out.State == ForcedExited && out.Cleanup == CleanupRequired && out.Confirmed()
		return nil
	}, after: func(d time.Duration) <-chan time.Time {
		c := make(chan time.Time, 1)
		alarms <- alarm{d, c}
		return c
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, events) }()
	old := receive(t, r.starts)
	receive(t, r.probes)
	receive(t, r.probes)
	for _, id := range []uint32{0, ^uint32(0), 1, 2} {
		r.id.Store(id)
		select {
		case events <- struct{}{}:
		case <-time.After(time.Second):
			t.Fatal("notification blocked")
		}
		if got := receive(t, r.probes); got != id {
			t.Fatalf("observed %d, want %d", got, id)
		}
	}
	wait := receive(t, alarms)
	if wait.delay != DefaultRestartPolicy().StopTimeout {
		t.Fatal("wrong graceful stop timeout")
	}
	wait.fire <- time.Now()
	next := receive(t, r.starts)
	if old.id != 1 || next.id != 2 || old.w.stops != 1 || old.w.kills != 1 || !recovered {
		t.Fatal("replacement before confirmed exit")
	}
	next.w.graceful = true
	cancel()
	if err := receive(t, done); err != nil || next.w.stops != 1 || next.w.kills != 0 || len(r.starts) != 0 {
		t.Fatal("shutdown", err)
	}
}

func verifyTestCrash(_ context.Context, out WorkerExitOutcome) error {
	if !out.Confirmed() || out.State != ForcedExited || out.Cleanup != CleanupRequired || out.FailureCode != "worker-exit-nonzero" {
		return errors.New("unexpected crash outcome")
	}
	return nil
}

func TestRestartBackoffCooldownAndHealthyReset(t *testing.T) {
	p := RestartPolicy{Initial: time.Second, Maximum: 2 * time.Second, CrashThreshold: 4, Cooldown: time.Minute, Healthy: 10 * time.Second, StopTimeout: time.Second}
	times := make(chan time.Time, 2)
	r := &fakeRunner{starts: make(chan launch, 1), graceful: true}
	r.id.Store(7)
	alarms := make(chan alarm, 3)
	s := Supervisor{Runner: r, Policy: p, VerifyRecovery: verifyTestCrash, now: func() time.Time { return <-times },
		after: func(d time.Duration) <-chan time.Time { c := make(chan time.Time, 1); alarms <- alarm{d, c}; return c }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, nil) }()
	for i, want := range []time.Duration{p.Initial, p.Maximum, p.Maximum, p.Cooldown, p.Initial, p.Initial} {
		worker := receive(t, r.starts)
		start := time.Unix(int64(i)*20, 0)
		times <- start
		if i == 5 {
			start = start.Add(p.Healthy)
		}
		times <- start
		worker.w.crashed = true
		close(worker.w.done)
		wait := receive(t, alarms)
		if wait.delay != want {
			t.Fatalf("crash %d delay %s, want %s", i, wait.delay, want)
		}
		if i == 5 {
			cancel()
			break
		}
		wait.fire <- time.Now()
	}
	if err := receive(t, done); err != nil || len(r.starts) != 0 {
		t.Fatal("restarted during shutdown", err)
	}
}

func TestFailedStartRechecksConsoleAfterBackoff(t *testing.T) {
	r := &fakeRunner{starts: make(chan launch, 1), graceful: true}
	r.id.Store(1)
	r.fail.Store(true)
	wait := make(chan time.Time, 1)
	reported := make(chan error, 1)
	s := Supervisor{Runner: r, Report: func(e error) { reported <- e }, after: func(time.Duration) <-chan time.Time { return wait }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, nil) }()
	if receive(t, reported) == nil {
		t.Fatal("lost launch error")
	}
	r.fail.Store(false)
	r.id.Store(2)
	wait <- time.Now()
	if got := receive(t, r.starts); got.id != 2 {
		t.Fatal("started stale session")
	}
	cancel()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestCleanRestartsResetCrashBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &fakeRunner{starts: make(chan launch), graceful: true}
		r.id.Store(1)
		p := DefaultRestartPolicy()
		p.CrashThreshold = 3
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- (Supervisor{Runner: r, Policy: p, VerifyRecovery: verifyTestCrash}).Run(ctx, nil) }()
		w := (<-r.starts).w
		exit := func(clean bool, want time.Duration) {
			t.Helper()
			start := time.Now()
			w.crashed = !clean
			close(w.done)
			w = (<-r.starts).w
			if got := time.Since(start); got != want {
				t.Fatalf("clean=%v delay=%v want %v", clean, got, want)
			}
		}
		exit(false, p.Initial)
		for range 2 * p.CrashThreshold {
			exit(true, p.Initial)
		}
		exit(false, p.Initial)
		exit(false, 2*p.Initial)
		exit(false, p.Cooldown)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
