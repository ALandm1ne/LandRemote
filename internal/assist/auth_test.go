package assist

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"
)

func handshakeConfig() HandshakeConfig {
	return HandshakeConfig{
		Origin: "wss://signal.example:443", AssistID: "976035642", Code: "ABCD2345",
		Attempt: [16]byte{1, 2, 3, 4}, Generation: [16]byte{9, 8, 7, 6},
	}
}

func TestTranscriptV1(t *testing.T) {
	// Independent length-prefixed encoding, with synthetic DER inputs. This
	// catches changes in field order or endianness shared by both peers.
	repeat := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	ex := exchange{
		attempt: [16]byte(repeat(1)), generation: [16]byte(repeat(2)), sessionID: [16]byte(repeat(3)),
		host:   hello{nonce: [32]byte(repeat(4)), publicKey: repeat(6), cert: &x509.Certificate{Raw: []byte("host certificate")}},
		helper: hello{nonce: [32]byte(repeat(5)), publicKey: repeat(7), cert: &x509.Certificate{Raw: []byte("helper certificate")}},
	}
	got := ex.transcript("wss://signal.example:443", "976035642")
	if hex.EncodeToString(got[:]) != "25e1c8d41f9801e79606f70096c8382572cb76a7ac97b8fccb55b2ac9cff46e1" {
		t.Fatalf("unexpected transcript: %x", got)
	}
}

type wireRecorder struct {
	net.Conn
	wire bytes.Buffer
}

func (r *wireRecorder) Write(p []byte) (int, error) {
	r.wire.Write(p)
	return r.Conn.Write(p)
}

func TestWrongCodeNoHostProof(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	host, helper := &wireRecorder{Conn: a}, &wireRecorder{Conn: b}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		cfg := handshakeConfig()
		cfg.Code = "ABCD2346"
		_, err := HandshakeHelper(ctx, helper, cfg)
		result <- err
	}()
	cfg := handshakeConfig()
	_, err := HandshakeHost(ctx, host, cfg)
	a.Close() // The helper needs EOF because no proof will be sent.
	if helperErr := <-result; helperErr == nil || !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("host=%v helper=%v", err, helperErr)
	}
	// Inspect independently of the protocol reader. Only H_INIT may be
	// present and its payload must end at the last DER byte.
	out := host.wire.Bytes()
	const certOffset = 4 + 1 + 16 + 16 + 32 + 32
	if len(out) < certOffset+2 || out[4] != 0x02 || int(binary.BigEndian.Uint32(out)) != len(out)-4 ||
		!bytes.Equal(out[5:21], cfg.Generation[:]) || int(binary.BigEndian.Uint16(out[certOffset:])) != len(out)-certOffset-2 {
		t.Fatalf("expected exactly H_INIT, got %d bytes", len(out))
	}
	if _, err := checkCertificate(out[certOffset+2:], true); err != nil {
		t.Fatal(err)
	}
	in := helper.wire.Bytes()
	if len(in) < 5 || in[4] != 0x01 {
		t.Fatal("missing C_INIT")
	}
	proofOffset := 4 + int(binary.BigEndian.Uint32(in))
	if len(in) != proofOffset+37 || !bytes.Equal(in[proofOffset:proofOffset+5], []byte{0, 0, 0, 33, 0x03}) {
		t.Fatal("helper did not send exactly one C_PROOF")
	}
}

func channelPair(t *testing.T) (*Channel, *Channel) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var helper *Channel
	result := make(chan error, 1)
	go func() {
		cfg := handshakeConfig()
		cfg.Code, cfg.AssistID, cfg.Origin = "abcd-2345", "976 035 642", "wss://Signal.example/v1/ws"
		cfg.Generation = [16]byte{}
		var err error
		helper, err = HandshakeHelper(ctx, b, cfg)
		if err != nil {
			b.Close()
		}
		result <- err
	}()
	host, err := HandshakeHost(ctx, a, handshakeConfig())
	if err != nil {
		a.Close()
	}
	if helperErr := <-result; err != nil || helperErr != nil {
		t.Fatalf("host=%v helper=%v", err, helperErr)
	}
	return host, helper
}

func TestHandshakeMutualTLSAndBinding(t *testing.T) {
	h, c := channelPair(t)
	if h.SessionID() == [16]byte{} || h.SessionID() != c.SessionID() || !h.HostPub().Equal(c.HostPub()) ||
		!h.HelperPub().Equal(c.HelperPub()) || h.HostPub().Equal(h.HelperPub()) {
		t.Fatal("channel identities do not agree")
	}
	exposed := h.HostPub()
	exposed[0] ^= 1
	if exposed.Equal(h.HostPub()) {
		t.Fatal("channel exposed mutable identity")
	}
	for _, ch := range []*Channel{h, c} {
		s := ch.conn.ConnectionState()
		if s.Version != tls.VersionTLS13 || s.NegotiatedProtocol != "landremote-assist/1" || s.DidResume ||
			len(s.VerifiedChains) == 0 || len(s.PeerCertificates) != 1 || ch.readSeq != 1 || ch.writeSeq != 1 {
			t.Fatal("missing mutual verification or exporter binding")
		}
		peer := h.HostPub()
		if ch == h {
			peer = c.HelperPub()
		}
		if !s.PeerCertificates[0].PublicKey.(ed25519.PublicKey).Equal(peer) {
			t.Fatal("wrong pinned key")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		from, to *Channel
		typ      byte
		payload  []byte
		seq      uint64
	}{
		{c, h, FrameOffer, []byte("{\"sdp\":\"v=0\"}"), 2},
		{h, c, FrameAnswer, []byte("v=0\r\n"), 2},
		{c, h, FrameCandidate, []byte("{}"), 3},
		{h, c, FrameReady, nil, 3},
		{c, h, FrameHeartbeat, make([]byte, 8), 4},
		{h, c, FrameHeartbeatAck, make([]byte, 8), 4},
		{h, c, FrameControlPolicy, []byte{1}, 5},
		{c, h, FrameBye, []byte{2}, 5},
	} {
		sent := make(chan error, 1)
		go func() { sent <- tc.from.WriteFrame(ctx, tc.typ, tc.payload) }()
		f, err := tc.to.ReadFrame(ctx)
		if sendErr := <-sent; err != nil || sendErr != nil {
			t.Fatalf("type %d send=%v read=%v", tc.typ, sendErr, err)
		}
		if f.Type != tc.typ || f.SessionID != h.SessionID() || f.Seq != tc.seq || !bytes.Equal(f.Payload, tc.payload) {
			t.Fatalf("bad frame: %+v", f)
		}
	}
}

func TestHandshakeCancellation(t *testing.T) {
	for _, fn := range []func(context.Context, net.Conn, HandshakeConfig) (*Channel, error){HandshakeHost, HandshakeHelper} {
		a, b := net.Pipe()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := fn(ctx, a, handshakeConfig())
		cancel()
		a.Close()
		b.Close()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("canceled handshake: %v", err)
		}
	}
}

func TestAuthPacketBoundsAndType(t *testing.T) {
	for _, input := range [][]byte{{0, 0, 0, 0}, {0, 0, 16, 1}, {0, 0, 0, 1, 0x02}} {
		if _, err := readAuth(bytes.NewReader(input), clientInit); !errors.Is(err, ErrProtocol) {
			t.Fatalf("accepted %x, error %v", input, err)
		}
	}
}
