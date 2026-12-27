package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"landremote/internal/input"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

func signalConfigCommand(args []string, out io.Writer) error {
	f := flag.NewFlagSet("signal-config", flag.ContinueOnError)
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	wsURL := f.String("url", "", "rendezvous WSS URL (e.g. wss://<host>:8443/v1/ws)")
	certPin := f.String("cert-pin", "", "server TLS leaf certificate SHA-256 pin (sha256:...)")
	tokenFile := f.String("token-file", "", "path to file containing signaling enrollment token")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote signal-config [--url wss://...] [--cert-pin sha256:...] [--token-file path]")
	}
	cfg, err := rendezvous.LoadSignalConfig(*stateDir)
	if err != nil {
		return err
	}
	changed := false
	if *wsURL != "" {
		cfg.URL = strings.TrimSpace(*wsURL)
		changed = true
	}
	if *certPin != "" {
		if _, err := rendezvous.NormalizePin(*certPin); err != nil {
			return err
		}
		cfg.CertPin = strings.TrimSpace(*certPin)
		changed = true
	}
	if *tokenFile != "" {
		cfg.TokenFile, err = filepath.Abs(strings.TrimSpace(*tokenFile))
		if err != nil {
			return err
		}
		changed = true
	}
	if changed {
		if err := rendezvous.SaveSignalConfig(*stateDir, cfg); err != nil {
			return err
		}
	}
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "device-id: %s\n", id.DeviceID)
	fmt.Fprintf(out, "signal-url-set: %v\n", cfg.URL != "")
	fmt.Fprintf(out, "cert-pin-set: %v\n", cfg.CertPin != "")
	fmt.Fprintf(out, "token-file-set: %v\n", cfg.TokenFile != "")
	return nil
}

func pairCommand(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("pair", flag.ContinueOnError)
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	role := f.String("role", "", "local device role: host or controller")
	code := f.String("code", "", "one-time pairing code (generated automatically for host if omitted)")
	label := f.String("label", "", "optional local device label")
	wsURL := f.String("signal", "", "rendezvous WSS URL")
	certPin := f.String("cert-pin", "", "server TLS SHA-256 pin")
	tokenFile := f.String("token-file", "", "enrollment token file path")
	bindSignalAliases(f, wsURL, certPin, tokenFile)
	ttl := f.Duration("ttl", 120*time.Second, "pairing slot timeout")
	listen := f.String("direct-listen", "", "direct host TCP listen address (host:port or :0)")
	addr := f.String("direct-addr", "", "direct controller destination (host:port)")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || (*role != rendezvous.RoleHost && *role != rendezvous.RoleController) {
		return errors.New("usage: landremote pair --role host|controller [--code XXXX-XXXX-XXXX-XXXX] [--signal wss://... | --direct-listen host:port | --direct-addr host:port] [--cert-pin sha256:...]")
	}
	direct := *listen != "" || *addr != ""
	var cfg rendezvous.ClientConfig
	if direct {
		if (*listen != "" && *role != rendezvous.RoleHost) || (*addr != "" && *role != rendezvous.RoleController) ||
			*wsURL != "" || *certPin != "" || *tokenFile != "" || *ttl <= 0 {
			return errors.New("use --direct-listen for host or --direct-addr for controller without signaling flags")
		}
	} else {
		var err error
		cfg.URL, cfg.CertPin, cfg.Token, err = resolveSignalSettings(*stateDir, *wsURL, *certPin, *tokenFile)
		if err != nil {
			return err
		}
		if cfg.URL == "" {
			return errors.New("configure a signaling server or use --direct-listen / --direct-addr")
		}
	}
	release, err := standaloneLease(*stateDir)
	if err != nil {
		return err
	}
	defer release()
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	store := openPeerStore(*stateDir)
	pairCode := strings.TrimSpace(*code)
	if *role == rendezvous.RoleHost && pairCode == "" {
		pairCode, err = rendezvous.GeneratePairCode()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Pairing code (one-time, valid %s): %s\n", *ttl, pairCode)
		if !direct {
			fmt.Fprintln(out, "Run on controller: landremote pair --role controller --code <CODE>")
		}
	}
	if pairCode == "" {
		return errors.New("controller pairing requires --code")
	}

	pctx, cancel := context.WithTimeout(ctx, *ttl)
	defer cancel()
	cfg.Identity = id
	var res rendezvous.PairResult
	if *listen != "" {
		res, err = rendezvous.RunDirectPairHost(pctx, rendezvous.DirectPairHostConfig{Identity: id, ListenAddr: *listen, Code: pairCode, Label: *label, TTL: *ttl,
			OnListening: func(a net.Addr, _ string) {
				fmt.Fprintf(out, "Listening on %s. Run on controller: landremote pair --role controller --direct-addr <HOST:PORT> --code <CODE>\n", a)
			}})
	} else if *addr != "" {
		res, err = rendezvous.RunDirectPairController(pctx, rendezvous.DirectPairControllerConfig{Identity: id, Addr: *addr, Code: pairCode, Label: *label})
	} else if *role == rendezvous.RoleHost {
		res, err = rendezvous.RunPairHost(pctx, cfg, pairCode, *label, *ttl)
	} else {
		res, err = rendezvous.RunPairController(pctx, cfg, pairCode, *label)
	}
	if err != nil {
		return err
	}
	if err := store.Upsert(res.Peer); err != nil {
		return err
	}
	fmt.Fprintf(out, "PAIRED peer=%s role=%s sas=%s\n", rendezvous.ShortID(res.Peer.DeviceID), res.Peer.Role, res.SAS)
	fmt.Fprintf(out, "full-peer-id: %s\n", res.Peer.DeviceID)
	return nil
}

func peersCommand(args []string, out io.Writer) error {
	f := flag.NewFlagSet("peers", flag.ContinueOnError)
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	revokeID := f.String("revoke", "", "revoke a paired peer by ID or prefix")
	allowID := f.String("allow", "", "re-allow a revoked paired peer by ID or prefix")
	removeID := f.String("remove", "", "delete a paired peer record by ID or prefix")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote peers [--revoke <id> | --allow <id> | --remove <id>]")
	}
	actions := 0
	if *revokeID != "" {
		actions++
	}
	if *allowID != "" {
		actions++
	}
	if *removeID != "" {
		actions++
	}
	if actions > 1 {
		return errors.New("choose at most one of --revoke, --allow, or --remove")
	}
	store := openPeerStore(*stateDir)
	switch {
	case *revokeID != "":
		rec, err := store.SetRevoked(*revokeID, true, 0)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "peer %s policy: revoked\n", rendezvous.ShortID(rec.DeviceID))
		return nil
	case *allowID != "":
		rec, err := store.SetRevoked(*allowID, false, 0)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "peer %s policy: allowed\n", rendezvous.ShortID(rec.DeviceID))
		return nil
	case *removeID != "":
		rec, err := store.Remove(*removeID)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "peer %s removed\n", rendezvous.ShortID(rec.DeviceID))
		return nil
	}
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "local-device: %s\n", id.DeviceID)
	peers, err := store.List()
	if err != nil {
		return err
	}
	if len(peers) == 0 {
		fmt.Fprintln(out, "paired peers: (none)")
		return nil
	}
	for _, p := range peers {
		state := "allowed"
		if p.IsRevoked() {
			state = "revoked"
		}
		fmt.Fprintf(out, "peer %s role=%s policy=%s label=%q\n", p.DeviceID, p.Role, state, p.Label)
	}
	return nil
}

func makeEndpointSampler(want netip.Addr) func(context.Context) (endpoint, error) {
	return func(ctx context.Context) (endpoint, error) {
		if rows, err := physicalFast(); err == nil && len(rows) > 0 {
			if ep, err := choose(rows, want); err == nil {
				return ep, nil
			}
		}
		return adapter(ctx, want)
	}
}

func pairedLocalAddress(raw string, opts residentOptions) (netip.Addr, error) {
	if raw == "" {
		return netip.Addr{}, nil
	}
	ip, err := netip.ParseAddr(raw)
	if err != nil || opts.signal != "" || privateIPv4(ip) {
		return parseLAN(raw)
	}
	profiles, err := rendezvous.NewProfileStore(opts.dir).Load()
	if err != nil {
		return netip.Addr{}, errSignalConfig
	}
	if ip.IsGlobalUnicast() && ip.Zone() == "" && !ip.Is4In6() {
		for _, p := range profiles.Profiles {
			if extendedCandidates(p) {
				return ip, nil
			}
		}
	}
	return parseLAN(raw)
}

// Keep the transport alive until the session flushes its signed BYE.
func startPairedSignal(o residentOptions, id *rendezvous.Identity, store *localPeerStore, peer string, want netip.Addr) (signalClient, error) {
	plan, err := o.resolveRuntime(id)
	if err != nil {
		return nil, err
	}
	if peer != "" && want.IsValid() && !extendedCandidates(peerProfile(plan.profiles, peer)) && !privateIPv4(want) {
		return nil, errors.New("candidate: expected a private IPv4 address")
	}
	return plan.start(context.Background(), store, peer == "")
}

func pairedHostCommand(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("paired-host", flag.ContinueOnError)
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	wsURL := f.String("signal", "", "rendezvous WSS URL")
	certPin := f.String("cert-pin", "", "server TLS SHA-256 pin")
	tokenFile := f.String("token-file", "", "enrollment token file path")
	bindSignalAliases(f, wsURL, certPin, tokenFile)
	var direct directOptions
	direct.bind(f)
	local := f.String("local-ip", "", "approved local address to bind")
	redact := f.Bool("redact", false, "omit IP addresses in output")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote paired-host [--signal wss://...] [--cert-pin sha256:...] [--local-ip IP] [--redact]")
	}
	opts := residentOptions{dir: *stateDir, signal: *wsURL, pin: *certPin, tokenFile: *tokenFile, direct: direct}
	want, err := pairedLocalAddress(*local, opts)
	if err != nil {
		return err
	}

	release, err := standaloneLease(*stateDir)
	if err != nil {
		return err
	}
	defer release()
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	store := openPeerStore(*stateDir)
	client, err := startPairedSignal(opts, id, store, "", want)
	if err != nil {
		return err
	}
	defer client.Close()
	fmt.Fprintf(out, "paired-host device=%s waiting for paired controller...\n", rendezvous.ShortID(id.DeviceID))
	return RunPairedHost(ctx, PairedHostConfig{
		Identity:       id,
		Store:          store,
		Client:         client,
		SampleEndpoint: makeEndpointSampler(want),
		LocalIP:        want,
		Redact:         *redact,
		Out:            out,
	})
}

func pairedConnectCommand(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("paired-connect", flag.ContinueOnError)
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	peerArg := f.String("peer", "", "paired host device ID or unique prefix (optional if only one host is paired)")
	wsURL := f.String("signal", "", "rendezvous WSS URL")
	certPin := f.String("cert-pin", "", "server TLS SHA-256 pin")
	tokenFile := f.String("token-file", "", "enrollment token file path")
	bindSignalAliases(f, wsURL, certPin, tokenFile)
	var direct directOptions
	direct.bind(f)
	local := f.String("local-ip", "", "approved local address to bind")
	redact := f.Bool("redact", false, "omit IP addresses in output")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote paired-connect [--peer <id>] [--signal wss://...] [--cert-pin sha256:...] [--local-ip IP] [--redact]")
	}
	opts := residentOptions{dir: *stateDir, signal: *wsURL, pin: *certPin, tokenFile: *tokenFile, direct: direct}
	want, err := pairedLocalAddress(*local, opts)
	if err != nil {
		return err
	}

	release, err := standaloneLease(*stateDir)
	if err != nil {
		return err
	}
	defer release()
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	store := openPeerStore(*stateDir)
	var targetPeer rendezvous.PeerRecord
	if strings.TrimSpace(*peerArg) != "" {
		targetPeer, err = store.Get(*peerArg)
		if err != nil {
			return err
		}
	} else {
		peers, err := store.List()
		if err != nil {
			return err
		}
		var hosts []rendezvous.PeerRecord
		for _, p := range peers {
			if p.Role == rendezvous.RoleHost && !p.IsRevoked() {
				hosts = append(hosts, p)
			}
		}
		if len(hosts) != 1 {
			return errors.New("specify --peer <device_id> (found zero or multiple paired hosts)")
		}
		targetPeer = hosts[0]
	}

	client, err := startPairedSignal(opts, id, store, targetPeer.DeviceID, want)
	if err != nil {
		return err
	}
	defer client.Close()

	osNotify := make(chan struct{}, 4)
	cancelOS, _ := watchOSIPChanges(ctx, func() {
		select {
		case osNotify <- struct{}{}:
		default:
		}
	})
	defer cancelOS()

	fmt.Fprintf(out, "paired-connect device=%s target=%s (auto-reconnect on IP change enabled; Ctrl+C to stop)\n", rendezvous.ShortID(id.DeviceID), rendezvous.ShortID(targetPeer.DeviceID))
	return RunPairedController(ctx, PairedControllerConfig{
		Identity:       id,
		Store:          store,
		PeerID:         targetPeer.DeviceID,
		Client:         client,
		SampleEndpoint: makeEndpointSampler(want),
		LocalIP:        want,
		OSNotify:       osNotify,
		Redact:         *redact,
		Out:            out,
	})
}

func resolveSinglePairedHost(store *localPeerStore, peerArg string) (rendezvous.PeerRecord, error) {
	if strings.TrimSpace(peerArg) != "" {
		return store.Get(peerArg)
	}
	peers, err := store.List()
	if err != nil {
		return rendezvous.PeerRecord{}, err
	}
	var hosts []rendezvous.PeerRecord
	for _, p := range peers {
		if p.Role == rendezvous.RoleHost && !p.IsRevoked() {
			hosts = append(hosts, p)
		}
	}
	if len(hosts) != 1 {
		return rendezvous.PeerRecord{}, errors.New("specify --peer <device_id> (found zero or multiple paired hosts)")
	}
	return hosts[0], nil
}

func pairedStreamMode(f *flag.FlagSet, source string, readOnly, sim bool) (string, error) {
	explicit := map[string]bool{}
	f.Visit(func(flag *flag.Flag) { explicit[flag.Name] = true })
	switch {
	case !isDisplaySource(source) && source != "pattern":
		return "", errVideoSource
	case explicit["read-only"] && (explicit["control"] || explicit["control-sim"]):
		return "", errors.New("choose either --read-only or a control mode")
	case explicit["control"] && explicit["control-sim"]:
		return "", errors.New("choose either --control or --control-sim")
	case source == "pattern" && (explicit["control"] || explicit["control-sim"]):
		return "", errControlSource
	case source == "pattern" || readOnly:
		return "", nil
	case sim:
		return "sim", nil
	default:
		return "desktop", nil
	}
}

func pairedStreamCommand(ctx context.Context, args []string, policy pairPolicy, out io.Writer) error {
	f := flag.NewFlagSet("paired-stream", flag.ContinueOnError)
	noAudio := f.Bool("no-audio", false, "disable loopback audio streaming")
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	source := f.String("source", "desktop", videoSourceHelp)
	f.Bool("control", false, "ordinary desktop control (default for desktop and picker)")
	readOnly := f.Bool("read-only", false, "share without granting control")
	sim := f.Bool("control-sim", false, "desktop control with memory device only")
	wsURL := f.String("signal", "", "rendezvous WSS URL")
	certPin := f.String("cert-pin", "", "server TLS SHA-256 pin")
	tokenFile := f.String("token-file", "", "enrollment token file path")
	bindSignalAliases(f, wsURL, certPin, tokenFile)
	var direct directOptions
	direct.bind(f)
	local := f.String("local-ip", "", "approved local address to bind")
	redact := f.Bool("redact", false, "omit IP addresses in output")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote paired-stream [--no-audio] [--source desktop|picker|pattern] [--read-only | --control | --control-sim] [--signal wss://...] [--cert-pin sha256:...] [--local-ip IP] [--redact]")
	}
	if policy == "" {
		policy = policyForStateDir(*stateDir)
	}
	mode, err := pairedStreamMode(f, *source, *readOnly, *sim)
	if err != nil {
		return err
	}
	if mode != "" {
		if err := policy.check(); err != nil {
			return err
		}
	}
	opts := residentOptions{dir: *stateDir, signal: *wsURL, pin: *certPin, tokenFile: *tokenFile, direct: direct}
	want, err := pairedLocalAddress(*local, opts)
	if err != nil {
		return err
	}
	if err := requireMedia(); err != nil {
		return err
	}

	release, err := standaloneLease(*stateDir)
	if err != nil {
		return err
	}
	defer release()
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	store := openPeerStore(*stateDir)
	client, err := startPairedSignal(opts, id, store, "", want)
	if err != nil {
		return err
	}
	defer client.Close()

	cfg := PairedVideoHostConfig{Sharing: nativeSharing(),
		AudioPolicy:     newHostAudioPolicy(),
		DisableAudio:    *noAudio,
		Identity:        id,
		Store:           store,
		Client:          client,
		SampleEndpoint:  makeEndpointSampler(want),
		LocalIP:         want,
		Source:          *source,
		ControlMode:     mode,
		Policy:          policy,
		Redact:          *redact,
		ExitOnPeerClose: true,
		Out:             out,
	}
	if mode == "desktop" && isDisplaySource(*source) {
		cfg.LiveDevice = func() input.Device { return wininput.NewSendInput() }
	}
	if mode == "desktop" && *source == "desktop" {
		cfg.Display = windisplay.NewManager(store.displayJournal().Path)
	}
	modeLabel := mode
	if modeLabel == "" {
		modeLabel = "read-only"
	}
	fmt.Fprintf(out, "paired-stream source=%s mode=%s waiting for paired controller...\n", *source, modeLabel)
	return RunPairedVideoHost(ctx, cfg)
}

// The managed CLI cannot supply a path, transport, enrollment secret or
// alternate state directory. The authenticated manager selects the route.
func managedPairedView(ctx context.Context, m *managedBackend, args []string, out io.Writer) error {
	f := flag.NewFlagSet("paired-view", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	host := f.String("peer", "", "paired host device ID")
	readOnly := f.Bool("read-only", false, "connect without remote control")
	noAudio := f.Bool("no-audio", false, "disable remote audio")
	mute := f.Bool("mute", false, "start with remote audio muted")
	rate := f.String("bitrate", "auto", "auto or 1..500 Mbps")
	if f.Parse(args) != nil || f.NArg() != 0 || !cacheHex(*host, 64) {
		return errors.New("usage: landremote paired-view --peer <device-id> [--read-only] [--no-audio] [--mute] [--bitrate auto|Mbps]")
	}
	bitrate, err := winmedia.ParseBitrate(*rate)
	if err != nil {
		return err
	}
	if err = requireMedia(); err != nil {
		return err
	}
	if _, err = m.observe(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	release, err := m.acquireViewerLease(ctx, *host, *readOnly)
	if err != nil {
		return err
	}
	defer release()
	client, end, err := m.openSignal(ctx, *host, cancel)
	if err != nil {
		return err
	}
	defer end()
	route := client.(*managedSignalRoute)
	playback := newAudioControl(nil)
	playback.setMuted(*mute)
	return RunPairedVideoController(ctx, PairedVideoControllerConfig{
		Identity: &rendezvous.Identity{DeviceID: route.self}, Peers: m, Client: route, Signaling: route, PeerID: *host,
		Bitrate: bitrate, ReadOnly: *readOnly, DisableAudio: *noAudio, playback: playback, DisplayConfig: defaultPeerDisplayConfig(),
		SampleEndpoint: residentEndpoint, CaptureKeyboard: true, Visible: true, Redact: true, Out: out,
	})
}

func pairedViewCommand(ctx context.Context, args []string, out io.Writer) error {
	if !standaloneDomain() {
		return errManagedUnavailable
	}
	f := flag.NewFlagSet("paired-view", flag.ContinueOnError)
	readOnly := f.Bool("read-only", false, "connect without remote control")
	list := f.Bool("display-list", false, "list host resolutions, refresh rates and DPI scales")
	displayFlags := registerDisplayFlags(f, "display-")
	noAudio := f.Bool("no-audio", false, "disable remote audio")
	mute := f.Bool("mute", false, "start with remote audio muted")
	rate := f.String("bitrate", "auto", "auto or 1..500 Mbps")
	stateDir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	peerArg := f.String("peer", "", "paired host device ID or unique prefix (optional if only one host is paired)")
	wsURL := f.String("signal", "", "rendezvous WSS URL")
	certPin := f.String("cert-pin", "", "server TLS SHA-256 pin")
	tokenFile := f.String("token-file", "", "enrollment token file path")
	bindSignalAliases(f, wsURL, certPin, tokenFile)
	var direct directOptions
	direct.bind(f)
	local := f.String("local-ip", "", "approved local address to bind")
	redact := f.Bool("redact", false, "omit IP addresses in output")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote paired-view [--read-only] [--display-res keep|follow|WxH] [--display-refresh auto|Hz] [--display-scale keep|follow|recommended|PERCENT] [--display-list] [--no-audio] [--mute] [--bitrate auto|Mbps] [--peer <id>] [--signal wss://...] [--cert-pin sha256:...] [--local-ip IP] [--redact]")
	}
	bitrate, err := winmedia.ParseBitrate(*rate)
	if err != nil {
		return err
	}
	if err := requireMedia(); err != nil {
		return err
	}
	opts := residentOptions{dir: *stateDir, signal: *wsURL, pin: *certPin, tokenFile: *tokenFile, direct: direct}
	want, err := pairedLocalAddress(*local, opts)
	if err != nil {
		return err
	}

	release, err := standaloneLease(*stateDir)
	if err != nil {
		return err
	}
	defer release()
	releaseSession, err := acquireSessionLease(*stateDir)
	if err != nil {
		return err
	}
	defer releaseSession()
	id, err := rendezvous.LoadOrCreateIdentity(*stateDir)
	if err != nil {
		return err
	}
	store := openPeerStore(*stateDir)
	targetPeer, err := resolveSinglePairedHost(store, *peerArg)
	if err != nil {
		return err
	}
	displayCfg, err := loadPeerDisplayConfig(*stateDir, targetPeer.DeviceID)
	if err != nil {
		return err
	}
	displayCfg, err = displayFlags.apply(displayCfg)
	if err != nil {
		return err
	}
	client, err := startPairedSignal(opts, id, store, targetPeer.DeviceID, want)
	if err != nil {
		return err
	}
	defer client.Close()

	osNotify := make(chan struct{}, 4)
	cancelOS, _ := watchOSIPChanges(ctx, func() {
		select {
		case osNotify <- struct{}{}:
		default:
		}
	})
	defer cancelOS()

	fmt.Fprintln(out, "paired-view (auto-reconnect on IP change enabled; Ctrl+Alt+F toggles fullscreen; close viewer window or Ctrl+C to stop)")
	playback := newAudioControl(nil)
	playback.setMuted(*mute)
	return RunPairedVideoController(ctx, PairedVideoControllerConfig{Sharing: nativeSharing(),
		ReadOnly: *readOnly, DisplayConfig: displayCfg, DisplayList: *list,
		Bitrate: bitrate, CaptureKeyboard: true, DisableAudio: *noAudio, playback: playback,
		Identity:       id,
		Store:          store,
		PeerID:         targetPeer.DeviceID,
		Client:         client,
		SampleEndpoint: makeEndpointSampler(want),
		LocalIP:        want,
		OSNotify:       osNotify,
		Visible:        true,
		Redact:         *redact,
		Out:            out,
	})
}

type displayFlags struct {
	res, refresh, scale *string
	prefix              string
	flags               *flag.FlagSet
}

func registerDisplayFlags(f *flag.FlagSet, prefix string) displayFlags {
	return displayFlags{res: f.String(prefix+"res", "", "keep, follow, or WxH"), refresh: f.String(prefix+"refresh", "", "auto or Hz"),
		scale: f.String(prefix+"scale", "", "keep, follow, recommended, or Windows scale percent"), flags: f, prefix: prefix}
}
func (d displayFlags) apply(c peerDisplayConfig) (peerDisplayConfig, error) {
	var err error
	d.flags.Visit(func(f *flag.Flag) {
		if err != nil {
			return
		}
		switch f.Name {
		case d.prefix + "res":
			c.ResolutionMode, c.CustomWidth, c.CustomHeight, err = parseDisplayResFlag(*d.res)
		case d.prefix + "refresh":
			c.RefreshHz, err = parseDisplayRefreshFlag(*d.refresh)
		case d.prefix + "scale":
			c.DPIMode, c.CustomDPIPercent, err = parseDisplayScaleFlag(*d.scale)
			if d.prefix == "display-" {
				c.DPIByResolution = nil
			}
		}
	})
	if err == nil {
		err = c.validate()
	}
	return c, err
}
func pairedDisplayConfigCommand(args []string, out io.Writer) error {
	f := flag.NewFlagSet("paired-display-config", flag.ContinueOnError)
	dir := f.String("state-dir", rendezvous.DefaultStateDir, "local state directory")
	peer := f.String("peer", "", "paired host device ID or unique prefix")
	f.Bool("show", false, "show the current configuration")
	reset := f.Bool("reset", false, "remove the saved configuration")
	opts := registerDisplayFlags(f, "")
	var entries []string
	f.Func("scale-for", "WxH=PERCENT or WxH=clear (repeatable)", func(s string) error { entries = append(entries, s); return nil })
	var restore *bool
	f.Func("restore-on-disconnect", "true or false", func(s string) error {
		b, err := strconv.ParseBool(s)
		if err == nil {
			restore = &b
		}
		return err
	})
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected paired-display-config arguments")
	}
	changing := false
	f.Visit(func(v *flag.Flag) {
		switch v.Name {
		case "res", "refresh", "scale", "scale-for", "restore-on-disconnect":
			changing = true
		}
	})
	if *reset && changing {
		return errors.New("--reset conflicts with display setters")
	}
	rec, err := resolveSinglePairedHost(openPeerStore(*dir), *peer)
	if err != nil {
		return err
	}
	var c peerDisplayConfig
	switch {
	case *reset:
		err = resetPeerDisplayConfig(*dir, rec.DeviceID)
		c = defaultPeerDisplayConfig()
	case changing:
		c, err = updateDisplayPrefs(*dir, rec.DeviceID, func(c peerDisplayConfig) (peerDisplayConfig, error) {
			for _, v := range entries {
				key, p, err := parseScaleForFlag(v)
				if err != nil {
					return c, err
				}
				if p == 0 {
					delete(c.DPIByResolution, key)
				} else {
					if c.DPIByResolution == nil {
						c.DPIByResolution = make(map[string]uint32)
					}
					c.DPIByResolution[key] = p
					c.DPIMode = "custom"
				}
			}
			if c.DPIMode == "custom" && len(c.DPIByResolution) == 0 && c.CustomDPIPercent == 0 {
				c.DPIMode = "keep"
			}
			if restore != nil {
				c.RestoreOnDisconnect = restore
			}
			return opts.apply(c)
		})
	default:
		c, err = loadPeerDisplayConfig(*dir, rec.DeviceID)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	// Show effective defaults even when their on-disk fields are omitted.
	return enc.Encode(struct {
		peerDisplayConfig
		RefreshHz uint32 `json:"refreshHz"`
		Restore   bool   `json:"restoreOnDisconnect"`
	}{c, c.RefreshHz, c.restoreOnDisconnect()})
}
