//go:build !windows

package main

import (
	"context"
	"errors"
)

func elevateServiceAction(context.Context, string, string) error {
	return errors.New("service management requires Windows")
}
