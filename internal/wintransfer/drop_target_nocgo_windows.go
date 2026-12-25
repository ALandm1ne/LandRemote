//go:build windows && !cgo

package wintransfer

func explorerFolder(root, hit uintptr) string { return "" }

func oleDropHint(uintptr) bool { return false }
