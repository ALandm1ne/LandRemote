package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func directProfile(addr net.Addr) rendezvous.SignalProfile {
	tcp := addr.(*net.TCPAddr)
	return rendezvous.SignalProfile{ID: "direct", Name: "Studio", Mode: rendezvous.ModeDirectEndpoint,
		Endpoints: []rendezvous.DirectEndpointSpec{{Host: tcp.IP.String(), Port: tcp.Port, Transport: rendezvous.TransportTCP}}}
}

func localListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

type directFixture struct {
	host, viewer *rendezvous.Identity
	hs, vs       *localPeerStore
	hc, vc       *directSignalClient
}

func directPair(t *testing.T) directFixture {
	t.Helper()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	l := localListener(t)
	p := directProfile(l.Addr())
	cfg := rendezvous.ProfileConfig{Version: 1, Profiles: []rendezvous.SignalProfile{p}, DefaultProfileID: p.ID}
	hc, err := newDirectSignalClient(t.Context(), host, hs, cfg, l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hc.Close)
	dir := filepath.Dir(vs.path)
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}
	plan, err := (residentOptions{dir: dir}).config(viewer)
	if err != nil || plan.URL != "" {
		t.Fatal("direct runtime required WSS", err)
	}
	client, err := plan.start(t.Context(), vs, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return directFixture{host, viewer, hs, vs, hc, client.(*directSignalClient)}
}

func TestDirectSignalAuthenticatedSessions(t *testing.T) {
	f := directPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, viewer := f.host.DeviceID, f.viewer.DeviceID
	send := func(sid string) rendezvous.Envelope {
		e, _ := rendezvous.SignEnvelope(f.viewer, host, rendezvous.KindHello, sid, 1, 0, rendezvous.VideoHello{}, time.Now())
		if err := f.vc.SendRelay(host, e); err != nil {
			t.Fatal(err)
		}
		m := simAwait(t, ctx, f.hc.Incoming())
		if m.From != viewer || m.Envelope.Nonce != e.Nonce {
			t.Fatal("wrong authenticated relay")
		}
		return e
	}
	first := send("first")
	send("second")
	for _, sid := range []string{"second", "first"} {
		e, _ := rendezvous.SignEnvelope(f.host, viewer, rendezvous.KindReady, sid, 1, 0, rendezvous.VideoReady{}, time.Now())
		if err := f.hc.SendRelay(viewer, e); err != nil {
			t.Fatal(err)
		}
		if got := simAwait(t, ctx, f.vc.Incoming()); got.From != host || got.Envelope.Nonce != e.Nonce {
			t.Fatal("misrouted reply")
		}
	}
	// A replay terminates only its own stream, before delivery to the session.
	if err := f.vc.SendRelay(host, first); err != nil {
		t.Fatal(err)
	}
	for f.vc.connection(directKey{host, "first"}) != nil {
		select {
		case <-ctx.Done():
			t.Fatal("replay left stream open")
		case <-time.After(time.Millisecond):
		}
	}
	if err := f.vc.SendRelay(host, first); err == nil {
		t.Fatal("stale handshake accepted")
	}
	select {
	case <-f.hc.Incoming():
		t.Fatal("duplicate delivered")
	default:
	}
	second := send("second")
	if _, err := f.vs.SetRevoked(host, true, 0); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(f.vc.SendRelay(host, second), rendezvous.ErrPeerUnknown) {
		t.Fatal("revoked peer kept stream access")
	}
	if err := f.vc.SendRelay(host, first); err == nil {
		t.Fatal("revoked peer reconnected")
	}
}

func TestDirectSignalSignedStatus(t *testing.T) {
	f := directPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := newHostDaemon(f.host, f.hs, f.hc)
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	d.lanIP = meshAddress(f.host).String()
	policy := tempPolicy(t)
	go d.Run(ctx, PairedVideoHostConfig{Policy: policy, ControlMode: "desktop"})
	tracker := newPeerStatusTracker(f.viewer, f.vs, f.vc)
	done := make(chan error, 1)
	go func() { done <- tracker.Run(ctx) }()
	defer func() { cancel(); <-d.done; <-done }()
	for {
		changed := tracker.Changed()
		rows, ok := tracker.Snapshot()
		if ok && len(rows) == 1 && rows[0].Ready && rows[0].Online && rows[0].LANIP == d.lanIP {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("missing signed direct status")
		}
	}
	key := directKey{f.host.DeviceID, statusSession}
	dc := f.vc.connection(key)
	if dc == nil {
		t.Fatal("no status connection")
	}
	probe, _ := rendezvous.SignEnvelope(f.viewer, key.peer, rendezvous.KindStatusReq, statusSession, f.vc.nextStatus(key.peer), 0, rendezvous.StatusReqPayload{}, time.Now())
	if err := f.vc.SendRelay(key.peer, probe); err != nil {
		t.Fatal(err)
	}
	if f.vc.connection(key) != dc {
		t.Fatal("did not reuse status connection")
	}
	dc.Close()
	for f.vc.PeerOnline(key.peer) && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if rows, _ := tracker.Snapshot(); rows[0].Ready {
		t.Fatal("retained disconnected status lease")
	}
}

func TestDirectFallbackRequiresOptIn(t *testing.T) {
	addr := localListener(t)
	p := directProfile(addr.Addr())
	addr.Close()
	url, pin, _, stop := startLocalRendezvous(t, "")
	defer stop()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	server := rendezvous.SignalProfile{ID: "server", Name: "Backup", Mode: rendezvous.ModeSignalServer, URL: url, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	hc, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{Identity: host, URL: url, CertPin: pin})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	if err := hc.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	for _, allow := range []bool{false, true} {
		cfg := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: server.ID, Profiles: []rendezvous.SignalProfile{server, p},
			PeerPolicies: map[string]rendezvous.PeerConnectPolicy{host.DeviceID: {BoundProfileID: p.ID, AllowFallback: allow}}}
		dir := filepath.Dir(vs.path)
		if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
			t.Fatal(err)
		}
		plan, err := (residentOptions{dir: dir}).config(viewer)
		if err != nil {
			t.Fatal(err)
		}
		c, err := plan.start(ctx, vs, false)
		if err != nil {
			t.Fatal(err)
		}
		m := c.(*multiSignalClient)
		if err := m.servers[server.ID].WaitConnected(ctx); err != nil {
			c.Close()
			t.Fatal(err)
		}
		e, _ := rendezvous.SignEnvelope(viewer, host.DeviceID, rendezvous.KindHello, "fallback", 1, 0, rendezvous.VideoHello{}, time.Now())
		err = c.SendRelay(host.DeviceID, e)
		if allow != (err == nil) {
			c.Close()
			t.Fatal("incorrect fallback decision", allow, err)
		}
		if allow {
			if simAwait(t, ctx, hc.Incoming()).Envelope.Nonce != e.Nonce {
				t.Fatal("wrong fallback envelope")
			}
			// Restore the endpoint after HELLO. The same session must keep
			// its WSS route through OFFER even if a direct dial would now work.
			ln, err := net.Listen("tcp", addr.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			direct, err := newDirectSignalClient(ctx, host, hs, cfg, ln)
			if err != nil {
				ln.Close()
				t.Fatal(err)
			}
			defer direct.Close()
			offer, _ := rendezvous.SignEnvelope(viewer, host.DeviceID, rendezvous.KindOffer, e.SessionID, 1, 1, rendezvous.SDPPayload{}, time.Now())
			if err := c.SendRelay(host.DeviceID, offer); err != nil {
				t.Fatal(err)
			}
			if simAwait(t, ctx, hc.Incoming()).Envelope.Nonce != offer.Nonce {
				t.Fatal("offer did not follow fallback HELLO")
			}
		}
		c.Close()
	}
}

func meshAddress(id *rendezvous.Identity) netip.Addr {
	a := [16]byte(id.Public[:16])
	a[0] = 0xfd
	return netip.AddrFrom16(a)
}

func TestCandidateProfilePolicy(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	lan := testPrivateAddr(host, ctrl)
	v6 := meshAddress(host)
	other := v6.Next()
	mesh := rendezvous.SignalProfile{Mode: rendezvous.ModeVirtualMesh, AllowedInterfaces: []string{"wg*", "Tailscale*"}}
	row := adapterCandidate{rendezvous.Candidate{Interface: "wg0", Description: "WireGuard", IP: lan}, 1, 24}
	expect := func(p rendezvous.SignalProfile, ok bool) endpoint {
		t.Helper()
		ep, err := approvedEndpoint(p, []adapterCandidate{row}, netip.Addr{})
		if (err == nil) != ok {
			t.Fatal("candidate decision mismatch", row.Interface, err)
		}
		return ep
	}
	strict := rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer}
	expect(strict, false)
	expect(mesh, true)
	row.Interface = "Ethernet"
	row.Description = ""
	row.Physical = true
	expect(strict, true)
	row.IP = v6
	expect(strict, false)
	expect(mesh, false)
	row.Physical = false
	row.Interface = "Tailscale"
	mesh.AllowedCIDRs = []string{netip.PrefixFrom(v6, 64).Masked().String()}
	ep := expect(mesh, true)
	row.Interface = "EasyTier"
	expect(mesh, false)
	mesh.AllowedInterfaces = nil
	expect(mesh, true)
	for _, name := range []string{"Clash", "Mihomo", "v2ray", "sing-box"} {
		row.Description = name
		expect(mesh, false)
	}
	mesh.AllowProxyTUN = true
	expect(mesh, true)
	fp := "a=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "CD\r\n"
	cand := func(ip netip.Addr) string {
		return "a=candidate:1 1 udp 2130706431 " + ip.String() + " 7777 typ host\r\n"
	}
	if _, err := ep.verifiedPeer(fp+cand(other)+cand(other.Next()), false); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{cand(other), fp + cand(v6), fp + cand(lan), fp + cand(other) + cand(lan), fp + "a=candidate:bad", fp + strings.Replace(cand(other), "udp", "tcp", 1), strings.Replace(fp, "AB", "ZZ", 1) + cand(other)} {
		if _, err := ep.verifiedPeer(bad, false); err == nil {
			t.Fatal("unsafe SDP accepted")
		}
	}
	if err := ep.checkLocal(fp + cand(v6)); err != nil {
		t.Fatal(err)
	}
	if err := ep.checkLocal(fp + cand(other)); err == nil {
		t.Fatal("local address escaped binding")
	}
	if _, err := extractVerifiedLANPeer(fp+cand(other), lan, false); err == nil {
		t.Fatal("LANv1 admitted IPv6")
	}
}

func TestDirectDesktopSignal(t *testing.T) {
	l := localListener(t)
	p := directProfile(l.Addr())
	b := desktopBridge{dir: t.TempDir(), model: &trayModel{}}
	defer b.Close()
	get := signalRequest{Op: "get-signal-config"}
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for _, mode := range []string{rendezvous.ModeDirectEndpoint, rendezvous.ModeVirtualMesh} {
		p.Mode = mode
		before := signalCommand(t, &b, get)
		data, _ := json.Marshal(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}})
		saved := signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: before.Signal.Revision, Bundle: data})
		if !saved.OK || !saved.Signal.Restart || saved.Signal.EffectiveID != p.ID || saved.Signal.EffectiveURL != "tcp://"+l.Addr().String() {
			t.Fatal("incorrect direct summary", saved.Message)
		}
		draft, _ := json.Marshal(p)
		if signalCommand(t, &b, signalRequest{Op: "probe-signal", Draft: draft, Token: "fixture-secret"}).OK {
			t.Fatal("accepted direct credential")
		}
		for _, req := range []signalRequest{{Op: "probe-signal", Draft: draft}, {Op: "probe-signal", ProfileID: p.ID}} {
			if !signalCommand(t, &b, req).OK {
				t.Fatal("probe rejected")
			}
			end := time.Now().Add(3 * time.Second)
			for b.signal.snapshot().Running && time.Now().Before(end) {
				time.Sleep(time.Millisecond)
			}
			got := b.signal.snapshot()
			raw, _ := json.Marshal(got)
			if !got.OK || got.Stage != "tcp" || got.Authenticated || strings.Contains(string(raw), p.Endpoints[0].Host) {
				t.Fatal("unexpected TCP probe", got.Code)
			}
		}
	}
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	ep := directProfile(ts.Listener.Addr()).Endpoints[0]
	ep.Transport = rendezvous.TransportTCPTLS
	got := rendezvous.ProbeDirectEndpoint(t.Context(), ep, nil)
	if got.OK || got.Stage != "tls" || got.Code != "ca_verification_failed" {
		t.Fatal("TLS bypassed CA verification", got.Code)
	}
}

func TestSaveSignalTLSListener(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, ctrl)
	cfg := testSignalConfig()
	p := directProfile(localListener(t).Addr())
	p.Endpoints[0].Transport = rendezvous.TransportTCPTLS
	cfg.Profiles[0] = p
	save := func(store *localPeerStore, wantTLSFailure bool) {
		t.Helper()
		b := desktopBridge{dir: filepath.Dir(store.path)}
		old, err := loadSignalSettings(b.dir)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(cfg)
		r := signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: old.revision, Bundle: data})
		if wantTLSFailure {
			if r.OK || r.Code != "direct-tls" || r.Message != errDirectTLS.Error() {
				t.Fatal("missing TLS warning", r.Message)
			}
			after, err := loadSignalSettings(b.dir)
			if err != nil || old.revision != after.revision {
				t.Fatal("rejected draft persisted")
			}
		} else if !r.OK {
			t.Fatal(r.Message)
		}
	}
	save(hs, false) // An unused direct profile does not listen.
	cfg.DefaultProfileID = p.ID
	save(vs, false) // Outbound only.
	save(hs, true)
	cfg.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{ctrl.DeviceID: {BoundProfileID: "home"}}
	save(hs, false)
	cfg.DefaultProfileID = "home"
	cfg.Profiles[0].Mode = rendezvous.ModeVirtualMesh
	cfg.PeerPolicies[ctrl.DeviceID] = rendezvous.PeerConnectPolicy{BoundProfileID: p.ID}
	save(hs, true)
	if _, err := hs.SetRevoked(ctrl.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}
	save(hs, false)
	cfg.Profiles[0].ListenPort = p.Endpoints[0].Port
	save(hs, true)
	cfg.Profiles[0].Endpoints[0].Transport = rendezvous.TransportTCP
	save(hs, false)
	cfg.Profiles[0].Endpoints[0].Transport = rendezvous.TransportTCPTLS
	dir := filepath.Dir(hs.path)
	if _, err := rendezvous.GenerateSelfSignedCert(filepath.Join(dir, "direct.crt"), filepath.Join(dir, "direct.key"), []string{"localhost"}); err != nil {
		t.Fatal(err)
	}
	save(hs, false)
}

func TestDirectPeerPolicyRestart(t *testing.T) {
	dir := t.TempDir()
	p := directProfile(localListener(t).Addr())
	cfg := rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}
	if err := rendezvous.NewProfileStore(dir).Save(cfg); err != nil {
		t.Fatal(err)
	}
	b := desktopBridge{dir: dir, model: &trayModel{}}
	defer b.Close()
	before := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
	if before.Signal.Restart {
		t.Fatal("unchanged profile needs restart")
	}
	id, _ := rendezvous.NewEphemeralIdentity()
	cfg.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{id.DeviceID: {BoundProfileID: p.ID, AllowFallback: true}}
	data, _ := json.Marshal(cfg)
	saved := signalCommand(t, &b, signalRequest{Op: "set-signal-config", Revision: before.Signal.Revision, Bundle: data})
	if !saved.OK || !saved.Signal.Restart {
		t.Fatal("peer policy change missed", saved.Message)
	}
}

func TestDirectDualFamilyGather(t *testing.T) {
	// Inject only the loopback adapter after filtering to test the real Windows
	// socket bindings and both Pion network types without exposing a desktop.
	ep := loopEndpoint(t)
	ep.candidates = &candidateSet{local: []adapterCandidate{
		{rendezvous.Candidate{Interface: ep.Interface, IP: ep.IP}, ep.Index, ep.PrefixLen},
		{rendezvous.Candidate{Interface: ep.Interface, IP: netip.IPv6Loopback()}, ep.Index, 128},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, closePeer, _, sdp, err := prepareP0Offer(ctx, p0LinkConfig{LocalEP: ep})
	if err != nil {
		t.Fatal(err)
	}
	defer closePeer()
	candidates, err := ep.candidates.validateSDP(sdp, true)
	if err != nil {
		t.Fatal(err)
	}
	v4, v6 := false, false
	for addr := range candidates {
		if !addr.Addr().IsLoopback() {
			t.Fatal("unbound interface exposed")
		}
		v4 = v4 || addr.Addr().Is4()
		v6 = v6 || addr.Addr().Is6()
	}
	if !v4 || !v6 {
		t.Fatal("missing ICE address family", v4, v6)
	}
}

func TestDirectListenerConfiguration(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	occupied := localListener(t)
	p := directProfile(occupied.Addr())
	p.ListenPort = p.Endpoints[0].Port
	plan := runtimeSignal{ClientConfig: rendezvous.ClientConfig{Identity: host}, profiles: rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}}}
	plan.direct.listen = occupied.Addr().String()
	if ln, err := plan.listen(hs); !errors.Is(err, errDirectListen) {
		if ln != nil {
			ln.Close()
		}
		t.Fatal("missing port conflict", err)
	}
	plan.direct.listen = "localhost:0"
	client, err := plan.start(t.Context(), hs, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	addr := client.(*directSignalClient).listener.Addr()
	target := directProfile(addr)
	target.Endpoints = append(p.Endpoints, target.Endpoints...)
	dial := runtimeSignal{ClientConfig: rendezvous.ClientConfig{Identity: viewer}, profiles: rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{target}}}
	vc, err := dial.start(t.Context(), vs, false)
	if err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	occupied.Close()
	msg, err := rendezvous.SignEnvelope(viewer, host.DeviceID, rendezvous.KindHello, "endpoints", 1, 0, rendezvous.VideoHello{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := vc.SendRelay(host.DeviceID, msg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if simAwait(t, ctx, client.Incoming()).Envelope.Nonce != msg.Nonce {
		t.Fatal("alternate endpoint failed")
	}
}
