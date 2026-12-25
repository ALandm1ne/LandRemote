package rendezvous

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClientRequiresAuthOKBeforeBusinessFrames(t *testing.T) {
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := UpgradeWS(w, r, defaultMaxWSMessage)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		challenge, _ := marshalWire(WireMessage{Type: WireChallenge, Nonce: strings.Repeat("a", 32)})
		if err := ws.WriteText(challenge); err != nil {
			t.Error(err)
			return
		}
		if _, err := ws.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		frame, _ := marshalWire(WireMessage{Type: WireRelay, Envelope: &Envelope{Kind: KindStatusReq}})
		if err := ws.WriteText(frame); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	ws, err := dialAndAuth(t.Context(), ClientConfig{URL: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/ws", Identity: id})
	if ws != nil {
		ws.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "auth rejected") {
		t.Fatalf("early relay should fail authentication, got %v", err)
	}
}

func TestClientRechecksRelayMissWithFullEvents(t *testing.T) {
	local, remote := net.Pipe()
	ws := newWSConn(local, nil, true, 0)
	server := newWSConn(remote, nil, false, 0)
	peer := strings.Repeat("a", 64)
	c := &Client{
		cfg:    ClientConfig{PingInterval: time.Minute},
		connCh: make(chan struct{}), events: make(chan ClientEvent, 1),
		watched: map[string]struct{}{peer: {}}, presence: make(map[string]PeerPresence),
		presenceChanged: make(chan struct{}, 1),
	}
	c.setConnected(ws)
	c.emit(ClientEvent{Type: EventSignalUp}) // Keep the event consumer stalled.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.serveConn(t.Context(), ws)
	}()
	defer func() {
		remote.Close()
		<-done
		c.setDisconnected(ws)
	}()
	send := func(msg WireMessage) {
		t.Helper()
		raw, err := marshalWire(msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.WriteText(raw); err != nil {
			t.Fatal(err)
		}
	}
	var version uint64
	check := func(known, online bool) {
		t.Helper()
		select {
		case <-c.PresenceChanged():
		case <-time.After(3 * time.Second):
			t.Fatal("full event queue lost presence wakeup")
		}
		p := c.PeerPresence(peer)
		if p.Version <= version || p.Known != known || p.Online != online {
			t.Fatalf("after version %d got %+v, want known=%v online=%v", version, p, known, online)
		}
		version = p.Version
	}
	check(false, false)
	send(WireMessage{Type: WirePresence, Peer: peer, Online: true})
	check(true, true)
	send(WireMessage{Type: WireRelayError, To: peer, Code: "peer_offline"})
	if msg := readOrderFrame(t, server); msg.Type != WireWatch || msg.Peer != peer {
		t.Fatal("relay miss did not recheck the watched peer")
	}
	check(false, false)
	send(WireMessage{Type: WirePresence, Peer: peer, Online: false})
	check(true, false)
	send(WireMessage{Type: WirePresence, Peer: peer, Online: true})
	check(true, true)
	if ev := <-c.Events(); ev.Type != EventSignalUp {
		t.Fatal("test did not keep the event queue full")
	}
}

func TestReconnectNowWakesBackoffAndLeavesHealthyConnectionAlone(t *testing.T) {
	url, pin, stop := startTestTLSServer(t, ServerConfig{EnrollmentToken: "wake"})
	defer stop()
	id, err := NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := StartClient(ctx, ClientConfig{
		URL: url, CertPin: pin, Token: "wake", Identity: id,
		MinBackoff: time.Minute, MaxBackoff: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitEvent := func(want ClientEventType) {
		t.Helper()
		select {
		case e := <-c.Events():
			if e.Type != want {
				t.Fatalf("got %+v, want %s", e, want)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", want)
		}
	}
	waitEvent(EventSignalUp)
	c.mu.Lock()
	first := c.ws
	c.mu.Unlock()
	c.ReconnectNow()
	local := first.conn.LocalAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	other := local.Next()
	c.EndpointAvailable(local, local)
	c.EndpointAvailable(other, local)
	if !c.Connected() || len(c.retryNow) != 0 {
		t.Fatal("wake disturbed a healthy session or leaked to a later disconnect")
	}
	_ = first.Close()
	waitEvent(EventSignalDown)
	var callers sync.WaitGroup
	for range 32 {
		callers.Go(c.ReconnectNow)
	}
	callers.Wait()
	waitEvent(EventSignalUp)
	c.EndpointAvailable(local, other)
	waitEvent(EventSignalDown)
	waitEvent(EventSignalUp)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected || c.ws == first || len(c.retryNow) != 0 {
		t.Fatal("did not reauthenticate cleanly after wake")
	}
}

func TestReconnectNowResetsGrowingBackoff(t *testing.T) {
	c := &Client{retryNow: make(chan struct{}, 1), cfg: ClientConfig{MinBackoff: time.Second, MaxBackoff: time.Minute}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c.ReconnectNow()
	c.ReconnectNow()
	if got := c.waitRetry(ctx, 30*time.Second); got != c.cfg.MinBackoff {
		t.Fatalf("backoff after wake = %v", got)
	}
	cancel()
	if got := c.waitRetry(ctx, 30*time.Second); got != 0 {
		t.Fatalf("backoff after cancel = %v", got)
	}
}
