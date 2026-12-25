//go:build !windows

package main

import "errors"

var errWindowsOnly = errors.New("requires Windows")

func sameAutoCommand(stored, want string) bool { return stored == want }
