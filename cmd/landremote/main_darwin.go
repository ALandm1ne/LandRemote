package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	rv "landremote/internal/rendezvous"
	"net"
	"net/netip"
	"os"
	ossignal "os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Only the app's inherited descriptors carry the viewer protocol. There is
// no public listener, desktop bridge, update command or inbound session.
type inheritedViewer struct{ net.Conn }

func (v inheritedViewer) Accept() (net.Conn, error) { return v.Conn, nil }
func (v inheritedViewer) Addr() net.Addr            { return v.LocalAddr() }
func (v inheritedViewer) Close() error              { return nil }

func discoverHost(ctx context.Context, id *rv.Identity, store *localPeerStore, peer string) (netip.AddrPort, error) {
	var empty netip.AddrPort
	t, err := openProfileLAN(rv.SignalProfile{})
	if err != nil {
		return empty, err
	}
	defer t.Close()
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	service := rv.NewLANDiscoveryService(id, func() ([]rv.PeerRecord, error) {
		r, _, e := store.CheckAllowed(peer)
		if e != nil {
			return nil, e
		}
		return []rv.PeerRecord{r}, nil
	})
	service.AllowAddr = lanAddressFilter(rv.SignalProfile{})
	found := make(chan netip.AddrPort, 1)
	service.OnDiscovered = func(who string, addr netip.AddrPort) {
		if who == peer && addr.Port() != 0 {
			select {
			case found <- addr:
			default:
			}
		}
	}
	stopped := make(chan error, 1)
	go func() { stopped <- service.Run(ctx, t) }()
	tick := time.NewTicker(3200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case addr := <-found:
			return addr, nil
		case <-ctx.Done():
			return empty, ctx.Err()
		case e := <-stopped:
			return empty, e
		case <-tick.C:
			service.ProbeNow()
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
	if err != nil || rec.Role != rv.RoleHost || rec.DeviceID != peer {
		return errors.New("unpaired")
	}
	dst, err := discoverHost(ctx, id, store, peer)
	if err != nil || !dst.IsValid() {
		return errors.New("discovery")
	}
	rows, err := physical(ctx)
	if err != nil {
		return errors.New("network")
	}
	var selected endpoint
	var b EgressBinding
	for _, ep := range rows {
		binding, e := resolveLegacyEgress(ep)
		if e == nil && binding.VerifyPeer(dst.Addr()) == nil {
			selected, b = ep, binding
			break
		}
	}
	if !selected.IP.IsValid() {
		return errors.New("network")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, err := newDirectSignalClient(ctx, id, store, rv.ProfileConfig{}, nil)
	if err != nil {
		return errors.New("signal")
	}
	defer client.Close()
	client.dialer, err = rv.NewDirectDialer(rv.DirectConfig{
		Identity: id, DialPolicy: b, HandshakeTimeout: 4 * time.Second, IOTimeout: 3 * time.Second, ReadTimeout: 24 * time.Hour,
		AuthorizePeer: func(who string) bool {
			r, _, e := store.CheckAllowed(peer)
			return e == nil && who == peer && r.Role == rv.RoleHost && r.DeviceID == peer
		},
	})
	if err != nil {
		return errors.New("signal")
	}
	client.UpdateLANHint(peer, dst)
	mux := newSignalRouter(ctx, client)
	go mux.Run(ctx)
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
	pipe.snapshot() // Advertise Viewer Pipe v2 before processing Hello.
	// Keep authenticated signaling alive until RunPairedVideoController sends its signed BYE.
	viewCtx, stopView := context.WithCancel(ctx)
	defer stopView()
	go pipe.serve(stopView)
	defer pipe.finish("local_close")
	if writeQtFrame(app, qtJSON(qtHello, map[string]any{"version": 2, "token": token, "decodeCaps": caps, "mediaControls": true, "appliedMedia": true})) != nil {
		return errors.New("pipe")
	}
	select {
	case <-pipe.ready:
	case <-viewCtx.Done():
		return errors.New("pipe")
	}
	go func() {
		defer stopView()
		for {
			f, e := readQtFrame(os.Stdin, func(k qtFrameType) bool {
				return k == qtPresent2 || k == qtConfigAck || k == qtClearInput || k == qtKeyframeRequest || k == qtMsgSetMediaPrefs || k == qtCloseSession || (!readOnly && (k == qtKey || k == qtPointer))
			})
			if e != nil || writeQtFrame(app, f) != nil {
				return
			}
		}
	}()
	go func() { defer stopView(); io.Copy(os.Stdout, app) }()
	cfg := PairedVideoControllerConfig{BindMedia: quality.bind, Identity: id, Store: store, PeerID: peer, Client: route, LocalIP: selected.IP,
		DisableAudio: true, Visible: true, CaptureKeyboard: !readOnly, ReadOnly: readOnly, Redact: true,
		DisplayConfig: defaultPeerDisplayConfig(),
		SampleEndpoint: func(context.Context) (endpoint, error) {
			if b.VerifyPeer(dst.Addr()) != nil {
				return endpoint{}, ErrEgressUnverified
			}
			return selected, nil
		},
	}

	pipe.configure(&cfg, dir)
	telemetry := cfg.OnVideoMetrics
	cfg.OnVideoMetrics = func(bytes, drops int64, rtt float64) {
		telemetry(bytes, drops, rtt)
		quality.observe(bytes, drops, rtt)
	}
	err = RunPairedVideoController(viewCtx, cfg)
	if err != nil && viewCtx.Err() == nil {

		var end hostVideoEnd
		if errors.As(err, &end) {
			return errors.New(string(end))
		}
		return errors.New("session")
	}
	return nil
}

func main() {
	// A closing GUI can break stdout before its close message is consumed.
	// Let the input goroutine stop the viewer and send the signed goodbye.
	broken := make(chan os.Signal, 1)
	ossignal.Notify(broken, syscall.SIGPIPE)
	defer ossignal.Stop(broken)
	if (len(os.Args) < 2 || len(os.Args) > 4) || (os.Args[1] != "watch" && os.Args[1] != "control") {
		os.Exit(2)
	}
	root, e := os.UserConfigDir()
	var peer [64]byte
	if _, err := io.ReadFull(os.Stdin, peer[:]); err != nil || e != nil {
		os.Exit(2)
	}
	rate := uint64(40)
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
