//go:build !windows

package winservice

import (
	"context"
	"errors"
)

func RequestSAS(context.Context, string) error {
	return errors.New("SAS IPC is supported on Windows only")
}
