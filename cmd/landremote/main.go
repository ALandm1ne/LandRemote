package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	ossignal "os/signal"
	"slices"
	"strings"
	"time"

	"landremote/internal/winaudio"
	"landremote/internal/winmedia"
)

const sessionTimeout = 30 * time.Second

const videoSourceHelp = "desktop (primary display), picker (choose a target), or pattern (synthetic)"

var errVideoSource = errors.New("source must be desktop, picker or pattern")
var errControlSource = errors.New("desktop control requires --source desktop or picker")

func isDisplaySource(source string) bool { return source == "desktop" || source == "picker" }

func parseLAN(s string) (netip.Addr, error) {
	ip, e := netip.ParseAddr(s)
	if e != nil || !privateIPv4(ip) {
		return netip.Addr{}, errors.New("candidate: expected a private IPv4 address")
	}
	return ip, nil
}
func adapter(ctx context.Context, want netip.Addr) (endpoint, error) {
	rows, e := physical(ctx)
	if e != nil {
		return endpoint{}, e
	}
	return choose(rows, want)
}
func selftest(parent context.Context, peer *sshPeer, ep endpoint) (result, error) {
	ctx, stop := context.WithTimeout(parent, sessionTimeout)
	defer stop()
	session, e := peer.startCommand(ctx, ep.IP, "controller")
	if e != nil {
		return result{}, fmt.Errorf("signaling start: %w", e)
	}
	res, e := runPeer(ctx, session.Signaling, false, ep, peer.ip)
	if e != nil {
		stop()
	}
	status := session.Finish()
	if e != nil {
		return result{}, e
	}
	if status != nil {
		return result{}, fmt.Errorf("controller exit: %w", status)
	}
	return res, nil
}
func cli(ctx context.Context, args []string) error {
	return cliWithPolicy(ctx, args, "")
}
func cliWithPolicy(ctx context.Context, args []string, policy pairPolicy) error {
	// The Windows SCM bootstrap preserves the original invocation before
	// rewriting argv to service-run. Recheck it here, including CLI calls
	// made without main. A disappearing installation never enables discovery.
	if managedServiceEntry != nil {
		args = startupArgs
	}
	probe, dispatch := probeInvocation(args)
	startMode := DetectManagedMode(probe)
	if startMode != Standalone {
		if dispatch == nil {
			return errManagedUnavailable
		}
		return dispatch(ctx, startMode, args, os.Stdout)
	}
	if managedServiceEntry != nil {
		return errManagedUnavailable
	}
	if defaultGUIMode && (len(args) == 0 || strings.HasPrefix(args[0], "-")) {
		return residentCommand(ctx, "app", args, policy, os.Stdout)
	}
	if len(args) == 0 {
		return errors.New("usage: landremote selftest [--retry-on-disconnect] | preview [--duration 5s] | picker-check | stream [--source desktop|picker|pattern] [--control | --control-sim] [--peer-ip IP] [--local-ip IP] [--redact] | view | peer-policy [--status | [--allow | --revoke] [--allow-login | --revoke-login]] | signal-config | pair | peers | paired-host | paired-connect | host | watch | resident | paired-stream | paired-view | paired-display-config | host-daemon | paired-status | display-observe | diag export | diag upload | checkpoint-cleanup --directory DIR [--interactive] | desktop-bridge | service-run | service-install | service-start | service-stop | service-restart | service-uninstall | service-status | service-wait-ready | app")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "host-audio-control":
		if len(args) != 1 {
			return errHostAudioDenied
		}
		return hostAudioControl(ctx, os.Stdin, os.Stdout, standaloneAudioControl)
	case "checkpoint-cleanup":
		return checkpointCleanupCommand(ctx, args[1:], os.Stdin, os.Stdout)
	case "update-config-downgrade":
		f.SetOutput(io.Discard)
		to := f.String("to", "", "target schema")
		dir := f.String("state-dir", "", "state directory")
		if f.Parse(args[1:]) != nil || *to != "3" || f.NArg() != 0 {
			return errors.New("usage: landremote update-config-downgrade --to 3 [--state-dir DIR]")
		}
		state, err := resolveDefaultStateDir(*dir)
		if err != nil {
			return errUpdateConfig
		}
		return downgradeUpdateConfig(ctx, state)
	case "diag":
		return diagCommand(ctx, args[1:], os.Stdout)
	case "clipboard-agent":
		return clipboardAgentCommand(ctx, args[1:])
	case "service-run":
		return serviceRunCommand(ctx, args[1:], os.Stdout)
	case "service-install":
		return serviceInstallCommand(args[1:])
	case "service-start":
		return serviceStartCommand(args[1:])
	case "service-restart":
		// Keep recovery in a single elevated process so cancelling a second
		// consent dialog cannot leave the service stopped.
		if err := serviceStopCommand(args[1:]); err != nil {
			return err
		}
		return serviceStartCommand(args[1:])
	case "service-stop":
		return serviceStopCommand(args[1:])
	case "service-uninstall":
		return serviceUninstallCommand(args[1:], os.Stdout)
	case "service-wait-ready":
		return serviceWaitReadyCommand(ctx, args[1:])
	case "service-status":
		return serviceStatusCommand(args[1:], os.Stdout)
	case "uninstall-cleanup":
		return uninstallCleanupCommand(ctx, args[1:], os.Stderr)
	case "display-observe":
		return displayObserveCommand(ctx, args[1:], os.Stdout)
	case "resident":
		return residentCommand(ctx, "resident", args[1:], policy, os.Stdout)
	case "app", "host-daemon", "paired-status", "desktop-bridge":
		return residentCommand(ctx, args[0], args[1:], policy, os.Stdout)
	case "peer-policy":
		return peerPolicyCommand(policy, args[1:], os.Stdout)
	case "signal-config":
		return signalConfigCommand(args[1:], os.Stdout)
	case "pair":
		return pairCommand(ctx, args[1:], os.Stdout)
	case "peers":
		return peersCommand(args[1:], os.Stdout)
	case "paired-host":
		return pairedHostCommand(ctx, args[1:], os.Stdout)
	case "paired-connect":
		return pairedConnectCommand(ctx, args[1:], os.Stdout)
	case "host", "paired-stream":
		// Only this explicit first argument can request a local, single-run
		// prompt. Never infer a choice from prefs or parse flag values as one.
		if len(args) > 1 && args[1] == "--share-default-audio" {
			args = append([]string{args[0]}, args[2:]...)
			noAudio := slices.ContainsFunc(args[1:], func(arg string) bool {
				name, _, _ := strings.Cut(arg, "=")
				return name == "--no-audio" || name == "-no-audio"
			})
			if !noAudio && winaudio.Available {
				if finish, err := confirmRunAudio(ctx); err == nil {
					defer finish()
				}
			}
		}
		return pairedStreamCommand(ctx, args[1:], policy, os.Stderr)
	case "paired-display-config":
		return pairedDisplayConfigCommand(args[1:], os.Stdout)
	case "watch", "paired-view":
		return pairedViewCommand(ctx, args[1:], os.Stderr)
	case "view":
		if _, err := loadSSHConfig(); err != nil {
			return err
		}
		fallthrough
	case "preview", "picker-check", "video-bridge":
		if e := requireMedia(); e != nil {
			return e
		}
	case "selftest", "controller", "stream":
	default:
		return errors.New("unknown command")
	}
	if args[0] == "picker-check" {
		if len(args) != 1 {
			return errors.New("usage: landremote picker-check")
		}
		return winmedia.CheckPicker(ctx, printVideo)
	}
	if args[0] == "view" {
		rate := f.String("bitrate", "auto", "auto or 1..500 Mbps")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return errors.New("usage: landremote view [--bitrate auto|Mbps]")
		}
		bps, err := winmedia.ParseBitrate(*rate)
		if err != nil {
			return err
		}
		return interactiveView(ctx, bps)
	}
	if args[0] == "preview" {
		d := f.Duration("duration", 0, "stop after this much visible playback (0: until closed)")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		if f.NArg() != 0 || *d < 0 {
			return errors.New("invalid preview arguments")
		}
		return localPreview(ctx, *d)
	}
	if policy == "" {
		policy = defaultPolicy
	}
	target := f.String("peer-ip", "", "current peer IPv4 for this run")
	local := f.String("local-ip", "", "physical IPv4 to bind when ambiguous")
	redact := f.Bool("redact", false, "omit endpoints in status")
	var source, mode string
	var live, sim bool
	if args[0] == "video-bridge" {
		f.StringVar(&mode, "control-mode", "", "verified session mode")
	}
	var retryOnce bool
	if args[0] == "selftest" {
		f.BoolVar(&retryOnce, "retry-on-disconnect", false, "retry a verified data-path disconnect once, rechecking address and identity")
	}
	if args[0] == "stream" {
		f.BoolVar(&live, "control", false, "ordinary desktop control")
		f.BoolVar(&sim, "control-sim", false, "desktop control with memory device only")
		f.StringVar(&source, "source", "desktop", videoSourceHelp)
	}
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if args[0] == "stream" && !isDisplaySource(source) && source != "pattern" {
		return errVideoSource
	}
	if args[0] == "stream" {
		if live && sim {
			return errors.New("choose either --control or --control-sim")
		}
		if live || sim {
			if !isDisplaySource(source) {
				return errControlSource
			}
			if err := policy.check(); err != nil {
				return err
			}
			if live {
				mode = "desktop"
			} else {
				mode = "sim"
			}
		}
	}
	var cfg sshConfig
	if args[0] == "stream" || args[0] == "selftest" {
		var err error
		cfg, err = loadSSHConfig()
		if err != nil {
			return err
		}
		if args[0] == "stream" {
			if err := requireMedia(); err != nil {
				return err
			}
		}
	}
	if !validControlMode(mode) {
		return errControlMode
	}
	var want netip.Addr
	var e error
	if *local != "" {
		want, e = parseLAN(*local)
		if e != nil {
			return e
		}
	}
	if args[0] == "controller" || args[0] == "video-bridge" {
		if !want.IsValid() || *target == "" {
			return errors.New("controller endpoints required")
		}
		ip, err := parseLAN(*target)
		if err != nil {
			return err
		}
		if ip == want {
			return errors.New("candidate: peer address is local")
		}
		if args[0] == "video-bridge" {
			return bridge(ctx, videoEndpoints{Local: want, Peer: ip, ControlMode: mode}, os.Stdin, os.Stdout)
		}
		ctx, stop := context.WithTimeout(ctx, sessionTimeout)
		defer stop()
		ep, err := adapter(ctx, want)
		if err != nil {
			return err
		}
		_, err = runPeer(ctx, newWire(ctx, os.Stdin, os.Stdout), true, ep, ip)
		return err
	}
	ep, e := adapter(ctx, want)
	if e != nil {
		return e
	}
	start := func(ctx context.Context, peer *sshPeer) error {
		if args[0] == "stream" {
			return startStream(ctx, peer, ep, source, mode, policy, *redact)
		}
		res, err := selftest(ctx, peer, ep)
		if err != nil {
			return err
		}
		printSelftest(res, *redact)
		return nil
	}
	bootstrap := controllerBootstrap{
		address: manualControllerAddress(*target, os.Stdin, os.Stderr),
		prepare: cfg.sshPreparation(ep, start),
	}
	return bootstrap.run(ctx, ep.IP, retryOnce, os.Stderr)
}

func printSelftest(res result, redact bool) {
	if !redact {
		for _, r := range []struct {
			name string
			o    observation
		}{{"host", res.Host}, {"controller", res.Controller}} {
			fmt.Printf("%s: %s | %s -> %s | UDP4 host/host\n", r.name, r.o.Interface, r.o.Local, r.o.Remote)
		}
	}
	fmt.Println(res.redacted())
}
func cliMain() {
	ctx, stop := ossignal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if e := cli(ctx, os.Args[1:]); e != nil {
		var coded interface{ ExitCode() int }
		if errors.As(e, &coded) && coded.ExitCode() != 0 {
			os.Exit(coded.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "FAIL:", e)
		os.Exit(1)
	}
}
