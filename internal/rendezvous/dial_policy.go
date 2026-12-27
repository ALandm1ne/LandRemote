package rendezvous

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"testing"
	"time"
)

var (
	ErrEgressDenied     = errors.New("egress_denied")
	ErrEgressUnverified = errors.New("egress_unverified")
)

// DialPolicy owns resolution, route verification, socket binding and the
// post-connect check. The transport never re-resolves a returned connection.
type DialPolicy interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

// ValidEndpointHost uses the same literal and DNS grammar as the profile loader.
func ValidEndpointHost(host string) bool { return validEndpointHost(host) }

// Skip graceful TLS shutdown after revocation. A close_notify would itself
// write bytes on an interface whose authority has already been withdrawn.
func abortStream(conn net.Conn) {
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	_ = conn.Close()
}

// Legacy in-process fixtures have no adapter inventory. Only a test binary
// may use the dedicated numeric loopback path, without invoking a resolver.
func testLoopbackAddress(addr string, listen bool) (string, bool) {
	if !testing.Testing() {
		return "", false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (!validEndpointPort(port) && !(listen && port == "0")) {
		return "", false
	}
	if host == "localhost" || (listen && host == "") {
		host = net.IPv4(127, 0, 0, 1).String()
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
		return "", false
	}
	return net.JoinHostPort(ip.Unmap().String(), port), true
}

func dialStream(ctx context.Context, policy DialPolicy, address string, cfg *tls.Config, onStage func(CommitStage)) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !validEndpointHost(host) || !validEndpointPort(port) {
		return nil, &TransportError{Class: FailureConfiguration, Err: errors.New("invalid dial target")}
	}
	// No adapter approval can make an inherently unsafe literal routable.
	// The policy applies the same check to every DNS answer and local IP.
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil && !ValidExternalAddress(ip.Unmap()) {
		if _, ok := testLoopbackAddress(address, false); !ok {
			return nil, &TransportError{Class: FailureNetwork, Err: ErrEgressDenied}
		}
	}
	if cfg != nil {
		cfg = cfg.Clone()
		if cfg.InsecureSkipVerify && cfg.VerifyConnection == nil && cfg.VerifyPeerCertificate == nil {
			return nil, &TransportError{Class: FailureSecurity, Err: errors.New("TLS server verification is required")}
		}
		cfg.MinVersion = tls.VersionTLS13
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
	}
	if policy == nil {
		numeric, ok := testLoopbackAddress(address, false)
		if !ok {
			return nil, &TransportError{Class: FailureAuthorization, Err: ErrEgressUnverified}
		}
		address, policy = numeric, &net.Dialer{}
	}
	if err := ctx.Err(); err != nil {
		return nil, &TransportError{Class: FailureCancelled, Err: err}
	}
	conn, err := policy.DialContext(ctx, "tcp", address)
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, &TransportError{Class: ClassifyTransportError(err), Err: err}
	}
	if conn == nil {
		return nil, &TransportError{Class: FailureAuthorization, Err: ErrEgressUnverified}
	}
	if onStage != nil {
		onStage(CommitTCPConnected)
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, &TransportError{Class: FailureCancelled, Stage: CommitTCPConnected, Err: err}
	}
	if cfg == nil {
		return conn, nil
	}
	// HandshakeContext may substitute ctx.Err() for the handshake result
	// during cancellation. Close the raw stream to interrupt I/O instead.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	secure := tls.Client(conn, cfg)
	err = secure.Handshake()
	stop()
	if err != nil {
		_ = conn.Close()
		class := FailureSecurity
		if errors.Is(err, net.ErrClosed) && ctx.Err() != nil && len(secure.ConnectionState().PeerCertificates) == 0 {
			class = ClassifyTransportError(ctx.Err())
		}
		return nil, &TransportError{Class: class, Stage: CommitTCPConnected, Err: err}
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, &TransportError{Class: FailureCancelled, Stage: CommitTLSVerified, Err: err}
	}
	if onStage != nil {
		onStage(CommitTLSVerified)
	}
	return secure, nil
}

// ProbeV2 uses the same authorized transport and trust policy as a real
// attempt. Direct probes never send pairing or session bytes. WSS probes
// authenticate, if requested, with an ephemeral identity on this same stream.
func ProbeV2(ctx context.Context, p SignalProfileV2, endpointID, token string, policy DialPolicy) ProbeReport {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r := ProbeReport{Stage: "url_parse"}
	if policy == nil {
		return r.failed(ctx, "egress_unverified", nil)
	}
	if err := p.validate(make(map[mappingKey]bool)); err != nil {
		return r.failed(ctx, "invalid_profile", err)
	}
	var target *url.URL
	var addr string
	var cfg *tls.Config
	var err error
	if p.Mode == ModeSignalServer {
		if endpointID != "" {
			return r.failed(ctx, "invalid_endpoint", nil)
		}
		target, err = parseSignalURL(p.URL, false)
		if err != nil {
			return r.failed(ctx, "invalid_url", err)
		}
		addr, _, _, err = CanonicalDialTarget(target)
		if err != nil {
			return r.failed(ctx, "invalid_url", err)
		}
		cfg, err = ClientTLSConfig(p.CertPinSHA256, target.Hostname())
		r.ExpectedPin = p.CertPinSHA256
	} else {
		index, e := indexRouteProfile(p)
		ep, ok := index.endpoints[endpointID]
		if e != nil || !ok || token != "" {
			return r.failed(ctx, "invalid_endpoint", e)
		}
		addr = net.JoinHostPort(ep.Host, strconv.Itoa(int(ep.Port)))
		cfg, err = endpointTLS(ep)
		r.ExpectedPin = ep.CertPinSHA256
	}
	if err != nil {
		return r.failed(ctx, "invalid_tls_policy", err)
	}
	r.Stage = "tcp"
	start := time.Now()
	conn, err := dialStream(ctx, policy, addr, cfg, func(stage CommitStage) {
		if stage == CommitTCPConnected {
			// DNS and route proof are internal to the policy, included here.
			r.TCPMS = time.Since(start).Milliseconds()
			if cfg != nil {
				r.Stage = "tls"
				start = time.Now()
			}
		}
	})
	if r.Stage == "tls" {
		r.TLSMS = time.Since(start).Milliseconds()
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrEgressDenied):
			r.Code = "egress_denied"
		case errors.Is(err, ErrEgressUnverified):
			r.Code = "egress_unverified"
		case ClassifyTransportError(err) == FailureSecurity:
			r.Code = "tls_failed"
		default:
			return r.failed(ctx, r.Stage+"_failed", err)
		}
		return r
	}
	defer conn.Close()
	if secure, ok := conn.(*tls.Conn); ok {
		r.ObservedPin = CertFingerprint(secure.ConnectionState().PeerCertificates[0])
	}
	if target != nil {
		stop := context.AfterFunc(ctx, func() { abortStream(conn) })
		defer stop()
		r.Stage = "ws"
		start = time.Now()
		ws, status, err := probeUpgrade(conn, target)
		r.HTTPStatus, r.UpgradeMS = status, time.Since(start).Milliseconds()
		r.WSMS = r.UpgradeMS
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			r.Code = "auth_rejected"
			return r
		}
		if err != nil {
			return r.failed(ctx, "ws_upgrade_failed", err)
		}
		if token != "" {
			r.Stage = "auth"
			err = probeAuth(ws, token)
			r.WSMS = time.Since(start).Milliseconds()
			r.AuthMS = r.WSMS - r.UpgradeMS
			if errors.Is(err, errProbeAuthRejected) {
				r.Code = "auth_rejected"
				return r
			}
			if err != nil {
				return r.failed(ctx, "auth_failed", err)
			}
			r.Authenticated = true
		} else if p.TokenRequired || p.TokenRef != "" {
			r.Stage, r.Code = "auth", "missing_token"
			return r
		}
	}
	r.OK, r.Code = true, "ok"
	return r
}
