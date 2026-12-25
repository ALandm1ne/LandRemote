package main

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

type testSignal struct {
	in, out chan rendezvous.RelayMessage
	ev      chan rendezvous.ClientEvent
	watches chan string
}

func newTestSignal() *testSignal {
	return &testSignal{make(chan rendezvous.RelayMessage, 64), make(chan rendezvous.RelayMessage, 64), make(chan rendezvous.ClientEvent, 64), make(chan string, 64)}
}

func (c *testSignal) Incoming() <-chan rendezvous.RelayMessage { return c.in }
func (c *testSignal) Events() <-chan rendezvous.ClientEvent    { return c.ev }
func (c *testSignal) Connected() bool                          { return true }
func (c *testSignal) PeerOnline(string) bool                   { return true }
func (c *testSignal) Watch(id string)                          { c.watches <- id }
func (c *testSignal) WaitConnected(context.Context) error      { return nil }
func (c *testSignal) SendRelay(to string, e rendezvous.Envelope) error {
	c.out <- rendezvous.RelayMessage{From: e.From, Envelope: e}
	return nil
}

func TestSignalRouterConcurrentRoles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	c := newTestSignal()
	r := newSignalRouter(ctx, c)
	go r.Run(ctx)
	peer, _ := rendezvous.NewEphemeralIdentity()
	session, _ := rendezvous.RandomHex(16)
	v, release, err := r.openViewer(ctx, peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	v.SendRelay(peer.DeviceID, rendezvous.Envelope{Kind: rendezvous.KindHello, SessionID: session})
	for i := 0; i < 100; i++ {
		for _, test := range []struct {
			route     *signalRoute
			kind, sid string
		}{{r.host, rendezvous.KindStatusReq, statusSession}, {r.host, rendezvous.KindVideoPath, "inbound"}, {v.signalRoute, rendezvous.KindVideoPath, session}, {r.status, rendezvous.KindHostStatus, statusSession}, {v.signalRoute, rendezvous.KindBye, session}} {
			c.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: rendezvous.Envelope{Kind: test.kind, SessionID: test.sid, Epoch: uint64(i + 1)}}
			got := simAwait(t, ctx, test.route.in)
			if got.Envelope.Epoch != uint64(i+1) || got.Envelope.Kind != test.kind {
				t.Fatal("misrouted message")
			}
		}
	}
	for _, kind := range []rendezvous.ClientEventType{rendezvous.EventPeerOnline, rendezvous.EventPeerOffline, rendezvous.EventSignalDown, rendezvous.EventSignalUp} {
		c.ev <- rendezvous.ClientEvent{Type: kind, Peer: peer.DeviceID}
		if simAwait(t, ctx, r.host.events).Type != kind || simAwait(t, ctx, r.status.events).Type != kind {
			t.Fatal("lost presence")
		}
	}
}

func TestHostStatusQueriesPushHintsAndTrust(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	unknown, _ := rendezvous.NewEphemeralIdentity()
	hs, cs := pairStores(t, host, ctrl)
	hc, cc := newTestSignal(), newTestSignal()
	d := newHostDaemon(host, hs, hc)
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	updates := make(chan endpoint, 1)
	d.changes = updates
	done := make(chan error, 1)
	go func() {
		done <- RunPairedVideoHost(ctx, PairedVideoHostConfig{Identity: host, Store: hs, Client: hc, Policy: tempPolicy(t), Resident: d})
	}()
	defer func() { cancel(); <-done }()
	tracker := newPeerStatusTracker(ctrl, cs, cc)
	if err := tracker.reload(); err != nil {
		t.Fatal(err)
	}
	if simAwait(t, ctx, cc.watches) != host.DeviceID || simAwait(t, ctx, hc.watches) != ctrl.DeviceID {
		t.Fatal("wrong subscriptions")
	}
	accept := func() rendezvous.RelayMessage { msg := simAwait(t, ctx, hc.out); tracker.accept(msg); return msg }
	accept()
	tracker.presence(rendezvous.ClientEvent{Type: rendezvous.EventPeerOnline, Peer: host.DeviceID})
	req := simAwait(t, ctx, cc.out)
	if req.Envelope.Kind != rendezvous.KindStatusReq {
		t.Fatal("missing query")
	}
	hc.in <- req
	accept()
	hc.ev <- rendezvous.ClientEvent{Type: rendezvous.EventPeerOnline, Peer: ctrl.DeviceID}
	accept()
	ip := testPrivateAddr(host, ctrl)
	updates <- endpoint{IP: ip}
	last := accept()
	rows, complete := tracker.Snapshot()
	if len(rows) != 1 || !complete || !rows[0].Ready || rows[0].LANIP != ip.String() {
		t.Fatal("missing authenticated endpoint")
	}
	rec, _ := cs.Get(host.DeviceID)
	if rec.LastLANIP != ip.String() {
		t.Fatal("hint not saved")
	}
	before := rows[0]
	now := time.Now()
	p := before.HostStatusPayload
	p.Ready = false
	p.Busy = true
	p.UpdatedAt = now.Unix()
	fake, _ := rendezvous.SignHostStatus(unknown, ctrl.Public, statusSession, last.Envelope.Epoch+1, p, now)
	tracker.accept(rendezvous.RelayMessage{From: unknown.DeviceID, Envelope: fake})
	fake.From = host.DeviceID
	tracker.accept(rendezvous.RelayMessage{From: host.DeviceID, Envelope: fake})
	tracker.accept(last)
	rows, _ = tracker.Snapshot()
	if rows[0] != before {
		t.Fatal("accepted untrusted status")
	}
	tracker.presence(rendezvous.ClientEvent{Type: rendezvous.EventPeerOffline, Peer: host.DeviceID})
	rows, complete = tracker.Snapshot()
	if !complete || rows[0].Online || rows[0].Ready || rows[0].LANIP != "" {
		t.Fatal("stale ready status")
	}
	tracker.presence(rendezvous.ClientEvent{Type: rendezvous.EventSignalDown})
	_, complete = tracker.Snapshot()
	if complete {
		t.Fatal("claimed offline without presence")
	}
}

func testPrivateAddr(host, ctrl *rendezvous.Identity) netip.Addr {
	return netip.AddrFrom4([4]byte{10, host.Public[0], ctrl.Public[1], ctrl.Public[2]})
}

func TestPeerStatusDelayedEventsAcrossFullQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	url, pin, _, stop := startLocalRendezvous(t, "ordering")
	defer stop()
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, ctrl)
	start := func(id *rendezvous.Identity) *rendezvous.Client {
		t.Helper()
		c, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{
			Identity: id, URL: url, CertPin: pin, Token: "ordering",
			MinBackoff: time.Hour, // The superseded socket must not compete for registration.
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.WaitConnected(ctx); err != nil {
			c.Close()
			t.Fatal(err)
		}
		return c
	}
	c := start(ctrl)
	defer c.Close()
	// Pause the router. Deliver the two streams explicitly in the order a
	// backlogged status route can observe them.
	tracker := newPeerStatusTracker(ctrl, store, newSignalRouter(ctx, c).status)
	if err := tracker.reload(); err != nil {
		t.Fatal(err)
	}
	next := func(kind rendezvous.ClientEventType) rendezvous.ClientEvent {
		t.Helper()
		ev := simAwait(t, ctx, c.Events())
		if ev.Type != kind {
			t.Fatalf("event = %s, want %s", ev.Type, kind)
		}
		return ev
	}
	up := next(rendezvous.EventSignalUp)
	offline := next(rendezvous.EventPeerOffline)
	tracker.request(host.DeviceID)
	miss := next(rendezvous.EventRelayOffline)
	// A self-relay after each Watch is a FIFO barrier. Only the client
	// event queue should fill, never the server's bounded write queue.
	for range cap(c.Events()) {
		c.Watch(host.DeviceID)
		if err := c.SendRelay(ctrl.DeviceID, rendezvous.Envelope{From: ctrl.DeviceID, To: ctrl.DeviceID}); err != nil {
			t.Fatal(err)
		}
		simAwait(t, ctx, c.Incoming())
	}
	if len(c.Events()) != cap(c.Events()) {
		t.Fatal("event queue did not saturate")
	}
	// The router remains paused and the client's queue is full. The sole
	// wakeup available to the tracker is the coalesced presence change.
	runCtx, stopTracker := context.WithCancel(ctx)
	defer stopTracker()
	done := make(chan error, 1)
	loaded := tracker.Changed()
	go func() { done <- tracker.Run(runCtx) }()
	simAwait(t, ctx, loaded)
	h := start(host)
	defer h.Close()
	if req := simAwait(t, ctx, h.Incoming()); req.Envelope.Kind != rendezvous.KindStatusReq {
		t.Fatal("tracker did not request status after the dropped online edge")
	}
	stopTracker()
	if err := simAwait(t, ctx, done); err != nil {
		t.Fatal(err)
	}
	send := func(epoch uint64) rendezvous.RelayMessage {
		t.Helper()
		now := time.Now()
		p := rendezvous.HostStatusPayload{Ready: true, SessionState: hostOrdinaryDesktop, LANIP: testPrivateAddr(host, ctrl).String(), UpdatedAt: now.Unix()}
		e, err := rendezvous.SignHostStatus(host, ctrl.Public, statusSession, epoch, p, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.SendRelay(ctrl.DeviceID, e); err != nil {
			t.Fatal(err)
		}
		return simAwait(t, ctx, c.Incoming())
	}
	tracker.accept(send(1))
	rows, complete := tracker.Snapshot()
	if !complete || len(rows) != 1 || !rows[0].Ready {
		t.Fatal("fresh signed status lost with dropped online edge")
	}
	for _, ev := range []rendezvous.ClientEvent{offline, miss, {Type: rendezvous.EventSignalDown}, up, next(rendezvous.EventPeerOffline)} {
		tracker.presence(ev)
		got, complete := tracker.Snapshot()
		if !complete || got[0] != rows[0] {
			t.Errorf("late %s changed fresh signed status", ev.Type)
		}
	}
	queued := send(2)
	for len(c.Events()) != 0 {
		next(rendezvous.EventPeerOffline)
	}
	h.Close()
	tracker.presence(next(rendezvous.EventPeerOffline))
	if got, complete := tracker.Snapshot(); !complete || got[0].Online || got[0].Ready {
		t.Fatal("real disconnect did not revoke readiness")
	}
	h = start(host)
	defer h.Close()
	tracker.presence(next(rendezvous.EventPeerOnline))
	tracker.accept(queued)
	if got, complete := tracker.Snapshot(); complete || !got[0].Online || got[0].Ready {
		t.Fatal("new presence reused an earlier generation's signature")
	}
	tracker.accept(send(3))
	rows, complete = tracker.Snapshot()
	if !complete || !rows[0].Ready {
		t.Fatal("current generation could not restore readiness")
	}

	// A repeated Watch may preserve the lease, but cannot renew it. An
	// overlapping replacement appears online without an intervening offline.
	c.Watch(host.DeviceID)
	tracker.presence(next(rendezvous.EventPeerOnline))
	if got, _ := tracker.Snapshot(); got[0] != rows[0] {
		t.Fatal("watch refresh changed a signed lease")
	}
	queued = send(4)
	old := h
	h = start(host)
	defer h.Close()
	old.Close()
	tracker.presence(next(rendezvous.EventPeerOnline))
	tracker.accept(queued)
	if got, complete := tracker.Snapshot(); complete || !got[0].Online || got[0].Ready {
		t.Fatal("overlapping registration reused a retired socket's signature")
	}
	tracker.accept(send(5))
	if got, complete := tracker.Snapshot(); !complete || !got[0].Ready {
		t.Fatal("replacement's fresh signature did not restore readiness")
	}
	c.Close()
	if got, complete := tracker.Snapshot(); complete || got[0].PresenceKnown || got[0].Ready {
		t.Fatal("local signaling disconnect did not immediately revoke readiness")
	}
}
