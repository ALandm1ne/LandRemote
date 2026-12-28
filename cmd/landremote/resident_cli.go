package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	urlpkg "net/url"
	"os"
	"path/filepath"
	"time"

	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
)

type residentOptions struct {
	// Local management UI or headless daemon lifetime.
	hostControlsAvailable          func() bool
	disableAudio                   bool
	disableInboundHost             bool
	headlessDesktop                bool
	dir                            string
	direct                         directOptions
	policy                         pairPolicy
	signal, pin, tokenFile         string
	stopEvent, sasPipe, hostLog    string
	redact, background, jsonStatus bool
	timeout                        time.Duration
}

func (o *residentOptions) setHostDaemonControls(ctx context.Context, name string) {
	o.headlessDesktop = name == "host-daemon"
	if o.headlessDesktop && o.hostControlsAvailable == nil {
		o.hostControlsAvailable = func() bool { return ctx.Err() == nil }
	}
}

func (o residentOptions) config(id *rendezvous.Identity) (runtimeSignal, error) {
	cfg, e := o.resolveRuntime(id)
	if e == nil && cfg.URL != "" {
		u, err := urlpkg.Parse(cfg.URL)
		if err != nil || u.Scheme != "wss" || u.Host == "" {
			e = errors.New("resident signaling requires a WSS URL")
		}
	}
	return cfg, e
}

// Standalone CLI roles cannot share an existing process router. Refuse to
// displace its authenticated socket or interrupt a live host session.
func standaloneLease(dir string) (func(), error) {
	abs, e := filepath.Abs(dir)
	if e != nil {
		return nil, e
	}
	release, busy, e := residentLock(abs, false)
	if busy {
		return nil, errors.New("this device is already in use; pair or connect from the resident tray")
	}
	return release, e
}

func recoverPendingSuperScreen(stateDir string, log func(string), newManager func(string) superScreenController) {
	mgr := newManager(filepath.Join(stateDir, windisplay.SuperScreenJournalFilename))
	defer mgr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), superScreenTimeout)
	defer cancel()
	result, err := mgr.RecoverPending(ctx)
	if err != nil {
		log("display: Super Screen startup recovery: " + err.Error())
	} else if result.Restored {
		log("display: recovered pending Super Screen topology")
	}
}

func residentCommand(ctx context.Context, name string, args []string, policy pairPolicy, out io.Writer) error {
	var o residentOptions
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.StringVar(&o.dir, "state-dir", "", "device state directory")
	o.direct.bind(f)
	bindSignalAliases(f, &o.signal, &o.pin, &o.tokenFile)
	f.StringVar(&o.signal, "signal", "", "signaling URL")
	f.StringVar(&o.pin, "cert-pin", "", "TLS certificate pin")
	f.StringVar(&o.tokenFile, "token-file", "", "enrollment token file")
	f.BoolVar(&o.redact, "redact", false, "hide LAN addresses")
	if name == "host-daemon" {
		f.BoolVar(&o.disableAudio, "no-audio", false, "disable loopback audio streaming")
		f.StringVar(&o.hostLog, "host-log", "", "append redacted host diagnostics to this file")
		f.StringVar(&o.stopEvent, "stop-event", "", "Windows service stop event name")
		f.StringVar(&o.sasPipe, "sas-pipe", "", "Windows service SAS pipe name")
	}
	if name == "app" {
		f.BoolVar(&o.background, "background", false, "start hidden in tray")
	}
	if name == "paired-status" {
		f.BoolVar(&o.jsonStatus, "json", false, "write a versioned device snapshot instead of text")
		f.DurationVar(&o.timeout, "timeout", 5*time.Second, "presence and signed status deadline")
	}
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || name == "paired-status" && o.timeout <= 0 {
		return errors.New("invalid resident command arguments")
	}
	dir, err := resolveDefaultStateDir(o.dir)
	if err != nil {
		return err
	}
	o.dir = dir
	o.policy = policy
	if o.policy == "" {
		o.policy = policyForStateDir(dir)
	}
	if name == "app" {
		return runTray(ctx, o)
	}
	if name == "desktop-bridge" {
		return runDesktopBridge(ctx, o, os.Stdin, out)
	}
	release, already, err := residentLock(dir, false)
	if err != nil {
		return err
	}
	if already {
		if name == "paired-status" {
			return residentStatusQuery(ctx, o, out)
		}
		return errors.New("host is already running for this state directory")
	}
	defer release()
	startupError := func(err error) error {
		if name == "host-daemon" {
			writeWorkerStartupError(dir, err)
		}
		return err
	}
	if name == "host-daemon" {
		recoverPendingSuperScreen(dir, func(line string) { fmt.Fprintln(out, line) }, func(path string) superScreenController { return windisplay.NewSuperScreenManager(path) })
	}
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		return startupError(err)
	}
	cfg, err := o.config(id)
	if err != nil {
		return startupError(err)
	}
	if name == "paired-status" {
		ctx, cancel := context.WithTimeout(ctx, o.timeout)
		defer cancel()
		c, err := cfg.start(ctx, openPeerStore(dir), false)
		if err != nil {
			return err
		}
		t := newPeerStatusTracker(id, openPeerStore(dir), c)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- t.Run(ctx)
		}()
		err = waitStatus(ctx, t, done, out, o)
		// Finish tracker/store work before releasing this identity's lease.
		cancel()
		c.Close()
		<-done
		return err
	}
	if name == "host-daemon" && o.stopEvent != "" {
		var stopCancel context.CancelFunc
		ctx, stopCancel = context.WithCancel(ctx)
		defer stopCancel()
		releaseStop, err := watchResidentStopEvent(o.stopEvent, stopCancel)
		if err != nil {
			return startupError(err)
		}
		defer releaseStop()
	}
	o.setHostDaemonControls(ctx, name)
	r, err := startResident(ctx, o, cfg)
	if err != nil {
		return startupError(err)
	}
	defer r.close()
	stopStatus, err := serveResidentStatus(ctx, dir, func() *PeerStatusTracker { return r.tracker })
	if err != nil {
		return startupError(err)
	}
	defer stopStatus()
	if o.sasPipe != "" || o.stopEvent != "" {
		stopWorkbench, err := serveWorkerWorkbench(r, dir)
		if err != nil {
			return startupError(err)
		}
		defer stopWorkbench()
	}
	if name == "host-daemon" {
		clearWorkerStartupError(dir)
	}
	fmt.Fprintln(out, "Resident host running; waiting for paired controllers.")
	select {
	case <-ctx.Done():
		return nil
	case <-r.reloadCh:
		return nil
	case <-r.host.done:
		return r.err()
	}
}

func waitStatus(ctx context.Context, t *PeerStatusTracker, done <-chan error, out io.Writer, o residentOptions) error {
	for {
		changed := t.Changed()
		rows, ok := t.Snapshot()
		if ok || ctx.Err() != nil {
			if o.jsonStatus {
				return makeStatusSnapshot(rows, ok).writeResult(out)
			}
			for _, p := range rows {
				fmt.Fprintln(out, peerSummary(p, o.redact))
			}
			if !ok {
				return errStatusIncomplete
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "No paired hosts.")
			}
			return nil
		}
		select {
		case <-ctx.Done():
		case err := <-done:
			if err != nil {
				return err
			}
		case <-changed:
		}
	}
}
