package winservice

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkerExitUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &fakeRunner{starts: make(chan launch, 2)}
		r.id.Store(1)
		events := make(chan struct{})
		done := make(chan error, 1)
		var out WorkerExitOutcome
		var verified bool
		s := Supervisor{
			Runner: r,
			OnExit: func(o WorkerExitOutcome) { out = o },
			VerifyRecovery: func(context.Context, WorkerExitOutcome) error {
				verified = true
				return nil
			},
		}
		go func() { done <- s.Run(t.Context(), events) }()
		w := (<-r.starts).w
		w.stuck = true
		r.id.Store(2)
		events <- struct{}{}
		if err := <-done; !errors.Is(err, ErrWorkerExitUnconfirmed) {
			t.Fatalf("shutdown = %v", err)
		}
		if out.State != ExitUnconfirmed || out.Confirmed() || out.WorkerEpoch == "" || out.ProcessCreated == 0 ||
			out.Cleanup != CleanupUnknown || out.FailureCode != "termination-timeout" {
			t.Fatalf("unconfirmed outcome = %+v", out)
		}
		if w.kills != 1 || verified || len(r.starts) != 0 {
			t.Fatalf("kills=%d recovery=%t replacements=%d", w.kills, verified, len(r.starts))
		}
		select {
		case <-w.Done():
			t.Fatal("termination request closed Done without exit proof")
		default:
		}
	})

	for _, verify := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r := &fakeRunner{starts: make(chan launch, 2)}
			r.id.Store(1)
			events := make(chan struct{})
			done := make(chan error, 1)
			s := Supervisor{Runner: r}
			want := errWorkerForced
			if verify {
				want = errors.New("recovery failed")
				s.VerifyRecovery = func(context.Context, WorkerExitOutcome) error { return want }
			}
			go func() { done <- s.Run(t.Context(), events) }()
			w := (<-r.starts).w
			r.id.Store(2)
			events <- struct{}{}
			if err := <-done; !errors.Is(err, want) || w.kills != 1 || len(r.starts) != 0 {
				t.Fatalf("verify=%t shutdown=%v kills=%d replacements=%d", verify, err, w.kills, len(r.starts))
			}
		})
	}
}

func TestWorkerStartBindingFailureStopsWithoutRetry(t *testing.T) {
	r := &fakeRunner{graceful: true, starts: make(chan launch, 2)}
	r.id.Store(1)
	want := errors.New("binding failed")
	var out WorkerExitOutcome
	s := Supervisor{
		Runner:  r,
		OnStart: func(context.Context, WorkerProcess) error { return want },
		OnExit:  func(o WorkerExitOutcome) { out = o },
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := s.Run(ctx, nil); !errors.Is(err, want) || len(r.starts) != 1 || !out.Confirmed() {
		t.Fatalf("result=%v starts=%d out=%+v", err, len(r.starts), out)
	}
}
