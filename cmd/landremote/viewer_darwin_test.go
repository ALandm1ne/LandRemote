package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/assist"
	"landremote/internal/input"
	"landremote/internal/peerstate"
	rv "landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

func TestMacAssistPreamble(t *testing.T) {
	var stream bytes.Buffer
	stream.WriteString(`{"code":"abcd-2345","address":"wss://host.test","pin":""}` + "\n")
	if err := writeQtFrame(&stream, qtJSON(qtClearInput, struct{}{})); err != nil {
		t.Fatal(err)
	}
	input := bufio.NewReader(&stream)
	q, err := readMacAssistRequest(input)
	if err != nil || q.Code != "ABCD2345" || q.Address != "wss://host.test" || q.Pin != "" {
		t.Fatal("valid stdin preamble rejected")
	}
	if _, err := readQtFrame(input, func(k qtFrameType) bool { return k == qtClearInput }); err != nil {
		t.Fatal("lost buffered control frame", err)
	}
	for _, raw := range []string{
		`{"code":"ABCD2345"}`, "{}\n", "{\"code\":null}\n",
		`{"code":"ABCD2345","code":"ABCD2346"}` + "\n",
		`{"Code":"ABCD2345"}` + "\n", `{"code":"ABCD2345","token":"unused"}` + "\n",
		`{"code":"ABCD2345","address":null}` + "\n", `{"code":"A0I1O678"}` + "\n",
		`{"code":"ABCD2345"}{}` + "\n", `{"code":"ABCD2345"}` + strings.Repeat(" ", 4096) + "\n",
	} {
		if q, err := readMacAssistRequest(bufio.NewReader(strings.NewReader(raw))); err != errMacAssistInvalid || q != (macAssistRequest{}) {
			t.Fatal("malformed request returned data or an unredacted error")
		}
	}
	for _, args := range [][]string{
		{}, {"assist-watch", "976035642", "20", "h264", "ABCD2345"},
		{"assist-watch", "976 035 642", "20", "h264"}, {"assist-watch", "97603564", "20", "h264"},
		{"assist-control", "976035642", "22", "h264"}, {"assist-control", "976035642", "20", "ABCD2345"},
	} {
		if err := macAssistSession(t.Context(), args, strings.NewReader(`{"code":"ABCD2345","address":"invalid"}`+"\n"), io.Discard); err != errMacAssistInvalid {
			t.Fatal("accepted invalid assist arguments")
		}
	}
}

func TestMacAssistSignal(t *testing.T) {
	oldURL, oldPin, oldToken := defaultSignalURL, defaultSignalCertPin, defaultSignalToken
	t.Cleanup(func() {
		defaultSignalURL, defaultSignalCertPin, defaultSignalToken = oldURL, oldPin, oldToken
	})
	defaultSignalURL, defaultSignalCertPin, defaultSignalToken = "", "", ""
	const id = "976035642"
	for _, mode := range []string{"assist-control", "assist-watch"} {
		input := strings.NewReader(`{"code":"ABCD2345"}` + "\n")
		if err := macAssistSession(t.Context(), []string{mode, id, "20", "h264"}, input, io.Discard); err != errMacAssistConfig {
			t.Fatal("missing WSS profile did not surface the configuration error", err)
		}
	}
	defaultSignalURL = "wss://signal.example.test/v1/ws"
	defaultSignalCertPin, defaultSignalToken = strings.Repeat("a", 64), "paired-enrollment"
	signal, err := macAssistSignal(macAssistRequest{}, id)
	if err != nil || signal.origin != "wss://signal.example.test:443" || signal.cfg.CertPin != defaultSignalCertPin ||
		signal.cfg.URL != signal.origin+"/v1/assist/ws" || signal.cfg.Route != assist.RouteKey(signal.origin, id) {
		t.Fatal("wrong built-in destination")
	}
	custom, err := macAssistSignal(macAssistRequest{Address: "wss://CUSTOM.example.test:8443/v1/ws"}, id)
	if err != nil || custom.origin != "wss://custom.example.test:8443" || custom.cfg.CertPin != "" || custom.cfg.Route == signal.cfg.Route {
		t.Fatal("custom server inherited the built-in pin or route")
	}
	if _, err := custom.cfg.Policy.DialContext(t.Context(), "tcp", "other.example.test:8443"); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("dial policy allowed another server")
	}
	for _, bad := range []macAssistRequest{
		{Address: "ws://plaintext.test"}, {Address: "wss://name:secret@host.test"},
		{Address: "wss://host.test?token=secret"}, {Address: "wss://host.test/unrelated"},
		{Address: "wss://host.test", Pin: "bad"}, {Pin: strings.Repeat("b", 64)},
	} {
		if _, err := macAssistSignal(bad, id); err != errMacAssistConfig {
			t.Fatal("invalid custom profile fell back to release defaults")
		}
	}
	for cause, tag := range map[error]string{
		rv.ErrAssistRateLimited: "assist_rate", rv.ErrAssistSlotLocked: "assist_rate",
		rv.ErrAssistUnavailable: "assist_unavailable", rv.ErrAssistUnsupported: "assist_unsupported",
		assist.ErrAuthFailed: "assist_auth", errors.New("ABCD2345"): "assist_connection",
	} {
		if got := macAssistFailure(cause); got == nil || got.Error() != tag {
			t.Fatal("expected fixed diagnostic", tag)
		}
	}
}

func TestMacAssistPipePermissions(t *testing.T) {
	for _, watch := range []bool{false, true} {
		s := qtViewerSession{Ephemeral: true, ReadOnly: watch}
		if !s.allowMacInput(qtPresent2) || !s.allowMacInput(qtConfigAck) || !s.allowMacInput(qtCloseSession) ||
			s.allowMacInput(qtPointer) == watch || s.allowMacInput(qtKey) == watch ||
			s.allowMacInput(qtMsgSetMediaPrefs) || s.allowMacInput(qtSetClipboardSync) || s.allowMacInput(qtSendSAS) {
			t.Fatal("invalid temporary viewer permissions")
		}
		p := newQtViewerPipe(nil, s)
		p.state.Phase = "connected"
		v := &assistViewer{model: new(trayModel), local: &localViewer{qt: p, readOnly: watch}}
		v.setControl(true)
		if p.state.ControlAuthorized == watch || p.state.ReadOnly != watch {
			t.Fatal("host grant changed the requested mode")
		}
		v.setControl(false)
		v.setControl(true)
		if !p.state.ReadOnly || p.state.ControlAuthorized || v.control.Load() {
			t.Fatal("revoked grant restored")
		}
	}
}

// A real, empty WSS directory exercises the inherited v2 hello, outbound
// route and clean failure without a physical NIC, a paired store or a GPU.
func TestMacAssistDirectoryUnavailable(t *testing.T) {
	s := rv.NewServer(rv.ServerConfig{AssistEnable: true})
	server := httptest.NewTLSServer(s.Handler())
	defer server.Close()
	defer s.CloseAll()
	const id = "976035642"
	signal, err := macAssistSignal(macAssistRequest{
		Address: "wss://" + server.Listener.Addr().String(), Pin: rv.CertFingerprint(server.Certificate()),
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	signal.cfg.Policy = profileDialPolicy{} // test-only numeric loopback
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	input, writer := io.Pipe()
	defer writer.Close()
	err = runMacAssist(ctx, signal, id, "ABCD2345", true, input, io.Discard)
	if err == nil || err.Error() != "assist_unavailable" || ctx.Err() != nil {
		t.Fatal("unexpected assist result", err)
	}
}

func TestMacViewerSignalProfiles(t *testing.T) {
	oldURL, oldPin, oldToken := defaultSignalURL, defaultSignalCertPin, defaultSignalToken
	t.Cleanup(func() {
		defaultSignalURL, defaultSignalCertPin, defaultSignalToken = oldURL, oldPin, oldToken
	})
	const address = "wss://signal.example.test:8443/v1/ws"
	const peer = "paired-host"
	for _, tc := range []struct{ url, pin string }{
		{"", ""}, {"not-a-url", ""}, {address, "bad-pin"},
	} {
		defaultSignalURL, defaultSignalCertPin, defaultSignalToken = tc.url, tc.pin, ""
		cfg := viewerSignalProfiles(peer)
		if cfg.DefaultProfileID != "" || len(cfg.Profiles) != 0 || len(cfg.PeerPolicies) != 0 {
			t.Fatal("absent or invalid defaults must leave the viewer LAN-only")
		}
	}
	defaultSignalURL, defaultSignalCertPin, defaultSignalToken = address, strings.Repeat("a", 64), "test-enrollment"
	cfg := viewerSignalProfiles(peer)
	p := peerProfile(cfg, peer)
	if p.ID != builtinSignalProfileID || p.Mode != rv.ModeSignalServer || p.URL != address ||
		p.TLSPolicy != rv.TLSPinnedCert || p.CertPinSHA256 != defaultSignalCertPin {
		t.Fatal("viewer did not resolve the pinned server for the selected peer")
	}
	if token, ok := builtinTokenFor(p); !ok || token != defaultSignalToken {
		t.Fatal("missing built-in credential")
	}
	p.URL = "wss://custom.example.test/v1/ws"
	if _, ok := builtinTokenFor(p); ok {
		t.Fatal("credential followed a different destination")
	}
	fallback, required := runtimeProfiles(cfg)
	if !required[builtinSignalProfileID] || !directMode(peerProfile(cfg, "")) {
		t.Fatal("expected server and direct routes")
	}
	// No socket or server connection is needed to test route selection.
	client := &multiSignalClient{directSignalClient: &directSignalClient{ctx: t.Context(), cfg: cfg}, fallback: fallback}
	if !client.Connected() || client.WaitConnected(t.Context()) != nil {
		t.Fatal("unavailable server blocked direct discovery")
	}
	server := &rv.Client{}
	client.servers = map[string]*rv.Client{builtinSignalProfileID: server}
	if client.server(peer) != server || client.server("other-host") != nil {
		t.Fatal("wrong host subscription")
	}
}

func TestMacViewerDiscoveryRace(t *testing.T) {
	for _, route := range []string{"LAN", "server", "OSS"} {
		t.Run(route, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lan, presence := make(chan struct{}, 1), make(chan struct{}, 1)
				if route == "OSS" {
					presence = nil
				}
				var online atomic.Bool
				start := time.Now()
				go func() {
					if presence != nil {
						pulse(presence) // unrelated change while the host is offline
					}
					time.Sleep(time.Second)
					if route == "server" {
						online.Store(true)
						pulse(presence)
					} else {
						pulse(lan)
					}
				}()
				if err := waitViewerDiscovery(t.Context(), lan, presence, online.Load); err != nil || time.Since(start) != time.Second {
					t.Fatal("did not start on first available route", err)
				}
			})
		})
	}
}

func TestMacViewerEndpointFallback(t *testing.T) {
	var hint netip.AddrPort
	serverIP := netip.MustParseAddr("192.0.2.2")
	lanIP := netip.MustParseAddr("192.168.10.2")
	s := lanSampler{
		hint: func() netip.AddrPort { return hint },
		resolve: func(ip netip.Addr) (endpoint, error) {
			if !ip.IsValid() {
				return endpoint{}, errDirectDial
			}
			return endpoint{IP: lanIP}, nil
		},
		fallback: func(context.Context) (endpoint, error) { return endpoint{IP: serverIP}, nil },
		refresh:  func() {},
	}
	if ep, err := s.sample(t.Context()); err != nil || ep.IP != serverIP {
		t.Fatal("missing server route without a LAN hint", err)
	}
	hint = netip.MustParseAddrPort("192.168.10.3:51270")
	if ep, err := s.sample(t.Context()); err != nil || ep.IP != lanIP {
		t.Fatal("did not prefer the verified LAN interface", err)
	}
}

func TestMacInputLease(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.version = 2
	p.state.Phase = "connected"
	p.epoch = 1
	p.acked = true
	p.configID = 7
	p.history[1] = qtVideoMeta{seq: 1, received: 100, tagged: true}
	q := &qtPresentation{epoch: 1}
	var events []input.Event
	focused := false
	granted := false
	ctl := winmedia.SinkControl{
		KeyboardActive: func() bool { return focused && granted },
		Frame: func(_ []byte, shown bool, _ winmedia.FrameTag, tagged bool) error {
			granted = shown && tagged
			return nil
		},
		Event: func(v winmedia.ViewerEvent) error {
			if v.Event.Kind == 0 {
				focused = v.Focused
			} else {
				events = append(events, v.Event)
			}
			return nil
		},
	}
	deliver := func(k qtFrameType, j string) {
		t.Helper()
		if err := p.handle(qtFrame{kind: k, data: []byte(j)}, q, ctl, true); err != nil {
			t.Fatal(err)
		}
	}
	key := func() { deliver(qtKey, `{"usage":4,"down":true}`) }
	key()
	if len(events) > 0 {
		t.Fatal("keyboard before presentation")
	}
	deliver(qtPresent2, `{"shown":true,"tagged":true,"epoch":"1","configId":6,"seq":"1","captureNs":"0","receivedNs":"100","width":1920,"height":1080,"active":true}`)
	if focused || granted {
		t.Fatal("stale config accepted")
	}
	show := func() {
		deliver(qtPresent2, `{"shown":true,"tagged":true,"epoch":"1","configId":7,"seq":"1","captureNs":"0","receivedNs":"100","width":1920,"height":1080,"active":true}`)
	}
	show()
	key()
	deliver(qtKey, `{"usage":4,"down":false}`)
	deliver(qtPointer, `{"kind":"button","button":1,"down":true,"x":1,"y":0}`)
	deliver(qtPointer, `{"kind":"move","x":0.5,"y":1}`)
	deliver(qtPointer, `{"kind":"button","button":1,"down":false,"x":0.5,"y":1}`)
	deliver(qtPointer, `{"kind":"wheel","wheelY":120,"x":0.2,"y":0.3}`)
	if len(events) != 7 || !events[0].Down || events[1].Down || events[2].X != 1919 || events[3].Y != 1079 || events[6].Kind != input.Wheel || events[6].Y != 120 {
		t.Fatal(events)
	}
	deliver(qtClearInput, "{}")
	show()
	key()
	if focused || len(events) != 7 {
		t.Fatal("old receipt restored control after focus loss")
	}
}

func TestMacLANQuality(t *testing.T) {
	for _, watch := range []bool{true, false} {
		p := newQtViewerPipe(nil, qtViewerSession{ReadOnly: watch})
		p.version = 1
		p.mediaControls = true
		quality, err := setupLANQuality(p, 40)
		if err != nil {
			t.Fatal(err)
		}
		pref := newVideoPreference(0, nil)
		quality.bind(&viewerMediaControls{setMedia: pref.setMedia})
		var bps, fps, enc, audio atomic.Uint32
		var lastBitrate, lastMedia uint32
		for _, rate := range []uint32{40, 65, 20, 0, 40} {
			next, _ := lanMedia(rate)
			payload, _ := json.Marshal(projectMedia(next))
			if err := p.handleMedia(qtFrame{kind: qtMsgSetMediaPrefs, data: payload}); err != nil {
				t.Fatal(err)
			}
			packets := pref.packets(123)
			if !applyBitratePacket(packets[0], &lastBitrate, &bps) || !applyMediaPacket(packets[1], &lastMedia, &fps, &enc, &audio) || fps.Load() != 60 || bps.Load() != rate*winmedia.Mbps {
				t.Fatal(rate, fps.Load(), bps.Load())
			}
		}
		quality.bind(nil)
		if err := p.setMedia(peerMediaConfig{FPSCap: 60, BitrateMbps: 999}); err == nil {
			t.Fatal("invalid rate accepted")
		}
	}
}

func TestAdaptiveLANRate(t *testing.T) {
	var s lanPacer
	now := time.Unix(1, 0)
	var bytes, drops int64
	rate := uint32(40)
	step := func(n int, mbps, loss int64, rtt float64) {
		for range n {
			bytes += mbps * 62500
			drops += loss
			rate = s.next(now, bytes, drops, rtt, rate)
			now = now.Add(500 * time.Millisecond)
		}
	}
	step(1, 0, 0, 10)
	step(4, 1, 0, 90)
	if rate != 40 {
		t.Fatal("idle desktop changed quality")
	}
	step(4, 35, 0, 90)
	if rate != 30 {
		t.Fatal("excessive RTT not handled", rate)
	}
	step(8, 25, 2, 20)
	if rate != 20 {
		t.Fatal("loss or rate floor", rate)
	}
	step(20, 10, 0, 10)
	if rate != 20 {
		t.Fatal("premature increase")
	}
	step(4, 10, 0, 10)
	if rate != 25 {
		t.Fatal("failed to recover", rate)
	}
	step(96, 10, 0, 10)
	if rate != 40 {
		t.Fatal("rate ceiling", rate)
	}
}

func TestMacNegotiation(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		formats []string
	}{
		{"h264", []string{"h2644:2:0"}},
		{"hevc", []string{"hevc4:2:0", "h2644:2:0"}},
		{"hevc444", []string{"hevc4:4:4", "hevc4:2:0", "h2644:2:0"}},
	} {
		p := newQtViewerPipe(nil, qtViewerSession{})
		q, err := setupLANQuality(p, 40)
		if err != nil {
			t.Fatal(err)
		}
		caps := macVideoOffer(p, q, tc.mode)
		endpoint, err := caps.endpoint()
		if err != nil {
			t.Fatal(err)
		}
		pref := newVideoPreference(0, nil)
		q.bind(&viewerMediaControls{setMedia: pref.setMedia})
		if err := q.edit(peerMediaConfig{BitrateMbps: 20, FPSCap: 60}); err != nil {
			t.Fatal(err)
		}
		offer := pref.videoOffer(endpoint, p.media.videoCodec, false, true)
		if len(offer.Formats) != len(tc.formats) {
			t.Fatal(offer)
		}
		for i, f := range offer.Formats {
			if f.Codec+f.Chroma != tc.formats[i] || !f.FrameProof || f.MaxFPS != 60 {
				t.Fatal(offer)
			}
		}
	}
}

// Exercise the same generation rotation and flock across both helpers.
func TestMacSharedPeerStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s := openPeerStore(dir)
	id, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	r := rv.PeerRecord{DeviceID: id.DeviceID, Role: rv.RoleHost, PairedAt: 1, PubKey: base64.StdEncoding.EncodeToString(id.Public)}
	unlock, err := peerstate.LockControllerDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := s.List(); !errors.Is(e, peerstate.ErrStateUnavailable) {
		t.Fatal("viewer did not report pairing lock", e)
	}
	if _, err := rv.LoadOrCreateIdentity(dir); err != nil {
		t.Fatal(err)
	}
	if e := viewerSession(t.Context(), dir, r.DeviceID, true, 20, "h264"); e == nil || e.Error() != "state_busy" {
		t.Fatal("viewer did not report busy state", e)
	}
	if err := peerstate.UpsertLocked(rv.NewPeerStore(dir), r); err != nil {
		t.Fatal(err)
	}
	unlock()
	a, _, err := s.CheckAllowed(r.DeviceID)
	if err != nil || a.RevokedEpoch == 0 {
		t.Fatal(err)
	}
	if err = s.Upsert(r); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.CheckAllowed(r.DeviceID)
	if err != nil || samePair(a, b) || b.RevokedEpoch != a.RevokedEpoch+1 {
		t.Fatal("generation not advanced", err)
	}
}
func TestMacLANResample(t *testing.T) {
	ctx := t.Context()
	dst := netip.MustParseAddrPort("192.168.10.10:51270")
	local := netip.MustParseAddr("192.168.10.20")
	var requests int
	s := lanSampler{hint: func() netip.AddrPort { return dst }, resolve: func(ip netip.Addr) (endpoint, error) {
		if !ip.IsValid() {
			return endpoint{}, errDirectDial
		}
		return endpoint{IP: local, Index: 3}, nil
	}, refresh: func() { requests++ }}
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal(err)
	}
	dst = netip.AddrPort{} // expired LAN hint
	if e, err := s.sample(ctx); err == nil || e.IP.IsValid() || requests == 0 {
		t.Fatal("stale route")
	}
	dst = netip.MustParseAddrPort("192.168.11.10:51270")
	local = netip.MustParseAddr("192.168.11.20")
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal("failed to rebind", err)
	}
	dst = netip.MustParseAddrPort("192.168.11.30:51270")
	if _, err := s.sample(ctx); err == nil {
		t.Fatal("did not invalidate changed peer address")
	}
	if e, err := s.sample(ctx); err != nil || e.IP != local {
		t.Fatal("failed to rediscover", err)
	}
}

func TestMacDiscoveryRetriesOpen(t *testing.T) {
	viewer, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	host, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store := openPeerStore(filepath.Join(t.TempDir(), "state"))
	if err := store.Upsert(rv.PeerRecord{DeviceID: host.DeviceID, Role: rv.RoleHost, PairedAt: 1,
		PubKey: base64.StdEncoding.EncodeToString(host.Public)}); err != nil {
		t.Fatal(err)
	}
	rec, _, err := store.CheckAllowed(host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		c, err := newDirectSignalClient(t.Context(), viewer, store, rv.ProfileConfig{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.probing[host.DeviceID] = true // keep the follow-up TCP status dial out of this test
		in, out := make(chan []byte, 8), make(chan []byte, 8)
		original := openLANTransport
		defer func() { openLANTransport = original }()
		defer c.Close()
		attempts := 0
		openLANTransport = func(rv.SignalProfile, ...netip.Addr) (rv.LANPacketTransport, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("interface not ready")
			}
			return inMemoryLAN{in, out}, nil
		}
		service := rv.NewLANDiscoveryService(host, func() ([]rv.PeerRecord, error) {
			return []rv.PeerRecord{{DeviceID: viewer.DeviceID, Role: rv.RoleController, Revoked: new(bool),
				PubKey: base64.StdEncoding.EncodeToString(viewer.Public)}}, nil
		})
		service.Port = 51270
		service.AllowAddr = netip.Addr.IsLoopback
		c.workers.Go(func() { _ = service.Run(c.ctx, inMemoryLAN{out, in}) })
		start := time.Now()
		select {
		case <-startViewerDiscovery(c, rec):
			if attempts != 2 || time.Since(start) != 2*time.Second || c.hint(host.DeviceID).Port() != service.Port {
				t.Fatal("unexpected discovery retry", attempts, time.Since(start), c.hint(host.DeviceID))
			}
		case <-time.After(4 * time.Second):
			t.Fatal("viewer missed initial discovery retry")
		}
	})
}

func checkMacFirstPresentation(t *testing.T, p *qtViewerPipe, budget *connectBudget) {
	t.Helper()
	p.acked = true
	p.history[1] = qtVideoMeta{seq: 1, received: 100, tagged: true}
	q := &qtPresentation{epoch: 1}
	ctl := winmedia.SinkControl{Frame: func([]byte, bool, winmedia.FrameTag, bool) error { return nil }}
	present := func(epoch uint64, received int64, shown bool) {
		t.Helper()
		msg := qtPresent2Msg{Shown: shown, Active: shown, Tagged: true, Width: 1920, Height: 1080,
			Seq: 1, ReceivedNS: received, Epoch: epoch, ConfigID: p.configID}
		if err := p.handle(qtJSON(qtPresent2, msg), q, ctl, true); err != nil {
			t.Fatal(err)
		}
	}
	present(2, 100, true)
	present(1, 99, true)
	present(1, 100, false)
	if budget.timer == nil {
		t.Fatal("invalid receipt cleared deadline")
	}
	present(1, 100, true)
	if budget.timer != nil || budget.expired {
		t.Fatal("presentation did not clear deadline")
	}
}

func TestMacConnectDeadline(t *testing.T) {
	for _, name := range []string{"initial", "reconnect"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var budget connectBudget
				defer budget.clear()
				timeout := make(chan time.Time, 1)
				stop := func() { timeout <- time.Now() }
				p := newQtViewerPipe(nil, qtViewerSession{})
				p.version = 2
				var cfg PairedVideoControllerConfig
				budget.bind(p, &cfg, stop, func() {})
				p.configure(&cfg, t.TempDir())
				connect := func(epoch uint64) {
					cfg.OnNegotiatedFormat(epoch, rv.BaselineH264VideoFormat())
					cfg.OnConnected(epoch, videoPath{}, "")
				}
				deadline := 30 * time.Second
				budget.arm(deadline, stop)
				if name == "reconnect" {
					connect(1)
					checkMacFirstPresentation(t, p, &budget)
					cfg.OnTearDown("rtp_timeout")
					p.onPresented(1) // late callback from the detached epoch
					deadline = 35 * time.Second
				}
				start := time.Now()
				for epoch := uint64(2); epoch <= 4; epoch++ {
					connect(epoch)
					time.Sleep(8 * time.Second)
					cfg.OnTearDown("rtp_timeout")
				}
				connect(5)
				select {
				case expired := <-timeout:
					if expired.Sub(start) != deadline || !budget.clear() {
						t.Fatal("wrong expiry", expired.Sub(start))
					}
				case <-time.After(deadline - time.Since(start) + time.Second):
					t.Fatal("connections without presentation extended the deadline")
				}
			})
		})
	}
}
