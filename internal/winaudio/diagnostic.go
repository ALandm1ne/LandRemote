package winaudio

import (
	"context"
	"time"
)

// OnEvent is a non-blocking enqueue hook. Endpoint IDs never enter log text.
type RenderEvent struct {
	Snapshot   RouteSnapshot
	At         time.Time
	Stage      uint32
	Elapsed    time.Duration
	MediaEpoch uint64
}

func (s *RenderSink) isolateLocked() {
	s.blocked = true
	if s.managed {
		isolatedOwner.CompareAndSwap(nil, s)
	}
	s.closeLocked()
	signal(s.changed)
}

func (s *RenderSink) event(stage uint32, elapsed time.Duration) {
	if send := s.opts.OnEvent; send != nil {
		snap := s.RouteSnapshot()
		send(RenderEvent{Snapshot: snap, At: time.Now(), Stage: stage, Elapsed: elapsed, MediaEpoch: s.auth.Load().MediaEpoch})
	}
}

// Observe the control block independently of the locked OS thread, including
// while Stop, Release or Unregister is in progress. Only the owner can clean up.
func (s *RenderSink) monitor(ctx context.Context) {
	defer close(s.monitorDone)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var seq uint64
	var since time.Time
	slow := false
	canceled := ctx.Done()
	for {
		select {
		case <-canceled:
			s.stop()
			canceled = nil
		case <-s.stopMonitor:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			current, stage := s.control.heartbeat()
			if current != seq || stage == 0 || since.IsZero() {
				seq, since, slow = current, now, false
			}
			age := now.Sub(since)
			report := !slow && age >= 500*time.Millisecond
			if report {
				slow = true
			}
			if age >= 2*time.Second && !s.blocked {
				s.isolateLocked()
				report = true
			}
			s.mu.Unlock()
			if report {
				s.event(stage, age)
			}
		}
	}
}
