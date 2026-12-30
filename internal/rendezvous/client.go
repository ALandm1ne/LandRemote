package rendezvous

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClientConfig configures the reconnecting WSS rendezvous client.
type ClientConfig struct {
	URL          string
	CertPin      string
	Token        string
	Identity     *Identity
	DialPolicy   DialPolicy
	PolicyGen    uint64
	TLSConfig    *tls.Config // optional override (e.g. tests); derived from CertPin if nil
	PingInterval time.Duration
	PongTimeout  time.Duration
	MinBackoff   time.Duration
	MaxBackoff   time.Duration
}

func (c *ClientConfig) defaults() error {
	if strings.TrimSpace(c.URL) == "" {
		return errors.New("signal client: missing URL")
	}
	if c.Identity == nil {
		return errors.New("signal client: missing Identity")
	}
	if c.PingInterval <= 0 {
		c.PingInterval = 15 * time.Second
	}
	if c.PongTimeout <= 0 {
		c.PongTimeout = 10 * time.Second
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = 500 * time.Millisecond
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 30 * time.Second
	}
	if c.TLSConfig != nil && c.CertPin != "" {
		return &TransportError{Class: FailureConfiguration, Err: errors.New("signal client: conflicting TLS and pin settings")}
	}
	if c.TLSConfig == nil && strings.HasPrefix(strings.ToLower(c.URL), "wss://") {
		tlsCfg, err := ClientTLSConfig(c.CertPin, "")
		if err != nil {
			return &TransportError{Class: FailureConfiguration, Err: err}
		}
		c.TLSConfig = tlsCfg
	}
	return nil
}

// PresenceToken identifies the local observation even when a replacement
// client starts its sequence at the same value as the retired one.
type PresenceToken struct {
	SourceInstanceID uint64
	PolicyGen        uint64
	Seq              uint64
}

var signalSourceID atomic.Uint64

func NextSourceInstanceID() uint64 { return signalSourceID.Add(1) }

// RelayMessage is an incoming E2E envelope delivered by the rendezvous server.
type RelayMessage struct {
	From     string
	Envelope Envelope
	// Local receive context only. A queued status from a retired connection
	// must not become current when the same peer comes online again.
	PresenceVersion   uint64        `json:"-"`
	PresenceToken     PresenceToken `json:"-"`
	Inbound           string        `json:"-"`
	BindingID         uint64        `json:"-"`
	RouteGen          uint64        `json:"-"`
	connectionVersion uint64
}

// PeerPresence is a snapshot for one watched peer. Version changes across
// connections and presence transitions, but not duplicate Watch replies.
type PeerPresence struct {
	PresenceToken PresenceToken `json:"-"`
	Version       uint64
	Known         bool
	Online        bool
}

// ClientEventType describes signaling transport and peer presence transitions.
type ClientEventType string

const (
	EventSignalUp     ClientEventType = "signal_up"
	EventSignalDown   ClientEventType = "signal_down"
	EventPeerOnline   ClientEventType = "peer_online"
	EventPeerOffline  ClientEventType = "peer_offline"
	EventRelayOffline ClientEventType = "relay_offline"
)

type ClientEvent struct {
	Type ClientEventType
	Peer string
	Err  error
}

// Client maintains a decoupled, auto-reconnecting WSS connection to the
// rendezvous server, keeping signaling availability independent of media state.
type Client struct {
	cfg      ClientConfig
	sourceID uint64
	incoming chan RelayMessage
	events   chan ClientEvent

	mu              sync.Mutex
	ws              *WSConn
	pair            *pendingPair
	connected       bool
	watched         map[string]struct{}
	presence        map[string]PeerPresence
	version         uint64
	connVersion     uint64
	presenceChanged chan struct{}
	connCh          chan struct{} // closed while connected; replaced on disconnect
	retryNow        chan struct{} // coalesced endpoint recovery notifications
	quarantineErr   error
	authRetry       chan struct{}
	networkGen      uint64
	cancelConn      context.CancelFunc
	stopOnce        sync.Once
	cancel          context.CancelFunc
	done            chan struct{}
}

func StartClient(parent context.Context, cfg ClientConfig) (*Client, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	c := &Client{
		cfg:             cfg,
		sourceID:        NextSourceInstanceID(),
		incoming:        make(chan RelayMessage, 64),
		events:          make(chan ClientEvent, 32),
		watched:         make(map[string]struct{}),
		presence:        make(map[string]PeerPresence),
		presenceChanged: make(chan struct{}, 1),
		connCh:          make(chan struct{}),
		retryNow:        make(chan struct{}, 1),
		cancel:          cancel,
		done:            make(chan struct{}),
	}
	go c.run(ctx)
	return c, nil
}

func (c *Client) Close() {
	c.stopOnce.Do(func() {
		c.cancel()
		c.mu.Lock()
		ws := c.ws
		c.mu.Unlock()
		if ws != nil {
			_ = ws.Close()
		}
	})
	<-c.done
}

func (c *Client) Incoming() <-chan RelayMessage { return c.incoming }
func (c *Client) Events() <-chan ClientEvent    { return c.events }

func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// CurrentRelay rejects queued relays from a replaced socket even when the
// pool entry, peer and application-level epoch survive reconnection.
func (c *Client) CurrentRelay(m RelayMessage) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected && m.connectionVersion == c.connVersion &&
		m.PresenceToken.SourceInstanceID == c.sourceID
}

func (c *Client) AuthQuarantined() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quarantineErr != nil
}

// RetryAuth is an explicit user retry. Endpoint changes and backoff wakeups
// can never clear a certificate or credential failure.
func (c *Client) RetryAuth() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.quarantineErr != nil {
		c.quarantineErr = nil
		c.connCh = make(chan struct{})
		close(c.authRetry)
		c.authRetry = nil
	}
}

// InvalidateNetwork detaches the active socket synchronously and prevents
// an in-flight dial from publishing a connection from the old generation.
// The client's loop remains the sole reconnect owner, including in quarantine.
func (c *Client) InvalidateNetwork() {
	c.mu.Lock()
	c.networkGen++
	cancel, ws := c.cancelConn, c.ws
	if ws != nil {
		c.disconnectLocked()
	}
	c.mu.Unlock()
	if ws != nil {
		// No WebSocket or TLS close frame over the withdrawn egress.
		ws.abort()
	}
	if cancel != nil {
		cancel()
	}
	c.ReconnectNow()
}

// ReconnectNow interrupts reconnect backoff. A recovery during a dial is
// remembered if the dial fails, and discarded if it authenticates.
func (c *Client) ReconnectNow() {
	c.reconnect(netip.Addr{})
}

// EndpointAvailable also retires a socket still bound to the old media
// address. Signaling may use another interface, or may already be back.
func (c *Client) EndpointAvailable(previous, current netip.Addr) {
	if previous == current || !previous.IsValid() || previous.IsUnspecified() {
		c.ReconnectNow()
		return
	}
	c.reconnect(previous)
}

func (c *Client) reconnect(departed netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connected {
		if !departed.IsValid() {
			return
		}
		ws := c.ws
		addr, ok := ws.conn.LocalAddr().(*net.TCPAddr)
		if !ok || addr.AddrPort().Addr().Unmap() != departed.Unmap() {
			return
		}
		// Don't block endpoint monitoring on a WebSocket close handshake.
		c.disconnectLocked()
		go ws.Close()
	}
	select {
	case c.retryNow <- struct{}{}:
	default:
	}
}

func (c *Client) PeerOnline(peerID string) bool {
	return c.PeerPresence(peerID).Online
}

// PresenceChanged coalesces updates for the status tracker independently of
// the best-effort Events queue. On wake, read all watched peers' snapshots.
func (c *Client) PresenceChanged() <-chan struct{} { return c.presenceChanged }

func (c *Client) PeerPresence(peerID string) PeerPresence {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peerPresenceLocked(peerID)
}

func (c *Client) peerPresenceLocked(peerID string) PeerPresence {
	p, ok := c.presence[peerID]
	if !ok {
		p.Version = c.connVersion
	}
	p.PresenceToken = PresenceToken{SourceInstanceID: c.sourceID, PolicyGen: c.cfg.PolicyGen, Seq: p.Version}
	return p
}

func (c *Client) changedLocked() uint64 {
	c.version++
	select {
	case c.presenceChanged <- struct{}{}:
	default:
	}
	return c.version
}

// A relay miss is a hint. Suspend an online claim until a new Watch reply
// confirms it, even when the event queue has no room for the hint.
func (c *Client) updatePresence(ws *WSConn, msg WireMessage) bool {
	peer := msg.Peer
	known := msg.Type == WirePresence
	if !known {
		peer = msg.To
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, watched := c.watched[peer]; !watched || c.ws != ws {
		return false
	}
	prev := c.presence[peer]
	if !known && !prev.Online {
		return false
	}
	online := known && msg.Online
	if prev.Known != known || prev.Online != online || (online && msg.Replaced) {
		c.presence[peer] = PeerPresence{Version: c.changedLocked(), Known: known, Online: online}
	}
	return true
}

// Watch subscribes to presence updates for peerID and persists across WSS reconnects.
func (c *Client) Watch(peerID string) {
	peerID = strings.ToLower(strings.TrimSpace(peerID))
	c.mu.Lock()
	c.watched[peerID] = struct{}{}
	ws := c.ws
	connected := c.connected
	c.mu.Unlock()
	if connected && ws != nil {
		if raw, err := marshalWire(WireMessage{Type: WireWatch, Peer: peerID}); err == nil {
			_ = ws.WriteText(raw)
		}
	}
}

// WaitConnected blocks until the WSS signaling channel is authenticated or ctx expires.
func (c *Client) WaitConnected(ctx context.Context) error {
	for {
		c.mu.Lock()
		if err := c.quarantineErr; err != nil {
			c.mu.Unlock()
			return err
		}
		if c.connected {
			c.mu.Unlock()
			return nil
		}
		ch := c.connCh
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			err := c.quarantineErr
			c.mu.Unlock()
			if err != nil {
				return err
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &TransportError{Class: FailureAvailability, Err: ctx.Err()}
			}
			return ctx.Err()
		case <-c.done:
			return &TransportError{Class: FailureAvailability, Err: errors.New("signal client closed")}
		case <-ch:
		}
	}
}

// SendRelay transmits an E2E-signed envelope over the current WSS connection.
func (c *Client) SendRelay(to string, env Envelope) error {
	c.mu.Lock()
	ws := c.ws
	connected := c.connected
	quarantined := c.quarantineErr
	c.mu.Unlock()
	if quarantined != nil {
		return quarantined
	}
	if !connected || ws == nil {
		return &TransportError{Class: FailureAvailability, Err: errors.New("signal client: not connected")}
	}
	raw, err := marshalWire(WireMessage{
		Type:     WireRelay,
		To:       to,
		Envelope: &env,
	})
	if err != nil {
		return err
	}
	if err := ws.WriteText(raw); err != nil {
		return &TransportError{Class: FailureCommitUnknown, Stage: CommitEnvelopeSent, Err: err}
	}
	return nil
}

func (c *Client) emit(ev ClientEvent) {
	select {
	case c.events <- ev:
	default:
	}
}

func (c *Client) run(ctx context.Context) {
	defer close(c.done)
	backoff := c.cfg.MinBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		connCtx, cancel := context.WithCancel(ctx)
		c.mu.Lock()
		gen := c.networkGen
		c.cancelConn = cancel
		c.mu.Unlock()
		ws, err := dialAndAuth(connCtx, c.cfg)
		var retry chan struct{}
		c.mu.Lock()
		stale := gen != c.networkGen || ctx.Err() != nil
		if err == nil && !stale {
			c.setConnectedLocked(ws)
		} else {
			c.cancelConn = nil
			switch ClassifyTransportError(err) {
			case FailureCredential, FailureSecurity, FailureAuthorization, FailureConfiguration:
				retry = make(chan struct{})
				c.quarantineErr, c.authRetry = err, retry
				close(c.connCh)
			}
		}
		c.mu.Unlock()
		if err != nil {
			cancel()
			c.emit(ClientEvent{Type: EventSignalDown, Err: err})
			if retry != nil {
				select {
				case <-ctx.Done():
					return
				case <-retry:
					backoff = c.cfg.MinBackoff
					continue
				}
			}
			backoff = c.waitRetry(ctx, backoff)
			continue
		}
		if stale {
			cancel()
			ws.abort()
			continue
		}
		backoff = c.cfg.MinBackoff
		c.emit(ClientEvent{Type: EventSignalUp})

		// Re-subscribe all watched peers after connect/reconnect.
		c.mu.Lock()
		peers := make([]string, 0, len(c.watched))
		for p := range c.watched {
			peers = append(peers, p)
		}
		c.mu.Unlock()
		for _, p := range peers {
			if raw, err := marshalWire(WireMessage{Type: WireWatch, Peer: p}); err == nil {
				_ = ws.WriteText(raw)
			}
		}

		readErr := c.serveConn(connCtx, ws)
		cancel()
		c.setDisconnected(ws)
		c.emit(ClientEvent{Type: EventSignalDown, Err: readErr})
		if ctx.Err() != nil {
			return
		}
		c.waitRetry(ctx, backoff)
	}
}

func (c *Client) setConnected(ws *WSConn) {
	c.mu.Lock()
	c.setConnectedLocked(ws)
	c.mu.Unlock()
}

func (c *Client) setConnectedLocked(ws *WSConn) {
	select {
	case <-c.retryNow:
	default:
	}
	c.ws = ws
	c.connected = true
	c.connVersion = c.changedLocked()
	close(c.connCh)
}

func (c *Client) setDisconnected(ws *WSConn) {
	c.mu.Lock()
	if c.ws == ws {
		c.disconnectLocked()
	}
	c.mu.Unlock()
	_ = ws.Close()
}

func (c *Client) disconnectLocked() {
	if c.pair != nil {
		close(c.pair.lost)
		c.pair = nil
	}
	c.cancelConn = nil
	c.ws = nil
	c.connected = false
	c.connCh = make(chan struct{})
	clear(c.presence)
	c.connVersion = c.changedLocked()
}

func (c *Client) serveConn(ctx context.Context, ws *WSConn) error {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Cancel blocked ReadMessage when context ends.
	go func() {
		<-connCtx.Done()
		_ = ws.Close()
	}()

	// Periodic WebSocket Ping keepalive.
	go func() {
		ticker := time.NewTicker(c.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if err := ws.WritePing([]byte("lr")); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	readTimeout := c.cfg.PingInterval + c.cfg.PongTimeout
	refreshDeadline := func() {
		_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
	}
	ws.SetOnPong(refreshDeadline)
	refreshDeadline()

	for {
		raw, err := ws.ReadMessage()
		if err != nil {
			return err
		}
		refreshDeadline()
		var msg WireMessage
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		switch msg.Type {
		case WirePairPeer, WirePairWait, WireError:
			c.mu.Lock()
			if p := c.pair; p != nil && c.ws == ws && p.id == msg.PairID {
				select {
				case p.replies <- msg:
				default:
					c.mu.Unlock()
					return errWSProtocol
				}
			}
			c.mu.Unlock()
		case WireRelay:
			if msg.Envelope != nil {
				c.mu.Lock()
				if c.ws != ws {
					c.mu.Unlock()
					return errWSClosed
				}
				p := c.peerPresenceLocked(msg.From)
				relay := RelayMessage{
					From: msg.From, Envelope: *msg.Envelope, PresenceVersion: p.Version,
					PresenceToken: p.PresenceToken, connectionVersion: c.connVersion,
				}
				c.mu.Unlock()
				select {
				case c.incoming <- relay:
				case <-connCtx.Done():
					return connCtx.Err()
				}
			}
		case WirePresence:
			if !c.updatePresence(ws, msg) {
				continue
			}
			if msg.Online {
				c.emit(ClientEvent{Type: EventPeerOnline, Peer: msg.Peer})
			} else {
				c.emit(ClientEvent{Type: EventPeerOffline, Peer: msg.Peer})
			}
		case WireRelayError:
			if msg.Code == "peer_offline" {
				if c.updatePresence(ws, msg) {
					c.Watch(msg.To)
				}
				c.emit(ClientEvent{Type: EventRelayOffline, Peer: msg.To})
			}
		}
	}
}

func dialAndAuth(ctx context.Context, cfg ClientConfig) (*WSConn, error) {
	ws, err := DialWSWithPolicy(ctx, cfg.URL, cfg.TLSConfig, defaultMaxWSMessage, cfg.DialPolicy)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, ws.abort)
	defer stop()
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := ws.ReadMessage()
	if err != nil {
		ws.Close()
		return nil, fmt.Errorf("signal auth challenge: %w", err)
	}
	var chal WireMessage
	if json.Unmarshal(raw, &chal) != nil || chal.Type != WireChallenge || len(chal.Nonce) < 16 {
		ws.Close()
		if chal.Type == WireError {
			return nil, &TransportError{Class: FailureCredential, Err: errors.New("signal auth rejected")}
		}
		return nil, &TransportError{Class: FailureSecurity, Err: errors.New("signal auth: invalid server challenge")}
	}
	authBytes, err := marshalWire(buildAuthMessage(cfg.Identity, chal.Nonce, cfg.Token))
	if err != nil {
		ws.Close()
		return nil, err
	}
	if err := ws.WriteText(authBytes); err != nil {
		ws.Close()
		return nil, fmt.Errorf("signal auth write: %w", err)
	}
	raw, err = ws.ReadMessage()
	if err != nil {
		ws.Close()
		return nil, fmt.Errorf("signal auth reply: %w", err)
	}
	var reply WireMessage
	if json.Unmarshal(raw, &reply) != nil {
		ws.Close()
		return nil, &TransportError{Class: FailureSecurity, Err: errors.New("signal auth: malformed reply")}
	}
	// No relay or presence processing is allowed before this first reply.
	if reply.Type != WireAuthOK {
		ws.Close()
		return nil, &TransportError{Class: FailureCredential, Err: errors.New("signal auth rejected")}
	}
	ws.livePair = reply.LivePair
	_ = ws.SetReadDeadline(time.Time{})
	return ws, nil
}

// waitRetry returns the delay to use after the next failed dial.
func (c *Client) waitRetry(ctx context.Context, d time.Duration) time.Duration {
	var b [4]byte
	_, _ = rand.Read(b[:])
	// ±25% jitter
	frac := float64(binary.BigEndian.Uint32(b[:])%500)/1000.0 + 0.75
	wait := time.Duration(float64(d) * frac)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return 0
	case <-c.retryNow:
		return c.cfg.MinBackoff
	case <-t.C:
		return min(d*2, c.cfg.MaxBackoff)
	}
}

// PairResult holds the verified peer record and 6-digit visual SAS from pairing.
type PairResult struct {
	Peer PeerRecord
	SAS  string
}

// PairOptions applies to a single attempt. Open selects the slot opener (host)
// or joiner (controller), including SAS ordering. Role defaults to that side's
// one-way role. Both sides must explicitly choose RoleBoth to pair both ways.
type PairOptions struct {
	Open   bool
	Role   string
	Code   string
	Label  string
	TTL    time.Duration
	OnWait func()
}

type pairRoles struct {
	open        bool
	local, peer string
}

func rolesForPair(open bool, role string) (pairRoles, error) {
	local, peer := RoleController, RoleHost
	if open {
		local, peer = peer, local
	}
	switch role {
	case "", local:
		return pairRoles{open, local, peer}, nil
	case RoleBoth:
		return pairRoles{open, RoleBoth, RoleBoth}, nil
	default:
		return pairRoles{}, errors.New("pair: invalid role for this side")
	}
}

// RunPairHost opens a one-time pairing slot on the rendezvous server and waits for
// the controller to join with the matching out-of-band pairing code.
func RunPairHost(ctx context.Context, cfg ClientConfig, code, label string, ttl time.Duration) (PairResult, error) {
	return RunPairHostWithWait(ctx, cfg, code, label, ttl, nil)
}

// RunPairHostWithWait publishes the code only once the server owns the slot.
func RunPairHostWithWait(ctx context.Context, cfg ClientConfig, code, label string, ttl time.Duration, onWait func()) (PairResult, error) {
	return Pair(ctx, cfg, PairOptions{Open: true, Code: code, Label: label, TTL: ttl, OnWait: onWait})
}

// RunPairController joins a host's one-time pairing slot using the out-of-band code.
func RunPairController(ctx context.Context, cfg ClientConfig, code, label string) (PairResult, error) {
	return Pair(ctx, cfg, PairOptions{Code: code, Label: label})
}

// Pair uses a dedicated signaling connection for a single pairing attempt.
func Pair(ctx context.Context, cfg ClientConfig, opts PairOptions) (PairResult, error) {
	if err := cfg.defaults(); err != nil {
		return PairResult{}, err
	}
	roles, err := rolesForPair(opts.Open, opts.Role)
	if err != nil {
		return PairResult{}, err
	}
	req, err := pairRequest(cfg.Identity, roles, opts)
	if err != nil {
		return PairResult{}, err
	}
	ws, err := dialAndAuth(ctx, cfg)
	if err != nil {
		return PairResult{}, err
	}
	defer ws.Close()

	stop := context.AfterFunc(ctx, ws.abort)
	defer stop()

	reqBytes, err := marshalWire(req)
	if err != nil {
		return PairResult{}, err
	}
	if err := ws.WriteText(reqBytes); err != nil {
		return PairResult{}, err
	}

	for {
		if dl, ok := ctx.Deadline(); ok {
			_ = ws.SetReadDeadline(dl)
		}
		raw, err := ws.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return PairResult{}, ctx.Err()
			}
			return PairResult{}, fmt.Errorf("pair read: %w", err)
		}
		var reply WireMessage
		if json.Unmarshal(raw, &reply) != nil {
			return PairResult{}, errors.New("pair: malformed server reply")
		}
		switch reply.Type {
		case WirePairWait:
			if opts.OnWait != nil {
				opts.OnWait()
				opts.OnWait = nil
			}
			continue
		case WireError:
			return PairResult{}, pairReplyError(reply.Code)
		case WirePairPeer:
			return verifyPairReply(cfg.Identity, roles, opts.Code, reply)
		}
	}
}

func verifyPairReply(id *Identity, roles pairRoles, code string, reply WireMessage) (PairResult, error) {
	if reply.PairMsg == nil {
		return PairResult{}, errors.New("pair: missing peer payload")
	}
	// In both mode the expected and local role are identical. Reject a
	// reflected, otherwise valid signed message from this same device.
	if reply.PairMsg.DeviceID == id.DeviceID {
		return PairResult{}, errors.New("pair: cannot pair with self")
	}
	peerPub, err := VerifyPairMessage(code, *reply.PairMsg, roles.peer, time.Now())
	if err != nil {
		return PairResult{}, err
	}
	revoked := false
	rec := PeerRecord{
		DeviceID: reply.PairMsg.DeviceID,
		PubKey:   reply.PairMsg.PubKey,
		Role:     roles.peer,
		Label:    reply.PairMsg.Label,
		PairedAt: time.Now().UTC().Unix(),
		Revoked:  &revoked,
	}
	var sas string
	if roles.open {
		sas = PairSAS(id.Public, peerPub, code)
	} else {
		sas = PairSAS(peerPub, id.Public, code)
	}
	return PairResult{Peer: rec, SAS: sas}, nil
}

var ErrPairRateLimited = errors.New("pair_rate_limited")
var errPairUnavailable = errors.New("signal: pairing unavailable")

func pairReplyError(code string) error {
	if code == "pair_rate_limited" {
		return ErrPairRateLimited
	}
	return fmt.Errorf("pair failed: %s", code)
}

func pairRequest(id *Identity, roles pairRoles, opts PairOptions) (WireMessage, error) {
	slot, err := PairSlotHash(opts.Code)
	if err != nil {
		return WireMessage{}, err
	}
	msg, err := SignPairMessage(opts.Code, id, roles.local, opts.Label, time.Now())
	if err != nil {
		return WireMessage{}, err
	}
	req := WireMessage{Type: WirePairJoin, Slot: slot, PairMsg: &msg}
	if roles.open {
		req.Type = WirePairOpen
		req.TTL = int((opts.TTL + time.Second - 1) / time.Second)
		if req.TTL <= 0 {
			req.TTL = 120
		}
	}
	return req, nil
}

// A new nonce identifies each attempt even when a code is reused. Never
// deliver a cancelled attempt's late response to a new waiter.
type pendingPair struct {
	id      string
	replies chan WireMessage
	lost    chan struct{}
}

func (c *Client) canPairLocked() bool {
	return c.connected && c.ws != nil && c.ws.livePair && c.pair == nil && c.quarantineErr == nil
}

// CanPair reports whether the authenticated server supports correlated
// replies and cancellation, and the connection has no active waiter.
func (c *Client) CanPair() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canPairLocked()
}

// PairHost reserves a slot on the current connection and acknowledges it via onWait.
func (c *Client) PairHost(ctx context.Context, code, label string, ttl time.Duration, onWait func()) (PairResult, error) {
	return c.Pair(ctx, PairOptions{Open: true, Code: code, Label: label, TTL: ttl, OnWait: onWait})
}

// PairController joins a slot without changing presence or reconnect ownership.
func (c *Client) PairController(ctx context.Context, code, label string) (PairResult, error) {
	return c.Pair(ctx, PairOptions{Code: code, Label: label})
}

// Pair uses the client's existing authenticated connection.
func (c *Client) Pair(ctx context.Context, opts PairOptions) (PairResult, error) {
	if err := ctx.Err(); err != nil {
		return PairResult{}, err
	}
	roles, err := rolesForPair(opts.Open, opts.Role)
	if err != nil {
		return PairResult{}, err
	}
	if roles.open {
		if opts.TTL <= 0 || opts.TTL > 180*time.Second {
			opts.TTL = 120 * time.Second
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.TTL)
		defer cancel()
	}
	c.mu.Lock()
	if !c.canPairLocked() {
		c.mu.Unlock()
		return PairResult{}, errPairUnavailable
	}
	ws := c.ws
	c.mu.Unlock()
	req, err := pairRequest(c.cfg.Identity, roles, opts)
	if err != nil {
		return PairResult{}, err
	}
	req.PairID = req.PairMsg.Nonce
	p := &pendingPair{id: req.PairID, replies: make(chan WireMessage, 2), lost: make(chan struct{})}
	c.mu.Lock()
	if c.ws != ws || !c.canPairLocked() {
		c.mu.Unlock()
		return PairResult{}, errPairUnavailable
	}
	c.pair = p
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.pair == p {
			c.pair = nil
		}
		c.mu.Unlock()
	}()
	raw, err := marshalWire(req)
	if err != nil {
		return PairResult{}, err
	}
	if err = ws.WriteText(raw); err != nil {
		return PairResult{}, err
	}
	if roles.open {
		defer func() {
			if ctx.Err() != nil {
				cancel, _ := marshalWire(WireMessage{Type: WirePairCancel, Slot: req.Slot, PairID: p.id})
				_ = ws.WriteText(cancel)
			}
		}()
	}
	waiting := !roles.open
	for {
		select {
		case <-ctx.Done():
			return PairResult{}, ctx.Err()
		case <-p.lost:
			return PairResult{}, errPairUnavailable
		case reply := <-p.replies:
			if err := ctx.Err(); err != nil {
				return PairResult{}, err
			}
			c.mu.Lock()
			current := c.pair == p && c.ws == ws
			c.mu.Unlock()
			if !current {
				return PairResult{}, errPairUnavailable
			}
			switch reply.Type {
			case WirePairWait:
				if waiting {
					return PairResult{}, errWSProtocol
				}
				waiting = true
				if opts.OnWait != nil {
					opts.OnWait()
				}
			case WireError:
				return PairResult{}, pairReplyError(reply.Code)
			case WirePairPeer:
				if !waiting {
					return PairResult{}, errWSProtocol
				}
				return verifyPairReply(c.cfg.Identity, roles, opts.Code, reply)
			}
		}
	}
}
