package rendezvous

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pairTestID(t *testing.T) *Identity {
	t.Helper()
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type slotOutcome struct {
	result PairResult
	err    error
}

func testPairSlot(t *testing.T, ctx context.Context, id *Identity, ttl time.Duration) (DirectPairControllerConfig, <-chan slotOutcome) {
	t.Helper()
	return testPairSlotWithRole(t, ctx, id, ttl, "")
}

func testPairSlotWithRole(t *testing.T, ctx context.Context, id *Identity, ttl time.Duration, role string) (DirectPairControllerConfig, <-chan slotOutcome) {
	t.Helper()
	ready := make(chan DirectPairControllerConfig, 1)
	done := make(chan slotOutcome, 1)
	ctrl := pairTestID(t)
	go func() {
		res, err := RunDirectPairHost(ctx, DirectPairHostConfig{Identity: id, Role: role, Label: "Host", ListenAddr: "localhost:0", TTL: ttl, OnListening: func(addr net.Addr, code string) {
			ready <- DirectPairControllerConfig{Identity: ctrl, Addr: addr.String(), Code: code, Label: "Controller"}
		}})
		done <- slotOutcome{res, err}
	}()
	select {
	case cfg := <-ready:
		return cfg, done
	case out := <-done:
		t.Fatal(out.err)
	case <-time.After(3 * time.Second):
		t.Fatal("no listener")
	}
	return DirectPairControllerConfig{}, nil
}

func TestDirectPairRequiresMutualBoth(t *testing.T) {
	host := pairTestID(t)
	cfg, done := testPairSlotWithRole(t, t.Context(), host, 0, RoleBoth)
	if result, err := RunDirectPairController(t.Context(), cfg); err == nil || result.Peer.DeviceID != "" {
		t.Fatal("legacy controller paired with a bidirectional host")
	}
	cfg.Role = RoleBoth
	ctrl, err := RunDirectPairController(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := awaitSlot(t, done)
	if got.err != nil || got.result.Peer.Role != RoleBoth || ctrl.Peer.Role != RoleBoth ||
		got.result.SAS != ctrl.SAS || ctrl.SAS != PairSAS(host.Public, cfg.Identity.Public, cfg.Code) {
		t.Fatal("bidirectional pair mismatch", got.err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg, done = testPairSlot(t, ctx, host, 0)
	cfg.Role = RoleBoth
	if result, err := RunDirectPairController(ctx, cfg); err == nil || result.Peer.DeviceID != "" {
		t.Fatal("bidirectional controller paired with a legacy host")
	}
	cancel()
	if got := awaitSlot(t, done); got.err == nil || got.result.Peer.DeviceID != "" {
		t.Fatal("host accepted mismatched controller")
	}
}

func awaitSlot(t *testing.T, done <-chan slotOutcome) slotOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(3 * time.Second):
		t.Fatal("listener did not stop")
	}
	return slotOutcome{}
}

func TestDirectPairSuccess(t *testing.T) {
	host := pairTestID(t)
	cfg, done := testPairSlot(t, t.Context(), host, 0)
	cfg.Code = strings.ToLower(strings.ReplaceAll(cfg.Code, "-", " "))
	ctrl, err := RunDirectPairController(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := awaitSlot(t, done)
	if got.err != nil || got.result.SAS != ctrl.SAS || ctrl.SAS != PairSAS(host.Public, cfg.Identity.Public, cfg.Code) ||
		got.result.Peer.DeviceID != cfg.Identity.DeviceID || got.result.Peer.Role != RoleController || got.result.Peer.Label != cfg.Label ||
		ctrl.Peer.DeviceID != host.DeviceID || ctrl.Peer.Role != RoleHost || ctrl.Peer.Label != "Host" || ctrl.Peer.IsRevoked() {
		t.Fatal("pair mismatch", got.err)
	}
	if _, err := RunDirectPairController(t.Context(), cfg); err == nil {
		t.Fatal("slot reused")
	}
}

func TestDirectPairWrongCodeAndLimit(t *testing.T) {
	cfg, done := testPairSlot(t, t.Context(), pairTestID(t), 0)
	cfg.Code, _ = GeneratePairCode()
	for range directPairAttempts {
		if result, err := RunDirectPairController(t.Context(), cfg); err == nil || result.Peer.DeviceID != "" {
			t.Fatal("accepted bad code")
		}
	}
	out := awaitSlot(t, done)
	if !errors.Is(out.err, ErrDirectPairAttempts) || out.result.Peer.DeviceID != "" {
		t.Fatal(out.err)
	}
}

func TestDirectPairTLS(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "host.crt"), filepath.Join(dir, "host.key")
	pin, err := GenerateSelfSignedCert(cert, key, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := ServerTLSConfig(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ClientTLSConfig(pin, "localhost")
	if err != nil {
		t.Fatal(err)
	}
	host, ctrl := pairTestID(t), pairTestID(t)
	ready := make(chan DirectPairControllerConfig, 1)
	done := make(chan slotOutcome, 1)
	go func() {
		res, err := RunDirectPairHost(t.Context(), DirectPairHostConfig{Identity: host, ListenAddr: "localhost:0", TLSConfig: server,
			OnListening: func(a net.Addr, code string) {
				ready <- DirectPairControllerConfig{Identity: ctrl, Code: code, Addr: a.String(), TLSConfig: client}
			}})
		done <- slotOutcome{res, err}
	}()
	select {
	case cfg := <-ready:
		got, err := RunDirectPairController(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		out := awaitSlot(t, done)
		if out.err != nil || out.result.SAS != got.SAS {
			t.Fatal("TLS pair", out.err)
		}
	case out := <-done:
		t.Fatal(out.err)
	case <-time.After(3 * time.Second):
		t.Fatal("no TLS listener")
	}
}

func TestDirectPairOversizeThenRetry(t *testing.T) {
	cfg, done := testPairSlot(t, t.Context(), pairTestID(t), 0)
	conn, err := net.Dial("tcp", cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Write(binary.BigEndian.AppendUint32(nil, directPairLimit+1)); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("oversized frame was not rejected")
	}
	if _, err = RunDirectPairController(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if out := awaitSlot(t, done); out.err != nil {
		t.Fatal(out.err)
	}
}

func TestDirectPairStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg, done := testPairSlot(t, ctx, pairTestID(t), 0)
	c, err := net.Dial("tcp", cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	if out := awaitSlot(t, done); !errors.Is(out.err, context.Canceled) {
		t.Fatal(out.err)
	}
	_, done = testPairSlot(t, t.Context(), pairTestID(t), 150*time.Millisecond)
	if out := awaitSlot(t, done); !errors.Is(out.err, context.DeadlineExceeded) {
		t.Fatal(out.err)
	}
}

func TestDirectPairTamperedSignature(t *testing.T) {
	host, ctrl := pairTestID(t), pairTestID(t)
	code, _ := GeneratePairCode()
	key, _ := directPairKey(host, code, "")
	a, b := net.Pipe()
	defer b.Close()
	done := make(chan slotOutcome, 1)
	go func() {
		roles, _ := rolesForPair(true, RoleHost)
		res, err := exchangePair(t.Context(), a, host, "", code, key, roles)
		done <- slotOutcome{res, err}
	}()
	nonce, _ := RandomHex(32)
	local := pairHello{ctrl.DeviceID, ctrl.Public, RoleController, "", nonce}
	var remote pairHello
	if writeDirectFrame(b, directPairLimit, local) != nil || readDirectFrame(b, directPairLimit, &remote) != nil {
		t.Fatal("hello")
	}
	data := pairTranscript(remote, local, RoleController)
	proof := pairProof{directPairMAC(key, data), ed25519.Sign(ctrl.Private, data)}
	proof.Signature[0] ^= 1
	if err := writeDirectFrame(b, directPairLimit, proof); err != nil {
		t.Fatal(err)
	}
	if out := awaitSlot(t, done); !errors.Is(out.err, ErrBadSignature) || out.result.Peer.DeviceID != "" {
		t.Fatal(out.err)
	}
}
