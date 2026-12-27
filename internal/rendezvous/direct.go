package rendezvous

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	directHandshakeLimit = 4096
	directMessageLimit   = defaultMaxWSMessage
	directReplayLimit    = 4096
)

var (
	ErrDirectFrame      = errors.New("direct: invalid or oversized frame")
	ErrDirectReplayFull = errors.New("direct: replay window full")
)

// DirectConfig requires a live pairing check on both peers. AuthorizePeer
// should consult CheckAllowed and the expected pairing role. It may be called
// concurrently and must deny access on lookup errors.
type DirectConfig struct {
	Identity         *Identity
	AuthorizePeer    func(peerDeviceID string) bool
	DialPolicy       DialPolicy
	OnStage          func(CommitStage) // synchronous, bounded state updates only
	History          *DirectHistory    // share across all listeners for this identity
	HandshakeTimeout time.Duration
	IOTimeout        time.Duration
	ReadTimeout      time.Duration // optional longer idle period for quiet media sessions
}

func (cfg *DirectConfig) init() error {
	id := cfg.Identity
	if id == nil || len(id.Private) != ed25519.PrivateKeySize || len(id.Public) != ed25519.PublicKeySize ||
		!id.Private.Public().(ed25519.PublicKey).Equal(id.Public) || DeviceIDFromPublic(id.Public) != id.DeviceID ||
		!ed25519.NewKeyFromSeed(id.Private.Seed()).Equal(id.Private) {
		return errors.New("direct: invalid local identity")
	}
	if cfg.AuthorizePeer == nil {
		return errors.New("direct: missing peer authorizer")
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.IOTimeout <= 0 {
		cfg.IOTimeout = 30 * time.Second
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = cfg.IOTimeout
	}
	return nil
}

type DirectListener struct {
	ln      net.Listener
	cfg     DirectConfig
	history DirectHistory
}

// NewDirectListener accepts TCP or a TLS-wrapped listener. Reuse the listener
// across sessions so its replay history survives reconnects.
func NewDirectListener(ln net.Listener, cfg DirectConfig) (*DirectListener, error) {
	if ln == nil {
		return nil, errors.New("direct: missing listener")
	}
	if err := cfg.init(); err != nil {
		return nil, err
	}
	l := &DirectListener{ln: ln, cfg: cfg}
	if l.cfg.History == nil {
		l.cfg.History = &l.history
	}
	return l, nil
}

func (l *DirectListener) Addr() net.Addr { return l.ln.Addr() }
func (l *DirectListener) Close() error   { return l.ln.Close() }

// Accept authenticates one connection. A peer rejection leaves the listener open.
func (l *DirectListener) Accept() (*DirectConn, error) {
	conn, err := l.ln.Accept()
	if err != nil {
		return nil, err
	}
	return l.Handshake(context.Background(), conn)
}

// Handshake takes ownership of an already accepted stream. Callers can use
// their own bounded accept loop and cancel individual handshakes.
func (l *DirectListener) Handshake(ctx context.Context, conn net.Conn) (*DirectConn, error) {
	return l.cfg.handshake(ctx, conn, l.accept)
}

// DirectDialer authenticates the intended peer independently of DNS and TLS.
// Configure TLSConfig before use, e.g. with ClientTLSConfig for a pinned leaf.
// A nil config uses system trust for tcp-tls. Raw tcp provides signatures but
// no confidentiality; use it only inside a separately encrypted network.
type DirectDialer struct {
	TLSConfig *tls.Config
	cfg       DirectConfig
}

func NewDirectDialer(cfg DirectConfig) (*DirectDialer, error) {
	if err := cfg.init(); err != nil {
		return nil, err
	}
	if cfg.History == nil {
		cfg.History = NewDirectHistory()
	}
	return &DirectDialer{cfg: cfg}, nil
}

func (d *DirectDialer) checkTarget(peerID, sessionID string, epoch uint64) error {
	if !validDirectSession(sessionID, epoch) {
		return ErrDirectFrame
	}
	if d.cfg.Identity == nil || !fullDeviceID.MatchString(peerID) || peerID == d.cfg.Identity.DeviceID || !d.cfg.AuthorizePeer(peerID) {
		return ErrPeerUnknown
	}
	return nil
}

// Dial connects only to the configured endpoint. ExternalHint is advertised
// metadata, never a replacement address or a source of peer identity.
func (d *DirectDialer) Dial(ctx context.Context, ep DirectEndpointSpec, peerID, sessionID string, epoch uint64) (*DirectConn, error) {
	if err := ep.validate(); err != nil {
		return nil, &TransportError{Class: FailureConfiguration, Err: err}
	}
	var cfg *tls.Config
	if ep.Transport == TransportTCPTLS {
		cfg = d.TLSConfig
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS13}
		}
	}
	return d.dial(ctx, net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)), cfg, peerID, sessionID, epoch)
}

// DialV2 binds TLS to the selected endpoint. Never inherit trust settings
// (notably a different endpoint's pin) from a previous route.
func (d *DirectDialer) DialV2(ctx context.Context, ep EndpointV2, peerID, sessionID string, epoch uint64) (*DirectConn, error) {
	cfg, err := endpointTLS(ep)
	if err != nil {
		return nil, &TransportError{Class: FailureConfiguration, Err: err}
	}
	return d.dial(ctx, net.JoinHostPort(ep.Host, strconv.Itoa(int(ep.Port))), cfg, peerID, sessionID, epoch)
}

func endpointTLS(ep EndpointV2) (*tls.Config, error) {
	if err := ep.validate(); err != nil {
		return nil, err
	}
	if ep.Transport == TransportTCP {
		return nil, nil
	}
	return ClientTLSConfig(ep.CertPinSHA256, ep.TLSName)
}

func (d *DirectDialer) dial(ctx context.Context, addr string, cfg *tls.Config, peerID, sessionID string, epoch uint64) (*DirectConn, error) {
	if err := d.checkTarget(peerID, sessionID, epoch); err != nil {
		return nil, directFailure(CommitNone, err)
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.HandshakeTimeout)
	defer cancel()
	conn, err := dialStream(ctx, d.cfg.DialPolicy, addr, cfg, d.cfg.OnStage)
	if err != nil {
		return nil, err
	}
	return d.Handshake(ctx, conn, peerID, sessionID, epoch)
}

// Handshake takes ownership of a connected stream, including on failure.
func (d *DirectDialer) Handshake(ctx context.Context, conn net.Conn, peerID, sessionID string, epoch uint64) (*DirectConn, error) {
	stage := CommitTCPConnected
	if _, ok := conn.(*tls.Conn); ok {
		stage = CommitTLSVerified
	}
	advance := func(next CommitStage) {
		stage = next
		if d.cfg.OnStage != nil {
			d.cfg.OnStage(next)
		}
	}
	dc, err := d.cfg.handshake(ctx, conn, func(conn net.Conn) (*DirectConn, error) {
		if err := d.checkTarget(peerID, sessionID, epoch); err != nil {
			return nil, err
		}
		return d.connect(conn, peerID, sessionID, epoch, advance)
	})
	if err != nil {
		return nil, directFailure(stage, err)
	}
	return dc, nil
}

func (cfg DirectConfig) handshake(ctx context.Context, conn net.Conn, exchange func(net.Conn) (*DirectConn, error)) (*DirectConn, error) {
	if conn == nil {
		return nil, errors.New("direct: missing connection")
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.HandshakeTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	stop := context.AfterFunc(ctx, func() { abortStream(conn) })
	var dc *DirectConn
	err := conn.SetDeadline(deadline)
	if err == nil && ctx.Err() == nil {
		dc, err = exchange(conn)
	}
	stop()
	if err == nil {
		err = ctx.Err()
	} else if ctx.Err() != nil && (errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed)) {
		// A cancellation racing the socket deadline can surface as a
		// closed stream. Preserve both the socket result and the timeout.
		err = errors.Join(err, ctx.Err())
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return dc, nil
}

// Separate roles prevent reflection. The signed final acknowledgment means a
// successful Dial also confirms the server accepted the client's proof.
type directHello struct {
	Public    ed25519.PublicKey `json:"public"`
	Nonce     []byte            `json:"nonce"`
	Timestamp int64             `json:"ts"`
}

type directRequest struct {
	directHello
	To        string `json:"to"`
	SessionID string `json:"session_id"`
	Epoch     uint64 `json:"epoch"`
}

type directChallenge struct {
	directHello
	Sig []byte `json:"sig"`
}

type directProof struct {
	Sig []byte `json:"sig"`
}

func newDirectHello(id *Identity) directHello {
	nonce := make([]byte, 32)
	rand.Read(nonce)
	return directHello{Public: id.Public, Nonce: nonce, Timestamp: time.Now().Unix()}
}

func validDirectSession(session string, epoch uint64) bool {
	return epoch > 0 && len(session) <= 128 && validSetting(session)
}

func (cfg DirectConfig) checkHello(h directHello, expected string) (string, error) {
	if len(h.Public) != ed25519.PublicKeySize || len(h.Nonce) != 32 {
		return "", ErrDirectFrame
	}
	if skew := time.Since(time.Unix(h.Timestamp, 0)); skew < -MaxClockSkew || skew > MaxClockSkew {
		return "", ErrClockSkew
	}
	peer := DeviceIDFromPublic(h.Public)
	if peer == cfg.Identity.DeviceID || (expected != "" && peer != expected) || !cfg.AuthorizePeer(peer) {
		return "", ErrPeerUnknown
	}
	return peer, nil
}

// Both IDs are computed from the keys used to verify the signatures. All
// variable-length fields use the same canonical encoding as signed envelopes.
func directTranscript(req directRequest, server directHello) []byte {
	var b bytes.Buffer
	b.WriteString("landremote-direct-v1\x00")
	for _, h := range []directHello{req.directHello, server} {
		writeLenPrefixed(&b, []byte(DeviceIDFromPublic(h.Public)))
		writeLenPrefixed(&b, h.Nonce)
		b.Write(binary.BigEndian.AppendUint64(nil, uint64(h.Timestamp)))
	}
	writeLenPrefixed(&b, []byte(req.SessionID))
	b.Write(binary.BigEndian.AppendUint64(nil, req.Epoch))
	return b.Bytes()
}

func directSigningBytes(transcript []byte, role string) []byte {
	var b bytes.Buffer
	b.Write(transcript)
	writeLenPrefixed(&b, []byte(role))
	return b.Bytes()
}

func (l *DirectListener) accept(conn net.Conn) (*DirectConn, error) {
	var req directRequest
	if err := readDirectFrame(conn, directHandshakeLimit, &req); err != nil {
		return nil, err
	}
	id := l.cfg.Identity
	if req.To != id.DeviceID {
		return nil, ErrWrongRecipient
	}
	if !validDirectSession(req.SessionID, req.Epoch) {
		return nil, ErrDirectFrame
	}
	peer, err := l.cfg.checkHello(req.directHello, "")
	if err != nil {
		return nil, err
	}
	server := newDirectHello(id)
	transcript := directTranscript(req, server)
	challenge := directChallenge{server, ed25519.Sign(id.Private, directSigningBytes(transcript, "server"))}
	if err := writeDirectFrame(conn, directHandshakeLimit, challenge); err != nil {
		return nil, err
	}
	var proof directProof
	if err := readDirectFrame(conn, directHandshakeLimit, &proof); err != nil {
		return nil, err
	}
	if !ed25519.Verify(req.Public, directSigningBytes(transcript, "client"), proof.Sig) {
		return nil, ErrBadSignature
	}
	if !l.cfg.AuthorizePeer(peer) {
		return nil, ErrPeerUnknown
	}
	record, err := l.cfg.History.accept(peer, req, req.directHello)
	if err != nil {
		return nil, err
	}
	ack := directProof{ed25519.Sign(id.Private, directSigningBytes(transcript, "accepted"))}
	if err := writeDirectFrame(conn, directHandshakeLimit, ack); err != nil {
		return nil, err
	}
	return newDirectConn(conn, l.cfg, req.Public, transcript, record), nil
}

func (d *DirectDialer) connect(conn net.Conn, peer, session string, epoch uint64, advance func(CommitStage)) (*DirectConn, error) {
	id := d.cfg.Identity
	req := directRequest{newDirectHello(id), peer, session, epoch}
	advance(CommitDirectReqWriteStarted)
	if err := writeDirectFrame(conn, directHandshakeLimit, req); err != nil {
		return nil, err
	}
	var server directChallenge
	if err := readDirectFrame(conn, directHandshakeLimit, &server); err != nil {
		return nil, err
	}
	if _, err := d.cfg.checkHello(server.directHello, peer); err != nil {
		return nil, err
	}
	transcript := directTranscript(req, server.directHello)
	if !ed25519.Verify(server.Public, directSigningBytes(transcript, "server"), server.Sig) {
		return nil, ErrBadSignature
	}
	advance(CommitChallengeVerified)
	proof := directProof{ed25519.Sign(id.Private, directSigningBytes(transcript, "client"))}
	advance(CommitClientProofWriteStarted)
	if err := writeDirectFrame(conn, directHandshakeLimit, proof); err != nil {
		return nil, err
	}
	var ack directProof
	if err := readDirectFrame(conn, directHandshakeLimit, &ack); err != nil {
		return nil, err
	}
	if !ed25519.Verify(server.Public, directSigningBytes(transcript, "accepted"), ack.Sig) {
		return nil, ErrBadSignature
	}
	if !d.cfg.AuthorizePeer(peer) {
		return nil, ErrPeerUnknown
	}
	record, err := d.cfg.History.accept(peer, req, server.directHello)
	if err != nil {
		return nil, err
	}
	advance(CommitAuthenticated)
	return newDirectConn(conn, d.cfg, server.Public, transcript, record), nil
}

// Only authenticated handshakes consume slots. Keep every nonce for the
// entire skew window, including future-dated messages. At capacity fail
// closed instead of evicting a nonce that could still be replayed.
type DirectHistory struct {
	mu      sync.Mutex
	records []*directRecord
}

func NewDirectHistory() *DirectHistory { return &DirectHistory{} }

type directRecord struct {
	peer, session, nonce string
	epoch                atomic.Uint64 // updated by the stream reader, checked on reconnect
	at                   time.Time
}

func (h *DirectHistory) accept(peer string, req directRequest, hello directHello) (*directRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if skew := now.Sub(time.Unix(hello.Timestamp, 0)); skew < -MaxClockSkew || skew > MaxClockSkew {
		return nil, ErrClockSkew
	}
	nonce := string(hello.Nonce)
	for len(h.records) > 0 && now.Sub(h.records[0].at) > 2*MaxClockSkew {
		h.records[0] = nil
		h.records = h.records[1:]
	}
	for _, r := range h.records {
		if r.peer != peer {
			continue
		}
		if r.nonce == nonce {
			return nil, ErrReplayedNonce
		}
		if r.session == req.SessionID && req.Epoch <= r.epoch.Load() {
			return nil, ErrStaleEpoch
		}
	}
	if len(h.records) >= directReplayLimit {
		return nil, ErrDirectReplayFull
	}
	record := &directRecord{peer: peer, session: req.SessionID, nonce: nonce, at: now}
	record.epoch.Store(req.Epoch)
	h.records = append(h.records, record)
	return record, nil
}

// DirectConn carries a single authenticated session. A reader and writer can
// run concurrently. Read errors and incomplete writes retire the stream.
// Keep using ReplayGuard for session-wide offer/terminal policy across
// transports and beyond the bounded handshake replay window.
type DirectConn struct {
	conn            net.Conn
	cfg             DirectConfig
	record          *directRecord
	public          ed25519.PublicKey
	epoch           uint64
	binding         [sha256.Size]byte
	readMu, writeMu sync.Mutex
	received        map[string]time.Time
}

func newDirectConn(conn net.Conn, cfg DirectConfig, pub ed25519.PublicKey, transcript []byte, record *directRecord) *DirectConn {
	return &DirectConn{conn: conn, cfg: cfg, public: pub, record: record,
		epoch: record.epoch.Load(), binding: sha256.Sum256(transcript), received: make(map[string]time.Time)}
}

func (c *DirectConn) PeerDeviceID() string { return c.record.peer }
func (c *DirectConn) SessionID() string    { return c.record.session }
func (c *DirectConn) Epoch() uint64        { return c.epoch }
func (c *DirectConn) Close() error         { return c.conn.Close() }
func (c *DirectConn) Abort()               { abortStream(c.conn) }

// The normal E2E signature remains usable by the shared session code. A
// second signature binds it to the fresh challenges, preventing injection of
// valid envelopes captured on WSS or a previous connection.
type directPacket struct {
	Envelope Envelope `json:"envelope"`
	Sig      []byte   `json:"sig"`
}

func (c *DirectConn) packetBytes(env Envelope) []byte {
	var b bytes.Buffer
	b.WriteString("landremote-direct-envelope-v1\x00")
	b.Write(c.binding[:])
	writeLenPrefixed(&b, []byte(env.Sig))
	return b.Bytes()
}

func (c *DirectConn) verify(env Envelope, pub ed25519.PublicKey, from, to string) error {
	if !c.cfg.AuthorizePeer(c.PeerDeviceID()) {
		return ErrPeerUnknown
	}
	if env.SessionID != c.SessionID() {
		return ErrWrongRecipient
	}
	if env.Epoch < c.epoch {
		return ErrStaleEpoch
	}
	if len(env.Nonce) > 128 {
		return ErrDirectFrame
	}
	return VerifyEnvelope(env, pub, from, to, time.Now())
}

func (c *DirectConn) WriteEnvelope(env Envelope) error {
	id := c.cfg.Identity
	if err := c.verify(env, id.Public, id.DeviceID, c.PeerDeviceID()); err != nil {
		return directFailure(CommitAuthenticated, err)
	}
	packet := directPacket{env, ed25519.Sign(id.Private, c.packetBytes(env))}
	c.writeMu.Lock()
	err := c.conn.SetWriteDeadline(time.Now().Add(c.cfg.IOTimeout))
	if err == nil {
		err = writeDirectFrame(c.conn, directMessageLimit, packet)
	}
	c.writeMu.Unlock()
	if err != nil {
		_ = c.Close()
		return directFailure(CommitEnvelopeSent, err)
	}
	return nil
}

func (c *DirectConn) ReadEnvelope() (Envelope, error) {
	c.readMu.Lock()
	var packet directPacket
	err := c.conn.SetReadDeadline(time.Now().Add(c.cfg.ReadTimeout))
	if err == nil {
		err = readDirectFrame(c.conn, directMessageLimit, &packet)
	}
	if err == nil {
		err = c.acceptPacket(packet)
	}
	c.readMu.Unlock()
	if err != nil {
		_ = c.Close()
		return Envelope{}, err
	}
	return packet.Envelope, nil
}

func (c *DirectConn) acceptPacket(packet directPacket) error {
	env := packet.Envelope
	if err := c.verify(env, c.public, c.PeerDeviceID(), c.cfg.Identity.DeviceID); err != nil {
		return err
	}
	if !ed25519.Verify(c.public, c.packetBytes(env), packet.Sig) {
		return ErrBadSignature
	}
	if env.Epoch < c.record.epoch.Load() {
		return ErrStaleEpoch
	}
	if _, seen := c.received[env.Nonce]; seen {
		return ErrReplayedNonce
	}
	now := time.Now()
	if len(c.received) >= directReplayLimit {
		for nonce, at := range c.received {
			if now.Sub(at) > 2*MaxClockSkew {
				delete(c.received, nonce)
			}
		}
		if len(c.received) >= directReplayLimit {
			return ErrDirectReplayFull
		}
	}
	c.received[env.Nonce] = now
	c.record.epoch.Store(env.Epoch)
	return nil
}

// Four-byte big-endian byte count. Check the unauthenticated length before
// allocating. An EOF between frames is clean, a partial frame is truncated.
func readDirectFrame(r io.Reader, limit uint32, dst any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > limit {
		return ErrDirectFrame
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r, raw); err != nil {
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid(raw) || dec.Decode(dst) != nil {
		return ErrDirectFrame
	}
	return nil
}

func writeDirectFrame(w io.Writer, limit int, value any) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return ErrDirectFrame
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(raw)))
	frame = append(frame, raw...)
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}
