package rendezvous

import (
	"encoding/json"
	"net"
	"net/http/httptest"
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
