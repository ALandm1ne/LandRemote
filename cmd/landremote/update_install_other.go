//go:build !windows

package main

// Preserve the existing platform launcher (unsupported outside Windows).
func installedUpdateSupervisor() (updateSupervisor, error) { return nil, nil }
