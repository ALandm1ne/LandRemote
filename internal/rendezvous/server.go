package rendezvous

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ServerConfig configures the lightweight zero-trust WSS signaling rendezvous server.
type ServerConfig struct {
	EnrollmentToken string
	MaxConns        int
	MaxMsgBytes     int
	MaxPairSlots    int
	AuthTimeout     time.Duration
	PingInterval    time.Duration
	PongTimeout     time.Duration
	RatePerMin      int
	Log             io.Writer
}

func (c *ServerConfig) defaults() {
	if c.MaxConns <= 0 {
		c.MaxConns = 64
	}
	if c.MaxMsgBytes <= 0 {
		c.MaxMsgBytes = defaultMaxWSMessage
	}
	if c.MaxPairSlots <= 0 {
		c.MaxPairSlots = 32
	}
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = 5 * time.Second
	}
	if c.PingInterval <= 0 {
		c.PingInterval = 20 * time.Second
	}
	if c.PongTimeout <= 0 {
		c.PongTimeout = 10 * time.Second
	}
	if c.RatePerMin <= 0 {
		c.RatePerMin = 60
	}
}

type ipBucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*ipBucket
}

func newRateLimiter(perMin int) *rateLimiter {
	return &rateLimiter{
		perMin:  float64(perMin),
		buckets: make(map[string]*ipBucket),
	}
}

func (rl *rateLimiter) allow(ip string, now time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if len(rl.buckets) > 1024 {
		cutoff := now.Add(-5 * time.Minute)
		for k, b := range rl.buckets {
			if b.last.Before(cutoff) {
				delete(rl.buckets, k)
			}
		}
	}
	b := rl.buckets[ip]
	if b == nil {
		b = &ipBucket{tokens: rl.perMin, last: now}
		rl.buckets[ip] = b
	}
	elapsed := now.Sub(b.last).Minutes()
	b.last = now
	b.tokens += elapsed * rl.perMin
	if b.tokens > rl.perMin {
		b.tokens = rl.perMin
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

type serverClient struct {
	deviceID string
	ws       *WSConn
	sendCh   chan []byte
	done     chan struct{}
	watched  map[string]struct{}
	stopOnce sync.Once
}

func (c *serverClient) stopped() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// enqueue may run under Server.mu. A full queue invalidates the stream: the
// writer closes the socket outside the lock and reconnect replays the watches.
func (c *serverClient) enqueue(data []byte) bool {
	if c.stopped() {
		return false
	}
	select {
	case c.sendCh <- data:
		return true
	default:
		c.stop()
		return false
	}
}

func (c *serverClient) sendMsg(m WireMessage) bool {
	raw, err := marshalWire(m)
	if err != nil {
		return false
	}
	return c.enqueue(raw)
}

func (c *serverClient) stop() {
	c.stopOnce.Do(func() { close(c.done) })
}

func (c *serverClient) close() {
	c.stop()
	_ = c.ws.Close()
}

type pairSlot struct {
	opener    *serverClient
	openerMsg PairMessage
	expiresAt time.Time
}

// Server is an in-memory, zero-DB WSS rendezvous & presence server.
// It never relays media/input and cannot forge end-to-end signed envelopes.
type Server struct {
	cfg     ServerConfig
	limiter *rateLimiter

	mu        sync.Mutex
	active    int
	clients   map[string]*serverClient
	watchers  map[string]map[*serverClient]struct{}
	pairSlots map[string]*pairSlot
}

func NewServer(cfg ServerConfig) *Server {
	cfg.defaults()
	return &Server{
		cfg:       cfg,
		limiter:   newRateLimiter(cfg.RatePerMin),
		clients:   make(map[string]*serverClient),
		watchers:  make(map[string]map[*serverClient]struct{}),
		pairSlots: make(map[string]*pairSlot),
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Log != nil {
		fmt.Fprintf(s.cfg.Log, "%s [signal] "+format+"\n", append([]any{time.Now().UTC().Format(time.RFC3339)}, args...)...)
	}
}

// Handler returns an HTTP handler exposing /v1/ws and /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/v1/ws", s.handleWS)
	return mux
}

// OnlineCount returns current active authenticated device count (useful for tests/diagnostics).
func (s *Server) OnlineCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// CloseAll closes all active hijacked WebSocket connections (e.g. on server shutdown).
func (s *Server) CloseAll() {
	s.mu.Lock()
	conns := make([]*serverClient, 0, len(s.clients))
	for _, c := range s.clients {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	remoteIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteIP = r.RemoteAddr
	}
	if !s.limiter.allow(remoteIP, time.Now()) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}

	s.mu.Lock()
	if s.active >= s.cfg.MaxConns {
		s.mu.Unlock()
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	s.active++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()

	ws, err := UpgradeWS(w, r, s.cfg.MaxMsgBytes)
	if err != nil {
		return
	}
	defer ws.Close()

	// Challenge-response Ed25519 authentication.
	nonce, err := RandomHex(16)
	if err != nil {
		return
	}
	chalBytes, _ := marshalWire(WireMessage{Type: WireChallenge, Nonce: nonce})
	if err := ws.WriteText(chalBytes); err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Now().Add(s.cfg.AuthTimeout))
	raw, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var authMsg WireMessage
	if json.Unmarshal(raw, &authMsg) != nil || authMsg.Type != WireAuth {
		s.writeError(ws, "bad_auth")
		return
	}
	if s.cfg.EnrollmentToken != "" {
		if subtle.ConstantTimeCompare([]byte(authMsg.Token), []byte(s.cfg.EnrollmentToken)) != 1 {
			s.writeError(ws, "unauthorized")
			return
		}
	}
	if _, ok := verifyAuthMessage(authMsg, nonce); !ok {
		s.writeError(ws, "unauthorized")
		return
	}

	sc := &serverClient{
		deviceID: authMsg.DeviceID,
		ws:       ws,
		sendCh:   make(chan []byte, 32),
		done:     make(chan struct{}),
		watched:  make(map[string]struct{}),
	}
	// Reserve the first frame before any other sender can discover sc.
	if !sc.sendMsg(WireMessage{Type: WireAuthOK}) {
		return
	}
	s.registerClient(sc)
	defer s.unregisterClient(sc)

	// Send the reserved AuthOK before the keepalive timer or the reader's
	// automatic Pong handling can write any control frames.
	if sc.stopped() || ws.WriteText(<-sc.sendCh) != nil {
		sc.close()
		return
	}

	// Writer + periodic Ping goroutine.
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		defer sc.close()
		ticker := time.NewTicker(s.cfg.PingInterval)
		defer ticker.Stop()
		for !sc.stopped() {
			select {
			case <-sc.done:
				return
			case data := <-sc.sendCh:
				if err := sc.ws.WriteText(data); err != nil {
					return
				}
			case <-ticker.C:
				if err := sc.ws.WritePing([]byte("lr")); err != nil {
					return
				}
			}
		}
	}()
	s.logf("connect device=%s online=%d", ShortID(sc.deviceID), s.OnlineCount())

	readTimeout := s.cfg.PingInterval + s.cfg.PongTimeout
	refreshDeadline := func() {
		_ = sc.ws.SetReadDeadline(time.Now().Add(readTimeout))
	}
	sc.ws.SetOnPong(refreshDeadline)
	refreshDeadline()

	for !sc.stopped() {
		msgBytes, err := sc.ws.ReadMessage()
		if err != nil {
			break
		}
		refreshDeadline()
		var msg WireMessage
		if json.Unmarshal(msgBytes, &msg) != nil {
			sc.sendMsg(WireMessage{Type: WireError, Code: "invalid_json"})
			continue
		}
		s.dispatch(sc, msg)
	}
	sc.close()
	<-writeDone
}

func (s *Server) writeError(ws *WSConn, code string) {
	b, _ := marshalWire(WireMessage{Type: WireError, Code: code})
	_ = ws.WriteText(b)
}

func (s *Server) registerClient(sc *serverClient) {
	s.mu.Lock()
	old := s.clients[sc.deviceID]
	s.clients[sc.deviceID] = sc
	s.notifyPresenceLocked(WireMessage{Type: WirePresence, Peer: sc.deviceID, Online: true, Replaced: old != nil && old != sc})
	s.mu.Unlock()

	if old != nil && old != sc {
		old.close()
	}
}

// Registry changes, Watch snapshots and relay decisions enter each recipient's
// FIFO under the same lock. No logging or socket I/O while holding it.
func (s *Server) notifyPresenceLocked(msg WireMessage) {
	raw, _ := marshalWire(msg)
	for w := range s.watchers[msg.Peer] {
		w.enqueue(raw)
	}
}

func (s *Server) unregisterClient(sc *serverClient) {
	s.mu.Lock()
	for peer := range sc.watched {
		if set := s.watchers[peer]; set != nil {
			delete(set, sc)
			if len(set) == 0 {
				delete(s.watchers, peer)
			}
		}
	}
	for slot, ps := range s.pairSlots {
		if ps.opener == sc {
			delete(s.pairSlots, slot)
		}
	}
	if s.clients[sc.deviceID] == sc {
		delete(s.clients, sc.deviceID)
		s.notifyPresenceLocked(WireMessage{Type: WirePresence, Peer: sc.deviceID})
	}
	online := len(s.clients)
	s.mu.Unlock()

	s.logf("disconnect device=%s online=%d", ShortID(sc.deviceID), online)
}

func (s *Server) dispatch(sc *serverClient, msg WireMessage) {
	switch msg.Type {
	case WireWatch:
		peer := strings.ToLower(strings.TrimSpace(msg.Peer))
		if len(peer) != 64 {
			sc.sendMsg(WireMessage{Type: WireError, Code: "invalid_peer"})
			return
		}
		s.mu.Lock()
		if len(sc.watched) < 32 {
			sc.watched[peer] = struct{}{}
			if s.watchers[peer] == nil {
				s.watchers[peer] = make(map[*serverClient]struct{})
			}
			s.watchers[peer][sc] = struct{}{}
		}
		_, online := s.clients[peer]
		sc.sendMsg(WireMessage{Type: WirePresence, Peer: peer, Online: online})
		s.mu.Unlock()

	case WireRelay:
		if msg.Envelope == nil || msg.To == "" {
			sc.sendMsg(WireMessage{Type: WireError, Code: "invalid_relay"})
			return
		}
		// Enforce sender identity consistency at the relay layer (in addition to E2E Ed25519).
		if msg.Envelope.From != sc.deviceID || msg.Envelope.To != msg.To {
			sc.sendMsg(WireMessage{Type: WireError, Code: "sender_mismatch"})
			return
		}
		// Marshal the potentially large opaque payload before taking the lock.
		raw, err := marshalWire(WireMessage{Type: WireRelay, From: sc.deviceID, Envelope: msg.Envelope})
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.clients[sc.deviceID] == sc {
			if dst := s.clients[msg.To]; dst != nil {
				dst.enqueue(raw)
			} else {
				sc.sendMsg(WireMessage{Type: WireRelayError, To: msg.To, Code: "peer_offline"})
			}
		}
		s.mu.Unlock()

	case WirePairOpen:
		slot := strings.ToLower(strings.TrimSpace(msg.Slot))
		if len(slot) != 64 || msg.PairMsg == nil || msg.PairMsg.DeviceID != sc.deviceID {
			sc.sendMsg(WireMessage{Type: WireError, Code: "invalid_pair_open"})
			return
		}
		ttl := time.Duration(msg.TTL) * time.Second
		if ttl <= 0 || ttl > 180*time.Second {
			ttl = 120 * time.Second
		}
		now := time.Now()
		s.mu.Lock()
		for k, ps := range s.pairSlots {
			if now.After(ps.expiresAt) {
				delete(s.pairSlots, k)
			}
		}
		if len(s.pairSlots) >= s.cfg.MaxPairSlots {
			s.mu.Unlock()
			sc.sendMsg(WireMessage{Type: WireError, Code: "pair_slots_full"})
			return
		}
		s.pairSlots[slot] = &pairSlot{
			opener:    sc,
			openerMsg: *msg.PairMsg,
			expiresAt: now.Add(ttl),
		}
		s.mu.Unlock()
		sc.sendMsg(WireMessage{Type: WirePairWait})

	case WirePairJoin:
		slot := strings.ToLower(strings.TrimSpace(msg.Slot))
		if len(slot) != 64 || msg.PairMsg == nil || msg.PairMsg.DeviceID != sc.deviceID {
			sc.sendMsg(WireMessage{Type: WireError, Code: "invalid_pair_join"})
			return
		}
		now := time.Now()
		s.mu.Lock()
		ps := s.pairSlots[slot]
		if ps != nil {
			delete(s.pairSlots, slot)
		}
		s.mu.Unlock()
		if ps == nil || now.After(ps.expiresAt) || ps.opener.deviceID == sc.deviceID {
			sc.sendMsg(WireMessage{Type: WireError, Code: "pair_slot_not_found"})
			return
		}
		hostMsg := ps.openerMsg
		ctrlMsg := *msg.PairMsg
		ps.opener.sendMsg(WireMessage{Type: WirePairPeer, PairMsg: &ctrlMsg})
		sc.sendMsg(WireMessage{Type: WirePairPeer, PairMsg: &hostMsg})

	default:
		sc.sendMsg(WireMessage{Type: WireError, Code: "unknown_type"})
	}
}
