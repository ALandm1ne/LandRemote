//go:build windows

package main

import (
	"context"

	"landremote/internal/winservice"
)

func residentSASSender(pipeName string) func(context.Context) error {
	if pipeName == "" {
		return nil
	}
	return func(ctx context.Context) error { return winservice.RequestSAS(ctx, pipeName) }
}
