package clientcore

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/media"
)

func TestBlockedRelayClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		l.waitBye, l.blockHello = true, true
		s := testStart(t, r, req)
		if s.State() != Negotiating {
			t.Fatal(s.State())
		}
		start := time.Now()
		done := s.BeginClose()
		if s.State() != Closing || s.ctx.Err() == nil || s.transition(Streaming) == nil || time.Since(start) >= 10*time.Millisecond {
			t.Fatal("late local fence")
		}
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if s.BeginClose() != done || s.Wait() != nil {
					t.Error("inconsistent terminal result")
				}
			})
		}
		wg.Wait()
		if time.Since(start) != 500*time.Millisecond || l.byes.Load() != 1 || s.State() != Closed {
			t.Fatalf("close %v, BYEs %d", time.Since(start), l.byes.Load())
		}
	})
}

func TestBlockedWorkerJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		v := req.Sink.(*testSink)
		v.blocked = make(chan struct{})
		defer close(v.blocked)
		s := testStart(t, r, req)
		l.units <- media.AccessUnit{Data: testIDR(t)}
		synctest.Wait()
		start := time.Now()
		s.BeginClose()
		if err := s.Wait(); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 2*time.Second {
			t.Fatalf("wait %v at %v", err, time.Since(start))
		}
		if _, err := r.Start(context.Background(), req); err != ErrClosed {
			t.Fatal("reused quarantined runtime")
		}
	})
}

func TestParentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, l, req := newTestLink(t)
		ctx, cancel := context.WithCancel(t.Context())
		s, err := r.Start(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		cancel()
		if s.Wait() != nil || s.State() != Closed || l.releases.Load() != 1 {
			t.Fatal("parent cancellation did not drain")
		}
	})
}
