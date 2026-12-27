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

type WorkerProcess interface {
	// Only a successful wait on the pinned process may close Done.
	Done() <-chan struct{}
	// WaitFailed closes on a wait error and never implies exit.
	WaitFailed() <-chan struct{}
	ExitOutcome() WorkerExitOutcome
	// Stop requests a graceful exit without blocking.
	Stop() error
	Terminate() error
}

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
	// BeforeStart must confirm the service is running and no recovery
	// remains outstanding before creating another process.
	BeforeStart func(context.Context) error
	// OnStart binds the pinned process to its control channel. A binding
	// error stops the process and ends supervision without retry.
	OnStart func(context.Context, WorkerProcess) error
	OnExit  func(WorkerExitOutcome)
	// Only an explicit recovery verification permits a replacement after
	// an unclean exit. Unknown exit is terminal even with this callback.
	VerifyRecovery      func(context.Context, WorkerExitOutcome) error
	resetOnNotification bool
	now                 func() time.Time
	after               func(time.Duration) <-chan time.Time
}

func (s Supervisor) restartPolicy() RestartPolicy {
	if s.Policy == (RestartPolicy{}) {
		return DefaultRestartPolicy()
	}
	return s.Policy
}

func observeExit(p WorkerProcess, timeout <-chan time.Time) (WorkerExitOutcome, bool) {
	select {
	case <-p.Done():
	case <-p.WaitFailed():
	case <-timeout:
	}
	// Prefer an observation if the timer was ready simultaneously.
	return pollExit(p)
}

func pollExit(p WorkerProcess) (WorkerExitOutcome, bool) {
	select {
	case <-p.Done():
		return p.ExitOutcome(), true
	case <-p.WaitFailed():
		out := p.ExitOutcome()
		return out.unconfirmed("worker-wait-failed", out.cause), true
	default:
		return WorkerExitOutcome{}, false
	}
}

// StopWorker reports a bounded shutdown attempt. Never treat a successful
// Terminate call as equivalent to observing the process object signaled.
func (s Supervisor) StopWorker(p WorkerProcess) (out WorkerExitOutcome) {
	if p == nil {
		return WorkerExitOutcome{FailureCode: "missing-worker"}
	}
	defer func() {
		if s.OnExit != nil {
			s.OnExit(out)
		}
		if err := out.Err(); err != nil && s.Report != nil {
			s.Report(err)
		}
	}()
	if observed, ok := pollExit(p); ok {
		return observed
	}
	if s.after == nil {
		s.after = time.After
	}
	// Even if signaling fails, the worker may already be restoring the
	// desktop in response to a disconnect or a previous stop request.
	if err := p.Stop(); err != nil && s.Report != nil {
		s.Report(err)
	}
	if observed, ok := observeExit(p, s.after(s.restartPolicy().StopTimeout)); ok {
		return observed
	}
	if err := p.Terminate(); err != nil {
		if observed, ok := pollExit(p); ok {
			return observed
		}
		return p.ExitOutcome().unconfirmed("terminate-failed", err)
	}
	if observed, ok := observeExit(p, s.after(terminationWait)); ok {
		return observed
	}
	return p.ExitOutcome().unconfirmed("termination-timeout", nil)
}

func (s Supervisor) stop(p WorkerProcess) error {
	if p == nil {
		return nil
	}
	return s.StopWorker(p).Err()
}

func (s Supervisor) beforeReplacement(ctx context.Context, p WorkerProcess) (WorkerExitOutcome, error) {
	if p == nil {
		return WorkerExitOutcome{}, nil
	}
	out := s.StopWorker(p)
	err := out.Err()
	if err != errWorkerForced || ctx.Err() != nil || s.VerifyRecovery == nil {
		return out, err
	}
	if err := s.VerifyRecovery(ctx, out); err != nil {
		return out, fmt.Errorf("worker recovery: %w", err)
	}
	return out, nil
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
	var exited, failed <-chan struct{}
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
				if _, err := s.beforeReplacement(ctx, worker); err != nil {
					return err
				}
				worker, exited, failed, retry = nil, nil, nil, nil
				failures, delay, id = 0, p.Initial, active
				continue
			}
			if worker == nil && retry == nil && ctx.Err() == nil {
				if s.BeforeStart != nil {
					if err := s.BeforeStart(ctx); err != nil {
						if ctx.Err() != nil {
							return nil
						}
						return err
					}
				}
				w, err := s.Runner.StartWorker(ctx, id)
				if err != nil {
					// A post-create failure may have left a process behind.
					if w != nil {
						return errors.Join(err, s.stop(w))
					}
					if s.Report != nil {
						s.Report(err)
					}
					schedule()
				} else {
					if w == nil {
						return errors.New("launcher returned an empty worker")
					}
					worker, exited, failed, started = w, w.Done(), w.WaitFailed(), s.now()
					if _, terminal := pollExit(w); !terminal && s.OnStart != nil && ctx.Err() == nil {
						if err := s.OnStart(ctx, w); err != nil {
							return errors.Join(err, s.stop(w))
						}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return s.stop(worker)
		case _, ok := <-consoleConnect:
			if !ok {
				consoleConnect = nil
			} else if s.resetOnNotification {
				// Even the same session number may now represent a different
				// login. Never renew the old epoch after lock, switch or resume.
				if _, err := s.beforeReplacement(ctx, worker); err != nil {
					return err
				}
				worker, exited, failed, retry = nil, nil, nil, nil
				id = 0
			}
		case <-retry:
			retry = nil
		case <-failed:
			return s.stop(worker)
		case <-exited:
			out, err := s.beforeReplacement(ctx, worker)
			if err != nil {
				return err
			}
			worker, exited, failed = nil, nil, nil
			// A proven clean workbench reload resets the crash budget.
			// A recovered forced exit still counts toward backoff.
			if out.Err() == nil {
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
