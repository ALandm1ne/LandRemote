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
	EnrollmentToken   string
	MaxConns          int
	MaxMsgBytes       int
	MaxPairSlots      int
	AuthTimeout       time.Duration
	PingInterval      time.Duration
	PongTimeout       time.Duration
	RatePerMin        int
	PairRatePerMin    int
	MaxConnsPerIP     int
	MaxPairSlotsPerIP int
	MsgRatePerMin     int
	Log               io.Writer

	AssistEnable             bool
	AssistMaxConns           int
	AssistMaxSlots           int
	AssistMaxReservations    int
	AssistCreateRatePerMin   int
	AssistJoinRatePerMin     int
	AssistMaxFailuresPerSlot uint8
	AssistReservationTTL     time.Duration
}

func (c *ServerConfig) defaults() {
	c.assistDefaults()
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
	if c.PairRatePerMin <= 0 {
		c.PairRatePerMin = 10
	}
	if c.MaxConnsPerIP <= 0 {
		c.MaxConnsPerIP = 16
	}
	if c.MaxPairSlotsPerIP <= 0 {
		c.MaxPairSlotsPerIP = 4
	}
	if c.MsgRatePerMin <= 0 {
		c.MsgRatePerMin = 600
	}
	if c.RatePerMin <= 0 {
		c.RatePerMin = 60
	}
}

const maxRateBuckets = 4096

type ipBucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu        sync.Mutex
	perMin    float64
	buckets   map[string]*ipBucket
	nextSweep time.Time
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
	if !now.Before(rl.nextSweep) {
		rl.nextSweep = now.Add(time.Minute)
		cutoff := now.Add(-5 * time.Minute)
		for k, b := range rl.buckets {
			if b.last.Before(cutoff) {
				delete(rl.buckets, k)
			}
		}
	}
	b := rl.buckets[ip]
	if b == nil {
		if len(rl.buckets) >= maxRateBuckets {
			return false
		}
		b = &ipBucket{tokens: rl.perMin, last: now}
		rl.buckets[ip] = b
	}
	return b.take(now, rl.perMin, rl.perMin, 1)
}

func (b *ipBucket) take(now time.Time, rate, burst, cost float64) bool {
	elapsed := now.Sub(b.last).Minutes()
	b.last = now
	b.tokens = min(burst, b.tokens+elapsed*rate)
	if b.tokens < cost {
		return false
	}
	b.tokens -= cost
	return true
}

// Account for control frames and fragments before allocating their payloads.
// Allow a reconnect burst of 32 watches, status requests and rechecks.
// Large frames also spend a separate byte budget.
func frameBudget(perMin int) func(int) bool {
	rate := float64(perMin)
	burst := min(rate, 96)
	now := time.Now()
	messages := ipBucket{burst, now}
	byteBurst := max(burst*8192, defaultMaxWSMessage)
	bytes := ipBucket{byteBurst, now}
	return func(size int) bool {
		now := time.Now()
		return messages.take(now, rate, burst, 1) && bytes.take(now, rate*8192, byteBurst, float64(size))
	}
}

type serverClient struct {
	remoteIP string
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
	pairID    string
	openerMsg PairMessage
	expiresAt time.Time
}

// Server is an in-memory, zero-DB WSS rendezvous & presence server.
// It never relays media/input and cannot forge end-to-end signed envelopes.
type Server struct {
	cfg         ServerConfig
	assist      *assistDirectory
	limiter     *rateLimiter
	pairLimiter *rateLimiter
	activeByIP  map[string]int

	mu        sync.Mutex
	active    int
	clients   map[string]*serverClient
	watchers  map[string]map[*serverClient]struct{}
	pairSlots map[string]*pairSlot
}

func NewServer(cfg ServerConfig) *Server {
	cfg.defaults()
	return &Server{
		cfg:         cfg,
		assist:      newAssistDirectory(cfg),
		limiter:     newRateLimiter(cfg.RatePerMin),
		pairLimiter: newRateLimiter(cfg.PairRatePerMin),
		activeByIP:  make(map[string]int),
		clients:     make(map[string]*serverClient),
		watchers:    make(map[string]map[*serverClient]struct{}),
		pairSlots:   make(map[string]*pairSlot),
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Log != nil {
		fmt.Fprintf(s.cfg.Log, "%s [signal] "+format+"\n", append([]any{time.Now().UTC().Format(time.RFC3339)}, args...)...)
	}
}

// Handler exposes /v1/ws, /healthz and, when enabled, /v1/assist/ws.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/v1/ws", s.handleWS)
	if s.assist != nil {
		mux.HandleFunc("/v1/assist/ws", s.assist.handleWS)
	}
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
	if s.assist != nil {
		s.assist.closeAll()
	}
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
	if s.activeByIP[remoteIP] >= s.cfg.MaxConnsPerIP {
		s.mu.Unlock()
		http.Error(w, "connection limit", http.StatusTooManyRequests)
		return
	}
	if s.active >= s.cfg.MaxConns {
		s.mu.Unlock()
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	s.active++
	s.activeByIP[remoteIP]++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.active--
		s.activeByIP[remoteIP]--
		if s.activeByIP[remoteIP] == 0 {
			delete(s.activeByIP, remoteIP)
		}
		s.mu.Unlock()
	}()

	ws, err := UpgradeWS(w, r, s.cfg.MaxMsgBytes)
	if err != nil {
		return
	}
	defer ws.Close()

	ws.allowFrame = frameBudget(s.cfg.MsgRatePerMin)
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
		remoteIP: remoteIP,
		deviceID: authMsg.DeviceID,
		ws:       ws,
		sendCh:   make(chan []byte, 32),
		done:     make(chan struct{}),
		watched:  make(map[string]struct{}),
	}
	ws.allowFrame = frameBudget(s.cfg.MsgRatePerMin)
	// Reserve the first frame before any other sender can discover sc.
	if !sc.sendMsg(WireMessage{Type: WireAuthOK, LivePair: true}) {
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
	if old != nil && old != sc {
		s.prunePairsLocked(time.Now(), old)
	}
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
	s.prunePairsLocked(time.Now(), sc)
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

	case WirePairOpen, WirePairJoin, WirePairCancel:
		s.dispatchPair(sc, msg)

	default:
		sc.sendMsg(WireMessage{Type: WireError, Code: "unknown_type"})
	}
}

// The global slot bound is small. Derive per-IP usage from the live slots
// under mu so expiry, cancellation and replacement cannot skew counters.
func (s *Server) prunePairsLocked(now time.Time, retired *serverClient) {
	for k, p := range s.pairSlots {
		if p.opener == retired || p.opener.stopped() || !now.Before(p.expiresAt) {
			delete(s.pairSlots, k)
		}
	}
}

func (s *Server) dispatchPair(sc *serverClient, msg WireMessage) {
	now := time.Now()
	invalidID := len(msg.PairID) > 64
	if invalidID {
		if msg.Type == WirePairCancel {
			return
		}
		msg.PairID = ""
	}
	reject := func(code string) { sc.sendMsg(WireMessage{Type: WireError, Code: code, PairID: msg.PairID}) }
	if msg.Type != WirePairCancel && !s.pairLimiter.allow(sc.remoteIP, now) {
		reject("pair_rate_limited")
		return
	}
	slot := strings.ToLower(strings.TrimSpace(msg.Slot))
	if msg.Type != WirePairCancel && (invalidID || len(slot) != 64 || msg.PairMsg == nil || msg.PairMsg.DeviceID != sc.deviceID) {
		if msg.Type == WirePairOpen {
			reject("invalid_pair_open")
		} else {
			reject("invalid_pair_join")
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[sc.deviceID] != sc || sc.stopped() {
		return
	}
	s.prunePairsLocked(now, nil)
	ps := s.pairSlots[slot]
	switch msg.Type {
	case WirePairCancel:
		if ps != nil && ps.opener == sc && ps.pairID == msg.PairID {
			delete(s.pairSlots, slot)
		}
	case WirePairOpen:
		if ps != nil {
			reject("pair_slot_exists")
			return
		}
		used := 0
		for _, p := range s.pairSlots {
			if p.opener == sc {
				reject("pair_slot_exists")
				return
			}
			if p.opener.remoteIP == sc.remoteIP {
				used++
			}
		}
		if used >= s.cfg.MaxPairSlotsPerIP || len(s.pairSlots) >= s.cfg.MaxPairSlots {
			reject("pair_slots_full")
			return
		}
		if msg.TTL <= 0 || msg.TTL > 180 {
			msg.TTL = 120
		}
		s.pairSlots[slot] = &pairSlot{opener: sc, pairID: msg.PairID, openerMsg: *msg.PairMsg, expiresAt: now.Add(time.Duration(msg.TTL) * time.Second)}
		sc.sendMsg(WireMessage{Type: WirePairWait, PairID: msg.PairID})
	case WirePairJoin:
		if ps == nil || ps.opener.deviceID == sc.deviceID || s.clients[ps.opener.deviceID] != ps.opener {
			reject("pair_slot_not_found")
			return
		}
		delete(s.pairSlots, slot)
		if !ps.opener.sendMsg(WireMessage{Type: WirePairPeer, PairID: ps.pairID, PairMsg: msg.PairMsg}) {
			reject("pair_slot_not_found")
			return
		}
		sc.sendMsg(WireMessage{Type: WirePairPeer, PairID: msg.PairID, PairMsg: &ps.openerMsg})
	}
}
