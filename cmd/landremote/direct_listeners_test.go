package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

// Supply an already accepted stream for DirectListener.Handshake without
// binding a port or relying on the machine's adapter configuration.
type directPipeListener struct{ net.Conn }

func (p directPipeListener) Addr() net.Addr            { return p.LocalAddr() }
func (p directPipeListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }

func TestBidirectionalDirectStatusPresence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	local, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store, _ := pairStores(t, local, peer)
	rec, err := store.Get(peer.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Role = rendezvous.RoleBoth
	if err := store.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	base, err := newDirectSignalClient(ctx, local, store, rendezvous.ProfileConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, policy := egressFixture()
	plan := RoutePlan{Kind: rendezvous.PathDirectLAN, MediaPolicy: policy}
	const listenerKey = "direct:primary"
	c := &RouteCoordinator{
		directSignalClient: base, allowInbound: true, runtime: &signalRuntimeSnapshot{revision: "fixture"},
		history: rendezvous.NewDirectHistory(), guard: rendezvous.NewReplayGuard(),
		inbound:  InboundDispatchTable{{listenerKey, peer.DeviceID, rendezvous.RoleController}: plan},
		sessions: make(map[directKey]*SessionBinding),
		resolveMedia: func(p rendezvous.EgressPolicyV2) (EgressBinding, error) {
			return snap.selectEgress(p, "", netip.Addr{}, netip.Addr{})
		},
	}
	t.Cleanup(c.shutdown)
	remote := rendezvous.DirectConfig{Identity: peer, History: rendezvous.NewDirectHistory(), AuthorizePeer: func(id string) bool { return id == local.DeviceID }}
	open := func(inbound bool, epoch uint64) (*rendezvous.DirectConn, func()) {
		t.Helper()
		left, right := net.Pipe()
		t.Cleanup(func() { left.Close(); right.Close() })
		listen, dial, key := remote, c.directConfig(rendezvous.RoleHost, ""), "out:lan"
		if inbound {
			listen, dial, key = c.directConfig(rendezvous.RoleController, listenerKey), remote, listenerKey
		}
		ln, err := rendezvous.NewDirectListener(directPipeListener{left}, listen)
		if err != nil {
			t.Fatal(err)
		}
		dialer, err := rendezvous.NewDirectDialer(dial)
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan error, 1)
		var theirs *rendezvous.DirectConn
		go func() {
			var acceptErr error
			theirs, acceptErr = ln.Handshake(ctx, left)
			accepted <- acceptErr
		}()
		ours, err := dialer.Handshake(ctx, right, listen.Identity.DeviceID, statusSession, epoch)
		if err != nil {
			t.Fatal(err)
		}
		if err := simAwait(t, ctx, accepted); err != nil {
			t.Fatal(err)
		}
		if inbound {
			ours, theirs = theirs, ours
		}
		e := &signalEntry{key: key, direct: ours, source: rendezvous.NextSourceInstanceID()}
		if !inbound {
			pin, _, err := store.outbound(peer.DeviceID)
			if err != nil {
				t.Fatal(err)
			}
			s, err := c.binding(directKey{peer.DeviceID, statusSession}, generationOf(pin), true)
			if err != nil {
				t.Fatal(err)
			}
			a := c.newAttempt(s, plan, epoch)
			a.entry = e
			if err := s.install(a, nil); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		c.workers.Go(func() { defer close(done); c.readDirect(e) })
		return theirs, func() { theirs.Close(); simAwait(t, ctx, done) }
	}
	send := func(dc *rendezvous.DirectConn, env rendezvous.Envelope, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := dc.WriteEnvelope(env); err != nil {
			t.Fatal(err)
		}
		if m := simAwait(t, ctx, c.Incoming()); m.Envelope.Nonce != env.Nonce || !c.accepts(m) {
			t.Fatal("status message used the opposite direction's lease")
		}
	}
	view, stopView := open(false, 1)
	reply, err := rendezvous.SignHostStatus(peer, local.Public, statusSession, 2, rendezvous.HostStatusPayload{Ready: true}, time.Now())
	send(view, reply, err)
	before := c.PeerPresence(peer.DeviceID)
	host, stopHost := open(true, 3)
	probe, err := rendezvous.SignEnvelope(peer, local.DeviceID, rendezvous.KindStatusReq, statusSession, 4, 0, rendezvous.StatusReqPayload{}, time.Now())
	send(host, probe, err)
	if !before.Online || c.PeerPresence(peer.DeviceID) != before {
		t.Fatal("inbound probe changed outbound status presence")
	}
	stopHost()
	if c.PeerPresence(peer.DeviceID) != before {
		t.Fatal("inbound teardown cleared outbound presence")
	}
	stopView()
	if c.PeerOnline(peer.DeviceID) {
		t.Fatal("closed viewer retained presence")
	}
	host, stopHost = open(true, 5)
	probe, err = rendezvous.SignEnvelope(peer, local.DeviceID, rendezvous.KindStatusReq, statusSession, 6, 0, rendezvous.StatusReqPayload{}, time.Now())
	send(host, probe, err)
	if !c.PeerOnline(peer.DeviceID) {
		t.Fatal("listener-only status cannot push updates")
	}
	c.active(directKey{peer.DeviceID, inboundStatusKey}).Session.terminate("permission_changed")
	stopHost()
	if c.PeerOnline(peer.DeviceID) {
		t.Fatal("closed listener retained presence")
	}
}

func TestInboundDispatchDirectSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hostID, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	viewID, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	hs, vs := pairStores(t, hostID, viewID)
	snap, policy := egressFixture()
	const entry, sid = "direct:primary", "video-session"
	setup := func(id *rendezvous.Identity, store *localPeerStore) *RouteCoordinator {
		t.Helper()
		base, err := newDirectSignalClient(ctx, id, store, rendezvous.ProfileConfig{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c := &RouteCoordinator{
			directSignalClient: base, runtime: &signalRuntimeSnapshot{revision: "fixture"},
			history: rendezvous.NewDirectHistory(), guard: rendezvous.NewReplayGuard(),
			sessions: make(map[directKey]*SessionBinding),
			resolveMedia: func(p rendezvous.EgressPolicyV2) (EgressBinding, error) {
				return snap.selectEgress(p, "", netip.Addr{}, netip.Addr{})
			},
		}
		t.Cleanup(c.shutdown)
		return c
	}
	host, viewer := setup(hostID, hs), setup(viewID, vs)
	host.allowInbound = true
	host.config = coordinatorConfig(viewID.DeviceID)
	lan := &host.config.Profiles[0]
	lan.Listeners = []rendezvous.ListenerV2{{
		ID: "primary", Enabled: true, Bind: "adapter", AdapterGUID: policy.InterfaceIDs[0],
		Port: 443, Transport: rendezvous.TransportTCP,
	}}
	host.config.PeerPolicies[viewID.DeviceID] = rendezvous.PeerPolicyV2{
		Routes:        []rendezvous.RouteSpecV2{},
		AcceptEntries: []rendezvous.InboundAcceptSpec{{ProfileID: lan.ID, ListenerIDs: []string{"primary"}}},
	}
	host.profiles = map[string]rendezvous.SignalProfileV2{lan.ID: *lan}
	host.planner, err = rendezvous.NewRoutePlanner(host.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.compileDispatch(); err != nil {
		t.Fatal(err)
	}
	if host.directConfig(rendezvous.RoleController, "direct:other").AuthorizePeer(viewID.DeviceID) {
		t.Fatal("pairing alone authorized another listener")
	}
	sign := func(from, to *RouteCoordinator, kind string, epoch uint64, payload any) rendezvous.Envelope {
		t.Helper()
		env, err := rendezvous.SignEnvelope(from.id, to.id.DeviceID, kind, sid, epoch, 0, payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	hello := sign(viewer, host, rendezvous.KindHello, 1, rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, ReadOnly: true}})
	s, err := viewer.binding(directKey{hostID.DeviceID, sid}, mustAllowedPair(t, vs, hostID.DeviceID), true)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	err = s.admitHelloLocked(hello, false)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	lease := viewer.newAttempt(s, RoutePlan{ProfileID: lan.ID, Kind: rendezvous.PathDirectLAN, MediaPolicy: policy}, 1)
	if err := viewer.bindMedia(lease); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	listener, err := rendezvous.NewDirectListener(directPipeListener{left}, host.directConfig(rendezvous.RoleController, entry))
	if err != nil {
		t.Fatal(err)
	}
	cfg := viewer.directConfig(rendezvous.RoleHost, "")
	cfg.OnStage = lease.advance
	dialer, err := rendezvous.NewDirectDialer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	host.workers.Go(func() {
		dc, err := listener.Handshake(ctx, left)
		accepted <- err
		if err == nil {
			host.readDirect(&signalEntry{key: entry, direct: dc})
		}
	})
	dc, err := dialer.Handshake(ctx, right, hostID.DeviceID, sid, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, accepted); err != nil {
		t.Fatal(err)
	}
	if lease.Stage != rendezvous.CommitAuthenticated || s.contaminated != 1 {
		t.Fatal("handshake did not commit the controller lease")
	}
	lease.entry = &signalEntry{key: "out:" + lan.ID, direct: dc}
	if err := s.install(lease, nil); err != nil {
		t.Fatal(err)
	}
	viewer.workers.Go(func() { viewer.readDirect(lease.entry) })

	relay := func(from, to *RouteCoordinator, env rendezvous.Envelope) rendezvous.RelayMessage {
		t.Helper()
		if err := from.SendRelay(to.id.DeviceID, env); err != nil {
			t.Fatal(err)
		}
		m := simAwait(t, ctx, to.Incoming())
		if m.From != from.id.DeviceID || m.Envelope.Nonce != env.Nonce || !to.accepts(m) {
			t.Fatalf("wrong source or lease for %s", env.Kind)
		}
		if env.Kind == rendezvous.KindOffer {
			if _, err := to.guard.AcceptOffer(m.From, sid, env.Epoch, env.Nonce, time.Now()); err != nil {
				t.Fatal(err)
			}
		} else if err := consumeSessionNonce(to, mediaReplayGuard(to), m, time.Now()); err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := relay(viewer, host, hello)
	inbound := host.active(directKey{viewID.DeviceID, sid})
	if !inbound.valid() || first.Inbound != entry || inbound.ProfileID != lan.ID || inbound.ApprovedEgress.Source != snap.Sources[0].IP || !inbound.Session.CapLimit.ReadOnly {
		t.Fatal("HELLO lost listener, egress or consent binding")
	}
	relay(host, viewer, sign(host, viewer, rendezvous.KindReady, 1, rendezvous.VideoReady{}))
	if lease.Stage != rendezvous.CommitReady {
		t.Fatal("READY did not advance the active controller lease")
	}
	offer := relay(viewer, host, sign(viewer, host, rendezvous.KindOffer, 1, rendezvous.SDPPayload{SDP: "v=0\r\n"}))
	if offer.RouteGen != first.RouteGen || inbound != host.active(directKey{viewID.DeviceID, sid}) {
		t.Fatal("OFFER replaced its own HELLO lease")
	}
	inbound.Session.advanceFloor(4)
	stale := relay(host, viewer, sign(host, viewer, rendezvous.KindStale, 4, rendezvous.StalePayload{CurrentEpoch: 4}))
	if s.HighWaterEpoch != 4 || s.current() != lease {
		t.Fatal("STALE did not advance only the session floor")
	}
	stale.Inbound = "another-authorized-source"
	if err := consumeSessionNonce(viewer, viewer.guard, stale, time.Now()); !errors.Is(err, rendezvous.ErrReplayedNonce) {
		t.Fatal("changing the input source reset nonce history", err)
	}
	relay(viewer, host, sign(viewer, host, rendezvous.KindBye, 5, rendezvous.ByePayload{Reason: rendezvous.ByeLocalClose}))
	if s.current() != nil || inbound.Session.current() != nil || !lease.AuthGate.Revoked() || !inbound.AuthGate.Revoked() {
		t.Fatal("BYE at the session floor plus one retained media authority")
	}
}
