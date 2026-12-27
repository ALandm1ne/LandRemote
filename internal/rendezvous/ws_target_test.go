package rendezvous

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanonicalDialTarget(t *testing.T) {
	for _, tc := range []struct {
		raw, addr, authority, name string
	}{
		{"wss://[2001:db8::1]/ws", "[2001:db8::1]:443", "[2001:db8::1]", "2001:db8::1"},
		{"wss://[2001:db8::1]:8443/ws", "[2001:db8::1]:8443", "[2001:db8::1]:8443", "2001:db8::1"},
		{"wss://signal.example.test/ws", "signal.example.test:443", "signal.example.test", "signal.example.test"},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		addr, authority, name, err := CanonicalDialTarget(u)
		if err != nil || addr != tc.addr || authority != tc.authority || name != tc.name {
			t.Fatalf("got %q %q %q %v", addr, authority, name, err)
		}
	}
	for _, raw := range []string{"wss://user@signal.example.test/", "wss://signal.example.test:0/",
		"wss://signal.example.test:/", "wss://[fe80::1%25zone]/", "wss://[signal.example.test]/",
		"wss://[2001:db8::1]:65536/", "wss://signal.example.test/?key", "https://signal.example.test/"} {
		u, _ := url.Parse(raw)
		if _, _, _, err := CanonicalDialTarget(u); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}

type fixtureDial func(context.Context, string, string) (net.Conn, error)

func (f fixtureDial) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

func TestCanonicalDialTargetPolicyAndSNI(t *testing.T) {
	const host = "signal.example.test"
	var observed atomic.Bool
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed.Store(r.Host == host && r.TLS.ServerName == host)
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer ts.Close()
	cfg, err := ClientTLSConfig(CertFingerprint(ts.Certificate()), "")
	if err != nil {
		t.Fatal(err)
	}
	dial := fixtureDial(func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != net.JoinHostPort(host, "443") {
			t.Fatalf("unexpected target: %s %s", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	})
	_, err = DialWSWithPolicy(t.Context(), "wss://"+host+"/", cfg, 0, dial)
	if !observed.Load() || ClassifyTransportError(err) != FailureCredential || CanFallback(err, true) {
		t.Fatalf("lost authority, SNI or credential rejection: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rejected := errors.New("certificate not accepted")
	cfg.VerifyConnection = func(tls.ConnectionState) error {
		cancel()
		return rejected
	}
	_, err = DialWSWithPolicy(ctx, "wss://"+host+"/", cfg, 0, dial)
	if !errors.Is(err, rejected) || ClassifyTransportError(err) != FailureSecurity || CanFallback(err, true) {
		t.Fatalf("context hid certificate rejection: %v", err)
	}
}

func TestTransportErrorWSSQuarantine(t *testing.T) {
	token, err := RandomHex(12)
	if err != nil {
		t.Fatal(err)
	}
	addr, pin, shutdown := startTestTLSServer(t, ServerConfig{EnrollmentToken: token})
	defer shutdown()
	for _, tc := range []struct {
		pin, token string
		want       FailureClass
	}{
		{pin, "", FailureCredential},
		{strings.Repeat("0", 64), token, FailureSecurity},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		var calls atomic.Int32
		policy := fixtureDial(func(ctx context.Context, network, address string) (net.Conn, error) {
			calls.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		})
		c, err := StartClient(ctx, ClientConfig{URL: addr, CertPin: tc.pin, Token: tc.token,
			Identity: directTestID(t), DialPolicy: policy, MinBackoff: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.WaitConnected(ctx); ClassifyTransportError(err) != tc.want || !c.AuthQuarantined() {
			t.Fatalf("missing quarantine: %v", err)
		}
		c.InvalidateNetwork()
		c.ReconnectNow()
		if err := c.WaitConnected(ctx); ClassifyTransportError(err) != tc.want || calls.Load() != 1 {
			t.Fatalf("network wake cleared quarantine: %v", err)
		}
		c.RetryAuth()
		if err := c.WaitConnected(ctx); ClassifyTransportError(err) != tc.want || calls.Load() != 2 {
			t.Fatalf("explicit retry did not authenticate again: %v", err)
		}
	}
}
