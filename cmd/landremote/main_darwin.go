package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	ossignal "os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"landremote/internal/assist"
	"landremote/internal/peerstate"
	rv "landremote/internal/rendezvous"
)

// Only the app's inherited descriptors carry the viewer protocol. There is
// no public listener, desktop bridge, update command or inbound session.
type inheritedViewer struct{ net.Conn }

func (v inheritedViewer) Accept() (net.Conn, error) { return v.Conn, nil }
func (v inheritedViewer) Addr() net.Addr            { return v.LocalAddr() }
func (v inheritedViewer) Close() error              { return nil }

// An assist session never exposes paired media settings, even to a
// modified GUI. The shared assistViewer also enforces host revocation.
func (s qtViewerSession) allowMacInput(k qtFrameType) bool {
	switch k {
	case qtPresent2, qtConfigAck, qtClearInput, qtKeyframeRequest, qtCloseSession:
		return true
	case qtMsgSetMediaPrefs:
		return !s.Ephemeral
	case qtKey, qtPointer:
		return !s.ReadOnly
	}
	return false
}

// Both launch modes use the same inherited Viewer Pipe v2.
func (p *qtViewerPipe) serveMac(ctx context.Context, stop context.CancelFunc, app net.Conn, caps qtDecodeCapsMsg, input io.Reader, output io.Writer) error {
	s := p.snapshot() // Advertise v2 before processing Hello.
	go p.serve(stop)
	hello := qtHelloMsg{Version: 2, Token: s.Token, DecodeCaps: &caps, MediaControls: !s.Ephemeral, AppliedMedia: true}
	if writeQtFrame(app, qtJSON(qtHello, hello)) != nil {
		return errors.New("pipe")
	}
	select {
	case <-p.ready:
	case <-ctx.Done():
		return errors.New("pipe")
	}
	go func() {
		defer stop()
		for {
			f, err := readQtFrame(input, s.allowMacInput)
			if err != nil || writeQtFrame(app, f) != nil {
				return
			}
		}
	}()
	go func() { defer stop(); io.Copy(output, app) }()
	return nil
}

func viewerSignalProfiles(peer string) rv.ProfileConfig {
	p, _, ok := builtinDefaultSignalProfile()
	if !ok {
		return rv.ProfileConfig{}
	}
	// This in-memory direct route only uses discovered endpoints. Keeping it
	// as the default makes WaitConnected independent of server availability.
	// Subscribe to the server only for the selected, already paired host.
	lan := rv.SignalProfile{ID: "lan", Mode: rv.ModeDirectEndpoint}
	return rv.ProfileConfig{
		Version:          1,
		DefaultProfileID: lan.ID,
		Profiles:         []rv.SignalProfile{lan, p},
		PeerPolicies:     map[string]rv.PeerConnectPolicy{peer: {BoundProfileID: p.ID}},
	}
}

func startViewerRoutes(ctx context.Context, id *rv.Identity, store *localPeerStore, peer string) (signalClient, *directSignalClient, error) {
	profiles := viewerSignalProfiles(peer)
	if len(profiles.Profiles) != 0 {
		// startRoutes binds the built-in token to its exact destination and
		// starts the server asynchronously. The viewer owns LAN discovery.
		r := runtimeSignal{ClientConfig: rv.ClientConfig{Identity: id}, profiles: profiles}
		if client, err := r.startRoutes(ctx, store, false, false); err == nil {
			if multi, ok := client.(*multiSignalClient); ok {
				return multi, multi.directSignalClient, nil
			}
			client.Close()
		}
	}
	direct, err := newDirectSignalClient(ctx, id, store, rv.ProfileConfig{}, nil)
	return direct, direct, err
}

func waitViewerDiscovery(ctx context.Context, changes, presence <-chan struct{}, online func() bool) error {
	initial := time.NewTimer(14 * time.Second)
	defer initial.Stop()
	for presence == nil || !online() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changes:
			return nil
		case <-presence:
		case <-initial.C:
			return errors.New("discovery")
		}
	}
	return nil
}

// Keep the transport alive and probe even while the status connection is
// healthy. Direct endpoints are hints, never a substitute for authentication.
func startViewerDiscovery(c *directSignalClient, rec rv.PeerRecord) <-chan struct{} {
	found := make(chan struct{}, 1)
	service := rv.NewLANDiscoveryService(c.id, func() ([]rv.PeerRecord, error) {
		current, _, err := c.store.CheckAllowed(rec.DeviceID)
		if err != nil {
			return nil, err
		}
		if !samePair(rec, current) {
			return nil, rv.ErrPeerRevoked
		}
		return []rv.PeerRecord{current}, nil
	})
	service.AllowAddr = lanAddressFilter(rv.SignalProfile{})
	service.OnDiscovered = func(id string, addr netip.AddrPort) {
		if id != rec.DeviceID || !addr.IsValid() || addr.Port() == 0 {
			return
		}
		old := c.hint(id)
		c.UpdateLANHint(id, addr)
		if old != addr && c.hint(id) == addr {
			pulse(found)
		}
	}
	// Leaving Online unset keeps the upstream 20 s refresh below the 90 s TTL.
	c.runLAN(service, rv.SignalProfile{}, nil)
	// A first probe may be lost while either NIC is rejoining multicast.
	// Retry before the initial 14 s budget and after a lost status channel.
	c.workers.Go(func() {
		retry := time.NewTicker(4 * time.Second)
		defer retry.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-retry.C:
				if !c.PeerOnline(rec.DeviceID) || !c.hint(rec.DeviceID).IsValid() {
					service.ProbeNow()
				}
			}
		}
	})
	return found
}

func sampleLANPeer(ip netip.Addr) (endpoint, error) {
	if !ip.IsValid() {
		return endpoint{}, errDirectDial
	}
	s, err := networkInventory()
	if err != nil {
		return endpoint{}, err
	}
	candidates, err := (profileDialPolicy{direct: true}).bindings(s, netip.Addr{}, ip)
	if err != nil {
		return endpoint{}, err
	}
	for _, b := range candidates {
		if b.VerifyPeer(ip) == nil {
			return endpoint{Interface: b.Interface, IP: b.Source, Index: int(b.IfIndex), PrefixLen: b.PrefixLen}, nil
		}
	}
	return endpoint{}, ErrEgressUnverified
}

// Serialized across watcher and negotiation. Withdraw the previous route
// even when only the host's DHCP address or listening port changed.
type lanSampler struct {
	mu       sync.Mutex
	last     netip.AddrPort
	hint     func() netip.AddrPort
	resolve  func(netip.Addr) (endpoint, error)
	refresh  func()
	fallback endpointSampler
}

func (s *lanSampler) sample(ctx context.Context) (endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return endpoint{}, ctx.Err()
	}
	addr := s.hint()
	changed := s.last.IsValid() && s.last != addr
	s.last = addr
	if changed {
		s.refresh()
		return endpoint{}, errDirectDial
	}
	ep, err := s.resolve(addr.Addr())
	if err != nil {
		if s.fallback != nil {
			return s.fallback(ctx)
		}
		s.refresh()
		return endpoint{}, errDirectDial
	}
	return ep, nil
}

// A host on another subnet need not have a multicast hint. Use the same
// approved local media candidates as a server-backed desktop session.
func viewerServerSampler(profile rv.SignalProfile) endpointSampler {
	return func(ctx context.Context) (endpoint, error) {
		if err := ctx.Err(); err != nil {
			return endpoint{}, err
		}
		rows, err := adapterCandidates()
		if err != nil {
			return endpoint{}, err
		}
		return approvedEndpoint(profile, rows, netip.Addr{})
	}
}

type connectBudget struct {
	mu      sync.Mutex
	timer   *time.Timer
	expired bool
}

func (b *connectBudget) arm(d time.Duration, stop func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil || b.expired {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(d, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if timer == b.timer {
			b.expired = true
			stop()
		}
	})
	b.timer = timer
}
func (b *connectBudget) clear() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	return b.expired
}

// A verified connection can still deliver no usable video. Keep the original
// deadline across retries until the viewer presents a new frame.
func (b *connectBudget) bind(pipe *qtViewerPipe, cfg *PairedVideoControllerConfig, stop, reconnect func()) {
	pipe.onPresented = func(epoch uint64) {
		// Teardown can race the callback after presentation releases pipe.mu.
		pipe.mu.Lock()
		defer pipe.mu.Unlock()
		if pipe.epoch == epoch && pipe.state.Phase == "connected" && !pipe.detached {
			b.clear()
		}
	}
	cfg.OnTearDown = func(reason string) {
		switch reason {
		case "ip_changed", "link_lost", "rtp_timeout", "format_rejected":
			b.arm(35*time.Second, stop)
			reconnect()
		}
	}
}

func viewerSession(ctx context.Context, dir, peer string, readOnly bool, rate uint32, codec string) error {
	id, err := rv.LoadExistingIdentity(dir)
	if err != nil {
		return errors.New("identity")
	}
	store := openPeerStore(dir)
	rec, _, err := store.CheckAllowed(peer)
	if errors.Is(err, peerstate.ErrStateUnavailable) {
		return errors.New("state_busy")
	}
	if err != nil || rec.Role != rv.RoleHost || rec.DeviceID != peer {
		return errors.New("unpaired")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, direct, err := startViewerRoutes(ctx, id, store, peer)
	if err != nil {
		return errors.New("signal")
	}
	defer client.Close()
	changes := startViewerDiscovery(direct, rec)
	refresh := func() { pulse(direct.rebind); direct.lan.ProbeNow() }
	sampler := lanSampler{hint: func() netip.AddrPort { return direct.hint(peer) }, resolve: sampleLANPeer, refresh: refresh}
	var presence <-chan struct{}
	if p := direct.signalProfile(peer); p.Mode == rv.ModeSignalServer {
		sampler.fallback = viewerServerSampler(p)
		presence = direct.PresenceChanged()
		client.Watch(peer)
	}
	// Only this outgoing viewer is subscribed. Drain auxiliary event queues
	// so long-running discovery cannot block delivery of session messages.
	mux := newSignalRouter(ctx, client)
	go mux.Run(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-mux.status.Incoming():
			case <-mux.status.Events():
			case <-mux.host.Incoming():
			case <-mux.host.Events():
			}
		}
	}()
	route, release, err := mux.openViewer(ctx, peer)
	if err != nil {
		return errors.New("signal")
	}
	defer release()
	token, err := rv.RandomHex(32)
	if err != nil {
		return errors.New("token")
	}
	local, app := net.Pipe()
	defer app.Close()
	pipe := newQtViewerPipe(inheritedViewer{local}, qtViewerSession{Token: token, DeviceID: peer, DeviceName: rec.Label, ReadOnly: readOnly, State: "connecting"})
	quality, err := setupLANQuality(pipe, rate)
	if err != nil {
		return err
	}
	caps := macVideoOffer(pipe, quality, codec)
	// Keep authenticated signaling alive until RunPairedVideoController sends its signed BYE.
	viewCtx, stopView := context.WithCancel(ctx)
	defer stopView()
	defer pipe.finish("local_close")
	if err := pipe.serveMac(viewCtx, stopView, app, caps, os.Stdin, os.Stdout); err != nil {
		return err
	}
	var budget connectBudget
	defer budget.clear()
	budget.arm(30*time.Second, stopView)
	if err := waitViewerDiscovery(viewCtx, changes, presence, func() bool { return client.PeerOnline(peer) }); err != nil {
		if viewCtx.Err() != nil {
			return nil
		}
		return err
	}
	cfg := PairedVideoControllerConfig{BindMedia: quality.bind, Identity: id, Store: store, PeerID: peer, Client: route,
		DisableAudio: true, Visible: true, CaptureKeyboard: !readOnly, ReadOnly: readOnly, Redact: true,
		DisplayConfig: defaultPeerDisplayConfig(), SampleEndpoint: sampler.sample, OSNotify: changes, PollInterval: 2 * time.Second,
	}
	budget.bind(pipe, &cfg, stopView, func() {
		refresh()
		// A dead TCP connection may still be cached. The next signed offer
		// must use the latest LAN hint and the current v0.3.1 dial policy.
		direct.mu.Lock()
		var old []*rv.DirectConn
		for k, dc := range direct.conns {
			if k.peer == peer {
				old = append(old, dc)
			}
		}
		direct.mu.Unlock()
		for _, dc := range old {
			dc.Close()
		}
	})
	pipe.configure(&cfg, dir)
	telemetry := cfg.OnVideoMetrics
	cfg.OnVideoMetrics = func(bytes, drops int64, rtt float64) {
		telemetry(bytes, drops, rtt)
		quality.observe(bytes, drops, rtt)
	}
	err = RunPairedVideoController(viewCtx, cfg)
	if budget.clear() {
		return errors.New("reconnect_timeout")
	}
	if err != nil && viewCtx.Err() == nil {

		var end hostVideoEnd
		if errors.As(err, &end) {
			return errors.New(string(end))
		}
		return errors.New("session")
	}
	return nil
}

var (
	errMacAssistInvalid = errors.New("assist_invalid")
	errMacAssistConfig  = errors.New("assist_config")
)

type macAssistRequest struct {
	Code    string `json:"code"`
	Address string `json:"address"`
	Pin     string `json:"pin"`
}

// One bounded JSON line precedes binary frames. Keep using this reader
// for the frames, since the initial read may have buffered some of them.
func readMacAssistRequest(input *bufio.Reader) (macAssistRequest, error) {
	line, err := input.ReadSlice('\n')
	if err != nil || len(line) > 4096 {
		return macAssistRequest{}, errMacAssistInvalid
	}
	defer clear(line)
	var q macAssistRequest
	if _, err := qtFields(line, "code", "address", "pin"); err != nil || decodeQtJSON(line, &q) != nil {
		return macAssistRequest{}, errMacAssistInvalid
	}
	q.Code, err = assist.NormalizeCode(q.Code)
	if err != nil {
		return macAssistRequest{}, errMacAssistInvalid
	}
	return q, nil
}

func macAssistSignal(q macAssistRequest, target string) (assistSignal, error) {
	address, pin := strings.TrimSpace(q.Address), strings.TrimSpace(q.Pin)
	if address == "" {
		p, _, ok := builtinDefaultSignalProfile()
		if !ok || pin != "" {
			return assistSignal{}, errMacAssistConfig
		}
		address, pin = p.URL, p.CertPinSHA256
	}
	origin, endpoint, err := assist.CanonicalOrigin(address)
	if err != nil {
		return assistSignal{}, errMacAssistConfig
	}
	if pin != "" {
		if _, err := rv.NormalizePin(pin); err != nil {
			return assistSignal{}, errMacAssistConfig
		}
	}
	// The assist directory uses its own authentication. Neither a built-in
	// nor a paired enrollment token belongs in this handshake.
	return assistSignal{origin: origin, cfg: rv.AssistDialConfig{
		URL: endpoint, CertPin: pin, Route: assist.RouteKey(origin, target),
		Policy: macAssistDialPolicy(strings.TrimPrefix(origin, "wss://")),
	}}, nil
}

// The UI localizes only fixed tags. Never print errors from the transport,
// the remote description or the credential decoder.
func macAssistFailure(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, rv.ErrAssistRateLimited), errors.Is(err, rv.ErrAssistSlotLocked):
		return errors.New("assist_rate")
	case errors.Is(err, rv.ErrAssistUnavailable):
		return errors.New("assist_unavailable")
	case errors.Is(err, rv.ErrAssistUnsupported):
		return errors.New("assist_unsupported")
	case errors.Is(err, assist.ErrAuthFailed):
		return errors.New("assist_auth")
	default:
		return errors.New("assist_connection")
	}
}

func macAssistSession(parent context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) != 4 || (args[0] != "assist-control" && args[0] != "assist-watch") {
		return errMacAssistInvalid
	}
	target, err := assist.NormalizeID(args[1])
	if err != nil || target != args[1] {
		return errMacAssistInvalid
	}
	// Keep the viewer launch slots consistent, but assistance v1 always
	// uses baseline H.264 and host-selected bitrate.
	rate, err := strconv.ParseUint(args[2], 10, 32)
	if err != nil || args[3] != "h264" {
		return errMacAssistInvalid
	}
	if _, err := lanMedia(uint32(rate)); err != nil {
		return errMacAssistInvalid
	}
	input := bufio.NewReaderSize(stdin, 4096)
	q, err := readMacAssistRequest(input)
	if err != nil {
		return err
	}
	signal, err := macAssistSignal(q, target)
	if err != nil {
		return err
	}
	return runMacAssist(parent, signal, target, q.Code, args[0] == "assist-watch", input, stdout)
}

func runMacAssist(parent context.Context, signal assistSignal, target, code string, readOnly bool, input io.Reader, output io.Writer) error {
	token, err := rv.RandomHex(32)
	if err != nil {
		return errors.New("token")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	local, app := net.Pipe()
	defer app.Close()
	peer := "assist:" + target
	p := newQtViewerPipe(inheritedViewer{local}, qtViewerSession{
		Token: token, DeviceID: peer, DeviceName: "远程协助 · " + assist.FormatID(target),
		ReadOnly: readOnly, Ephemeral: true, State: "connecting",
	})
	// Only the in-memory viewer reservation is needed. Do not open a
	// Windows listener, initialize a host or touch the paired identity.
	viewer := &localViewer{peer: peer, qt: p, readOnly: readOnly, cancel: cancel, done: make(chan struct{})}
	model := &trayModel{ctx: ctx, viewer: viewer}
	v := &assistViewer{model: model, local: viewer, verified: make(chan struct{})}
	defer v.close()
	caps := qtDecodeCapsMsg{Codecs: map[string]qtCodecFormatCaps{"h264": {NV12: true}}, MaxFPS: 60}
	if err := p.serveMac(ctx, cancel, app, caps, input, output); err != nil {
		return err
	}
	a := assistRuntime{model: model}
	return macAssistFailure(a.runHelper(ctx, signal, v, target, code, readOnly))
}

func main() {
	// A closing GUI can break stdout before its close message is consumed.
	// Let the input goroutine stop the viewer and send the signed goodbye.
	broken := make(chan os.Signal, 1)
	ossignal.Notify(broken, syscall.SIGPIPE)
	defer ossignal.Stop(broken)
	if len(os.Args) > 1 && (os.Args[1] == "assist-control" || os.Args[1] == "assist-watch") {
		if err := macAssistSession(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "viewer:", err)
			os.Exit(1)
		}
		return
	}
	if (len(os.Args) < 2 || len(os.Args) > 4) || (os.Args[1] != "watch" && os.Args[1] != "control") {
		os.Exit(2)
	}
	root, e := os.UserConfigDir()
	var peer [64]byte
	if _, err := io.ReadFull(os.Stdin, peer[:]); err != nil || e != nil {
		os.Exit(2)
	}
	rate := uint64(20)
	if len(os.Args) >= 3 {
		var err error
		rate, err = strconv.ParseUint(os.Args[2], 10, 32)
		if err != nil {
			os.Exit(2)
		}
	}
	codec := "h264"
	if len(os.Args) == 4 {
		codec = os.Args[3]
	}
	err := viewerSession(context.Background(), filepath.Join(root, "LandRemote", "Controller"), string(peer[:]), os.Args[1] == "watch", uint32(rate), codec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "viewer:", err)
		os.Exit(1)
	}
}
