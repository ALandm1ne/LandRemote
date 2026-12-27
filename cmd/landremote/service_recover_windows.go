package main

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/winsecurestore"
	"landremote/internal/winservice"
)

func offlineServiceCommand(loc installationLocator, args []string, out io.Writer) (err error) {
	if loc.State != "maintenance" || len(args) != 3 || args[1] != "--transaction-id" || !manageipc.ValidID(args[2]) ||
		(args[0] != "service-migrate" && args[0] != "service-recover") {
		return managedstate.ErrReview
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	member, err := windows.Token(0).IsMember(admins)
	if err != nil || !member || !windows.GetCurrentProcessToken().IsElevated() {
		return managedstate.ErrReview
	}
	plan, err := readOfflinePlan(loc.ID, args[2])
	if err != nil {
		return err
	}
	store, err := openMachineStore(loc)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	if args[0] == "service-recover" {
		decision := offlineRecoveryDecision(store, plan)
		if _, err = fmt.Fprintln(out, decision); err != nil {
			return err
		}
		switch decision {
		case managedstate.UpgradeRequired:
			return managedstate.ErrUpgrade
		case managedstate.RecoveryRequired, managedstate.RecoverDenials:
			return managedstate.ErrRecovery
		}
		return nil
	}
	evidence := &offlineEvidence{plan: plan}
	guard, err := store.BeginMaintenance(plan.Domains, evidence.verifyFence, evidence.verifyFence)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, guard.Close()) }()
	evidence.fence = guard
	phase, err := advanceOfflineMigration(store, evidence)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, phase)
	return err
}

// Recovery inspection is read-only. In particular a pending intent, a newer
// candidate or a successful lock acquisition cannot select a generation.
func offlineRecoveryDecision(store *winsecurestore.Store, p offlinePlan) managedstate.Decision {
	facts := p.Facts
	r := p.Record
	status, err := winservice.QueryServiceStatus(defaultServiceName)
	if err != nil || status.Installed && status.State != "stopped" {
		return managedstate.RecoveryRequired
	}
	if _, err = store.ReadCurrent(); err == nil {
		j, err := winservice.OpenRunJournal(store)
		if err != nil {
			return managedstate.RecoveryRequired
		}
		run, err := j.ReadRunState()
		if err = errors.Join(err, j.Close()); err != nil {
			return managedstate.RecoveryRequired
		}
		facts.Unclean = facts.Unclean || run.Dirty
		c, s, err := managedstate.ReadCommitted(store, r.InstallationID)
		if errors.Is(err, managedstate.ErrUpgrade) {
			return managedstate.UpgradeRequired
		}
		if err != nil {
			return managedstate.RecoveryRequired
		}
		if _, err = openServiceWriter(store, c, s); err != nil {
			facts.PendingDeny = true
		}
	}
	return managedstate.Recover(store, r.InstallationID, r.TransactionID, facts)
}
