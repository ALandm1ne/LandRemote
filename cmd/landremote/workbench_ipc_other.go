//go:build !windows

package main

import "errors"

func serveWorkerWorkbench(*residentRun, string) (func(), error) {
	return nil, errors.New("workbench IPC requires Windows")
}
