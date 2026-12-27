package rendezvous

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectDialV2UsesSelectedPinAndTLSName(t *testing.T) {
	p := directLoopback(t, TransportTCPTLS, 0)
	cs := p.client.conn.(*tls.Conn).ConnectionState()
	ep := EndpointV2{ID: "secure", Host: "target.example.test", TLSName: "direct.example.test",
		Port: uint16(p.ep.Port), Transport: TransportTCPTLS, TLSPolicy: TLSPinnedCert,
		CertPinSHA256: CertFingerprint(cs.PeerCertificates[0])}
	var stages []CommitStage
	p.dialer.cfg.OnStage = func(stage CommitStage) { stages = append(stages, stage) }
	p.dialer.cfg.DialPolicy = fixtureDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != net.JoinHostPort(ep.Host, strconv.Itoa(p.ep.Port)) || network != "tcp" {
			t.Fatal("dial target replaced by TLS name")
		}
		return (&net.Dialer{}).DialContext(ctx, network, p.listener.Addr().String())
	})
	for _, valid := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		stages = nil
		if !valid {
			ep.CertPinSHA256 = strings.Repeat("0", 64)
		}
		accepted := make(chan *DirectConn, 1)
		go func() {
			conn, _ := p.listener.Accept()
			accepted <- conn
		}()
		conn, err := p.dialer.DialV2(ctx, ep, p.host.DeviceID, "v2", 1)
		if conn != nil {
			defer conn.Close()
		}
		if !valid {
			if ClassifyTransportError(err) != FailureSecurity || CanFallback(err, true) ||
				!slices.Equal(stages, []CommitStage{CommitTCPConnected}) {
				t.Fatalf("pin mismatch reached protocol: stages=%v err=%v", stages, err)
			}
			select {
			case server := <-accepted:
				if server != nil {
					server.Close()
					t.Fatal("server accepted connection after pin failure")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			continue
		}
		if err != nil || !slices.Equal(stages, []CommitStage{CommitTCPConnected, CommitTLSVerified, CommitDirectReqWriteStarted,
			CommitChallengeVerified, CommitClientProofWriteStarted, CommitAuthenticated}) {
			t.Fatalf("unexpected stages=%v err=%v", stages, err)
		}
		select {
		case server := <-accepted:
			if server == nil {
				t.Fatal("listener rejected authenticated peer")
			}
			defer server.Close()
			if server.conn.(*tls.Conn).ConnectionState().ServerName != ep.TLSName {
				t.Fatal("lost endpoint TLS name")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestDirectDialUnsafeLiteralNeverReachesSocket(t *testing.T) {
	dial := fixtureDial(func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("attempted a socket for a denied address")
		return nil, ErrEgressUnverified
	})
	for _, host := range []string{"198.18.0.1", "::ffff:198.19.255.254", "::", "fe80::1", "ff02::1"} {
		_, err := dialStream(t.Context(), dial, net.JoinHostPort(host, "443"), nil, nil)
		if !errors.Is(err, ErrEgressDenied) {
			t.Fatalf("unsafe literal: %v", err)
		}
	}
}

func TestDirectDialPolicyRequired(t *testing.T) {
	p := profileV2Fixture().Profiles[1]
	ep := p.Endpoints[0]
	ep.Host = "peer.example.test"
	p.Endpoints = []EndpointV2{ep}
	host, controller := directTestID(t), directTestID(t)
	code, err := GeneratePairCode()
	if err != nil {
		t.Fatal(err)
	}
	target := net.JoinHostPort(ep.Host, strconv.Itoa(int(ep.Port)))
	var calls int
	deny := fixtureDial(func(_ context.Context, network, addr string) (net.Conn, error) {
		calls++
		if network != "tcp" || addr != target {
			t.Fatalf("unexpected dial target %s %s", network, addr)
		}
		return nil, ErrEgressDenied
	})
	for _, tc := range []struct {
		policy DialPolicy
		want   error
	}{
		{nil, ErrEgressUnverified},
		{deny, ErrEgressDenied},
	} {
		d, err := NewDirectDialer(DirectConfig{Identity: controller,
			AuthorizePeer: func(id string) bool { return id == host.DeviceID },
			DialPolicy:    tc.policy,
			OnStage:       func(stage CommitStage) { t.Fatalf("advanced to %d before approval", stage) },
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.DialV2(t.Context(), ep, host.DeviceID, "test", 1)
		if !errors.Is(err, tc.want) {
			t.Fatalf("direct: %v", err)
		}
		_, err = RunDirectPairController(t.Context(), DirectPairControllerConfig{
			Identity: controller, Addr: target, Code: code, DialPolicy: tc.policy,
		})
		if !errors.Is(err, tc.want) {
			t.Fatalf("pair: %v", err)
		}
		if r := ProbeV2(t.Context(), p, ep.ID, "", tc.policy); r.OK || r.Code != tc.want.Error() {
			t.Fatalf("probe: %+v", r)
		}
		if _, err := DialWSWithPolicy(t.Context(), "wss://"+target+"/", nil, 0, tc.policy); !errors.Is(err, tc.want) {
			t.Fatalf("WSS: %v", err)
		}
	}
	if calls != 4 {
		t.Fatalf("got %d policy requests", calls)
	}
}

func TestDirectProbeV2ApprovedStream(t *testing.T) {
	token, err := RandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	rawURL, pin, stop := startTestTLSServer(t, ServerConfig{EnrollmentToken: token})
	defer stop()
	server := profileV2Fixture().Profiles[0]
	server.URL, server.CertPinSHA256, server.TLSPolicy = rawURL, pin, TLSPinnedCert
	if got := ProbeV2(t.Context(), server, "", token, &net.Dialer{}); !got.OK || !got.Authenticated || got.ObservedPin != pin {
		t.Fatalf("approved WSS probe: %+v", got)
	}
}

func TestTransportErrorNetworkInvalidatesDial(t *testing.T) {
	rawURL, pin, stop := startTestTLSServer(t, ServerConfig{})
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	var calls atomic.Int32
	dial := fixtureDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	c, err := StartClient(ctx, ClientConfig{URL: rawURL, CertPin: pin, DialPolicy: dial,
		Identity: directTestID(t), MinBackoff: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c.InvalidateNetwork()
	if err := c.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	old := RelayMessage{PresenceToken: c.peerPresenceLocked("").PresenceToken, connectionVersion: c.connVersion}
	c.mu.Unlock()
	if !c.CurrentRelay(old) || calls.Load() != 2 {
		t.Fatal("fresh connection was not published")
	}
	c.InvalidateNetwork()
	if err := c.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	if c.CurrentRelay(old) || calls.Load() != 3 {
		t.Fatal("retired socket remained current")
	}
}
