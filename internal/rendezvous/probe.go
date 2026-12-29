package rendezvous

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ProbeReport identifies the last stage attempted. Earlier stages succeeded.
// WSMS includes authentication for compatibility. UpgradeMS and AuthMS split it. Only local codes and
// certificate digests are reported, never server text, URLs or raw errors.
type ProbeReport struct {
	OK            bool   `json:"ok"`
	Stage         string `json:"stage"`
	Code          string `json:"code"`
	DNSMS         int64  `json:"dns_ms"`
	TCPMS         int64  `json:"tcp_ms"`
	TLSMS         int64  `json:"tls_ms"`
	WSMS          int64  `json:"ws_ms"`
	UpgradeMS     int64  `json:"upgrade_ms"`
	AuthMS        int64  `json:"auth_ms"`
	ObservedPin   string `json:"observed_pin,omitempty"`
	ExpectedPin   string `json:"expected_pin,omitempty"`
	HTTPStatus    int    `json:"http_status,omitempty"`
	Authenticated bool   `json:"authenticated"`
}

func (r ProbeReport) failed(ctx context.Context, code string, err error) ProbeReport {
	var netErr net.Error
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		r.Code = "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		r.Code = "timeout"
	default:
		r.Code = code
	}
	return r
}

// ProbeSignalProfile tests WSS reachability on a single connection. An empty
// token stops at the upgrade and reports missing_token if credentials were
// configured. A supplied token is sent only in the encrypted LandRemote
// challenge response, using a throwaway identity to avoid evicting the
// resident client. Callers resolve TokenRef themselves.
func ProbeSignalProfile(ctx context.Context, profile SignalProfile, token string) ProbeReport {
	return ProbeSignalProfileWithProgress(ctx, profile, token, nil)
}

// ProbeSignalProfileTLS stops after certificate verification without sending
// an HTTP request or loading credentials.
func ProbeSignalProfileTLS(ctx context.Context, profile SignalProfile) ProbeReport {
	return probeSignalProfile(ctx, profile, "", false, nil, nil)
}

// ProbeSignalProfileWithProgress publishes a copy before each blocking stage.
func ProbeSignalProfileWithProgress(ctx context.Context, profile SignalProfile, token string, progress func(ProbeReport)) ProbeReport {
	return ProbeSignalProfileWithPolicy(ctx, profile, token, progress, nil)
}

// ProbeSignalProfileWithPolicy uses the same resolution and socket authority as StartClient.
func ProbeSignalProfileWithPolicy(ctx context.Context, profile SignalProfile, token string, progress func(ProbeReport), policy DialPolicy) ProbeReport {
	return probeSignalProfile(ctx, profile, token, true, progress, policy)
}

func probeSignalProfile(ctx context.Context, profile SignalProfile, token string, upgrade bool, progress func(ProbeReport), policy DialPolicy) ProbeReport {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r := ProbeReport{Stage: "url_parse"}
	if profile.Mode != ModeSignalServer {
		return r.failed(ctx, "invalid_mode", nil)
	}
	u, err := parseSignalURL(profile.URL, false)
	if err != nil {
		return r.failed(ctx, "invalid_url", err)
	}
	if err := validateProfileTLS(profile.TLSPolicy, profile.CertPinSHA256); err != nil {
		if profile.TLSPolicy == TLSPinnedCert {
			return r.failed(ctx, "invalid_pin", err)
		}
		return r.failed(ctx, "invalid_tls_policy", err)
	}
	if profile.TLSPolicy == TLSPinnedCert {
		pin, err := NormalizePin(profile.CertPinSHA256)
		if err != nil {
			return r.failed(ctx, "invalid_pin", err)
		}
		r.ExpectedPin = fmt.Sprintf("sha256:%x", pin)
	}
	cfg, err := ClientTLSConfig(r.ExpectedPin, u.Hostname())
	if err != nil {
		return r.failed(ctx, "invalid_pin", err)
	}

	return probeConnection(ctx, u, cfg, r, profile, token, upgrade, progress, policy)
}

// ProbeDirectEndpoint checks reachability only. No identity, enrollment
// credential or application bytes are sent on this connection.
func ProbeDirectEndpoint(ctx context.Context, ep DirectEndpointSpec, progress func(ProbeReport)) ProbeReport {
	return ProbeDirectEndpointWithPolicy(ctx, ep, progress, nil)
}

func ProbeDirectEndpointWithPolicy(ctx context.Context, ep DirectEndpointSpec, progress func(ProbeReport), policy DialPolicy) ProbeReport {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if ep.validate() != nil {
		return ProbeReport{Stage: "url_parse", Code: "invalid_endpoint"}
	}
	u := &url.URL{Host: net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))}
	var cfg *tls.Config
	if ep.Transport == TransportTCPTLS {
		cfg = &tls.Config{MinVersion: tls.VersionTLS13, ServerName: ep.Host}
	}
	return probeConnection(ctx, u, cfg, ProbeReport{}, SignalProfile{}, "", false, progress, policy)
}

func probeConnection(ctx context.Context, u *url.URL, cfg *tls.Config, r ProbeReport, profile SignalProfile, token string, upgrade bool, progress func(ProbeReport), policy DialPolicy) ProbeReport {
	stage := func(name string) {
		r.Stage = name
		if progress != nil {
			progress(r)
		}
	}
	// As in ProbeV2, DNS belongs to the approved dial and is included in
	// TCP timing. Do not resolve again or open a second socket for TLS.
	port := u.Port()
	if port == "" {
		port = "443"
	}
	stage("tcp")
	start := time.Now()
	conn, err := dialStream(ctx, policy, net.JoinHostPort(u.Hostname(), port), nil, nil)
	r.TCPMS = time.Since(start).Milliseconds()
	if err != nil {
		switch {
		case errors.Is(err, ErrEgressDenied):
			return r.failed(ctx, "egress_denied", err)
		case errors.Is(err, ErrEgressUnverified):
			return r.failed(ctx, "egress_unverified", err)
		default:
			return r.failed(ctx, "tcp_failed", err)
		}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return r.failed(ctx, "tcp_failed", err)
	}

	if cfg == nil {
		r.OK, r.Code = true, "ok"
		return r
	}
	// Preserve ClientTLSConfig's pin check, including on self-signed peers.
	// System verification failures occur before VerifyConnection is called.
	stage("tls")
	verify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) > 0 {
			r.ObservedPin = CertFingerprint(cs.PeerCertificates[0])
		}
		if verify != nil {
			return verify(cs)
		}
		return nil
	}
	secure := tls.Client(conn, cfg)
	start = time.Now()
	err = secure.HandshakeContext(ctx)
	r.TLSMS = time.Since(start).Milliseconds()
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			if len(certErr.UnverifiedCertificates) > 0 {
				r.ObservedPin = CertFingerprint(certErr.UnverifiedCertificates[0])
			}
			return r.failed(ctx, "ca_verification_failed", err)
		}
		if r.ExpectedPin != "" && r.ObservedPin != "" && r.ObservedPin != r.ExpectedPin {
			return r.failed(ctx, "pin_mismatch", err)
		}
		return r.failed(ctx, "tls_failed", err)
	}
	if !upgrade {
		r.OK, r.Code = true, "ok"
		return r
	}

	stage("ws")
	start = time.Now()
	ws, status, err := probeUpgrade(secure, u)
	r.UpgradeMS = time.Since(start).Milliseconds()
	r.HTTPStatus = status
	if err == nil && token != "" {
		stage("auth")
		authStart := time.Now()
		err = probeAuth(ws, token)
		r.AuthMS = time.Since(authStart).Milliseconds()
		r.Authenticated = err == nil
	}
	r.WSMS = time.Since(start).Milliseconds()
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || errors.Is(err, errProbeAuthRejected):
		return r.failed(ctx, "auth_rejected", err)
	case err != nil && r.Stage == "auth":
		return r.failed(ctx, "auth_failed", err)
	case err != nil:
		return r.failed(ctx, "ws_upgrade_failed", err)
	case token == "" && (profile.TokenRequired || profile.TokenRef != ""):
		r.Stage = "auth"
		return r.failed(ctx, "missing_token", nil)
	}
	r.OK, r.Code = true, "ok"
	return r
}

// DialWS would create a second connection and lose the HTTP status. Use its
// RFC 6455 validation and framing on the already verified TLS stream instead.
func probeUpgrade(conn net.Conn, u *url.URL) (*WSConn, int, error) {
	var rawKey [16]byte
	if _, err := rand.Read(rawKey[:]); err != nil {
		return nil, 0, err
	}
	key := base64.StdEncoding.EncodeToString(rawKey[:])
	req := &http.Request{Method: http.MethodGet, URL: u, Header: make(http.Header)}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(conn); err != nil {
		return nil, 0, err
	}
	// Limit all input including HTTP headers, control frames and both replies.
	br := bufio.NewReader(io.LimitReader(conn, (16<<10)+2*defaultMaxWSMessage))
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, 0, err
	}
	// The caller always closes the connection. Never drain an error body or
	// follow a redirect to another endpoint.
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!headerContainsToken(resp.Header, "Connection", "upgrade") ||
		!headerContainsToken(resp.Header, "Upgrade", "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != computeWSAccept(key) ||
		resp.Header.Get("Sec-WebSocket-Extensions") != "" || resp.Header.Get("Sec-WebSocket-Protocol") != "" {
		return nil, resp.StatusCode, errWSProtocol
	}
	return newWSConn(conn, br, true, defaultMaxWSMessage), resp.StatusCode, nil
}

var errProbeAuthRejected = errors.New("probe: auth rejected")

func probeAuth(ws *WSConn, token string) error {
	raw, err := ws.ReadMessage()
	if err != nil {
		return err
	}
	var challenge WireMessage
	if json.Unmarshal(raw, &challenge) != nil || challenge.Type != WireChallenge || len(challenge.Nonce) < 16 {
		return errWSProtocol
	}
	id, err := NewEphemeralIdentity()
	if err != nil {
		return err
	}
	raw, err = marshalWire(buildAuthMessage(id, challenge.Nonce, token))
	if err != nil {
		return err
	}
	if err := ws.WriteText(raw); err != nil {
		return err
	}
	raw, err = ws.ReadMessage()
	if err != nil {
		return err
	}
	var reply WireMessage
	if json.Unmarshal(raw, &reply) != nil {
		return errWSProtocol
	}
	switch reply.Type {
	case WireAuthOK:
		return nil
	case WireError:
		return errProbeAuthRejected
	default:
		return errWSProtocol
	}
}
