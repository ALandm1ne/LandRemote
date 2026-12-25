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
	"time"
)

// ClientConfig configures the reconnecting WSS rendezvous client.
type ClientConfig struct {
	URL          string
	CertPin      string
	Token        string
	Identity     *Identity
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
	if c.TLSConfig == nil && strings.HasPrefix(strings.ToLower(c.URL), "wss://") {
		tlsCfg, err := ClientTLSConfig(c.CertPin, "")
		if err != nil {
			return err
		}
		c.TLSConfig = tlsCfg
	}
	return nil
}

// RelayMessage is an incoming E2E envelope delivered by the rendezvous server.
type RelayMessage struct {
	From     string
	Envelope Envelope
	// Local receive context only. A queued status from a retired connection
	// must not become current when the same peer comes online again.
	PresenceVersion uint64 `json:"-"`
}

// PeerPresence is a snapshot for one watched peer. Version changes across
// connections and presence transitions, but not duplicate Watch replies.
type PeerPresence struct {
	Version uint64
	Known   bool
	Online  bool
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
	incoming chan RelayMessage
	events   chan ClientEvent

	mu              sync.Mutex
	ws              *WSConn
	connected       bool
	watched         map[string]struct{}
	presence        map[string]PeerPresence
	version         uint64
	connVersion     uint64
	presenceChanged chan struct{}
	connCh          chan struct{} // closed while connected; replaced on disconnect
	retryNow        chan struct{} // coalesced endpoint recovery notifications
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
	if p, ok := c.presence[peerID]; ok {
		return p
	}
	return PeerPresence{Version: c.connVersion}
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
		if c.connected {
			c.mu.Unlock()
			return nil
		}
		ch := c.connCh
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return errors.New("signal client closed")
		case <-ch:
		}
	}
}

// SendRelay transmits an E2E-signed envelope over the current WSS connection.
func (c *Client) SendRelay(to string, env Envelope) error {
	c.mu.Lock()
	ws := c.ws
	connected := c.connected
	c.mu.Unlock()
	if !connected || ws == nil {
		return errors.New("signal client: not connected")
	}
	raw, err := marshalWire(WireMessage{
		Type:     WireRelay,
		To:       to,
		Envelope: &env,
	})
	if err != nil {
		return err
	}
	return ws.WriteText(raw)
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
		ws, err := dialAndAuth(ctx, c.cfg)
		if err != nil {
			c.emit(ClientEvent{Type: EventSignalDown, Err: err})
			backoff = c.waitRetry(ctx, backoff)
			continue
		}
		backoff = c.cfg.MinBackoff
		c.setConnected(ws)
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

		readErr := c.serveConn(ctx, ws)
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
	select {
	case <-c.retryNow:
	default:
	}
	c.ws = ws
	c.connected = true
	c.connVersion = c.changedLocked()
	close(c.connCh)
	c.mu.Unlock()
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
		case WireRelay:
			if msg.Envelope != nil {
				p := c.PeerPresence(msg.From)
				select {
				case c.incoming <- RelayMessage{From: msg.From, Envelope: *msg.Envelope, PresenceVersion: p.Version}:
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
	ws, err := DialWS(ctx, cfg.URL, cfg.TLSConfig, defaultMaxWSMessage)
	if err != nil {
		return nil, err
	}
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := ws.ReadMessage()
	if err != nil {
		ws.Close()
		return nil, fmt.Errorf("signal auth challenge: %w", err)
	}
	var chal WireMessage
	if json.Unmarshal(raw, &chal) != nil || chal.Type != WireChallenge || len(chal.Nonce) < 16 {
		ws.Close()
		return nil, errors.New("signal auth: invalid server challenge")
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
		return nil, errors.New("signal auth: malformed reply")
	}
	// No relay or presence processing is allowed before this first reply.
	if reply.Type != WireAuthOK {
		ws.Close()
		return nil, fmt.Errorf("signal auth rejected: %s", reply.Code)
	}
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

// RunPairHost opens a one-time pairing slot on the rendezvous server and waits for
// the controller to join with the matching out-of-band pairing code.
func RunPairHost(ctx context.Context, cfg ClientConfig, code, label string, ttl time.Duration) (PairResult, error) {
	return runPair(ctx, cfg, RoleHost, RoleController, code, label, ttl)
}

// RunPairController joins a host's one-time pairing slot using the out-of-band code.
func RunPairController(ctx context.Context, cfg ClientConfig, code, label string) (PairResult, error) {
	return runPair(ctx, cfg, RoleController, RoleHost, code, label, 0)
}

func runPair(ctx context.Context, cfg ClientConfig, localRole, peerRole, code, label string, ttl time.Duration) (PairResult, error) {
	if err := cfg.defaults(); err != nil {
		return PairResult{}, err
	}
	slot, err := PairSlotHash(code)
	if err != nil {
		return PairResult{}, err
	}
	pairMsg, err := SignPairMessage(code, cfg.Identity, localRole, label, time.Now())
	if err != nil {
		return PairResult{}, err
	}
	ws, err := dialAndAuth(ctx, cfg)
	if err != nil {
		return PairResult{}, err
	}
	defer ws.Close()

	go func() {
		<-ctx.Done()
		_ = ws.Close()
	}()

	var wireReq WireMessage
	if localRole == RoleHost {
		sec := int(ttl.Seconds())
		if sec <= 0 {
			sec = 120
		}
		wireReq = WireMessage{Type: WirePairOpen, Slot: slot, TTL: sec, PairMsg: &pairMsg}
	} else {
		wireReq = WireMessage{Type: WirePairJoin, Slot: slot, PairMsg: &pairMsg}
	}
	reqBytes, err := marshalWire(wireReq)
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
			continue
		case WireError:
			return PairResult{}, fmt.Errorf("pair failed: %s", reply.Code)
		case WirePairPeer:
			if reply.PairMsg == nil {
				return PairResult{}, errors.New("pair: missing peer payload")
			}
			peerPub, err := VerifyPairMessage(code, *reply.PairMsg, peerRole, time.Now())
			if err != nil {
				return PairResult{}, err
			}
			revoked := false
			rec := PeerRecord{
				DeviceID: reply.PairMsg.DeviceID,
				PubKey:   reply.PairMsg.PubKey,
				Role:     peerRole,
				Label:    reply.PairMsg.Label,
				PairedAt: time.Now().UTC().Unix(),
				Revoked:  &revoked,
			}
			var sas string
			if localRole == RoleHost {
				sas = PairSAS(cfg.Identity.Public, peerPub, code)
			} else {
				sas = PairSAS(peerPub, cfg.Identity.Public, code)
			}
			return PairResult{Peer: rec, SAS: sas}, nil
		}
	}
}
