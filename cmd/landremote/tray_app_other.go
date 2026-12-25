//go:build !windows

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
)

func runTray(context.Context, residentOptions) error  { return errWindowsOnly }
func parentHostControlsAvailable() func() bool        { return nil }
func residentLock(string, bool) (func(), bool, error) { return func() {}, false, nil }
func serveResidentStatus(context.Context, string, func() *PeerStatusTracker) (func(), error) {
	return func() {}, nil
}

func residentStatusQuery(context.Context, residentOptions, io.Writer) error { return errWindowsOnly }

var otherPolicyWrite sync.Mutex

func canonicalStorePath(path string) (string, error) { return filepath.Abs(path) }

func publishPolicy(from, to string) error { return os.Rename(from, to) }
func publishPolicyIf(from, to string, allowed func() bool) error {
	if allowed != nil && !allowed() {
		return context.Canceled
	}
	return publishPolicy(from, to)
}

func lockStore(string) (func(), error) {
	otherPolicyWrite.Lock()
	return otherPolicyWrite.Unlock, nil
}
