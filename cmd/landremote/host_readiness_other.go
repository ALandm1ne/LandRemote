//go:build !windows

package main

// No console-session probe has been implemented for this platform.
func residentDesktopState() string { return hostDesktopUnknown }

func interactiveWindowStation() bool { return false }
func hostLogonSession() string       { return "" }
