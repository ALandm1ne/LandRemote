package winupdate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"landremote/internal/managedstate"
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
	pin := procs.add
	if req.B2Evidence != nil {
		pin = func(pids []uint32) error { return procs.addB2(pids, req.InstallDir) }
	}
	if err = pin(req.WatchPIDs); err != nil {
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
	var locks maintenanceLocks
	var managed *managedMaintenance
	if req.Managed != nil {
		managed, locks, err = reserveManaged(req, initial)
		if err == nil {
			defer func() { err = errors.Join(err, managed.close()) }()
		}
	} else {
		if req.B2Evidence != nil && (initial.Installed || noManagedInstallation() != nil) {
			return reply, managedstate.ErrRecovery
		}
		if err = validateService(initial, req.InstallDir); err != nil {
			return reply, err
		}
		locks, err = reserveBoundMaintenance(req.StateDir, initial, req.LockIDs, req.StateDirs...)
	}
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
		if err = pin(decision.WatchPIDs); err != nil {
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
	if managed != nil {
		if err = managed.recheck(req); err != nil {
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
	if err == nil && managed != nil {
		err = managed.publish(req, stage.file)
	} else if err == nil && req.B2Evidence != nil {
		// An independent first hop cannot cross a concurrent installation.
		err = noManagedInstallation()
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
	args := setupArgs
	if req.B2Evidence != nil {
		args = append(slices.Clone(args), "/B2OP="+req.TransactionID)
	}
	code, err := ops.setup(stage.path, statePath(req.StateDir), args, 5*time.Minute)
	if err == nil {
		reply.ExitCode = &code
		reply.RebootRequired = code == 3010
		if code != 0 && !reply.RebootRequired {
			err = fmt.Errorf("Setup exited with code %d", code)
		}
	}
	if req.B2Evidence != nil {
		// No legacy service flags or user state paths are used to repair a
		// managed installation. Retain X1 until the independent checks finish.
		return finishB2(c, req, initial, managed, reply, err)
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

func finishB2(c net.Conn, req TransactionRequest, initial serviceSnapshot, guard *managedMaintenance, reply message, setupErr error) (message, error) {
	var recoveryErr error
	if reply.ExitCode == nil {
		reply.Outcome = "unknown"
	} else {
		_, recoveryErr = confirmB2Installation(req, initial)
		reply.ServiceRestored = recoveryErr == nil
		if recoveryErr == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			recoveryErr = workerProbe(c)(ctx, "")
			reply.WorkerReady = recoveryErr == nil
		}
		if setupErr == nil {
			switch {
			case recoveryErr != nil:
				reply.Outcome = "recovery_failed"
			case reply.RebootRequired:
				reply.Outcome = "reboot_required"
			default:
				reply.Outcome = "installed"
			}
		}
	}
	if guard != nil {
		phase := reply.Outcome
		if reply.RebootRequired {
			phase = "reboot_required"
		}
		recoveryErr = errors.Join(recoveryErr, guard.phase(phase))
		if phase != "installed" || recoveryErr != nil {
			recoveryErr = errors.Join(recoveryErr, guard.fence(false))
		}
	}
	err := errors.Join(setupErr, recoveryErr)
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
