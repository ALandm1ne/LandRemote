package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/rendezvous"
)

func startLocalRendezvous(t *testing.T, token string) (string, string, *rendezvous.Server, func()) {
	t.Helper()
	dir := t.TempDir()
	certPath := filepath.Join(dir, "srv.crt")
	keyPath := filepath.Join(dir, "srv.key")
	pin, err := rendezvous.GenerateSelfSignedCert(certPath, keyPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	tlsCfg, err := rendezvous.ServerTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatalf("ServerTLSConfig: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	srv := rendezvous.NewServer(rendezvous.ServerConfig{
		EnrollmentToken: token,
		PingInterval:    500 * time.Millisecond,
		PongTimeout:     500 * time.Millisecond,
	})
	hs := &http.Server{Handler: srv.Handler()}
	go func() { _ = hs.Serve(ln) }()
	return "wss://" + ln.Addr().String() + "/v1/ws", pin, srv, func() {
		srv.CloseAll()
		_ = hs.Close()
		_ = ln.Close()
	}
}

func loopbackVideoPeerFactory() func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
	return func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(ep.IP.AsSlice())})
		if err != nil {
			return nil, nil, err
		}
		configureUDPBuffers(conn)
		return peerOnBoundSocket(ep, conn, opts...)
	}
}

func loopbackPeerFactory() func(endpoint) (*webrtc.PeerConnection, func(), error) {
	return func(ep endpoint) (*webrtc.PeerConnection, func(), error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(ep.IP.AsSlice())})
		if err != nil {
			return nil, nil, err
		}
		return peerOnBoundSocket(ep, conn)
	}
}

func pairStores(t *testing.T, hostID, ctrlID *rendezvous.Identity) (*localPeerStore, *localPeerStore) {
	t.Helper()
	hostStore := openPeerStore(t.TempDir())
	ctrlStore := openPeerStore(t.TempDir())
	revoked := false
	if err := hostStore.Upsert(rendezvous.PeerRecord{
		DeviceID: ctrlID.DeviceID,
		PubKey:   base64.StdEncoding.EncodeToString(ctrlID.Public),
		Role:     rendezvous.RoleController,
		Label:    "test-laptop",
		PairedAt: time.Now().Unix(),
		Revoked:  &revoked,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ctrlStore.Upsert(rendezvous.PeerRecord{
		DeviceID: hostID.DeviceID,
		PubKey:   base64.StdEncoding.EncodeToString(hostID.Public),
		Role:     rendezvous.RoleHost,
		Label:    "test-host",
		PairedAt: time.Now().Unix(),
		Revoked:  &revoked,
	}); err != nil {
		t.Fatal(err)
	}
	return hostStore, ctrlStore
}

func TestEndpointWatcherDebounce(t *testing.T) {
	epA := endpoint{Interface: "Wi-Fi", IP: netip.MustParseAddr("10.10.1.5"), Index: 5, PrefixLen: 24}
	epB := endpoint{Interface: "Wi-Fi", IP: netip.MustParseAddr("10.10.2.9"), Index: 5, PrefixLen: 24}

	var mu sync.Mutex
	cur := epA
	var sampleErr error
	set := func(ep endpoint, err error) {
		mu.Lock()
		cur = ep
		sampleErr = err
		mu.Unlock()
	}
	sample := func(context.Context) (endpoint, error) {
		mu.Lock()
		defer mu.Unlock()
		return cur, sampleErr
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	notify := make(chan struct{}, 8)
	w := newEndpointWatcher(sample, 80*time.Millisecond, 500*time.Millisecond)
	go w.Run(ctx, epA, notify)

	// Transient flap A -> B -> A within debounce window must NOT emit.
	set(epB, nil)
	notify <- struct{}{}
	time.Sleep(25 * time.Millisecond)
	set(epA, nil)
	notify <- struct{}{}
	select {
	case got := <-w.Changes():
		t.Fatalf("unexpected change during transient flap: %+v", got)
	case <-time.After(140 * time.Millisecond):
	}

	// Temporary error mid-switch, then stable epB across debounce window MUST emit once.
	set(endpoint{}, errors.New("no ip"))
	notify <- struct{}{}
	time.Sleep(20 * time.Millisecond)
	set(epB, nil)
	notify <- struct{}{}

	select {
	case got := <-w.Changes():
		if got.IP != epB.IP {
			t.Fatalf("expected %s, got %s", epB.IP, got.IP)
		}
	case <-time.After(400 * time.Millisecond):
		t.Fatal("expected debounced IP change notification")
	}
}

func TestExtractVerifiedLANPeerPolicy(t *testing.T) {
	local := netip.MustParseAddr("10.20.1.10")
	dtls := "a=fingerprint:sha-256 00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF\r\n"

	valid := "v=0\r\n" + dtls + "a=candidate:1 1 udp 2122260223 10.30.2.55 51234 typ host\r\n"
	got, err := extractVerifiedLANPeer(valid, local, false)
	if err != nil || got != netip.MustParseAddr("10.30.2.55") {
		t.Fatalf("valid LAN SDP failed: ip=%v err=%v", got, err)
	}

	cases := []struct {
		name string
		sdp  string
	}{
		{"missing DTLS fingerprint", "v=0\r\na=candidate:1 1 udp 2122260223 10.30.2.55 51234 typ host\r\n"},
		{"public IP rejected", "v=0\r\n" + dtls + "a=candidate:1 1 udp 2122260223 8.8.8.8 51234 typ host\r\n"},
		{"APIPA rejected", "v=0\r\n" + dtls + "a=candidate:1 1 udp 2122260223 169.254.10.5 51234 typ host\r\n"},
		{"srflx rejected", "v=0\r\n" + dtls + "a=candidate:1 1 udp 1686052607 10.30.2.55 51234 typ srflx raddr 10.30.2.55 rport 51234\r\n"},
		{"TCP rejected", "v=0\r\n" + dtls + "a=candidate:1 1 tcp 1518280447 10.30.2.55 51234 typ host tcptype passive\r\n"},
		{"multiple remote IPs rejected", "v=0\r\n" + dtls + "a=candidate:1 1 udp 2122260223 10.30.2.55 51234 typ host\r\na=candidate:2 1 udp 2122260222 10.30.2.56 51235 typ host\r\n"},
		{"peer equals local rejected", "v=0\r\n" + dtls + "a=candidate:1 1 udp 2122260223 10.20.1.10 51234 typ host\r\n"},
	}
	for _, tc := range cases {
		if ip, err := extractVerifiedLANPeer(tc.sdp, local, false); err == nil {
			t.Fatalf("%s: expected rejection, got ip=%v", tc.name, ip)
		}
	}
}

func TestPairedIPChangeAutoReconnectAndSpoofRejection(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-1")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	attackerID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)

	baseEP := loopEndpoint(t)
	hostEP := baseEP
	ctrlEP1 := baseEP
	ctrlEP2 := endpoint{Interface: baseEP.Interface, IP: netip.MustParseAddr("127.0.0.2"), Index: baseEP.Index, PrefixLen: baseEP.PrefixLen}

	// Verify 127.0.0.2 is bindable on this machine; if not, fall back to same IP with index toggle.
	if probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(ctrlEP2.IP.AsSlice())}); err == nil {
		probe.Close()
	} else {
		ctrlEP2 = endpoint{Interface: baseEP.Interface, IP: baseEP.IP, Index: baseEP.Index + 1, PrefixLen: baseEP.PrefixLen}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	hostCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
		URL: wsURL, CertPin: pin, Token: "tok-1", Identity: hostID,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
		URL: wsURL, CertPin: pin, Token: "tok-1", Identity: ctrlID,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlCli.Close()
	if err := hostCli.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ctrlCli.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}

	var hostTearDowns atomic.Int32
	rejectCh := make(chan string, 16)
	hostVerified := make(chan uint64, 4)

	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedHost(ctx, PairedHostConfig{
			Identity:          hostID,
			Store:             hostStore,
			Client:            hostCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { return hostEP, nil },
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			HeartbeatInterval: 200 * time.Millisecond,
			HeartbeatTimeout:  1200 * time.Millisecond,
			PolicyPoll:        100 * time.Millisecond,
			Out:               io.Discard,
			OnVerified:        func(epoch uint64, _ string, _ result) { hostVerified <- epoch },
			OnTearDown:        func(string) { hostTearDowns.Add(1) },
			OnRejected:        func(r string) { rejectCh <- r },
		})
	}()

	var epMu sync.Mutex
	curCtrlEP := ctrlEP1
	osNotify := make(chan struct{}, 8)
	ctrlConnected := make(chan struct {
		epoch uint64
		res   result
	}, 4)

	ctrlCtx, cancelCtrl := context.WithCancel(ctx)
	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedController(ctrlCtx, PairedControllerConfig{
			Identity:          ctrlID,
			Store:             ctrlStore,
			PeerID:            hostID.DeviceID,
			Client:            ctrlCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { epMu.Lock(); defer epMu.Unlock(); return curCtrlEP, nil },
			OSNotify:          osNotify,
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			DebounceWindow:    60 * time.Millisecond,
			PollInterval:      500 * time.Millisecond,
			HeartbeatInterval: 200 * time.Millisecond,
			HeartbeatTimeout:  1200 * time.Millisecond,
			OfferTimeout:      5 * time.Second,
			RetryBackoff:      80 * time.Millisecond,
			Out:               io.Discard,
			OnConnected: func(epoch uint64, res result) {
				ctrlConnected <- struct {
					epoch uint64
					res   result
				}{epoch, res}
			},
		})
	}()

	// 1. Wait for epoch 1 connection.
	select {
	case c1 := <-ctrlConnected:
		if c1.epoch != 1 || c1.res.Controller.Local.Addr() != ctrlEP1.IP {
			t.Fatalf("unexpected epoch 1 connect: epoch=%d ip=%v", c1.epoch, c1.res.Controller.Local.Addr())
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for epoch 1 connect")
	}
	<-hostVerified

	// 2. Simulate controller IP change (127.0.0.1 -> 127.0.0.2) without manual entry or re-pairing.
	epMu.Lock()
	curCtrlEP = ctrlEP2
	epMu.Unlock()
	osNotify <- struct{}{}

	select {
	case c2 := <-ctrlConnected:
		if c2.epoch != 2 || c2.res.Controller.Local.Addr() != ctrlEP2.IP {
			t.Fatalf("unexpected epoch 2 reconnect: epoch=%d ip=%v", c2.epoch, c2.res.Controller.Local.Addr())
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for epoch 2 auto-reconnect after IP change")
	}
	if ep2 := <-hostVerified; ep2 != 2 {
		t.Fatalf("expected host verified epoch 2, got %d", ep2)
	}
	if hostTearDowns.Load() < 1 {
		t.Fatal("expected fail-closed host teardown before accepting epoch 2")
	}

	// 3. Another device at the old IP (unpaired Ed25519 key) must be silently rejected.
	attCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
		URL: wsURL, CertPin: pin, Token: "tok-1", Identity: attackerID,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer attCli.Close()
	if err := attCli.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	spoofOffer, _ := rendezvous.SignEnvelope(attackerID, hostID.DeviceID, rendezvous.KindOffer, "spoof-sess", 99, 1, rendezvous.SDPPayload{SDP: "v=0"}, time.Now())
	if err := attCli.SendRelay(hostID.DeviceID, spoofOffer); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-rejectCh:
		if reason != "peer_not_allowed" {
			t.Fatalf("expected peer_not_allowed for attacker at old IP, got %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected host to reject attacker offer")
	}
	// Verify attacker receives NO response (no oracle).
	select {
	case m := <-attCli.Incoming():
		t.Fatalf("attacker unexpectedly received reply: %+v", m)
	case <-time.After(150 * time.Millisecond):
	}

	// Cleanly stop controller and verify host finishes cleanly.
	cancelCtrl()
	if err := <-ctrlDone; err != nil {
		t.Fatalf("controller clean stop error: %v", err)
	}
	cancel()
	<-hostDone
}

func TestPairedRevocationStopsAutoReconnect(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-2")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)
	ep := loopEndpoint(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hostCli, _ := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-2", Identity: hostID})
	defer hostCli.Close()
	ctrlCli, _ := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-2", Identity: ctrlID})
	defer ctrlCli.Close()
	_ = hostCli.WaitConnected(ctx)
	_ = ctrlCli.WaitConnected(ctx)

	tearReasonCh := make(chan string, 4)
	go func() {
		_ = RunPairedHost(ctx, PairedHostConfig{
			Identity:          hostID,
			Store:             hostStore,
			Client:            hostCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			HeartbeatInterval: 200 * time.Millisecond,
			HeartbeatTimeout:  1200 * time.Millisecond,
			PolicyPoll:        80 * time.Millisecond,
			Out:               io.Discard,
			OnTearDown:        func(r string) { tearReasonCh <- r },
		})
	}()

	connected := make(chan uint64, 4)
	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedController(ctx, PairedControllerConfig{
			Identity:          ctrlID,
			Store:             ctrlStore,
			PeerID:            hostID.DeviceID,
			Client:            ctrlCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			HeartbeatInterval: 200 * time.Millisecond,
			HeartbeatTimeout:  1200 * time.Millisecond,
			OfferTimeout:      4 * time.Second,
			RetryBackoff:      80 * time.Millisecond,
			Out:               io.Discard,
			OnConnected:       func(epoch uint64, _ result) { connected <- epoch },
		})
	}()

	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial connection")
	}

	// Revoke controller locally on host.
	if _, err := hostStore.SetRevoked(ctrlID.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}

	// Controller MUST exit with terminal revoked error and never reconnect.
	select {
	case err := <-ctrlDone:
		if err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("expected terminal revoked error, got %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("controller did not terminate after host revocation")
	}

	// Host must have invoked fail-closed teardown with local_revoked.
	select {
	case r := <-tearReasonCh:
		if r != "local_revoked" {
			t.Fatalf("expected teardown reason local_revoked, got %q", r)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("expected fail-closed teardown on revocation")
	}
}

func TestPairedWSSDropKeepsMediaAliveAndLocalCloseIsTerminal(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "srv.crt")
	keyPath := filepath.Join(dir, "srv.key")
	pin, err := rendezvous.GenerateSelfSignedCert(certPath, keyPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := rendezvous.ServerTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln1, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	addr := ln1.Addr().String()
	wsURL := "wss://" + addr + "/v1/ws"
	srv1 := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "tok-3", PingInterval: 200 * time.Millisecond, PongTimeout: 200 * time.Millisecond})
	hs1 := &http.Server{Handler: srv1.Handler()}
	go func() { _ = hs1.Serve(ln1) }()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)
	ep := loopEndpoint(t)

	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()

	hostCli, _ := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
		URL: wsURL, CertPin: pin, Token: "tok-3", Identity: hostID,
		PingInterval: 150 * time.Millisecond, PongTimeout: 150 * time.Millisecond,
		MinBackoff: 30 * time.Millisecond, MaxBackoff: 80 * time.Millisecond,
	})
	defer hostCli.Close()
	ctrlCli, _ := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
		URL: wsURL, CertPin: pin, Token: "tok-3", Identity: ctrlID,
		PingInterval: 150 * time.Millisecond, PongTimeout: 150 * time.Millisecond,
		MinBackoff: 30 * time.Millisecond, MaxBackoff: 80 * time.Millisecond,
	})
	defer ctrlCli.Close()
	_ = hostCli.WaitConnected(ctx)
	_ = ctrlCli.WaitConnected(ctx)

	var hostTearDowns atomic.Int32
	hostCtx, cancelHost := context.WithCancel(ctx)
	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedHost(hostCtx, PairedHostConfig{
			Identity:          hostID,
			Store:             hostStore,
			Client:            hostCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			HeartbeatInterval: 150 * time.Millisecond,
			HeartbeatTimeout:  900 * time.Millisecond,
			Out:               io.Discard,
			OnTearDown:        func(string) { hostTearDowns.Add(1) },
		})
	}()

	connected := make(chan uint64, 4)
	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedController(ctx, PairedControllerConfig{
			Identity:          ctrlID,
			Store:             ctrlStore,
			PeerID:            hostID.DeviceID,
			Client:            ctrlCli,
			SampleEndpoint:    func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:           loopbackPeerFactory(),
			AllowLoopback:     true,
			Redact:            true,
			HeartbeatInterval: 150 * time.Millisecond,
			HeartbeatTimeout:  900 * time.Millisecond,
			OfferTimeout:      4 * time.Second,
			RetryBackoff:      80 * time.Millisecond,
			Out:               io.Discard,
			OnConnected:       func(epoch uint64, _ result) { connected <- epoch },
		})
	}()

	select {
	case ep1 := <-connected:
		if ep1 != 1 {
			t.Fatalf("expected epoch 1, got %d", ep1)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for epoch 1")
	}

	// DSH P0-4: Drop WSS server completely; live UDP4 media MUST stay connected (no teardown).
	srv1.CloseAll()
	_ = hs1.Close()
	_ = ln1.Close()
	time.Sleep(450 * time.Millisecond)
	if hostTearDowns.Load() != 0 {
		t.Fatalf("expected UDP4 media to stay alive during WSS outage, teardowns=%d", hostTearDowns.Load())
	}

	// Bring WSS back on the same address and verify clients reconnect signaling.
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	srv2 := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "tok-3", PingInterval: 200 * time.Millisecond, PongTimeout: 200 * time.Millisecond})
	hs2 := &http.Server{Handler: srv2.Handler()}
	go func() { _ = hs2.Serve(tls.NewListener(ln2, tlsCfg)) }()
	defer func() {
		srv2.CloseAll()
		_ = hs2.Close()
		_ = ln2.Close()
	}()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && srv2.OnlineCount() < 2 {
		time.Sleep(30 * time.Millisecond)
	}
	if srv2.OnlineCount() != 2 {
		t.Fatalf("expected both peers to reconnect WSS, online=%d", srv2.OnlineCount())
	}
	if hostTearDowns.Load() != 0 {
		t.Fatalf("UDP4 media unexpectedly tore down across WSS reconnect: %d", hostTearDowns.Load())
	}

	// DSH P0-5: Host local close sends signed BYE(local_close); controller exits without reconnecting.
	cancelHost()
	<-hostDone
	select {
	case err := <-ctrlDone:
		if err == nil || !strings.Contains(err.Error(), rendezvous.ByeLocalClose) {
			t.Fatalf("expected terminal local_close error on controller, got %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("controller did not stop after host BYE(local_close)")
	}
}
