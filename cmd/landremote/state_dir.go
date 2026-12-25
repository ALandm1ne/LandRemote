package main

import (
	"errors"
	"os"
	"path/filepath"
)

func resolveDefaultStateDir(explicit string) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	cwd, e := os.Getwd()
	if e != nil {
		return "", e
	}
	exe, e := os.Executable()
	if e != nil {
		return "", e
	}
	return discoverStateDir(cwd, filepath.Dir(exe), os.Getenv("LOCALAPPDATA"), dirWritable)
}

func discoverStateDir(cwd, bin, appdata string, writable func(string) bool) (string, error) {
	return discoverMachineStateDir(cwd, bin, appdata, os.Getenv("ProgramData"), writable)
}

func discoverMachineStateDir(cwd, bin, appdata, programData string, writable func(string) bool) (string, error) {
	portable := filepath.Join(bin, ".local")
	candidates := []string{filepath.Join(cwd, ".local"), portable, filepath.Join(bin, "..", ".local")}
	var machine string
	if programData != "" {
		machine = filepath.Join(programData, "LandRemote")
		candidates = append(candidates, machine)
	}
	// Existing identities and legacy settings retain their original precedence.
	for _, markers := range [][]string{{"signal-config.json", "device-key.json"}, {"signal-profiles.json"}} {
		for _, d := range candidates {
			for _, name := range markers {
				info, e := os.Stat(filepath.Join(d, name))
				if e == nil && !info.IsDir() {
					return d, nil
				}
				if e != nil && !errors.Is(e, os.ErrNotExist) {
					return "", e
				}
			}
		}
	}
	if writable(portable) {
		return portable, nil
	}
	// Only the installer provisions the shared directory and its ACL.
	if machine != "" {
		if info, err := os.Stat(machine); err == nil && info.IsDir() && writable(machine) {
			return machine, nil
		}
	}
	if appdata == "" {
		return "", errors.New("no writable state directory; specify --state-dir")
	}
	return filepath.Join(appdata, "LandRemote"), nil
}

func dirWritable(d string) bool {
	if _, err := os.Stat(d); errors.Is(err, os.ErrNotExist) {
		d = filepath.Dir(d)
	}
	f, err := os.CreateTemp(d, ".landremote-write-test-*")
	if err != nil {
		return false
	}
	_ = f.Close()
	return os.Remove(f.Name()) == nil
}
