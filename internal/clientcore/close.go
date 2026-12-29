package clientcore

import (
	"context"
	"errors"
	"time"

	"landremote/internal/rendezvous"
)

const (
	byeLimit  = 500 * time.Millisecond
	joinLimit = 2 * time.Second
)

// BeginClose is safe from callbacks. The local fence is synchronous.
// Only the owner waits, and never while holding a lock.
func (s *Session) BeginClose() <-chan struct{} {
	s.finish(nil)
	return s.done
}
func (s *Session) Wait() error {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *Session) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil && s.state != Closed {
		s.err = err
	}
}

func (s *Session) finish(err error) {
	s.mu.Lock()
	if s.state == Closing || s.state == Closed {
		s.mu.Unlock()
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrClosed) {
		s.err = err
	}
	s.state = Closing
	s.presentation.close()
	sendBye := s.helloSent
	s.mu.Unlock()
	if s.control != nil {
		s.control.fence()
	}
	start := time.Now()
	s.cancel()
	go s.drain(start, sendBye)
}

func (s *Session) drain(start time.Time, sendBye bool) {
	if sendBye {
		ctx, cancel := context.WithDeadline(context.Background(), start.Add(byeLimit))
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			p := s.runtime.ports
			env, err := rendezvous.SignEnvelope(p.Identity, s.req.PeerID, rendezvous.KindBye, s.id, wireEpoch+1, 0,
				rendezvous.ByePayload{Reason: rendezvous.ByeLocalClose}, p.Clock.Now())
			if err == nil && ctx.Err() == nil {
				_ = p.Signal.SendRelayContext(ctx, s.req.PeerID, env)
			}
		}()
		select {
		case <-sent:
		case <-ctx.Done():
		}
		cancel()
	}
	timer := time.NewTimer(time.Until(start.Add(joinLimit)))
	defer timer.Stop()
	joined := false
	select {
	case <-s.workerDone:
		joined = true
	case <-timer.C:
		s.fail(context.DeadlineExceeded)
	}
	r := s.runtime
	r.mu.Lock()
	s.mu.Lock()
	s.state = Closed
	if r.current == s {
		// Never reuse the transport while a non-cooperative worker survives.
		if !joined {
			r.closed = true
		}
		if s.control != nil && joined {
			r.presentFloor = s.control.presentFloor
			r.editorFloor = s.control.editorFloor
		}
		r.current = nil
	}
	s.mu.Unlock()
	r.mu.Unlock()
	close(s.done)
}
