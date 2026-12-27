package winupdate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

type applyOps struct {
	stage    func(TransactionRequest, string) (*stagedInstaller, error)
	snapshot func() (serviceSnapshot, error)
	setup    func(string, string, []string, time.Duration) (uint32, error)
	recover  func(context.Context, serviceSnapshot, TransactionRequest, func(context.Context, string) error) error
}

func productionOps() applyOps {
	return applyOps{stage: stageInstaller, snapshot: snapshotService, setup: runSetup, recover: recoverService}
}

// Always report abort or completion *after* cleanup. Losing the pipe before
// commitment abandons the transaction. Afterwards recovery is unconditional.
func applyUpdate(c net.Conn, req TransactionRequest, opID string, ops applyOps) error {
	reply, err := apply(c, req, opID, ops)
	if err != nil {
		if reply.Kind == "install_done" {
			reply.Success = false
			if reply.Outcome == "installed" || reply.Outcome == "reboot_required" {
				reply.Outcome = "recovery_failed"
			}
			reply.Detail = reply.Outcome
		} else {
			reply = failure(err)
		}
	}
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return errors.Join(err, send(c, reply))
}

func apply(c net.Conn, req TransactionRequest, opID string, ops applyOps) (reply message, err error) {
	procs := make(processSet)
	defer procs.close()
	if err = procs.add(req.WatchPIDs); err != nil {
		return reply, err
	}
	stage, err := ops.stage(req, opID)
	if err != nil {
		return reply, err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	initial, err := ops.snapshot()
	if err != nil {
		return reply, err
	}
	if err = validateService(initial, req.InstallDir); err != nil {
		return reply, err
	}
	locks, err := reserveMaintenance(req.StateDir, initial, req.StateDirs...)
	if err != nil {
		return reply, err
	}
	defer func() { err = errors.Join(err, locks.close()) }()

	c.SetDeadline(time.Now().Add(drainTimeout))
	required := initial.Installed && initial.State == "running"
	if err = send(c, message{Kind: "elevation_ready", ProtocolVersion: req.ProtocolVersion, ServiceRequired: required}); err != nil {
		return reply, err
	}
	decision, err := receive(c)
	if err != nil {
		return reply, err
	}
	if decision.ProtocolVersion != req.ProtocolVersion {
		return reply, errors.New("incompatible supervisor protocol")
	}
	switch decision.Kind {
	case "abort":
		return message{Kind: "aborted", ProtocolVersion: req.ProtocolVersion}, nil
	case "commit":
		if err = procs.add(decision.WatchPIDs); err != nil {
			return reply, err
		}
	default:
		return reply, errors.New("invalid transaction decision")
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, l := range locks {
		if err = l.acquire(activeByte, deadline); err != nil {
			return reply, err
		}
	}
	exitDeadline := time.Now().Add(desktopExitBudget)
	if err = send(c, message{Kind: "handoff_committed", ProtocolVersion: req.ProtocolVersion, ExitDeadline: exitDeadline.UnixMilli()}); err != nil {
		return reply, err
	}

	reply = message{Kind: "install_done", ProtocolVersion: req.ProtocolVersion, ServiceRequired: required, Outcome: "setup_failed"}
	if err = procs.wait(max(0, time.Until(exitDeadline))); err == nil {
		var snapshot serviceSnapshot
		snapshot, err = ops.snapshot()
		if err == nil && snapshot != initial {
			err = errors.New("service configuration changed during update")
		}
	}
	// Setup takes its own exclusive byte 0 in PrepareToInstall. Keep byte
	// 1 throughout, including the gap between these two acquisitions.
	for i := len(locks) - 1; i >= 0; i-- {
		err = errors.Join(err, locks[i].release(activeByte))
	}
	if err != nil {
		// Setup never ran. Do not undo an independent SCM policy change.
		return reply, err
	}
	code, err := ops.setup(stage.path, statePath(req.StateDir), setupArgs, 5*time.Minute)
	if err == nil {
		reply.ExitCode = &code
		reply.RebootRequired = code == 3010
		if code != 0 && !reply.RebootRequired {
			err = fmt.Errorf("Setup exited with code %d", code)
		}
	}
	unlockErr := locks.close()
	ctx, cancel := context.WithTimeout(context.Background(), recoveryTimeout)
	defer cancel()
	recoveryErr := ops.recover(ctx, initial, req, workerProbe(c))
	reply.ServiceRestored = recoveryErr == nil || errors.Is(recoveryErr, errWorkerNotReady)
	reply.WorkerReady = required && recoveryErr == nil
	if err == nil {
		switch {
		case unlockErr != nil || recoveryErr != nil:
			reply.Outcome = "recovery_failed"
		case reply.RebootRequired:
			reply.Outcome = "reboot_required"
		default:
			reply.Outcome = "installed"
		}
	}
	err = errors.Join(err, unlockErr, recoveryErr)
	reply.Success = err == nil
	return reply, err
}

func workerProbe(c net.Conn) func(context.Context, string) error {
	return func(ctx context.Context, dir string) error {
		deadline, _ := ctx.Deadline()
		ms := time.Until(deadline).Milliseconds()
		if ms <= 0 {
			return context.DeadlineExceeded
		}
		c.SetDeadline(deadline)
		if err := send(c, message{Kind: "probe_worker", StateDir: dir, TimeoutMS: ms}); err != nil {
			return err
		}
		m, err := receive(c)
		if err != nil {
			return err
		}
		if m.Kind != "worker_status" || !m.Success {
			return errors.New("worker unavailable")
		}
		return nil
	}
}
