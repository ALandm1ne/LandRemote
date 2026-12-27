package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const defaultServiceName = "LandRemoteService"

type serviceRunOptions struct {
	serviceName  string
	stateDir     string
	worker       string
	sasJournal   string
	signal       string
	pin          string
	tokenFile    string
	hostLog      string
	allowTempSAS bool
	redact       bool
	sasPipe      string
}

func (o serviceRunOptions) workerArgs() []string {
	args := []string{"host-daemon", "--state-dir", o.stateDir}
	if o.sasPipe != "" {
		args = append(args, "--sas-pipe", o.sasPipe)
	}
	return o.appendWorkerConfig(args)
}

func (o serviceRunOptions) serviceArgs() []string {
	args := []string{"service-run", "--service-name", o.serviceName, "--state-dir", o.stateDir,
		"--worker", o.worker, "--sas-journal", o.sasJournal}
	if o.allowTempSAS {
		args = append(args, "--allow-temp-sas")
	}
	return o.appendWorkerConfig(args)
}

func (o serviceRunOptions) appendWorkerConfig(args []string) []string {
	if o.signal != "" {
		args = append(args, "--signal", o.signal)
	}
	if o.pin != "" {
		args = append(args, "--cert-pin", o.pin)
	}
	if o.tokenFile != "" {
		args = append(args, "--token-file", o.tokenFile)
	}
	if o.hostLog != "" {
		args = append(args, "--host-log", o.hostLog)
	}
	if o.redact {
		args = append(args, "--redact")
	}
	return args
}

func (o *serviceRunOptions) bindFlags(f *flag.FlagSet) {
	f.StringVar(&o.serviceName, "service-name", defaultServiceName, "Windows SCM service name")
	f.StringVar(&o.stateDir, "state-dir", "", "device state directory")
	f.StringVar(&o.worker, "worker", "", "worker executable path (defaults to current executable)")
	f.StringVar(&o.sasJournal, "sas-journal", "", "SAS temporary-policy recovery journal path")
	f.StringVar(&o.signal, "signal", "", "signaling URL")
	f.StringVar(&o.pin, "cert-pin", "", "TLS certificate pin")
	f.StringVar(&o.tokenFile, "token-file", "", "enrollment token file")
	f.StringVar(&o.hostLog, "host-log", "", "append redacted service and host diagnostics to this file")
	f.BoolVar(&o.allowTempSAS, "allow-temp-sas", false, "allow audited temporary SoftwareSASGeneration grant")
	f.BoolVar(&o.redact, "redact", false, "hide LAN addresses in worker diagnostics")
}

func parseServiceRunOptions(args []string) (serviceRunOptions, error) {
	var o serviceRunOptions
	f := flag.NewFlagSet("service-run", flag.ContinueOnError)
	o.bindFlags(f)
	if err := f.Parse(args); err != nil {
		return serviceRunOptions{}, err
	}
	if f.NArg() != 0 {
		return serviceRunOptions{}, errors.New("usage: landremote service-run [--service-name NAME] [--state-dir DIR] [--worker PATH] [--sas-journal PATH] [--signal URL] [--cert-pin PIN] [--token-file FILE] [--host-log PATH] [--allow-temp-sas] [--redact]")
	}
	return resolveServiceRunOptions(o)
}

func resolveServiceRunOptions(o serviceRunOptions) (serviceRunOptions, error) {
	o.serviceName = strings.TrimSpace(o.serviceName)
	if o.serviceName == "" {
		return serviceRunOptions{}, errors.New("service name must not be empty")
	}
	dir, err := resolveDefaultStateDir(o.stateDir)
	if err != nil {
		return serviceRunOptions{}, err
	}
	o.stateDir, err = filepath.Abs(dir)
	if err != nil {
		return serviceRunOptions{}, err
	}
	o.worker = strings.TrimSpace(o.worker)
	if o.worker == "" {
		exe, err := os.Executable()
		if err != nil {
			return serviceRunOptions{}, err
		}
		o.worker = exe
	}
	o.worker, err = filepath.Abs(o.worker)
	if err != nil {
		return serviceRunOptions{}, err
	}
	o.sasJournal, err = resolveSASJournal(o.stateDir, o.sasJournal)
	if err != nil {
		return serviceRunOptions{}, err
	}
	o.signal = strings.TrimSpace(o.signal)
	o.pin = strings.TrimSpace(o.pin)
	o.tokenFile = strings.TrimSpace(o.tokenFile)
	if o.tokenFile != "" {
		o.tokenFile, err = filepath.Abs(o.tokenFile)
		if err != nil {
			return serviceRunOptions{}, err
		}
	}
	o.hostLog = strings.TrimSpace(o.hostLog)
	if o.hostLog != "" {
		o.hostLog, err = filepath.Abs(o.hostLog)
	}
	return o, err
}

func resolveSASJournal(stateDir, journal string) (string, error) {
	if journal = strings.TrimSpace(journal); journal != "" {
		return filepath.Abs(journal)
	}
	dir, err := resolveDefaultStateDir(stateDir)
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(dir, "sas-policy-journal.json"))
}

type serviceInstallOptions struct {
	serviceRunOptions
	automatic, start bool
}

func parseServiceInstallOptions(args []string) (serviceInstallOptions, error) {
	var o serviceInstallOptions
	var startType string
	f := flag.NewFlagSet("service-install", flag.ContinueOnError)
	o.bindFlags(f)
	f.StringVar(&startType, "start-type", "manual", "service startup type (manual or auto)")
	f.BoolVar(&o.start, "start", false, "start the service after installation")
	if err := parseServiceManagementFlags(f, args, &o.serviceName); err != nil {
		return serviceInstallOptions{}, err
	}
	switch startType {
	case "manual":
	case "auto":
		o.automatic = true
	default:
		return serviceInstallOptions{}, errors.New("start-type must be manual or auto")
	}
	var err error
	o.serviceRunOptions, err = resolveServiceRunOptions(o.serviceRunOptions)
	return o, err
}

func parseServiceManagementFlags(f *flag.FlagSet, args []string, name *string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New(f.Name() + " accepts flags only")
	}
	*name = strings.TrimSpace(*name)
	if *name == "" {
		return errors.New("service name must not be empty")
	}
	return nil
}

// The Windows process guard installs this only for a verified managed
// invocation. Dispatch before parsing any of the legacy path flags.
var managedServiceEntry func(context.Context, io.Writer) error

func serviceRunCommand(ctx context.Context, args []string, out io.Writer) error {
	if managedServiceEntry != nil {
		if len(args) != 0 {
			return errManagedUnavailable
		}
		return managedServiceEntry(ctx, out)
	}
	o, err := parseServiceRunOptions(args)
	if err != nil {
		return err
	}
	return runServiceCommand(ctx, o, out)
}
