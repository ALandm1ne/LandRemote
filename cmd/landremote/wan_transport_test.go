//go:build windows && cgo

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
)

func TestWANProof(t *testing.T) {
	stunOnly := []rendezvous.ICEServerSpec{{URLs: []string{"stun:one.test"}}}
	turn := []rendezvous.ICEServerSpec{{URLs: []string{"turns:relay.test:443"}}}
	for _, tc := range []struct {
		ip, local, remote, label string
		mesh                     bool
	}{
		{"10.1.2.3", "host", "host", "LAN", false},
		{"2001:db8::1", "host", "host", "IPv6", false},
		{"100.64.0.4", "host", "host", "Mesh", true},
		{"fd7a:115c:a1e0::1", "host", "host", "Mesh", true},
		{"192.0.2.1", "srflx", "host", "STUN", false},
		{"192.0.2.1", "host", "prflx", "STUN", false},
		{"192.0.2.1", "relay", "prflx", "TURN", false},
		{"2001:db8::1", "srflx", "relay", "TURN", false},
	} {
		ip := netip.MustParseAddr(tc.ip)
		a := videoPath{Local: netip.AddrPortFrom(ip, 1234), Remote: netip.AddrPortFrom(ip.Next(), 2345), LocalType: tc.local, RemoteType: tc.remote}
		mesh := (rendezvous.Candidate{IP: ip, Physical: true, Interface: "Ethernet"}).Mesh()
		a.Transport = classifyPath(a, mesh)
		if mesh != tc.mesh || a.Transport != tc.label {
			t.Error("classification", a.Transport, tc.label)
		}
		ep := endpoint{IP: ip, candidates: &candidateSet{servers: turn}}
		b := videoPath{Local: a.Remote, Remote: a.Local, LocalType: a.RemoteType, RemoteType: a.LocalType, Transport: a.Transport}
		payload := makePathPayload(b)
		if !verifyPathPayload(ep, a, payload) {
			t.Fatal("valid path rejected", tc.label)
		}
		if tc.label == "LAN" {
			raw, _ := json.Marshal(payload)
			if bytes.Contains(raw, []byte("version")) || !verifyPathPayload(endpoint{IP: ip}, a, payload) {
				t.Fatal("legacy LAN wire format")
			}
		}
		b.wan = true
		payload = makePathPayload(b)
		if !verifyPathPayload(ep, a, payload) {
			t.Fatal("valid v2 path rejected", tc.label)
		}
		for _, tamper := range []func(*rendezvous.PathPayload){
			func(p *rendezvous.PathPayload) { p.Local = netip.AddrPortFrom(ip.Next(), 5555).String() },
			func(p *rendezvous.PathPayload) { p.Version = 9 },
			func(p *rendezvous.PathPayload) { p.Transport = "invalid" },
			func(p *rendezvous.PathPayload) { p.RemoteType = "bogus" },
			func(p *rendezvous.PathPayload) { p.Remote = "127.0.0.1:1234" },
		} {
			bad := payload
			tamper(&bad)
			if verifyPathPayload(ep, a, bad) {
				t.Fatal("forged path accepted", tc.label)
			}
		}
		ep.candidates.servers = stunOnly
		if tc.label == "TURN" && verifyPathPayload(ep, a, payload) {
			t.Fatal("unauthorized TURN")
		}
		if tc.label == "STUN" && verifyPathPayload(endpoint{IP: ip}, a, payload) {
			t.Fatal("unauthorized STUN")
		}
		checkTelemetry(t, a, tc.label)
	}
}

func checkTelemetry(t *testing.T, path videoPath, want string) {
	t.Helper()
	p := newQtViewerPipe(nil, qtViewerSession{})
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	cfg.OnConnected(1, path, "")
	if got := p.telemetryMsg(time.Now(), 30, 4000).Transport; got != want {
		t.Fatalf("telemetry %q want %q", got, want)
	}
}

func TestWANCredentials(t *testing.T) {
	b := desktopBridge{dir: t.TempDir(), model: &trayModel{}}
	defer b.Close()
	cfg := testSignalConfig()
	store := rendezvous.NewProfileStore(b.dir)
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	r := signalCommand(t, &b, signalRequest{Op: "get-signal-config"})
	p := &cfg.Profiles[1]
	p.ICEServers = []rendezvous.ICEServerSpec{{URLs: []string{"stun:one.test"}}, {URLs: []string{"turns:relay.test:443?transport=tcp"}, Username: "alice"}}
	save := func(edit *iceCredentialEdit) bool {
		raw, _ := json.Marshal(cfg)
		req := signalRequest{Op: "set-signal-config", Revision: r.Signal.Revision, Bundle: raw}
		if edit != nil {
			req.ICECredentials = map[string]map[int]iceCredentialEdit{p.ID: {1: *edit}}
		}
		r = signalCommand(t, &b, req)
		if !r.OK || !r.Signal.Restart {
			t.Fatal("save/restart", r.Message)
		}
		return r.SignalConfig.Profiles[1].ICEServers[1].HasCredential
	}
	edit := iceCredentialEdit{Credential: " turn-fixture-secret "}
	if !save(&edit) || !save(nil) {
		t.Fatal("TURN credential lost")
	}
	stored, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	spec := stored.Profiles[1].ICEServers[1]
	path, err := signalSecretPath(b.dir, spec.CredentialRef)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, filepath.Join(b.dir, "signal-profiles.json")} {
		data, err := os.ReadFile(f)
		if err != nil || bytes.Contains(data, []byte("fixture-secret")) {
			t.Fatal("secret storage", err)
		}
	}
	set := candidateSet{servers: stored.Profiles[1].ICEServers, dir: b.dir, profileID: p.ID}
	resolved, err := set.iceServers()
	if err != nil || len(resolved) != 2 || resolved[1].Credential != edit.Credential {
		t.Fatal("DPAPI roundtrip", err)
	}
	for _, change := range []func(*rendezvous.ICEServerSpec){
		func(s *rendezvous.ICEServerSpec) { s.Username = "mallory" },
		func(s *rendezvous.ICEServerSpec) { s.URLs = []string{"turn:other.test"} },
	} {
		bad := spec
		change(&bad)
		if _, err := readBoundSecret(b.dir, spec.CredentialRef, iceBinding(p.ID, bad)); err == nil {
			t.Fatal("replayed TURN secret")
		}
	}
	exported := signalCommand(t, &b, signalRequest{Op: "export-signal-config"}).SignalExport
	if strings.Contains(exported, spec.CredentialRef) || !strings.Contains(exported, "credential_required") {
		t.Fatal("bad export")
	}
	p.ICEServers[1].Username = "bob"
	if save(nil) {
		t.Fatal("reused redirected credential")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("orphan secret")
	}
	if !save(&edit) || save(&iceCredentialEdit{Clear: true}) {
		t.Fatal("clear")
	}
}

// Suppress only host sockets to force selection of the real Pion STUN
// sockets. No SDP rewriting, public network, desktop or real input.
func TestWANSTUNVideoAndControl(t *testing.T) {
	ep := loopEndpoint(t)
	socket, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ep.IP, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	go func() {
		var buf [1500]byte
		for {
			n, src, err := socket.ReadFromUDP(buf[:])
			if err != nil {
				return
			}
			req := new(stun.Message)
			if stun.Decode(buf[:n], req) != nil || req.Type != stun.BindingRequest {
				continue
			}
			response, err := stun.Build(req, stun.BindingSuccess, &stun.XORMappedAddress{IP: src.IP, Port: src.Port}, stun.Fingerprint)
			if err == nil {
				_, _ = socket.WriteToUDP(response.Raw, src)
			}
		}
	}()
	ep.candidates = &candidateSet{
		local:   []adapterCandidate{{rendezvous.Candidate{Interface: ep.Interface, IP: ep.IP, Physical: true}, ep.Index, ep.PrefixLen}},
		servers: []rendezvous.ICEServerSpec{{URLs: []string{"stun:" + socket.LocalAddr().String()}}},
		filter:  &rendezvous.CandidateFilter{}, loopback: true,
	}
	path := runDirectControl(t, ep, func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
		return peerOnMux(ep, ice.NewMultiUDPMuxDefault(), opts...)
	})
	if path.LocalType != "srflx" || path.RemoteType != "srflx" || path.Transport != "STUN" || path.certificate == [32]byte{} {
		t.Fatal("unverified STUN pair")
	}
	checkTelemetry(t, path, "STUN")
	t.Run("P0", func(t *testing.T) { checkP0STUN(t, ep) })
	t.Run("prefer-host", func(t *testing.T) {
		direct := runDirectControl(t, ep, loopbackVideoPeerFactory())
		if direct.LocalType != "host" || direct.RemoteType != "host" || direct.Transport != "LAN" {
			t.Fatal("direct pair lost priority")
		}
	})
}

// TCP control avoids the additional STUN/UDP candidate on turn: URLs.
// Allocations and permissions are restricted to this process's loopback.
func TestWANTURNVideoAndControl(t *testing.T) {
	ep := loopEndpoint(t)
	listener, err := net.Listen("tcp4", netip.AddrPortFrom(ep.IP, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	const user, realm, password = "fixture", "test.invalid", "turn-fixture-secret"
	server, err := turn.NewServer(turn.ServerConfig{Realm: realm,
		AuthHandler: func(a *turn.RequestAttributes) (string, []byte, bool) {
			return user, turn.GenerateAuthKey(user, realm, password), a.Username == user
		},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener:              listener,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.IP(ep.IP.AsSlice()), Address: ep.IP.String()},
			PermissionHandler:     func(_ net.Addr, ip net.IP) bool { return ip.IsLoopback() },
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	spec := rendezvous.ICEServerSpec{URLs: []string{"turn:" + listener.Addr().String() + "?transport=tcp"}, Username: user, CredentialRequired: true}
	dir := t.TempDir()
	spec.CredentialRef, err = storeBoundSecret(dir, iceBinding("fixture", spec), password)
	if err != nil {
		t.Fatal(err)
	}
	ep.candidates = &candidateSet{
		local:   []adapterCandidate{{rendezvous.Candidate{Interface: ep.Interface, IP: ep.IP, Physical: true}, ep.Index, ep.PrefixLen}},
		servers: []rendezvous.ICEServerSpec{spec}, profileID: "fixture",
		filter: &rendezvous.CandidateFilter{}, loopback: true,
	}
	path := runDirectControl(t, ep, func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
		ep.bindICEStore(dir)
		return peerOnMux(ep, ice.NewMultiUDPMuxDefault(), opts...)
	})
	if path.LocalType != "relay" || path.RemoteType != "relay" || path.Transport != "TURN" {
		t.Fatal("unverified TURN pair")
	}
	checkTelemetry(t, path, "TURN")
}

func checkP0STUN(t *testing.T, ep endpoint) {
	f := directPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	factory := func(ep endpoint) (*webrtc.PeerConnection, func(), error) {
		return peerOnMux(ep, ice.NewMultiUDPMuxDefault())
	}
	done := make(chan error, 2)
	verified := make(chan result, 2)
	go func() {
		done <- RunPairedHost(ctx, PairedHostConfig{Identity: f.host, Store: f.hs, Client: f.hc, AllowLoopback: true,
			SampleEndpoint: sample, NewPeer: factory, OnVerified: func(_ uint64, _ string, r result) { verified <- r }})
	}()
	go func() {
		done <- RunPairedController(ctx, PairedControllerConfig{Identity: f.viewer, Store: f.vs, Client: f.vc, PeerID: f.host.DeviceID, AllowLoopback: true,
			SampleEndpoint: sample, NewPeer: factory, OnConnected: func(_ uint64, r result) { verified <- r }})
	}()
	for range 2 {
		select {
		case r := <-verified:
			if r.Host.Path == nil || r.Controller.Path == nil || r.Host.Path.Transport != "STUN" || r.Controller.Path.Transport != "STUN" {
				t.Fatal("missing P0 WAN proof")
			}
		case err := <-done:
			t.Fatal("P0 ended early", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-done
	<-done
}

func TestWANPolicyAndNAT(t *testing.T) {
	set := &candidateSet{filter: &rendezvous.CandidateFilter{}, servers: []rendezvous.ICEServerSpec{{URLs: []string{"stun:one.test"}}}}
	ep := endpoint{IP: netip.MustParseAddr("10.0.0.5"), candidates: set}
	fp := "a=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "CD\r\n"
	candidate := func(ip, kind string) string {
		return "a=candidate:1 1 udp 16777215 " + ip + " 4040 typ " + kind + "\r\n"
	}
	for _, bad := range []string{"0.0.0.0", "224.0.0.1", "169.254.2.1", "127.0.0.1", "::", "::1", "fe80::2", "ff02::1", "198.18.0.1"} {
		if _, err := ep.verifiedPeer(fp+candidate(bad, "srflx"), false); err == nil {
			t.Fatal("unsafe ICE IP", bad)
		}
	}
	if _, err := ep.verifiedPeer(fp+candidate("192.0.2.1", "relay"), false); err == nil {
		t.Fatal("unauthorized relay")
	}
	if _, err := ep.verifiedPeer(candidate("192.0.2.1", "srflx"), false); err == nil {
		t.Fatal("missing fingerprint")
	}
	if _, err := ep.verifiedPeer(fp+candidate("192.0.2.1", "srflx"), false); err != nil {
		t.Fatal(err)
	}
	own := videoPath{Local: netip.AddrPortFrom(ep.IP, 5050), Remote: netip.MustParseAddrPort("192.0.2.1:4040"), LocalType: "host", RemoteType: "srflx", Transport: "STUN"}
	pp := rendezvous.PathPayload{Version: 2, Local: own.Remote.String(), Remote: "203.0.113.2:5060", LocalType: "srflx", RemoteType: "prflx", Transport: "STUN"}
	if !verifyPathPayload(ep, own, pp) {
		t.Fatal("mapped source rejected")
	}
	a, _ := rendezvous.NewEphemeralIdentity()
	b, _ := rendezvous.NewEphemeralIdentity()
	now := time.Now()
	env, err := rendezvous.SignEnvelope(a, b.DeviceID, rendezvous.KindVideoPath, "fixture", 1, 0, pp, now)
	if err != nil || rendezvous.VerifyEnvelope(env, a.Public, a.DeviceID, b.DeviceID, now) != nil {
		t.Fatal("valid signature rejected")
	}
	pp.RemoteType = "host"
	if verifyPathPayload(ep, own, pp) {
		t.Fatal("non-reciprocal host accepted")
	}
	env.Payload, _ = json.Marshal(pp)
	if rendezvous.VerifyEnvelope(env, a.Public, a.DeviceID, b.DeviceID, now) == nil {
		t.Fatal("forged proof")
	}
	if !(rendezvous.Candidate{Interface: "wg0", Physical: true, IP: ep.IP}).Mesh() {
		t.Fatal("missed virtual adapter")
	}
	if _, err := approvedEndpoint(rendezvous.SignalProfile{ICEServers: set.servers}, []adapterCandidate{{rendezvous.Candidate{IP: ep.IP, Interface: "Clash", Physical: true}, 1, 24}}, netip.Addr{}); err == nil {
		t.Fatal("STUN bypassed proxy filter")
	}
}
