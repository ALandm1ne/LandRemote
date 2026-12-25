package rendezvous

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func probeTestProfile(rawURL, pin string) SignalProfile {
	return SignalProfile{ID: "test", Name: "Test", Mode: ModeSignalServer,
		URL: rawURL, TLSPolicy: TLSPinnedCert, CertPinSHA256: pin}
}

func checkProbeRedacted(t *testing.T, report ProbeReport, token string) {
	t.Helper()
	wire, err := json.Marshal(report)
	if err != nil || bytes.Contains(wire, []byte(token)) {
		t.Fatal("invalid or unredacted probe report")
	}
	for _, field := range []string{"dns_ms", "tcp_ms", "tls_ms", "ws_ms"} {
		if !bytes.Contains(wire, []byte(`"`+field+`":`)) {
			t.Fatalf("missing %s", field)
		}
	}
}

func TestProbeSignalProfile(t *testing.T) {
	token, err := RandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	rawURL, pin, stop := startTestTLSServer(t, ServerConfig{EnrollmentToken: token})
	defer stop()
	p := probeTestProfile(rawURL, pin)
	tlsOnly := ProbeSignalProfileTLS(t.Context(), p)
	if !tlsOnly.OK || tlsOnly.Stage != "tls" || tlsOnly.ObservedPin != pin || tlsOnly.HTTPStatus != 0 || tlsOnly.Authenticated {
		t.Fatalf("TLS-only: %+v", tlsOnly)
	}
	r := ProbeSignalProfile(t.Context(), p, token)
	checkProbeRedacted(t, r, token)
	if !r.OK || !r.Authenticated || r.Stage != "auth" || r.Code != "ok" ||
		r.HTTPStatus != 101 || r.ObservedPin != pin || r.ExpectedPin != pin {
		t.Fatalf("pinned WSS: %+v", r)
	}
	r = ProbeSignalProfile(t.Context(), p, "")
	if !r.OK || r.Stage != "ws" || r.HTTPStatus != 101 || r.Authenticated {
		t.Fatalf("upgrade without auth: %+v", r)
	}
	for _, required := range []bool{false, true} {
		needsToken := p
		if required {
			needsToken.TokenRequired = true
		} else {
			needsToken.TokenRef = "vault://test/" + token
		}
		r := ProbeSignalProfile(t.Context(), needsToken, "")
		checkProbeRedacted(t, r, token)
		if r.OK || r.Stage != "auth" || r.Code != "missing_token" || r.HTTPStatus != 101 || r.Authenticated {
			t.Fatalf("missing credentials: %+v", r)
		}
	}
	r = ProbeSignalProfile(t.Context(), p, token+"-bad")
	checkProbeRedacted(t, r, token)
	if r.OK || r.Authenticated || r.Code != "auth_rejected" || r.Stage != "auth" || r.HTTPStatus != 101 {
		t.Fatalf("wire auth rejection: %+v", r)
	}

	p.CertPinSHA256 = strings.Repeat("AB", 32)
	r = ProbeSignalProfile(t.Context(), p, token)
	checkProbeRedacted(t, r, token)
	if r.OK || r.Stage != "tls" || r.Code != "pin_mismatch" || r.ObservedPin != pin ||
		r.ExpectedPin != "sha256:"+strings.Repeat("ab", 32) || r.HTTPStatus != 0 {
		t.Fatalf("pin mismatch: %+v", r)
	}
	p.TLSPolicy, p.CertPinSHA256 = TLSSystemCA, ""
	r = ProbeSignalProfile(t.Context(), p, token)
	if r.OK || r.Stage != "tls" || r.Code != "ca_verification_failed" ||
		r.ObservedPin != pin || r.ExpectedPin != "" || r.HTTPStatus != 0 {
		t.Fatalf("self-signed certificate: %+v", r)
	}
}

func TestProbeSignalProfileRedactsUntrustedInput(t *testing.T) {
	token, err := RandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	bad := probeTestProfile("wss://"+token+"@bad host/v1/ws", "")
	r := ProbeSignalProfile(t.Context(), bad, token)
	checkProbeRedacted(t, r, token)
	if r.OK || r.Stage != "url_parse" || r.Code != "invalid_url" {
		t.Fatalf("invalid URL: %+v", r)
	}
	bad.URL = "ws://localhost/v1/ws"
	if r := ProbeSignalProfile(t.Context(), bad, token); r.Code != "invalid_url" {
		t.Fatalf("accepted plaintext URL: %+v", r)
	}
	bad.URL, bad.CertPinSHA256 = "wss://localhost/v1/ws", token
	r = ProbeSignalProfile(t.Context(), bad, token)
	checkProbeRedacted(t, r, token)
	if r.OK || r.Stage != "url_parse" || r.Code != "invalid_pin" || r.ExpectedPin != "" {
		t.Fatalf("accepted invalid pin: %+v", r)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || strings.Contains(req.RequestURI, token) {
			t.Error("probe sent enrollment token outside signed auth exchange")
		}
		switch req.URL.Path {
		case "/reject":
			w.Header().Set("WWW-Authenticate", "Bearer "+token)
			http.Error(w, token, http.StatusUnauthorized)
		case "/redirect":
			http.Redirect(w, req, "/reject?secret="+token, http.StatusTemporaryRedirect)
		case "/echo":
			ws, err := UpgradeWS(w, req, defaultMaxWSMessage)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.Close()
			challenge, _ := marshalWire(WireMessage{Type: WireChallenge, Nonce: strings.Repeat("n", 32)})
			if err := ws.WriteText(challenge); err != nil {
				t.Error(err)
				return
			}
			data, err := ws.ReadMessage()
			var auth WireMessage
			if err != nil || json.Unmarshal(data, &auth) != nil || auth.Token != token {
				t.Error("missing auth")
				return
			}
			rejection, _ := marshalWire(WireMessage{Type: WireError, Code: auth.Token})
			if err := ws.WriteText(rejection); err != nil {
				t.Error(err)
			}
		default:
			t.Error("unexpected probe path")
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		path, stage, code string
		status            int
	}{
		{"/reject", "ws", "auth_rejected", 401},
		{"/redirect", "ws", "ws_upgrade_failed", 307},
		{"/echo", "auth", "auth_rejected", 101},
	} {
		p := probeTestProfile("wss://"+srv.Listener.Addr().String()+tc.path, CertFingerprint(srv.Certificate()))
		r := ProbeSignalProfile(t.Context(), p, token)
		checkProbeRedacted(t, r, token)
		if r.OK || r.Authenticated || r.Stage != tc.stage || r.Code != tc.code || r.HTTPStatus != tc.status {
			t.Fatalf("%s: %+v", tc.path, r)
		}
	}
}

func TestProbeCancellationDuringUpgrade(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		cancel()
		<-req.Context().Done()
	}))
	defer srv.Close()
	p := probeTestProfile("wss://"+srv.Listener.Addr().String()+"/v1/ws", CertFingerprint(srv.Certificate()))
	start := time.Now()
	r := ProbeSignalProfile(ctx, p, "")
	if r.OK || r.Stage != "ws" || r.Code != "canceled" || time.Since(start) > 5*time.Second {
		t.Fatalf("upgrade cancellation: %+v", r)
	}
}

func TestProbeSignalProfileTimeoutAndUnreachable(t *testing.T) {
	// Leave the listener open without responding to the TLS ClientHello.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := probeTestProfile("wss://"+ln.Addr().String()+"/v1/ws", strings.Repeat("0", 64))
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	r := ProbeSignalProfile(ctx, p, "")
	if r.OK || r.Stage != "tls" || r.Code != "timeout" || r.TLSMS == 0 {
		t.Fatalf("stalled TLS: %+v", r)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if r := ProbeSignalProfile(ctx, p, ""); r.OK || r.Code != "canceled" {
		t.Fatalf("canceled: %+v", r)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	r = ProbeSignalProfile(t.Context(), p, "")
	if r.OK || r.Stage != "tcp" || r.Code != "tcp_failed" || r.ObservedPin != "" {
		t.Fatalf("unreachable: %+v", r)
	}
}
