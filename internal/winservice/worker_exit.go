package winservice

import (
	"errors"
	"fmt"
)

type WorkerExitState uint8

const (
	ExitUnconfirmed WorkerExitState = iota
	CleanExited
	ForcedExited
)

// Cleanup describes the process and its supervisor-owned handles. Hardware
// release receipts and the durable dirty marker are separate requirements.
type WorkerCleanup uint8

const (
	CleanupUnknown WorkerCleanup = iota
	CleanupCompleted
	CleanupRequired
)

type WorkerExitOutcome struct {
	State          WorkerExitState
	WorkerEpoch    string
	ProcessCreated uint64
	PID            uint32
	Cleanup        WorkerCleanup
	FailureCode    string
	cause          error
}

var (
	ErrWorkerExitUnconfirmed = errors.New("worker exit unconfirmed")
	errWorkerForced          = errors.New("unclean worker exit requires recovery")
)

func (o WorkerExitOutcome) Confirmed() bool {
	return (o.State == CleanExited || o.State == ForcedExited) && o.WorkerEpoch != "" && o.ProcessCreated != 0
}

func (o WorkerExitOutcome) Err() error {
	if !o.Confirmed() {
		if o.cause != nil {
			return fmt.Errorf("%w (%s): %w", ErrWorkerExitUnconfirmed, o.FailureCode, o.cause)
		}
		return ErrWorkerExitUnconfirmed
	}
	if o.State != CleanExited || o.Cleanup != CleanupCompleted {
		return errWorkerForced
	}
	return nil
}

// Even if the watcher makes progress concurrently, a timeout by itself
// cannot confer proof. Preserve the identity of the worker under quarantine.
func (o WorkerExitOutcome) unconfirmed(code string, cause error) WorkerExitOutcome {
	o.State, o.Cleanup = ExitUnconfirmed, CleanupUnknown
	o.FailureCode, o.cause = code, cause
	return o
}
