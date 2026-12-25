package rendezvous

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type directTestPair struct {
	host, controller *Identity
	server, client   *DirectConn
	listener         *DirectListener
	dialer           *DirectDialer
	ep               DirectEndpointSpec
	revoked          atomic.Bool
}

func directTestID(t *testing.T) *Identity {
	t.Helper()
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func directLoopback(t *testing.T, transport string, ioTimeout time.Duration) *directTestPair {
	t.Helper()
	p := &directTestPair{host: directTestID(t), controller: directTestID(t)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	p.ep = DirectEndpointSpec{Host: addr.IP.String(), Port: addr.Port, Transport: transport}
	p.dialer, err = NewDirectDialer(DirectConfig{
		Identity: p.controller, IOTimeout: ioTimeout,
		AuthorizePeer: func(id string) bool { return id == p.host.DeviceID },
	})
	if err != nil {
		t.Fatal(err)
	}
	if transport == TransportTCPTLS {
		dir := t.TempDir()
		cert, key := filepath.Join(dir, "host.crt"), filepath.Join(dir, "host.key")
		pin, err := GenerateSelfSignedCert(cert, key, []string{p.ep.Host})
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := ServerTLSConfig(cert, key)
		if err != nil {
			t.Fatal(err)
		}
		ln = tls.NewListener(ln, cfg)
		p.dialer.TLSConfig, err = ClientTLSConfig(pin, p.ep.Host)
		if err != nil {
			t.Fatal(err)
		}
	}
	p.listener, err = NewDirectListener(ln, DirectConfig{
		Identity: p.host, IOTimeout: ioTimeout,
		AuthorizePeer: func(id string) bool { return id == p.controller.DeviceID && !p.revoked.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.listener.Close() })
	p.client, p.server = p.connect(t, p.dialer, p.host.DeviceID, true)
	return p
}

func (p *directTestPair) connect(t *testing.T, d *DirectDialer, target string, wantOK bool) (*DirectConn, *DirectConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		conn *DirectConn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		c, err := p.listener.Accept()
		accepted <- result{c, err}
	}()
	session := "test-session"
	if !wantOK {
		// A stale epoch from the successful baseline must not mask a
		// missing allowlist or certificate check on the second connection.
		session = "untrusted-attempt"
	}
	client, err := d.Dial(ctx, p.ep, target, session, 7)
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	if err != nil {
		_ = p.listener.Close() // The dialer may reject the target before making a connection.
	}
	select {
	case r := <-accepted:
		if r.conn != nil {
			t.Cleanup(func() { _ = r.conn.Close() })
		}
		if wantOK {
			if err != nil || r.err != nil || client == nil || r.conn == nil {
				t.Fatalf("expected authentication, dial %v, accept %v", err, r.err)
			}
		} else if err == nil || r.err == nil || client != nil || r.conn != nil {
			t.Fatalf("expected rejection, dial %v, accept %v", err, r.err)
		}
		return client, r.conn
	case <-ctx.Done():
		t.Fatal("direct handshake stalled")
		return nil, nil
	}
}

func directTestSDP(t *testing.T, from, to *Identity, kind string) Envelope {
	t.Helper()
	payload := SDPPayload{SDP: "v=0\r\na=candidate:1 1 udp 123 127.0.0.1 5000 typ host\r\n"}
	env, err := SignEnvelope(from, to.DeviceID, kind, "test-session", 7, 1, payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestDirectRoundTrip(t *testing.T) {
	for _, transport := range []string{TransportTCP, TransportTCPTLS} {
		t.Run(transport, func(t *testing.T) {
			p := directLoopback(t, transport, 0)
			for _, m := range []struct {
				src, dst *DirectConn
				from, to *Identity
				kind     string
			}{
				{p.client, p.server, p.controller, p.host, KindOffer},
				{p.server, p.client, p.host, p.controller, KindAnswer},
			} {
				if m.dst.PeerDeviceID() != m.from.DeviceID || m.dst.SessionID() != "test-session" || m.dst.Epoch() != 7 {
					t.Fatal("wrong authenticated connection metadata")
				}
				want := directTestSDP(t, m.from, m.to, m.kind)
				if err := m.src.WriteEnvelope(want); err != nil {
					t.Fatal(err)
				}
				got, err := m.dst.ReadEnvelope()
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatal("signed SDP round trip failed", err)
				}
			}
		})
	}
}

func TestDirectRejectsSameAddressImpersonation(t *testing.T) {
	for _, name := range []string{"unpaired controller", "host not authorized", "different paired host"} {
		t.Run(name, func(t *testing.T) {
			// First prove the endpoint works. Reuse the exact listening socket and loopback address.
			p := directLoopback(t, TransportTCP, 0)
			other := directTestID(t)
			target := p.host.DeviceID
			cfg := DirectConfig{Identity: p.controller, AuthorizePeer: func(id string) bool { return id == p.host.DeviceID }}
			switch name {
			case "unpaired controller":
				cfg.Identity = other
			case "host not authorized":
				cfg.AuthorizePeer = func(string) bool { return false }
			case "different paired host":
				target = other.DeviceID
				cfg.AuthorizePeer = func(id string) bool { return id == p.host.DeviceID || id == other.DeviceID }
			}
			d, err := NewDirectDialer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			p.connect(t, d, target, false)
		})
	}
}

func TestDirectTLSRequiresServerVerification(t *testing.T) {
	p := directLoopback(t, TransportTCPTLS, 0)
	p.dialer.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	p.connect(t, p.dialer, p.host.DeviceID, false)
}

func TestDirectTLSRejectsWrongPin(t *testing.T) {
	p := directLoopback(t, TransportTCPTLS, 0)
	bad, err := ClientTLSConfig(strings.Repeat("0", 64), p.ep.Host)
	if err != nil {
		t.Fatal(err)
	}
	p.dialer.TLSConfig = bad
	p.connect(t, p.dialer, p.host.DeviceID, false)
}

func TestDirectRechecksAuthorization(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		p := directLoopback(t, TransportTCP, 0)
		if err := p.client.WriteEnvelope(directTestSDP(t, p.controller, p.host, KindOffer)); err != nil {
			t.Fatal(err)
		}
		p.revoked.Store(true)
		if _, err := p.server.ReadEnvelope(); err == nil {
			t.Fatal("delivered queued signaling after revocation")
		}
	})
	t.Run("write", func(t *testing.T) {
		p := directLoopback(t, TransportTCP, 0)
		p.revoked.Store(true)
		if err := p.server.WriteEnvelope(directTestSDP(t, p.host, p.controller, KindAnswer)); err == nil {
			t.Fatal("sent signaling after revocation")
		}
	})
}

func TestDirectConfigFailsClosed(t *testing.T) {
	id := directTestID(t)
	mismatch := *id
	mismatch.DeviceID = directTestID(t).DeviceID
	allow := func(peer string) bool { return peer == id.DeviceID }
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, cfg := range []DirectConfig{
		{AuthorizePeer: allow},
		{Identity: id},
		{Identity: &Identity{}, AuthorizePeer: allow},
		{Identity: &mismatch, AuthorizePeer: allow},
	} {
		if _, err := NewDirectDialer(cfg); err == nil {
			t.Fatal("accepted invalid dialer identity or missing allowlist")
		}
		if _, err := NewDirectListener(ln, cfg); err == nil {
			t.Fatal("accepted invalid listener identity or missing allowlist")
		}
	}
	if _, err := NewDirectListener(nil, DirectConfig{Identity: id, AuthorizePeer: allow}); err == nil {
		t.Fatal("accepted a nil listener")
	}
}

func TestDirectEOFAndReadDeadline(t *testing.T) {
	t.Run("EOF", func(t *testing.T) {
		p := directLoopback(t, TransportTCP, time.Second)
		if err := p.client.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := p.server.ReadEnvelope(); !errors.Is(err, io.EOF) {
			t.Fatalf("wanted clean EOF, got %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		p := directLoopback(t, TransportTCP, 100*time.Millisecond)
		var timeout net.Error
		if _, err := p.client.ReadEnvelope(); !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("wanted read timeout, got %v", err)
		}
	})
}

// Act as a raw client so a test can reuse a nonce with a valid fresh proof,
// change one signed field, or revoke a pairing while the listener is waiting.
func tryDirectRequest(t *testing.T, p *directTestPair, req directRequest, alter func(*directRequest, *directHello)) error {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		conn, err := p.listener.Handshake(t.Context(), server)
		if conn != nil {
			conn.Close()
		}
		result <- err
	}()
	if err := writeDirectFrame(client, directHandshakeLimit, req); err != nil {
		t.Fatal(err)
	}
	var challenge directChallenge
	if err := readDirectFrame(client, directHandshakeLimit, &challenge); err == nil {
		if len(challenge.Nonce) != 32 || !ed25519.Verify(p.host.Public,
			directSigningBytes(directTranscript(req, challenge.directHello), "server"), challenge.Sig) {
			t.Fatal("invalid server challenge")
		}
		if alter != nil {
			alter(&req, &challenge.directHello)
		}
		proof := directProof{ed25519.Sign(p.controller.Private,
			directSigningBytes(directTranscript(req, challenge.directHello), "client"))}
		if err := writeDirectFrame(client, directHandshakeLimit, proof); err != nil {
			t.Fatal(err)
		}
		var ack directProof
		err = readDirectFrame(client, directHandshakeLimit, &ack)
		if err == nil && !ed25519.Verify(p.host.Public, directSigningBytes(directTranscript(req, challenge.directHello), "accepted"), ack.Sig) {
			t.Fatal("invalid server acknowledgement")
		}
	}
	return <-result
}

func TestDirectListenerRejectsTamperingAndReplay(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	request := func() directRequest {
		return directRequest{newDirectHello(p.controller), p.host.DeviceID, "replay-test", 1}
	}
	for name, alter := range map[string]func(*directRequest, *directHello){
		"session":      func(r *directRequest, _ *directHello) { r.SessionID += "-other" },
		"epoch":        func(r *directRequest, _ *directHello) { r.Epoch++ },
		"timestamp":    func(r *directRequest, _ *directHello) { r.Timestamp++ },
		"client nonce": func(r *directRequest, _ *directHello) { r.Nonce[0] ^= 1 },
		"server nonce": func(_ *directRequest, s *directHello) { s.Nonce[0] ^= 1 },
		"server ID":    func(_ *directRequest, s *directHello) { s.Public = p.controller.Public },
	} {
		t.Run(name, func(t *testing.T) {
			if err := tryDirectRequest(t, p, request(), alter); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("tampered transcript: %v", err)
			}
		})
	}
	for _, offset := range []time.Duration{-2 * MaxClockSkew, 2 * MaxClockSkew} {
		req := request()
		req.Timestamp = time.Now().Add(offset).Unix()
		if err := tryDirectRequest(t, p, req, nil); !errors.Is(err, ErrClockSkew) {
			t.Fatalf("out-of-window timestamp: %v", err)
		}
	}
	short := request()
	short.Nonce = short.Nonce[:31]
	if err := tryDirectRequest(t, p, short, nil); !errors.Is(err, ErrDirectFrame) {
		t.Fatalf("short nonce: %v", err)
	}
	req := request()
	if err := tryDirectRequest(t, p, req, nil); err != nil {
		t.Fatal(err)
	}
	req.Epoch++
	if err := tryDirectRequest(t, p, req, nil); !errors.Is(err, ErrReplayedNonce) {
		t.Fatalf("reused nonce with fresh signature: %v", err)
	}
	if err := tryDirectRequest(t, p, request(), nil); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("fresh nonce at stale epoch: %v", err)
	}
	req.directHello = newDirectHello(p.controller)
	if err := tryDirectRequest(t, p, req, nil); err != nil {
		t.Fatalf("valid reconnect: %v", err)
	}
	req = request()
	req.Epoch = 3
	if err := tryDirectRequest(t, p, req, func(*directRequest, *directHello) {
		p.revoked.Store(true)
	}); !errors.Is(err, ErrPeerUnknown) {
		t.Fatalf("revoked during handshake: %v", err)
	}
}

func TestDirectDialerRejectsInvalidServerProof(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	for _, badAck := range []bool{false, true} {
		client, server := net.Pipe()
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			c, err := p.dialer.Handshake(ctx, client, p.host.DeviceID, "server-proof", 1)
			if c != nil {
				c.Close()
			}
			done <- err
		}()
		var req directRequest
		if err := readDirectFrame(server, directHandshakeLimit, &req); err != nil {
			t.Fatal(err)
		}
		hello := newDirectHello(p.host)
		transcript := directTranscript(req, hello)
		sig := ed25519.Sign(p.host.Private, directSigningBytes(transcript, "server"))
		if !badAck {
			sig[0] ^= 1
		}
		if err := writeDirectFrame(server, directHandshakeLimit, directChallenge{hello, sig}); err != nil {
			t.Fatal(err)
		}
		if badAck {
			var clientProof directProof
			if err := readDirectFrame(server, directHandshakeLimit, &clientProof); err != nil {
				t.Fatal(err)
			}
			// Reflect the valid server challenge signature as an acknowledgment.
			if err := writeDirectFrame(server, directHandshakeLimit, directProof{sig}); err != nil {
				t.Fatal(err)
			}
		}
		if err := <-done; !errors.Is(err, ErrBadSignature) {
			t.Fatalf("invalid server proof (ack=%v): %v", badAck, err)
		}
	}
}

func TestDirectReplayCapacity(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	req := directRequest{newDirectHello(p.controller), p.host.DeviceID, "new-session", 1}
	history := &p.listener.history
	original := history.records[0]
	history.records = make([]*directRecord, directReplayLimit)
	for i := range history.records {
		history.records[i] = original
	}
	if err := tryDirectRequest(t, p, req, nil); !errors.Is(err, ErrDirectReplayFull) {
		t.Fatalf("full cache accepted a new entry: %v", err)
	}
	history.records[0] = &directRecord{at: time.Now().Add(-3 * MaxClockSkew)}
	if err := tryDirectRequest(t, p, req, nil); err != nil {
		t.Fatalf("expired entries did not free capacity: %v", err)
	}
}

func TestDirectReconnectRespectsReceivedEpoch(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	env, err := SignEnvelope(p.controller, p.host.DeviceID, KindOffer, p.client.SessionID(), 9, 1, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.client.WriteEnvelope(env); err != nil {
		t.Fatal(err)
	}
	if _, err := p.server.ReadEnvelope(); err != nil {
		t.Fatal(err)
	}
	req := directRequest{newDirectHello(p.controller), p.host.DeviceID, p.client.SessionID(), 8}
	if err := tryDirectRequest(t, p, req, nil); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("reconnect rolled back a signed epoch: %v", err)
	}
}

func TestDirectPacketIntegrity(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"payload", ErrBadSignature}, {"binding", ErrBadSignature}, {"replay", ErrReplayedNonce},
		{"wrong session", ErrWrongRecipient}, {"stale epoch", ErrStaleEpoch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := directLoopback(t, TransportTCP, 0)
			env := directTestSDP(t, p.controller, p.host, KindOffer)
			packet := directPacket{env, ed25519.Sign(p.controller.Private, p.client.packetBytes(env))}
			switch tc.name {
			case "payload":
				packet.Envelope.Payload = []byte(`{"sdp":"replaced"}`)
			case "binding":
				p.client.binding[0] ^= 1
				packet.Sig = ed25519.Sign(p.controller.Private, p.client.packetBytes(env))
			case "wrong session":
				other, err := SignEnvelope(p.controller, p.host.DeviceID, KindOffer, "other", 7, 1, nil, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				packet = directPacket{other, ed25519.Sign(p.controller.Private, p.client.packetBytes(other))}
			case "replay", "stale epoch":
				first := env
				if tc.name == "stale epoch" {
					var err error
					first, err = SignEnvelope(p.controller, p.host.DeviceID, KindOffer, p.client.SessionID(), 8, 1, nil, time.Now())
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := p.client.WriteEnvelope(first); err != nil {
					t.Fatal(err)
				}
				if _, err := p.server.ReadEnvelope(); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeDirectFrame(p.client.conn, directMessageLimit, packet); err != nil {
				t.Fatal(err)
			}
			if e, err := p.server.ReadEnvelope(); !errors.Is(err, tc.want) || e.Sig != "" {
				t.Fatalf("packet delivered or wrong rejection: %v", err)
			}
		})
	}
}

func TestDirectFrameLimits(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	for _, tc := range []struct {
		size uint32
		want error
	}{
		{0, ErrDirectFrame}, {directHandshakeLimit + 1, ErrDirectFrame}, {^uint32(0), ErrDirectFrame}, {10, io.ErrUnexpectedEOF},
	} {
		client, server := net.Pipe()
		go func() {
			defer client.Close()
			client.Write(binary.BigEndian.AppendUint32(nil, tc.size))
		}()
		if _, err := p.listener.Handshake(t.Context(), server); !errors.Is(err, tc.want) {
			t.Fatalf("frame size %d: %v", tc.size, err)
		}
	}
	if _, err := p.client.conn.Write(binary.BigEndian.AppendUint32(nil, directMessageLimit+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.server.ReadEnvelope(); !errors.Is(err, ErrDirectFrame) {
		t.Fatalf("oversized packet: %v", err)
	}
	p = directLoopback(t, TransportTCP, 0)
	env, err := SignEnvelope(p.controller, p.host.DeviceID, KindOffer, p.client.SessionID(), 7, 1,
		SDPPayload{SDP: strings.Repeat("x", directMessageLimit)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.client.WriteEnvelope(env); !errors.Is(err, ErrDirectFrame) {
		t.Fatalf("oversized outgoing packet: %v", err)
	}
}

func TestDirectHandshakeTimeoutAndCancellation(t *testing.T) {
	p := directLoopback(t, TransportTCP, 0)
	for _, canceled := range []bool{false, true} {
		client, server := net.Pipe()
		defer client.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		if canceled {
			cancel()
		}
		_, err := p.listener.Handshake(ctx, server)
		cancel()
		var timeout net.Error
		if canceled && !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled handshake: %v", err)
		}
		if !canceled && (!errors.As(err, &timeout) || !timeout.Timeout()) {
			t.Fatalf("stalled handshake: %v", err)
		}
		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("failed handshake left stream open: %v", err)
		}
	}
	// An unbuffered stream with no reader must also bound an envelope write.
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	p.client.conn.Close()
	p.client.conn = client
	p.client.cfg.IOTimeout = 100 * time.Millisecond
	var timeout net.Error
	if err := p.client.WriteEnvelope(directTestSDP(t, p.controller, p.host, KindOffer)); !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("stalled write: %v", err)
	}
}
