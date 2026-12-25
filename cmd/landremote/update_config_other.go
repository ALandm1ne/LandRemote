//go:build !windows

package main

import (
	"os"
	"path/filepath"
)

func updateConfigPath(dir string) (string, error) {
	return filepath.Abs(filepath.Join(dir, updateConfigName))
}
func prepareUpdateDir(dir string) error { return os.MkdirAll(dir, 0700) }

// The Windows updater has no plaintext fallback.
func protectUpdateToken(string) (string, error)   { return "", errUpdateConfig }
func unprotectUpdateToken(string) (string, error) { return "", errUpdateConfig }

func createPrivateUpdateDir(dir string) error { return os.Mkdir(dir, 0700) }
