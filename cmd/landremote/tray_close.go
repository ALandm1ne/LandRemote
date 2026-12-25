package main

import (
	"errors"
	"os"
	"path/filepath"
)

// A UI preference, not a pairing, Windows autostart, or pre-login grant.
// The empty marker means exit; absence means hide. Creating/removing the entry
// commits the entire setting, so an interrupted write has no partial value.
const quitOnManagerCloseFile = "quit-on-manager-close"

type managerCloseMode uint8

const (
	hideManager managerCloseMode = iota
	quitManager
)

func managerCloseSetting(dir string) (managerCloseMode, error) {
	info, err := os.Lstat(filepath.Join(dir, quitOnManagerCloseFile))
	if errors.Is(err, os.ErrNotExist) {
		return hideManager, nil
	}
	if err != nil {
		return quitManager, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return quitManager, errors.New("invalid manager close preference")
	}
	return quitManager, nil
}

func setManagerCloseSetting(dir string, want managerCloseMode) error {
	if want != hideManager && want != quitManager {
		return errors.New("unknown manager close mode")
	}
	current, err := managerCloseSetting(dir)
	if err != nil || want == current {
		return err
	}
	path := filepath.Join(dir, quitOnManagerCloseFile)
	if want == hideManager {
		return os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// Never leave a hidden accepting host behind if the tray is unavailable.
func (m managerCloseMode) exits(trayAvailable bool) bool {
	return m != hideManager || !trayAvailable
}
