package winupdate

import "errors"

// LockResultRecovery holds both gates in every domain through reconciliation.
// A failed attempt must release the partial set before backing off.
func LockResultRecovery(dirs []string) (func(), error) {
	if len(dirs) == 0 {
		return nil, errors.New("missing maintenance domains")
	}
	var unlocks []func()
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, dir := range dirs {
		unlock, err := LockMaintenanceRecovery(dir)
		if err != nil {
			release()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}
