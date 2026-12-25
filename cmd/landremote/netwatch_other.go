//go:build !windows

package main

import (
	"context"
	"errors"
)

func physicalFast() ([]endpoint, error) {
	return nil, errors.New("physicalFast: unsupported platform")
}

func watchOSIPChanges(ctx context.Context, onEvent func()) (func(), error) {
	return func() {}, errors.New("watchOSIPChanges: unsupported platform")
}
