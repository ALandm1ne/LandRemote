//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
)

func runServiceCommand(context.Context, serviceRunOptions, io.Writer) error {
	return errors.New("service-run is supported on Windows only")
}

func serviceInstallCommand([]string) error {
	return errors.New("service-install is supported on Windows only")
}

func serviceStartCommand([]string) error {
	return errors.New("service-start is supported on Windows only")
}

func serviceStopCommand([]string) error {
	return errors.New("service-stop is supported on Windows only")
}

func serviceUninstallCommand([]string, io.Writer) error {
	return errors.New("service-uninstall is supported on Windows only")
}

func serviceStatusCommand([]string, io.Writer) error {
	return errors.New("service-status is supported on Windows only")
}

func serviceWaitReadyCommand(context.Context, []string) error {
	return errors.New("service-wait-ready is supported on Windows only")
}
