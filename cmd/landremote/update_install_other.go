//go:build !windows

package main

import "time"

func platformInstallEnvironment(dir string) (installEnvironment, error) {
	return installEnvironment{SessionID: 1, StateDirs: []string{dir}}, nil
}

func lastSystemBoot() time.Time { return time.Time{} }

func installedServiceDomain() (string, bool, error) { return "", false, nil }

// Preserve the existing platform launcher (unsupported outside Windows).
func installedUpdateSupervisor() (updateSupervisor, error) { return nil, nil }
