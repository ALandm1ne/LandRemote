package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

// Each endpoint has a private in-memory inbox, including before its peer
// starts. The only OS connections in these tests are loopback TCP.
type lanTestLink struct{ in, out chan []byte }

func (l lanTestLink) Broadcast(b []byte) error                { l.out <- b; return nil }
func (l lanTestLink) SendTo(b []byte, _ netip.AddrPort) error { return l.Broadcast(b) }
func (l lanTestLink) Close() error                            { return nil }
func (l lanTestLink) ReadFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	case b := <-l.in:
		return b, netip.MustParseAddrPort("127.0.0.1:51271"), nil
	}
}

func enableTestLAN(t *testing.T) {
	t.Helper()
	if lanDiscoveryEnabled {
		t.Fatal("LAN is enabled by default in tests")
	}
	old := openLANTransport
	t.Cleanup(func() { openLANTransport = old; lanDiscoveryEnabled = false })
	a, b := make(chan []byte, 32), make(chan []byte, 32)
	links := make(chan lanTestLink, 2)
	links <- lanTestLink{a, b}
	links <- lanTestLink{b, a}
	openLANTransport = func(rendezvous.SignalProfile, ...netip.Addr) (rendezvous.LANPacketTransport, error) {
		select {
		case l := <-links:
			return l, nil
		default:
			return nil, errors.New("no test link")
		}
	}
	lanDiscoveryEnabled = true
}

func TestLANDiscoveryPairCodeOnly(t *testing.T) {
	enableTestLAN(t)
	host, ctrl := pairBridgeFixture(t, residentOptions{}), pairBridgeFixture(t, residentOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan rendezvous.PairResult, 1)
	go func() {
		res, _ := host.model.runPair(ctx, desktopPairRequest{Transport: "direct", Role: rendezvous.RoleHost}, host.model.id, nil)
		done <- res
	}()
	code := pairPhase(t, host, "waiting").PairState.Code
	res, err := ctrl.model.runPair(ctx, desktopPairRequest{Transport: "direct", Role: rendezvous.RoleController, Code: code}, ctrl.model.id, nil)
	if err != nil {
		t.Fatal(err)
	}
	other := simAwait(t, ctx, done)
	if res.Peer.DeviceID != host.model.id.DeviceID || other.Peer.DeviceID != ctrl.model.id.DeviceID || len(res.SAS) != 6 || other.SAS != res.SAS {
		t.Fatal("wrong pair or SAS")
	}
	if _, err := discoverPair(ctx, rendezvous.SignalProfile{}, code); !errors.Is(err, errLANPairDiscovery) {
		t.Fatal("missing discovery guidance")
	}
}

func TestLANDiscoveryRuntime(t *testing.T) {
	setBuiltinSignalForTest(t, "", "", "")
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for name, url := range map[string]string{"pure": "", "offline-WSS": "wss://127.0.0.1:1", "controller-only": ""} {
		t.Run(name, func(t *testing.T) {
			enableTestLAN(t)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			host, _ := rendezvous.NewEphemeralIdentity()
			ctrl, _ := rendezvous.NewEphemeralIdentity()
			hs, cs := pairStores(t, host, ctrl)
			start := func(id *rendezvous.Identity, store *localPeerStore) signalClient {
				plan, err := (residentOptions{dir: filepath.Dir(store.path), signal: url}).resolveRuntime(id)
				if err != nil || plan.URL != url {
					t.Fatal("cannot resolve resident", err)
				}
				listen := name != "controller-only" || id == host
				c, err := plan.startRoutes(ctx, store, listen, true)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(c.Close)
				if !listen {
					direct := c.(*directSignalClient)
					if direct.listener != nil || direct.lan.Port != 0 {
						t.Fatal("controller opened an inbound port")
					}
				}
				if !c.Connected() {
					t.Fatal("listener unavailable")
				}
				if url != "" {
					multi, ok := c.(*multiSignalClient)
					if !ok || multi.server("").Connected() {
						t.Fatal("expected disconnected WSS companion")
					}
				}
				return c
			}
			hc, cc := start(host, hs), start(ctrl, cs)
			d := newHostDaemon(host, hs, hc)
			d.probeDesktop = func() string { return hostOrdinaryDesktop }
			d.lanIP = testPrivateAddr(host, ctrl).String()
			policy := tempPolicy(t)
			go d.Run(ctx, PairedVideoHostConfig{Policy: policy, ControlMode: "desktop"})
			tracker := newPeerStatusTracker(ctrl, cs, cc)
			done := make(chan error, 1)
			go func() { done <- tracker.Run(ctx) }()
			defer func() { cancel(); <-done; <-d.done }()
			for {
				changed := tracker.Changed()
				rows, ok := tracker.Snapshot()
				if ok && len(rows) == 1 && rows[0].Ready && rows[0].Online && rows[0].LANIP == d.lanIP {
					break
				}
				select {
				case <-changed:
				case <-ctx.Done():
					t.Fatal("LAN status did not become ready")
				}
			}
			env, err := rendezvous.SignEnvelope(ctrl, host.DeviceID, rendezvous.KindHello, "new-session", 1, 0, rendezvous.VideoHello{}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := cc.SendRelay(host.DeviceID, env); err != nil {
				t.Fatal("could not open direct session", err)
			}
		})
	}
}

func TestLANDiscoveryReconnectAfterEndpointChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	hs, cs := pairStores(t, host, ctrl)
	stale := localListener(t)
	p := directProfile(stale.Addr())
	stale.Close()
	cfg := rendezvous.ProfileConfig{DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}
	cc, err := newDirectSignalClient(ctx, ctrl, cs, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	var epoch uint64
	for range 2 {
		ln := localListener(t)
		hc, err := newDirectSignalClient(ctx, host, hs, cfg, ln)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(hc.Close)
		addr := ln.Addr().(*net.TCPAddr).AddrPort()
		cc.UpdateLANHint(host.DeviceID, addr)
		req := simAwait(t, ctx, hc.Incoming())
		if req.From != ctrl.DeviceID || req.Envelope.Kind != rendezvous.KindStatusReq || req.Envelope.Epoch <= epoch {
			t.Fatal("missing authenticated status request on replacement listener")
		}
		epoch = req.Envelope.Epoch
		if cc.PeerOnline(host.DeviceID) {
			t.Fatal("endpoint hint alone granted presence")
		}
		hc.Close()
		for cc.connection(directKey{host.DeviceID, statusSession}) != nil {
			select {
			case <-ctx.Done():
				t.Fatal("stale status connection")
			case <-time.After(time.Millisecond):
			}
		}
	}
}

func TestLANDiscoveryPolicyAndExpiry(t *testing.T) {
	setBuiltinSignalForTest(t, "", "", "")
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	enableTestLAN(t)
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	_, cs := pairStores(t, host, ctrl)
	opts := residentOptions{dir: filepath.Dir(cs.path)}
	if _, err := (residentOptions{dir: t.TempDir()}).resolveRuntime(ctrl); !errors.Is(err, errMissingSignal) {
		t.Fatal("empty store enabled LAN")
	}
	p := rendezvous.SignalProfile{AllowedCIDRs: []string{"10.0.0.0/8", "203.0.113.0/24"}}
	allow := lanAddressFilter(p)
	if !allow(netip.MustParseAddr("10.2.3.4")) {
		t.Fatal("private subnet rejected")
	}
	for _, s := range []string{"203.0.113.7", "192.168.1.2", "0.0.0.0", "224.0.0.1", "2001:db8::1"} {
		if allow(netip.MustParseAddr(s)) {
			t.Fatal("disallowed source")
		}
	}
	c, err := newDirectSignalClient(t.Context(), ctrl, cs, rendezvous.ProfileConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	peer := host.DeviceID
	c.UpdateLANHint(peer, netip.MustParseAddrPort("203.0.113.1:51270"))
	if c.hint(peer).IsValid() {
		t.Fatal("public hint stored")
	}
	c.lanHints[peer] = lanHint{netip.MustParseAddrPort("127.0.0.1:1234"), time.Now().Add(-time.Second)}
	if c.hint(peer).IsValid() {
		t.Fatal("expired hint")
	}
	if _, err := cs.SetRevoked(peer, true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := opts.resolveRuntime(ctrl); !errors.Is(err, errMissingSignal) {
		t.Fatal("revoked peer enabled LAN")
	}
	c.UpdateLANHint(peer, netip.MustParseAddrPort("127.0.0.1:1234"))
	if c.hint(peer).IsValid() {
		t.Fatal("revoked hint stored")
	}
}

func TestLANDiscoveryCompanionSubnet(t *testing.T) {
	p := rendezvous.SignalProfile{}
	row := adapterCandidate{Candidate: rendezvous.Candidate{IP: netip.MustParseAddr("10.195.18.5"), Physical: true, Interface: "Ethernet"}, prefix: 20}
	allow := companionFilter(p, []adapterCandidate{row})
	for ip, want := range map[string]bool{
		"10.195.31.254": true, "10.195.16.1": true, "10.170.18.6": false,
		"10.195.32.1": false, "10.195.16.0": false, "10.195.31.255": false,
		"127.0.0.1": true, "fd00::1": false,
	} {
		if allow(netip.MustParseAddr(ip)) != want {
			t.Errorf("%s: want %v", ip, want)
		}
	}
	peer := netip.MustParseAddr("10.195.18.4")
	row.prefix = 31
	if !companionFilter(p, []adapterCandidate{row})(peer) {
		t.Fatal("point-to-point peer rejected")
	}
	row.Loopback = true
	if companionFilter(p, []adapterCandidate{row})(peer) || companionFilter(p, nil)(peer) {
		t.Fatal("no eligible interface")
	}
}
