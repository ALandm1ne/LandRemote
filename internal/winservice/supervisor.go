// Package winservice manages the lifetime of a single console worker.
package winservice

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// HostTeardownBudget covers epoch/capture shutdown, the host's 15s
	// Super Screen exit, then physical mode and DPI restoration.
	HostTeardownBudget = 5*time.Second + 15*time.Second + 5*time.Second
	workerExitMargin   = 5 * time.Second
	terminationWait    = 2 * time.Second
)

var errWorkerForced = errors.New("worker shutdown timed out, forced exit with display recovery unconfirmed")

type WorkerProcess interface {
	// Done closes after the process has exited and its handles are released.
	Done() <-chan struct{}
	// Stop requests a graceful exit without blocking.
	Stop() error
	Terminate() error
}

// CleanExit is consulted only after Done closes. Unknown exits count as crashes.
type cleanExitWorker interface{ CleanExit() bool }

type WorkerRunner interface {
	ConsoleSessionID() uint32
	StartWorker(context.Context, uint32) (WorkerProcess, error)
}

type RestartPolicy struct {
	Initial, Maximum, Healthy, Cooldown, StopTimeout time.Duration
	CrashThreshold                                   int
}

func DefaultRestartPolicy() RestartPolicy {
	return RestartPolicy{Initial: 250 * time.Millisecond, Maximum: 8 * time.Second,
		Healthy: 30 * time.Second, Cooldown: time.Minute, StopTimeout: HostTeardownBudget + workerExitMargin, CrashThreshold: 5}
}

type Supervisor struct {
	Runner WorkerRunner
	Policy RestartPolicy
	Report func(error)
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time
}

func (s Supervisor) restartPolicy() RestartPolicy {
	if s.Policy == (RestartPolicy{}) {
		return DefaultRestartPolicy()
	}
	return s.Policy
}

func (s Supervisor) waitForExit(p WorkerProcess, timeout time.Duration) bool {
	select {
	case <-p.Done():
		return true
	case <-s.after(timeout):
	}
	// Prefer a confirmed exit if both notifications were ready.
	select {
	case <-p.Done():
		return true
	default:
		return false
	}
}

func (s Supervisor) stop(p WorkerProcess) error {
	if p == nil {
		return nil
	}
	select {
	case <-p.Done():
		return nil
	default:
	}
	// Even if signaling fails, the worker may already be restoring the
	// desktop in response to a disconnect or a previous stop request.
	if err := p.Stop(); err != nil && s.Report != nil {
		s.Report(err)
	}
	if s.waitForExit(p, s.Policy.StopTimeout) {
		return nil
	}
	if err := p.Terminate(); err != nil {
		select {
		case <-p.Done():
			return nil
		default:
			return fmt.Errorf("terminate worker: %w", err)
		}
	}
	if !s.waitForExit(p, terminationWait) {
		return errors.New("worker exit unconfirmed after termination")
	}
	if s.Report != nil {
		s.Report(errWorkerForced)
	}
	return errWorkerForced
}

// Run owns all mutable state. Notifications are hints: always query the active
// console again after stopping an old worker or waiting for a restart.
func (s Supervisor) Run(ctx context.Context, consoleConnect <-chan struct{}) error {
	s.Policy = s.restartPolicy()
	p := s.Policy
	if s.Runner == nil || p.Initial <= 0 || p.Maximum < p.Initial || p.Cooldown <= 0 ||
		p.Healthy <= 0 || p.StopTimeout <= 0 || p.CrashThreshold < 1 {
		return errors.New("invalid supervisor configuration")
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.after == nil {
		s.after = time.After
	}
	var worker WorkerProcess
	var exited <-chan struct{}
	var retry <-chan time.Time
	var id uint32
	var started time.Time
	failures, delay := 0, p.Initial
	schedule := func() {
		failures++
		if failures >= p.CrashThreshold {
			retry = s.after(p.Cooldown)
			failures, delay = 0, p.Initial
		} else {
			retry = s.after(delay)
			delay += min(delay, p.Maximum-delay)
		}
	}
	for ctx.Err() == nil {
		active := s.Runner.ConsoleSessionID()
		if active != 0 && active != ^uint32(0) {
			if active != id {
				// A confirmed forced exit permits a new console worker to
				// recover pending journals, but is never a clean shutdown.
				if err := s.stop(worker); err != nil && (err != errWorkerForced || ctx.Err() != nil) {
					return err
				}
				worker, exited, retry = nil, nil, nil
				failures, delay, id = 0, p.Initial, active
				continue
			}
			if worker == nil && retry == nil && ctx.Err() == nil {
				w, err := s.Runner.StartWorker(ctx, id)
				if err != nil {
					if s.Report != nil {
						s.Report(err)
					}
					schedule()
				} else {
					if w == nil {
						return errors.New("launcher returned an empty worker")
					}
					worker, exited, started = w, w.Done(), s.now()
				}
			}
		}
		select {
		case <-ctx.Done():
			return s.stop(worker)
		case _, ok := <-consoleConnect:
			if !ok {
				consoleConnect = nil
			}
		case <-retry:
			retry = nil
		case <-exited:
			w, ok := worker.(cleanExitWorker)
			worker, exited = nil, nil
			if ok && w.CleanExit() {
				failures, delay = 0, p.Initial
				retry = s.after(p.Initial)
				continue
			}
			if s.now().Sub(started) >= p.Healthy {
				failures, delay = 0, p.Initial
			}
			schedule()
		}
	}
	return s.stop(worker)
}
