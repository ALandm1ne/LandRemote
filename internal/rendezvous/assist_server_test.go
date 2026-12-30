package rendezvous

import (
	"bufio"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestAssistServerDefaultsAndOptIn(t *testing.T) {
	s := NewServer(ServerConfig{})
	cfg := s.cfg
	if cfg.AssistEnable || cfg.AssistMaxConns != 256 || cfg.AssistMaxSlots != 128 ||
		cfg.AssistMaxReservations != 64 || cfg.AssistCreateRatePerMin != 3 ||
		cfg.AssistJoinRatePerMin != 10 || cfg.AssistMaxFailuresPerSlot != 5 ||
		cfg.AssistReservationTTL != 10*time.Second {
		t.Fatal("incorrect assist defaults")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/assist/ws", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled endpoint returned %d", rec.Code)
	}
}

func TestAssistServerBudgets(t *testing.T) {
	s := NewServer(ServerConfig{AssistEnable: true, MaxConns: 1, RatePerMin: 1})
	defer s.CloseAll()
	d := s.assist
	now := time.Now()
	admit := func(addr string, want int) *assistPeer {
		t.Helper()
		p, status := d.admit(netip.MustParseAddr(addr), now)
		if status != want {
			t.Fatalf("admit %s returned %d, want %d", addr, status, want)
		}
		return p
	}

	// IPv4-mapped addresses must share limits with plain IPv4.
	v4 := admit("::ffff:192.0.2.1", 0)
	for range 7 {
		admit("192.0.2.1", 0)
	}
	admit("192.0.2.1", http.StatusTooManyRequests)
	d.remove(v4)
	admit("192.0.2.1", 0)

	a := admit("2001:db8::1", 0)
	b := admit("2001:db8::2", 0)
	other := admit("2001:db8:0:1::1", 0)
	// Both address and /64 buckets must have a token. Creating and joining
	// have separate bursts and replenish at different rates.
	d.mu.Lock()
	defer d.mu.Unlock()
	if !a.allow(true, s.cfg, now) || !a.allow(true, s.cfg, now) || b.allow(true, s.cfg, now) ||
		!other.allow(true, s.cfg, now) || !b.allow(true, s.cfg, now.Add(20*time.Second)) {
		t.Fatal("unexpected create budget")
	}
	if !a.allow(false, s.cfg, now) || !a.allow(false, s.cfg, now) || !b.allow(false, s.cfg, now) ||
		b.allow(false, s.cfg, now) || !b.allow(false, s.cfg, now.Add(6*time.Second)) {
		t.Fatal("unexpected join budget")
	}
}

func TestAssistServerBucketBoundAndReclamation(t *testing.T) {
	s := NewServer(ServerConfig{AssistEnable: true})
	defer s.CloseAll()
	d := s.assist
	now := time.Now()
	for i := range assistMaxBuckets {
		p, status := d.admit(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), now)
		if status != 0 {
			t.Fatalf("bucket %d rejected", i)
		}
		d.remove(p)
	}
	fresh := netip.MustParseAddr("192.0.2.1")
	if _, status := d.admit(fresh, now); status != http.StatusTooManyRequests || len(d.buckets) != assistMaxBuckets {
		t.Fatal("rate map not bounded")
	}
	if _, status := d.admit(fresh, now.Add(6*time.Minute)); status != 0 || len(d.buckets) != 1 {
		t.Fatal("expired rate buckets not reclaimed")
	}
}

func TestAssistServerOutboundCaps(t *testing.T) {
	d := &assistDirectory{}
	p := &assistPeer{out: make(chan []byte, assistQueueFrames)}
	for range 16 {
		if !d.enqueueLocked(p, []byte("x")) {
			t.Fatal("premature frame rejection")
		}
	}
	<-p.out // One frame now in flight.
	if d.enqueueLocked(p, []byte("x")) {
		t.Fatal("frame bound exceeded")
	}
	d.remove(p)
	p = &assistPeer{out: make(chan []byte, assistQueueFrames)}
	for range 8 {
		if !d.enqueueLocked(p, make([]byte, 32<<10)) {
			t.Fatal("premature byte rejection")
		}
	}
	if d.enqueueLocked(p, []byte("x")) || d.outBytes != 256<<10 {
		t.Fatal("connection byte bound exceeded")
	}
	d.remove(p)
	if d.outBytes != 0 {
		t.Fatal("disconnected queue still charged")
	}
	d.outBytes = (32 << 20) - 1
	p = &assistPeer{out: make(chan []byte, assistQueueFrames)}
	if !d.enqueueLocked(p, []byte("x")) || d.enqueueLocked(p, []byte("x")) {
		t.Fatal("global byte budget")
	}
}

func assistDirectoryFixture(t *testing.T, cfg ServerConfig) (*assistDirectory, func() *WSConn) {
	t.Helper()
	cfg.AssistEnable = true
	s := NewServer(cfg)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(s.CloseAll)
	return s.assist, func() *WSConn {
		t.Helper()
		ws, err := DialWS(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/v1/assist/ws", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ws.Abort)
		return ws
	}
}

func writeDirectory(t *testing.T, ws *WSConn, msg assistMessage) {
	t.Helper()
	raw, err := marshalAssist(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteText(raw); err != nil {
		t.Fatal(err)
	}
}

func readDirectory(t *testing.T, ws *WSConn, want assistMessage) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, err := ws.ReadTextMessage()
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseAssist(raw)
	want.V = 1
	if err != nil || got != want {
		t.Fatalf("got %+v (%v), want %+v", got, err, want)
	}
}

func TestAssistServerStrictInput(t *testing.T) {
	_, dial := assistDirectoryFixture(t, ServerConfig{})
	for _, raw := range []string{
		"{\"v\":1,\"v\":1,\"type\":\"close\"}",
		"{\"v\":1,\"type\":\"close\",\"extra\":false}",
		"{\"v\":2,\"type\":\"close\"}",
		"{\"v\":1,\"type\":\"created\",\"ttl\":60}",
	} {
		ws := dial()
		if err := ws.WriteText([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		readDirectory(t, ws, assistMessage{Type: "error", Code: "assist_unsupported"})
	}
	ws := dial()
	if err := ws.writeFrame(wsOpBinary, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := ws.ReadMessage(); err == nil {
		t.Fatal("binary frame reached JSON dispatch")
	}
}

func TestAssistServerRefreshReleaseAndExpiry(t *testing.T) {
	d, dial := assistDirectoryFixture(t, ServerConfig{
		AssistReservationTTL:     100 * time.Millisecond,
		AssistMaxFailuresPerSlot: 2,
	})
	route := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	first := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	second := base64.RawURLEncoding.EncodeToString([]byte("second attempt!!"))
	host := dial()
	writeDirectory(t, host, assistMessage{Type: "create", Route: route, TTL: 60})
	readDirectory(t, host, assistMessage{Type: "created", TTL: 60})

	helper := dial()
	join := assistMessage{Type: "join", Route: route, Attempt: first}
	writeDirectory(t, helper, join)
	for _, ws := range []*WSConn{host, helper} {
		readDirectory(t, ws, assistMessage{Type: "reserved", Attempt: first})
	}
	// The sweeper must end the reservation even when both sides are idle.
	readDirectory(t, host, assistMessage{Type: "released", Attempt: first})
	writeDirectory(t, host, assistMessage{Type: "release", Attempt: first})
	writeDirectory(t, host, assistMessage{Type: "refresh", Route: route, TTL: 86400})
	readDirectory(t, host, assistMessage{Type: "refreshed", TTL: 86400})
	d.mu.Lock()
	slot := d.slots[route]
	valid := slot != nil && time.Until(slot.expires) > 23*time.Hour && len(slot.released) == 1 && d.reservations == 0
	d.mu.Unlock()
	if !valid {
		t.Fatal("refresh lost failure count or did not extend expiry")
	}

	replay := dial()
	writeDirectory(t, replay, join)
	readDirectory(t, replay, assistMessage{Type: "error", Code: "assist_unavailable"})
	fresh := dial()
	join.Attempt = second
	writeDirectory(t, fresh, join)
	readDirectory(t, host, assistMessage{Type: "reserved", Attempt: second})
	writeDirectory(t, host, assistMessage{Type: "data", Attempt: first, Data: "eA"})
	fresh.Abort()
	readDirectory(t, host, assistMessage{Type: "error", Code: "assist_slot_locked"})
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.slots) != 0 || d.reservations != 0 {
		t.Fatal("locked slot leaked")
	}
}

func TestAssistServerCapacityAndDetachedPair(t *testing.T) {
	d, dial := assistDirectoryFixture(t, ServerConfig{AssistMaxSlots: 2, AssistMaxReservations: 1})
	route := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	other := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))
	attempt := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	create := func(key string) *WSConn {
		t.Helper()
		host := dial()
		writeDirectory(t, host, assistMessage{Type: "create", Route: key, TTL: 60})
		readDirectory(t, host, assistMessage{Type: "created", TTL: 60})
		return host
	}
	join := func(key string) *WSConn {
		t.Helper()
		helper := dial()
		writeDirectory(t, helper, assistMessage{Type: "join", Route: key, Attempt: attempt})
		return helper
	}
	host := create(route)
	waiting := create(other)
	first := join(route)
	for _, ws := range []*WSConn{host, first} {
		readDirectory(t, ws, assistMessage{Type: "reserved", Attempt: attempt})
	}
	readDirectory(t, join(other), assistMessage{Type: "error", Code: "assist_unavailable"})
	writeDirectory(t, host, assistMessage{Type: "consume", Attempt: attempt})
	for _, ws := range []*WSConn{host, first} {
		readDirectory(t, ws, assistMessage{Type: "consumed", Attempt: attempt})
	}
	second := join(other)
	for _, ws := range []*WSConn{waiting, second} {
		readDirectory(t, ws, assistMessage{Type: "reserved", Attempt: attempt})
	}

	// Republish while the consumed pair is still alive. Reusing a route and
	// attempt on an independent slot must not change either pair's destination.
	d.mu.Lock()
	for _, b := range d.buckets {
		b.create.tokens = 1
	}
	d.mu.Unlock()
	replacement := create(route)
	data := assistMessage{Type: "data", Attempt: attempt, Data: "ZGF0YQ"}
	writeDirectory(t, host, assistMessage{Type: "refresh", Route: route, TTL: 60})
	writeDirectory(t, host, data)
	readDirectory(t, first, data)
	writeDirectory(t, first, data)
	readDirectory(t, host, data)
	writeDirectory(t, first, assistMessage{Type: "close"})
	_ = host.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := host.ReadMessage(); err == nil {
		t.Fatal("detached host still open")
	}
	writeDirectory(t, replacement, assistMessage{Type: "refresh", Route: route, TTL: 120})
	readDirectory(t, replacement, assistMessage{Type: "refreshed", TTL: 120})
	d.mu.Lock()
	d.expireLocked(time.Now().Add(3 * time.Minute))
	d.mu.Unlock()
	for _, ws := range []*WSConn{replacement, waiting} {
		readDirectory(t, ws, assistMessage{Type: "error", Code: "assist_unavailable"})
	}
}

type assistPipeWriter struct {
	http.ResponseWriter
	net.Conn
	writing chan struct{}
}

func (w *assistPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w, bufio.NewReadWriter(bufio.NewReader(w), bufio.NewWriter(w)), nil
}

func (w *assistPipeWriter) Write(b []byte) (int, error) {
	close(w.writing)
	return w.Conn.Write(b)
}

func TestAssistServerCloseAllInterruptsUpgrade(t *testing.T) {
	s := NewServer(ServerConfig{AssistEnable: true})
	defer s.CloseAll()
	left, right := net.Pipe()
	defer right.Close()
	w := &assistPipeWriter{httptest.NewRecorder(), left, make(chan struct{})}
	r := httptest.NewRequest("GET", "/v1/assist/ws", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	go s.Handler().ServeHTTP(w, r)
	select {
	case <-w.writing:
	case <-time.After(time.Second):
		t.Fatal("101 write did not start")
	}
	done := make(chan struct{})
	go func() {
		s.CloseAll()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled upgrade kept server alive")
	}
	if _, err := right.Read(make([]byte, 1)); err == nil {
		t.Fatal("upgrade socket left open")
	}
}
