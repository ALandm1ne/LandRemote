package rendezvous

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"landremote/internal/assist"
)

func assistIntegration(t *testing.T) (context.Context, *Server, AssistDialConfig, assist.HandshakeConfig) {
	t.Helper()
	// Exercise the five-attempt slot budget independently of the three-join IP burst.
	s := NewServer(ServerConfig{AssistEnable: true, AssistJoinRatePerMin: 600000})
	server := httptest.NewTLSServer(s.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(s.CloseAll)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	url := "wss://" + server.Listener.Addr().String() + "/v1/ws"
	origin, _, err := assist.CanonicalOrigin(url)
	if err != nil {
		t.Fatal(err)
	}
	auth := assist.HandshakeConfig{Origin: origin, AssistID: "976035642", Code: "ABCD2345"}
	cfg := AssistDialConfig{URL: url, CertPin: CertFingerprint(server.Certificate()), Route: assist.RouteKey(origin, auth.AssistID)}
	return ctx, s, cfg, auth
}

func publishAssist(t *testing.T, ctx context.Context, cfg AssistDialConfig) *AssistHostClient {
	t.Helper()
	host, err := DialAssistHost(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	return host
}

func reserveAssist(t *testing.T, ctx context.Context, cfg AssistDialConfig, host *AssistHostClient) (*AssistAttempt, *AssistHelperClient) {
	t.Helper()
	helper, err := DialAssistHelper(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { helper.Close() })
	a, err := host.AcceptAttempt(ctx)
	if err != nil || a.Attempt() != helper.Attempt() {
		t.Fatalf("reservation mismatch: %v", err)
	}
	return a, helper
}

func TestAssistFiveFailedHandshakesLockAndEvict(t *testing.T) {
	ctx, _, cfg, auth := assistIntegration(t)
	host := publishAssist(t, ctx, cfg)
	for i := 1; i <= 5; i++ {
		a, helper := reserveAssist(t, ctx, cfg, host)
		auth.Attempt = a.Attempt()
		wrong := auth
		wrong.Code = "ABCD2346"
		result := make(chan error, 1)
		go func() {
			_, err := assist.HandshakeHelper(ctx, helper.Conn(), wrong)
			result <- err
		}()
		if _, err := assist.HandshakeHost(ctx, a.Conn(), auth); !errors.Is(err, assist.ErrAuthFailed) {
			t.Fatalf("failure %d, host handshake = %v", i, err)
		}
		var want error
		if i == 5 {
			want = ErrAssistSlotLocked
		}
		if err := a.Release(ctx); !errors.Is(err, want) {
			t.Fatalf("failure %d, release = %v, want %v", i, err, want)
		}
		if err := <-result; err == nil || ctx.Err() != nil {
			t.Fatalf("helper was not disconnected after failure %d: %v", i, err)
		}
	}
	if _, err := host.AcceptAttempt(ctx); !errors.Is(err, ErrAssistSlotLocked) {
		t.Fatalf("accept after lock: %v", err)
	}
	if helper, err := DialAssistHelper(ctx, cfg); helper != nil || !errors.Is(err, ErrAssistUnavailable) {
		t.Fatalf("join after lock: %v", err)
	}
	// The host can republish the same ID after rotating its code.
	publishAssist(t, ctx, cfg)
}

func TestAssistAuthenticatedConsumeExcludesConcurrentHelper(t *testing.T) {
	ctx, _, cfg, auth := assistIntegration(t)
	host := publishAssist(t, ctx, cfg)
	a, helper := reserveAssist(t, ctx, cfg, host)
	auth.Attempt = a.Attempt()
	var clientChannel *assist.Channel
	result := make(chan error, 1)
	go func() {
		var err error
		clientChannel, err = assist.HandshakeHelper(ctx, helper.Conn(), auth)
		result <- err
	}()
	serverChannel, err := assist.HandshakeHost(ctx, a.Conn(), auth)
	if err != nil {
		t.Fatal(err)
	}
	defer serverChannel.Close()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	defer clientChannel.Close()
	if serverChannel.SessionID() != clientChannel.SessionID() {
		t.Fatal("session mismatch")
	}

	go func() {
		second, err := DialAssistHelper(ctx, cfg)
		if second != nil {
			second.Close()
		}
		result <- err
	}()
	if err := a.Consume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := helper.WaitConsumed(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrAssistUnavailable) {
		t.Fatalf("concurrent join: %v", err)
	}
	if _, err := DialAssistHelper(ctx, cfg); !errors.Is(err, ErrAssistUnavailable) {
		t.Fatalf("join after consume: %v", err)
	}

	// The largest offer spans multiple TLS records and WS data messages.
	offer := []byte(`{"sdp":"` + strings.Repeat("a", 49142) + `"}`)
	for _, tc := range []struct {
		from, to *assist.Channel
		typ      byte
		payload  []byte
	}{
		{clientChannel, serverChannel, assist.FrameOffer, offer},
		{serverChannel, clientChannel, assist.FrameAnswer, []byte("v=0\r\n")},
		{serverChannel, clientChannel, assist.FrameControlPolicy, []byte{1}},
	} {
		if err := tc.from.WriteFrame(ctx, tc.typ, tc.payload); err != nil {
			t.Fatal(err)
		}
		f, err := tc.to.ReadFrame(ctx)
		if err != nil || f.Type != tc.typ || !bytes.Equal(f.Payload, tc.payload) {
			t.Fatalf("relay type %d: %v", tc.typ, err)
		}
	}
	// Delay the read until the underlying WSS has closed. A complete final
	// TLS record must survive teardown of the outer transport.
	if err := serverChannel.WriteFrame(ctx, assist.FrameBye, []byte{2}); err != nil {
		t.Fatal(err)
	}
	if err := serverChannel.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-helper.stream.client.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	f, err := clientChannel.ReadFrame(ctx)
	if err != nil || f.Type != assist.FrameBye || !bytes.Equal(f.Payload, []byte{2}) {
		t.Fatalf("final frame: %+v, %v", f, err)
	}
}

func TestAssistCloseAllIdleReservedAndConsumed(t *testing.T) {
	ctx, s, cfg, auth := assistIntegration(t)
	_, url, err := assist.CanonicalOrigin(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := ClientTLSConfig(cfg.CertPin, "")
	if err != nil {
		t.Fatal(err)
	}
	idle, err := DialWSWithPolicy(ctx, url, tlsConfig, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Abort()
	host := publishAssist(t, ctx, cfg)
	a, helper := reserveAssist(t, ctx, cfg, host)
	if err := a.Consume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := helper.WaitConsumed(ctx); err != nil {
		t.Fatal(err)
	}
	cfg.Route = assist.RouteKey(auth.Origin, "123456789")
	other := publishAssist(t, ctx, cfg)
	_, waiting := reserveAssist(t, ctx, cfg, other)
	timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { s.CloseAll(); close(done) }()
	for _, ch := range []<-chan struct{}{done, host.client.done, helper.stream.client.done, other.client.done, waiting.stream.client.done} {
		select {
		case <-ch:
		case <-timeout.Done():
			t.Fatal("shutdown exceeded two seconds")
		}
	}
	deadline, _ := timeout.Deadline()
	_ = idle.SetReadDeadline(deadline)
	if _, err := idle.ReadTextMessage(); err == nil || timeout.Err() != nil {
		t.Fatalf("idle peer still connected: %v", err)
	}
	d := s.assist
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.peers) != 0 || len(d.slots) != 0 || d.reservations != 0 || d.outBytes != 0 {
		t.Fatal("directory resources left after shutdown")
	}
}
