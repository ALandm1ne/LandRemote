//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
)

func uninstallCleanupCommand(context.Context, []string, io.Writer) error {
	return errors.New("uninstall-cleanup is only supported on Windows")
}
