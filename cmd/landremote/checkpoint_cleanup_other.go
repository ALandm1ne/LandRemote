//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
)

func checkpointCleanupCommand(context.Context, []string, io.Reader, io.Writer) error {
	return fmt.Errorf("checkpoint-cleanup requires Windows: %w", errors.ErrUnsupported)
}
