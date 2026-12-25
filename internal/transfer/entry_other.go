//go:build !windows

package transfer

func inaccessibleEntry(error) bool { return false }
