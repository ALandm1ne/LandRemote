package rendezvous

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func orderClient(id string) *serverClient {
	return &serverClient{
		deviceID: id, sendCh: make(chan []byte, 32),
		done: make(chan struct{}), watched: make(map[string]struct{}),
	}
}

func (c *serverClient) queuedFrame(t *testing.T) WireMessage {
	t.Helper()
	select {
	case raw := <-c.sendCh:
		var msg WireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	default:
		t.Fatal("missing queued frame")
		return WireMessage{}
	}
}

func relayFrame(from, to *serverClient, kind string) WireMessage {
	return WireMessage{Type: WireRelay, To: to.deviceID, Envelope: &Envelope{
		From: from.deviceID, To: to.deviceID, Kind: kind,
	}}
}

type disconnectBarrier struct {
	entered chan struct{}
	resume  chan struct{}
}

func (b *disconnectBarrier) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "disconnect device=") {
		close(b.entered)
		<-b.resume
	}
	return len(p), nil
}

func TestServerPresenceOrderAcrossDelayedUnregister(t *testing.T) {
	log := &disconnectBarrier{make(chan struct{}), make(chan struct{})}
	s := NewServer(ServerConfig{Log: log})
	old := orderClient(strings.Repeat("a", 64))
	next := orderClient(old.deviceID)
	ctrl := orderClient(strings.Repeat("b", 64))
	s.clients[old.deviceID], s.clients[ctrl.deviceID] = old, ctrl
	watch := WireMessage{Type: WireWatch, Peer: old.deviceID}
	s.dispatch(ctrl, watch)
	if !ctrl.queuedFrame(t).Online {
		t.Fatal("missing initial online")
	}

	released := make(chan struct{})
	go func() {
		s.unregisterClient(old)
		close(released)
	}()
	<-log.entered // Old has left the registry, but unregister has not returned.
	if !s.mu.TryLock() {
		close(log.resume)
		t.Fatal("logging with registry locked")
	}
	s.mu.Unlock()
	// Keep both negative replies unread through the next registration.
	s.dispatch(ctrl, watch)
	s.dispatch(ctrl, relayFrame(ctrl, old, KindStatusReq))
	s.registerClient(next)
	s.dispatch(next, relayFrame(next, ctrl, KindHostStatus))
	close(log.resume)
	<-released

	if s.clients[old.deviceID] != next {
		t.Fatal("lost replacement")
	}
	for _, want := range []struct {
		kind   string
		online bool
	}{
		{WirePresence, false}, // Unregister
		{WirePresence, false}, // Watch snapshot
		{WireRelayError, false},
		{WirePresence, true},
		{WireRelay, false},
	} {
		got := ctrl.queuedFrame(t)
		if got.Type != want.kind || got.Online != want.online {
			t.Fatalf("got %s online=%v, want %+v", got.Type, got.Online, want)
		}
	}
	if len(ctrl.sendCh) != 0 {
		t.Fatal("late frame after replacement status")
	}
}

func readOrderFrame(t *testing.T, ws *WSConn) WireMessage {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	raw, err := ws.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var m WireMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Pause after publishing the new registry entry but before starting its writer.
func blockReplacement(t *testing.T, s *Server, id *Identity) (*WSConn, string, func()) {
	t.Helper()
	old := s.clients[id.DeviceID]
	local, remote := net.Pipe()
	old.ws = newWSConn(local, nil, false, 0)
	httpServer := httptest.NewServer(s.Handler())
	t.Cleanup(httpServer.Close)
	release := func() { _ = remote.Close() }
	t.Cleanup(release)
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/v1/ws"
	ws, err := DialWS(t.Context(), url, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	auth, err := marshalWire(buildAuthMessage(id, readOrderFrame(t, ws).Nonce, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteText(auth); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.ws.closed: // Close frame is blocked in net.Pipe until remote closes.
	case <-time.After(3 * time.Second):
		t.Fatal("replacement did not retire old socket")
	}
	if !s.mu.TryLock() {
		t.Fatal("closing socket with registry locked")
	}
	s.mu.Unlock()
	return ws, url, release
}

func TestServerAuthOKBeforeInFlightRelay(t *testing.T) {
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(ServerConfig{})
	old := orderClient(id.DeviceID)
	ctrl := orderClient(strings.Repeat("b", 64))
	s.clients[old.deviceID], s.clients[ctrl.deviceID] = old, ctrl
	s.dispatch(ctrl, WireMessage{Type: WireWatch, Peer: id.DeviceID})
	ctrl.queuedFrame(t)

	ws, _, release := blockReplacement(t, s, id)
	s.dispatch(old, relayFrame(old, ctrl, KindHostStatus)) // Superseded sender
	s.dispatch(ctrl, relayFrame(ctrl, old, KindStatusReq))
	release()
	if got := readOrderFrame(t, ws); got.Type != WireAuthOK {
		t.Fatalf("first post-auth frame = %s, want auth_ok", got.Type)
	}
	if got := readOrderFrame(t, ws); got.Type != WireRelay || got.Envelope == nil || got.Envelope.Kind != KindStatusReq {
		t.Fatalf("second frame = %+v, want relayed status request", got)
	}
	s.unregisterClient(old)
	if got := ctrl.queuedFrame(t); got.Type != WirePresence || !got.Online || len(ctrl.sendCh) != 0 {
		t.Fatalf("want one online notification, got %+v and %d more", got, len(ctrl.sendCh))
	}
}

func TestServerSaturatedWatcherResubscribesToCurrentState(t *testing.T) {
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(ServerConfig{})
	s.clients[id.DeviceID] = orderClient(id.DeviceID)
	_, url, release := blockReplacement(t, s, id)
	s.mu.Lock()
	ctrl := s.clients[id.DeviceID]
	s.mu.Unlock()
	host := orderClient(strings.Repeat("a", 64))
	watch := WireMessage{Type: WireWatch, Peer: host.deviceID}
	for range cap(ctrl.sendCh) - len(ctrl.sendCh) {
		s.dispatch(ctrl, watch)
	}
	// A lost online edge must retire the slow watcher. Its old queue can no
	// longer be used even if capacity becomes available during shutdown.
	s.registerClient(host)
	select {
	case <-ctrl.done:
	default:
		t.Fatal("kept a live watcher with stale presence")
	}
	release()
	select {
	case <-ctrl.ws.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("slow watcher's socket stayed open")
	}
	for len(ctrl.sendCh) > 0 {
		<-ctrl.sendCh
	}
	if ctrl.sendMsg(watch) {
		t.Fatal("retired queue accepted another message")
	}

	fresh, err := dialAndAuth(t.Context(), ClientConfig{URL: url, Identity: id})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	raw, err := marshalWire(watch)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.WriteText(raw); err != nil {
		t.Fatal(err)
	}
	if got := readOrderFrame(t, fresh); got.Type != WirePresence || !got.Online {
		t.Fatalf("replacement watcher did not converge: %+v", got)
	}
}

func TestServerPairBudgetsAndCleanup(t *testing.T) {
	s := NewServer(ServerConfig{})
	add := func(name, ip string) *serverClient {
		c := orderClient(name)
		c.remoteIP = ip
		s.registerClient(c)
		return c
	}
	send := func(c *serverClient, kind, slot, want string) {
		t.Helper()
		s.dispatch(c, WireMessage{Type: kind, Slot: strings.Repeat(slot, 64), PairMsg: &PairMessage{DeviceID: c.deviceID}})
		if want == "" {
			return
		}
		r := c.queuedFrame(t)
		if r.Type == WireError {
			if r.Code != want {
				t.Fatalf("got %s want %s", r.Code, want)
			}
		} else if r.Type != want {
			t.Fatalf("got %s want %s", r.Type, want)
		}
	}
	a, b := add("a", "nat"), add("b", "nat")
	send(a, WirePairOpen, "1", WirePairWait)
	send(a, WirePairOpen, "2", "pair_slot_exists")
	send(b, WirePairOpen, "1", "pair_slot_exists")
	send(b, WirePairCancel, "1", "")
	send(b, WirePairOpen, "2", WirePairWait)
	c, d, e := add("c", "nat"), add("d", "nat"), add("e", "nat")
	send(c, WirePairOpen, "3", WirePairWait)
	send(d, WirePairOpen, "4", WirePairWait)
	send(e, WirePairOpen, "5", "pair_slots_full")
	send(a, WirePairCancel, "1", "")
	send(e, WirePairOpen, "5", WirePairWait)
	s.unregisterClient(b)
	if len(s.pairSlots) != 3 {
		t.Fatal("disconnect accounting")
	}
	send(a, WirePairJoin, "0", "pair_slot_not_found")
	send(add("new", "nat"), WirePairJoin, "0", "pair_slot_not_found")
	send(a, WirePairJoin, "3", "pair_rate_limited")
	send(a, WirePairOpen, "6", "pair_rate_limited")
	other := add("other", "other")
	send(other, WirePairJoin, "3", WirePairPeer)
	if c.queuedFrame(t).Type != WirePairPeer || len(s.pairSlots) != 2 {
		t.Fatal("slot consumption")
	}
	s.pairSlots[strings.Repeat("4", 64)].expiresAt = time.Now().Add(-time.Second)
	send(other, WirePairOpen, "4", WirePairWait)
	local, remote := net.Pipe()
	other.ws = newWSConn(local, nil, false, 0)
	remote.Close()
	replacement := add("other", "other")
	send(other, WirePairOpen, "7", "")
	send(replacement, WirePairOpen, "4", WirePairWait)
	s.unregisterClient(other)
	if len(s.pairSlots) != 2 || s.pairSlots[strings.Repeat("4", 64)].opener != replacement {
		t.Fatal("replacement accounting")
	}
}

func TestRateBucketsBounded(t *testing.T) {
	now := time.Now()
	rl := newRateLimiter(10)
	for i := range maxRateBuckets {
		if !rl.allow(strconv.Itoa(i), now) {
			t.Fatalf("entry %d", i)
		}
	}
	if rl.allow("overflow", now) || len(rl.buckets) != maxRateBuckets {
		t.Fatal("unbounded buckets")
	}
	if !rl.allow("new", now.Add(6*time.Minute)) || len(rl.buckets) != 1 {
		t.Fatal("stale buckets not reclaimed")
	}
}

func TestWebSocketConnectionAndMessageLimits(t *testing.T) {
	s := NewServer(ServerConfig{MaxConnsPerIP: 1, MsgRatePerMin: 3})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/ws"
	ctx := t.Context()
	first, err := DialWS(ctx, url, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if readOrderFrame(t, first).Type != WireChallenge {
		t.Fatal("challenge")
	}
	if extra, err := DialWS(ctx, url, nil, 0); err == nil {
		extra.Close()
		t.Fatal("pre-auth cap bypassed")
	}
	first.Close()
	waitReleased := func() {
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			s.mu.Lock()
			idle := s.active == 0 && len(s.activeByIP) == 0
			s.mu.Unlock()
			if idle {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("connection accounting leaked")
	}
	waitReleased()
	id, _ := NewEphemeralIdentity()
	ws, err := dialAndAuth(ctx, ClientConfig{URL: url, Identity: id})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if extra, err := DialWS(ctx, url, nil, 0); err == nil {
		extra.Close()
		t.Fatal("authenticated cap bypassed")
	}
	for _, typ := range []string{WireWatch, WireRelay, "unknown"} {
		raw, _ := marshalWire(WireMessage{Type: typ})
		if err := ws.WriteText(raw); err != nil {
			t.Fatal(err)
		}
		if readOrderFrame(t, ws).Type != WireError {
			t.Fatal("expected rejection")
		}
	}
	if err := ws.WriteText([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := ws.ReadMessage(); err == nil {
		t.Fatal("message budget not enforced")
	}
	waitReleased()
}

func TestDefaultFrameBudgetAllowsPresenceReplay(t *testing.T) {
	allow := frameBudget(600)
	for range 32 * 3 {
		if !allow(512) {
			t.Fatal("reconnect burst interrupted")
		}
	}
	if allow(512) {
		t.Fatal("frame burst not bounded")
	}
	allow = frameBudget(600)
	for range 12 {
		if !allow(defaultMaxWSMessage) {
			t.Fatal("byte burst interrupted")
		}
	}
	if allow(defaultMaxWSMessage) {
		t.Fatal("byte burst not bounded")
	}
}
