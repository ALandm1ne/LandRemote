package rendezvous

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestTLSServer(t *testing.T, srvCfg ServerConfig) (wsURL, pin string, shutdown func()) {
	t.Helper()
	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	pin, err := GenerateSelfSignedCert(certPath, keyPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	tlsCfg, err := ServerTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatalf("ServerTLSConfig: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	srv := NewServer(srvCfg)
	hs := &http.Server{Handler: srv.Handler()}
	go func() { _ = hs.Serve(ln) }()
	return "wss://" + ln.Addr().String() + "/v1/ws", pin, func() {
		_ = hs.Close()
		_ = ln.Close()
	}
}

func TestTLSPinAcceptsAndRejectsMismatch(t *testing.T) {
	wsURL, pin, stop := startTestTLSServer(t, ServerConfig{EnrollmentToken: "tok"})
	defer stop()

	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// Good pin succeeds.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := StartClient(ctx, ClientConfig{
		URL:        wsURL,
		CertPin:    pin,
		Token:      "tok",
		Identity:   id,
		MinBackoff: 20 * time.Millisecond,
		MaxBackoff: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	defer c.Close()
	if err := c.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected with valid pin failed: %v", err)
	}

	// Wrong pin must fail TLS verification.
	badPin := "sha256:" + strings.Repeat("0", 64)
	badCfg, err := ClientTLSConfig(badPin, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DialWS(ctx, wsURL, badCfg, defaultMaxWSMessage); err == nil {
		t.Fatal("expected TLS pin mismatch error, got nil")
	}
}

func TestIdentityAndPeerStoreFailClosed(t *testing.T) {
	dir := t.TempDir()
	id1, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity(1): %v", err)
	}
	id2, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity(2): %v", err)
	}
	if id1.DeviceID != id2.DeviceID {
		t.Fatalf("identity not persisted: %s != %s", id1.DeviceID, id2.DeviceID)
	}

	peer, _ := NewEphemeralIdentity()
	store := NewPeerStore(dir)
	revoked := false
	if err := store.Upsert(PeerRecord{
		DeviceID: peer.DeviceID,
		PubKey:   base64.StdEncoding.EncodeToString(peer.Public),
		Role:     RoleController,
		Label:    "laptop",
		PairedAt: time.Now().Unix(),
		Revoked:  &revoked,
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	if _, _, err := store.CheckAllowed(peer.DeviceID); err != nil {
		t.Fatalf("CheckAllowed: %v", err)
	}
	if _, err := store.SetRevoked(peer.DeviceID[:10], true, 3); err != nil {
		t.Fatalf("SetRevoked: %v", err)
	}
	if _, _, err := store.CheckAllowed(peer.DeviceID); !errors.Is(err, ErrPeerRevoked) {
		t.Fatalf("expected ErrPeerRevoked, got %v", err)
	}

	// Corrupting paired-peers.json must fail closed.
	if err := os.WriteFile(filepath.Join(dir, "paired-peers.json"), []byte(`{"version":1,"peers":{"bad":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CheckAllowed(peer.DeviceID); !errors.Is(err, ErrStoreCorrupt) {
		t.Fatalf("expected ErrStoreCorrupt, got %v", err)
	}
}

func TestEnvelopeSignatureReplayEpochAndTerminal(t *testing.T) {
	ctrl, _ := NewEphemeralIdentity()
	host, _ := NewEphemeralIdentity()
	other, _ := NewEphemeralIdentity()
	now := time.Unix(1760000000, 0)

	env, err := SignEnvelope(ctrl, host.DeviceID, KindOffer, "sess-1", 1, 1, SDPPayload{SDP: "v=0\r\na=fingerprint:sha-256 AA\r\n"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyEnvelope(env, ctrl.Public, ctrl.DeviceID, host.DeviceID, now); err != nil {
		t.Fatalf("VerifyEnvelope valid failed: %v", err)
	}
	// Wrong key (impersonator at old IP) must fail.
	if err := VerifyEnvelope(env, other.Public, ctrl.DeviceID, host.DeviceID, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("expected ErrBadSignature for wrong pubkey, got %v", err)
	}
	// Tampering payload (modifying SDP candidate/DTLS fingerprint in transit) must fail.
	tampered := env
	tampered.Payload = json.RawMessage(`{"sdp":"v=0\r\na=fingerprint:sha-256 BB\r\n"}`)
	if err := VerifyEnvelope(tampered, ctrl.Public, ctrl.DeviceID, host.DeviceID, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("expected ErrBadSignature on tampered SDP, got %v", err)
	}
	// Clock skew > 120s must fail.
	if err := VerifyEnvelope(env, ctrl.Public, ctrl.DeviceID, host.DeviceID, now.Add(121*time.Second)); !errors.Is(err, ErrClockSkew) {
		t.Fatalf("expected ErrClockSkew, got %v", err)
	}

	guard := NewReplayGuard()
	if _, err := guard.AcceptOffer(ctrl.DeviceID, "sess-1", 1, env.Nonce, now); err != nil {
		t.Fatalf("AcceptOffer epoch 1 failed: %v", err)
	}
	// Replay same nonce must fail.
	if _, err := guard.AcceptOffer(ctrl.DeviceID, "sess-1", 2, env.Nonce, now); !errors.Is(err, ErrReplayedNonce) {
		t.Fatalf("expected ErrReplayedNonce, got %v", err)
	}
	// Stale epoch with fresh nonce must fail.
	if cur, err := guard.AcceptOffer(ctrl.DeviceID, "sess-1", 1, "fresh-nonce-111111", now); !errors.Is(err, ErrStaleEpoch) || cur != 1 {
		t.Fatalf("expected ErrStaleEpoch cur=1, got %v cur=%d", err, cur)
	}
	// Higher epoch succeeds.
	if _, err := guard.AcceptOffer(ctrl.DeviceID, "sess-1", 2, "fresh-nonce-222222", now); err != nil {
		t.Fatalf("AcceptOffer epoch 2 failed: %v", err)
	}
	// Once terminal (local_close/revoked), even higher epoch is rejected.
	guard.MarkTerminal(ctrl.DeviceID, "sess-1", 2)
	if _, err := guard.AcceptOffer(ctrl.DeviceID, "sess-1", 3, "fresh-nonce-333333", now); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("expected ErrSessionClosed after terminal, got %v", err)
	}
}

func TestZeroTrustPairingAndMITMRejection(t *testing.T) {
	wsURL, pin, stop := startTestTLSServer(t, ServerConfig{EnrollmentToken: "enroll-1"})
	defer stop()

	hostID, _ := NewEphemeralIdentity()
	ctrlID, _ := NewEphemeralIdentity()
	code, err := GeneratePairCode()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostResCh := make(chan PairResult, 1)
	hostErrCh := make(chan error, 1)
	go func() {
		res, err := RunPairHost(ctx, ClientConfig{URL: wsURL, CertPin: pin, Token: "enroll-1", Identity: hostID}, code, "my-host", 30*time.Second)
		if err != nil {
			hostErrCh <- err
			return
		}
		hostResCh <- res
	}()

	time.Sleep(80 * time.Millisecond)
	ctrlRes, err := RunPairController(ctx, ClientConfig{URL: wsURL, CertPin: pin, Token: "enroll-1", Identity: ctrlID}, code, "my-laptop")
	if err != nil {
		t.Fatalf("RunPairController: %v", err)
	}
	var hostRes PairResult
	select {
	case err := <-hostErrCh:
		t.Fatalf("RunPairHost: %v", err)
	case hostRes = <-hostResCh:
	}

	if hostRes.Peer.DeviceID != ctrlID.DeviceID || ctrlRes.Peer.DeviceID != hostID.DeviceID {
		t.Fatalf("paired device IDs mismatch")
	}
	if hostRes.SAS != ctrlRes.SAS || len(hostRes.SAS) != 6 {
		t.Fatalf("SAS mismatch: host=%q ctrl=%q", hostRes.SAS, ctrlRes.SAS)
	}

	// Simulate an untrusted VPS trying to swap the public key in PairMessage:
	// without the out-of-band code, MAC verification must fail.
	attacker, _ := NewEphemeralIdentity()
	wrongCode, _ := GeneratePairCode()
	forged, err := SignPairMessage(wrongCode, attacker, RoleController, "evil", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPairMessage(code, forged, RoleController, time.Now()); err == nil {
		t.Fatal("expected MITM forged pair message to be rejected")
	}
}

func TestRelayAndReconnectAfterServerRestart(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	pin, err := GenerateSelfSignedCert(certPath, keyPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := ServerTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	wsURL := "wss://" + addr + "/v1/ws"

	srv1 := NewServer(ServerConfig{EnrollmentToken: "t", PingInterval: 200 * time.Millisecond, PongTimeout: 200 * time.Millisecond})
	hs1 := &http.Server{Handler: srv1.Handler()}
	go func() { _ = hs1.Serve(ln) }()

	hostID, _ := NewEphemeralIdentity()
	ctrlID, _ := NewEphemeralIdentity()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	hostCli, err := StartClient(ctx, ClientConfig{
		URL: wsURL, CertPin: pin, Token: "t", Identity: hostID,
		PingInterval: 150 * time.Millisecond, PongTimeout: 150 * time.Millisecond,
		MinBackoff: 30 * time.Millisecond, MaxBackoff: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := StartClient(ctx, ClientConfig{
		URL: wsURL, CertPin: pin, Token: "t", Identity: ctrlID,
		PingInterval: 150 * time.Millisecond, PongTimeout: 150 * time.Millisecond,
		MinBackoff: 30 * time.Millisecond, MaxBackoff: 100 * time.Millisecond,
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
	ctrlCli.Watch(hostID.DeviceID)

	env1, _ := SignEnvelope(ctrlID, hostID.DeviceID, KindOffer, "s1", 1, 1, SDPPayload{SDP: "sdp-1"}, time.Now())
	if err := ctrlCli.SendRelay(hostID.DeviceID, env1); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-hostCli.Incoming():
		if m.Envelope.Epoch != 1 {
			t.Fatalf("unexpected epoch %d", m.Envelope.Epoch)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for first relay")
	}

	// Simulate VPS restart on same port: both clients must auto-reconnect.
	srv1.CloseAll()
	_ = hs1.Close()
	_ = ln.Close()
	time.Sleep(60 * time.Millisecond)

	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("rebind %s: %v", addr, err)
	}
	tlsLn2 := tls.NewListener(ln2, tlsCfg)
	srv2 := NewServer(ServerConfig{EnrollmentToken: "t", PingInterval: 200 * time.Millisecond, PongTimeout: 200 * time.Millisecond})
	hs2 := &http.Server{Handler: srv2.Handler()}
	go func() { _ = hs2.Serve(tlsLn2) }()
	defer hs2.Close()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if srv2.OnlineCount() == 2 && hostCli.Connected() && ctrlCli.Connected() {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if srv2.OnlineCount() != 2 {
		t.Fatalf("expected 2 clients reconnected, got %d", srv2.OnlineCount())
	}

	env2, _ := SignEnvelope(ctrlID, hostID.DeviceID, KindOffer, "s1", 2, 1, SDPPayload{SDP: "sdp-2"}, time.Now())
	if err := ctrlCli.SendRelay(hostID.DeviceID, env2); err != nil {
		t.Fatalf("SendRelay after reconnect: %v", err)
	}
	select {
	case m := <-hostCli.Incoming():
		if m.Envelope.Epoch != 2 {
			t.Fatalf("unexpected epoch after reconnect %d", m.Envelope.Epoch)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for relay after reconnect")
	}
}

func TestOptionalInboundFirewallStatus(t *testing.T) {
	host, _ := NewEphemeralIdentity()
	ctrl, _ := NewEphemeralIdentity()
	now := time.Now()
	p := HostStatusPayload{UpdatedAt: now.Unix()}
	raw, _ := json.Marshal(p)
	if bytes.Contains(raw, []byte("inbound_firewall_ok")) {
		t.Fatal("unknown must be omitted")
	}
	for _, ok := range []bool{false, true} {
		p.InboundFirewallOK = &ok
		s, err := SignHostStatus(host, ctrl.Public, "status", 1, p, now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := OpenHostStatus(ctrl, host.Public, s, now)
		if err != nil || got.InboundFirewallOK == nil || *got.InboundFirewallOK != ok {
			t.Fatalf("firewall status lost: %v", err)
		}
	}
}

func TestSealedHostStatus(t *testing.T) {
	host, _ := NewEphemeralIdentity()
	ctrl, _ := NewEphemeralIdentity()
	other, _ := NewEphemeralIdentity()
	now := time.Now()
	name, _ := RandomHex(12)
	ip := netip.AddrFrom4([4]byte{10, host.Public[1], host.Public[2], host.Public[3]})
	p := HostStatusPayload{Ready: true, LANIP: ip.String(), Hostname: name, UpdatedAt: now.Unix()}
	s, err := SignHostStatus(host, ctrl.Public, "status", 1, p, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s)
	if bytes.Contains(raw, []byte(p.Hostname)) || bytes.Contains(raw, []byte(p.LANIP)) {
		t.Fatal("relay observed plaintext")
	}
	out, err := OpenHostStatus(ctrl, host.Public, s, now)
	if err != nil || out != p {
		t.Fatal("round trip failed", err)
	}
	if _, err = decryptHostStatus(other, s); err == nil {
		t.Fatal("wrong private key decrypted")
	}
	bad := s
	bad.Epoch++
	if _, err = decryptHostStatus(ctrl, bad); err == nil {
		t.Fatal("modified AAD decrypted")
	}
	var box sealedStatus
	_ = json.Unmarshal(s.Payload, &box)
	box.Ciphertext[0] ^= 1
	bad = s
	bad.Payload, _ = json.Marshal(box)
	if _, err = decryptHostStatus(ctrl, bad); err == nil {
		t.Fatal("modified ciphertext decrypted")
	}
	req, err := SignEnvelope(ctrl, host.DeviceID, KindStatusReq, "status", 1, 0, StatusReqPayload{}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		e                 Envelope
		sender, recipient *Identity
	}{{req, ctrl, host}, {s, host, ctrl}} {
		e := test.e
		if err := VerifyEnvelope(e, test.sender.Public, e.From, test.recipient.DeviceID, now); err != nil {
			t.Fatal(err)
		}
		g := NewReplayGuard()
		if g.CheckNonce(e.From, e.SessionID, e.Nonce, now) != nil || g.CheckNonce(e.From, e.SessionID, e.Nonce, now) != ErrReplayedNonce {
			t.Fatal("status replay accepted")
		}
		e.Payload = append(e.Payload, ' ')
		if VerifyEnvelope(e, test.sender.Public, e.From, e.To, now) == nil {
			t.Fatal("tampered payload verified")
		}
	}
}

func TestLivePairCancelReconnectAndRetry(t *testing.T) {
	url, pin, stop := startTestTLSServer(t, ServerConfig{})
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := func() *Client {
		id, _ := NewEphemeralIdentity()
		c, err := StartClient(ctx, ClientConfig{URL: url, CertPin: pin, Identity: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err = c.WaitConnected(ctx); err != nil || !c.CanPair() {
			t.Fatal("not ready", err)
		}
		return c
	}
	h, c := start(), start()
	code, _ := GeneratePairCode()
	type outcome struct {
		res PairResult
		err error
	}
	begin := func(ctx context.Context) <-chan outcome {
		ack := make(chan struct{})
		done := make(chan outcome, 1)
		go func() {
			r, e := h.PairHost(ctx, code, "host", time.Minute, func() { close(ack) })
			done <- outcome{r, e}
		}()
		select {
		case <-ack:
		case result := <-done:
			t.Fatal("early result", result.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, err := h.PairController(ctx, code, "duplicate"); err == nil {
			t.Fatal("accepted concurrent pair")
		}
		return done
	}
	h.mu.Lock()
	original := h.ws
	h.mu.Unlock()
	attempt, abort := context.WithCancel(ctx)
	first := begin(attempt)
	abort()
	if r := <-first; !errors.Is(r.err, context.Canceled) {
		t.Fatal(r.err)
	}
	// Reusing the same code on the same socket proves cancellation released it.
	second := begin(ctx)
	h.mu.Lock()
	same := original == h.ws
	h.mu.Unlock()
	if !same {
		t.Fatal("cancel recycled the connection")
	}
	h.InvalidateNetwork()
	if r := <-second; r.err == nil {
		t.Fatal("pending pair survived disconnect")
	}
	if err := h.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	third := begin(ctx)
	result, err := c.PairController(ctx, code, "controller")
	if err != nil {
		t.Fatal(err)
	}
	host := <-third
	if host.err != nil || host.res.SAS != result.SAS || host.res.Peer.DeviceID != c.cfg.Identity.DeviceID || result.Peer.DeviceID != h.cfg.Identity.DeviceID || !h.CanPair() || !c.CanPair() {
		t.Fatal("live pair", host.err)
	}
	for range 6 {
		if _, err := c.PairController(ctx, code, ""); err == nil || errors.Is(err, ErrPairRateLimited) {
			t.Fatal("failed join", err)
		}
	}
	if _, err := h.PairHost(ctx, code, "", time.Minute, func() { t.Error("published unacknowledged code") }); !errors.Is(err, ErrPairRateLimited) {
		t.Fatal("combined rate limit", err)
	}
}
