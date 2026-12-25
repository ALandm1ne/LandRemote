package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseServiceRunOptionsAndWorkerArgs(t *testing.T) {
	dir := t.TempDir()
	worker, token := filepath.Join(dir, "landremote.exe"), filepath.Join(dir, "token.txt")
	hostLog := filepath.Join(dir, "host diagnostics.log")
	o, err := parseServiceRunOptions([]string{
		"--service-name", "LandRemoteTestSvc",
		"--state-dir", dir,
		"--worker", worker,
		"--signal", "wss://signal.example:8443/v1/ws",
		"--cert-pin", "sha256:abcd",
		"--token-file", token,
		"--host-log", hostLog,
		"--redact",
	})
	if err != nil {
		t.Fatalf("parseServiceRunOptions: %v", err)
	}
	if o.hostLog != hostLog {
		t.Fatalf("hostLog = %q, want %q", o.hostLog, hostLog)
	}
	if o.serviceName != "LandRemoteTestSvc" {
		t.Fatalf("serviceName = %q", o.serviceName)
	}
	wantJournal := filepath.Join(dir, "sas-policy-journal.json")
	if o.sasJournal != wantJournal {
		t.Fatalf("sasJournal = %q want %q", o.sasJournal, wantJournal)
	}
	wantArgs := []string{
		"host-daemon",
		"--state-dir", dir,
		"--signal", "wss://signal.example:8443/v1/ws",
		"--cert-pin", "sha256:abcd",
		"--token-file", token,
		"--host-log", hostLog,
		"--redact",
	}
	if !slices.Equal(o.workerArgs(), wantArgs) {
		t.Fatalf("workerArgs = %v want %v", o.workerArgs(), wantArgs)
	}

	if _, err := parseServiceRunOptions([]string{"--service-name", "   "}); err == nil {
		t.Fatal("accepted empty service name")
	}
	o.sasPipe = "service-pipe"
	withPipe := append(append([]string{}, wantArgs[:3]...), append([]string{"--sas-pipe", o.sasPipe}, wantArgs[3:]...)...)
	if got := o.workerArgs(); !slices.Equal(got, withPipe) {
		t.Fatalf("worker args with SAS = %v, want %v", got, withPipe)
	}
	if _, err := parseServiceRunOptions([]string{"extra-positional"}); err == nil {
		t.Fatal("accepted unexpected positional argument")
	}
}

func TestServiceInstallResolvesPathsAndBuildsRunArguments(t *testing.T) {
	args := []string{"--service-name", "Custom", "--state-dir", "device state", "--worker", "bin/worker.exe",
		"--sas-journal", "state/recovery.json", "--token-file", "secret/token.txt", "--signal", "wss://signal.example/ws",
		"--cert-pin", "sha256:abcd", "--host-log", "logs/host log.txt", "--allow-temp-sas", "--redact", "--start-type", "auto", "--start"}
	o, err := parseServiceInstallOptions(args)
	if err != nil || !o.automatic || !o.start {
		t.Fatalf("install options = %+v, %v", o, err)
	}
	abs := func(p string) string {
		t.Helper()
		path, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	want := []string{"service-run", "--service-name", "Custom", "--state-dir", abs("device state"), "--worker", abs("bin/worker.exe"),
		"--sas-journal", abs("state/recovery.json"), "--allow-temp-sas", "--signal", "wss://signal.example/ws",
		"--cert-pin", "sha256:abcd", "--token-file", abs("secret/token.txt"), "--host-log", abs("logs/host log.txt"), "--redact"}
	if got := o.serviceArgs(); !slices.Equal(got, want) {
		t.Fatalf("SCM run arguments = %v, want %v", got, want)
	}
	if parsed, err := parseServiceRunOptions(want[1:]); err != nil || parsed != o.serviceRunOptions {
		t.Fatalf("installed arguments failed to round trip: %+v, %v", parsed, err)
	}

	dir := t.TempDir()
	o, err = parseServiceInstallOptions([]string{"--state-dir", dir})
	exe, exeErr := os.Executable()
	if err != nil || exeErr != nil || o.start || o.automatic || o.serviceName != defaultServiceName ||
		o.worker != exe || o.hostLog != "" || o.sasJournal != filepath.Join(dir, "sas-policy-journal.json") {
		t.Fatalf("default options = %+v, %v, %v", o, err, exeErr)
	}
	for _, args := range [][]string{{"--start-type", "automatic"}, {"--service-name", "  "}, {"unexpected"}} {
		if _, err := parseServiceInstallOptions(args); err == nil {
			t.Errorf("accepted invalid service-install arguments %q", args)
		}
	}
}
