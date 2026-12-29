package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/winmedia"
)

func TestPeerDisplayConfigCLI(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, cs := pairStores(t, host, viewer)
	dir := filepath.Dir(cs.path)
	run := func(args ...string) peerDisplayConfig {
		t.Helper()
		var out bytes.Buffer
		if err := pairedDisplayConfigCommand(append([]string{"--state-dir", dir}, args...), &out); err != nil {
			t.Fatal(err)
		}
		var c peerDisplayConfig
		if err := json.Unmarshal(out.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		disk, err := loadPeerDisplayConfig(dir, host.DeviceID)
		if err != nil || !reflect.DeepEqual(c, disk) {
			t.Fatalf("show/disk mismatch: %+v %+v %v", c, disk, err)
		}
		return c
	}
	if c := run("--show"); !c.isNoOp() || !c.restoreOnDisconnect() || c.RestoreOnDisconnect == nil {
		t.Fatal(c)
	}
	cfg := run("--res", "1920X1080", "--refresh", "120", "--scale", "125%", "--scale-for", "1920x1080=150", "--scale-for", "1280x720=100%", "--restore-on-disconnect", "false", "--peer", host.DeviceID[:12])
	if cfg.ResolutionMode != "custom" || cfg.CustomWidth != 1920 || cfg.CustomHeight != 1080 || cfg.RefreshHz != 120 || cfg.DPIMode != "custom" || cfg.CustomDPIPercent != 125 || cfg.restoreOnDisconnect() {
		t.Fatal(cfg)
	}
	a, err := cfg.resolve(displayWireState{}, nil)
	if err != nil || a.DPIPercent != 150 || *a.RestoreOnDisconnect {
		t.Fatal(a, err)
	}
	// A viewer override wins over a per-resolution entry for this launch only.
	f := flag.NewFlagSet("view", flag.ContinueOnError)
	overrides := registerDisplayFlags(f, "display-")
	if err = f.Parse([]string{"--display-scale", "100%", "--display-res", "follow", "--display-refresh", "auto"}); err != nil {
		t.Fatal(err)
	}
	once, err := overrides.apply(cfg)
	if err != nil || once.CustomDPIPercent != 100 || once.ResolutionMode != "follow_controller" || once.RefreshHz != 0 || len(once.DPIByResolution) != 0 {
		t.Fatal(once, err)
	}
	if !reflect.DeepEqual(run(), cfg) {
		t.Fatal("one-shot flags changed disk")
	}
	if c := run("--scale-for", "1920x1080=clear"); len(c.DPIByResolution) != 1 || c.DPIByResolution["1280x720"] != 100 {
		t.Fatal(c)
	}
	for _, args := range [][]string{{"--res", "639x480"}, {"--res", "1280x"}, {"--refresh", "1001"}, {"--refresh", "-1"}, {"--scale", "275%"}, {"--scale-for", "desktop=125"}, {"--scale-for", "640x480=follow"}, {"--reset", "--res", "keep"}} {
		if err := pairedDisplayConfigCommand(append([]string{"--state-dir", dir}, args...), &bytes.Buffer{}); err == nil {
			t.Fatal(args)
		}
	}
	if !run("--reset").isNoOp() {
		t.Fatal("reset failed")
	}
	path, _ := displayPrefsPath(dir, host.DeviceID)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	cfg = run("--scale-for", "1920x1080=125")
	if cfg.DPIMode != "custom" || cfg.CustomDPIPercent != 0 {
		t.Fatal(cfg)
	}
	if !run("--scale-for", "1920x1080=clear").isNoOp() {
		t.Fatal("last override not cleared")
	}
	for _, change := range []func(*peerDisplayConfig){
		func(c *peerDisplayConfig) { c.ResolutionMode = "bad" }, func(c *peerDisplayConfig) { c.ResolutionMode = "custom"; c.CustomWidth = 32768; c.CustomHeight = 1080 },
		func(c *peerDisplayConfig) { c.DPIMode = "unknown" }, func(c *peerDisplayConfig) { c.DPIMode = "custom" }, func(c *peerDisplayConfig) { c.DPIByResolution = map[string]uint32{"1920x1080": 55} },
		func(c *peerDisplayConfig) { c.DPIByResolution = map[string]uint32{"01024x768": 125} },
	} {
		c := defaultPeerDisplayConfig()
		change(&c)
		if savePeerDisplayConfig(dir, host.DeviceID, c) == nil {
			t.Fatal(c)
		}
	}
	if _, err := loadPeerDisplayConfig(dir, "../other"); err == nil {
		t.Fatal("accepted unsafe peer ID")
	}
}

func TestControllerMonitorMetricsFallback(t *testing.T) {
	fallback := func() (windisplay.Snapshot, error) {
		return windisplay.Snapshot{
			CurrentMode: windisplay.Mode{Width: 1920, Height: 1080, RefreshHz: 60},
			DPI:         windisplay.DPIScaleState{Supported: true, CurrentPercent: 100},
		}, nil
	}
	for _, test := range []struct{ monitor, want controllerMonitor }{
		{controllerMonitor{}, controllerMonitor{1920, 1080, 100, 60}},
		{controllerMonitor{Width: 1280, DPIPercent: 150}, controllerMonitor{1280, 1080, 150, 60}},
		{controllerMonitor{Width: 1280, Height: 720, RefreshHz: 120}, controllerMonitor{1280, 720, 100, 120}},
	} {
		s, err := test.monitor.query(fallback, true, true)
		got := controllerMonitor{s.CurrentMode.Width, s.CurrentMode.Height, s.DPI.CurrentPercent, s.CurrentMode.RefreshHz}
		if err != nil || got != test.want || !s.DPI.Supported {
			t.Fatal(test, got, err)
		}
	}
	monitor := controllerMonitor{1280, 720, 150, 120}
	s, err := monitor.query(func() (windisplay.Snapshot, error) {
		return windisplay.Snapshot{}, errors.New("should use Qt monitor metrics")
	}, true, true)
	if err != nil || s.CurrentMode.Width != 1280 || s.CurrentMode.Height != 720 || s.DPI.CurrentPercent != 150 {
		t.Fatal(s, err)
	}
}

func TestSuperScreenRequestRefresh(t *testing.T) {
	for _, tc := range []struct {
		name               string
		monitorHz, savedHz uint32
		queryErr           error
		want               uint32
	}{
		{"local snapshot", 0, 0, nil, 60},
		{"viewer monitor", 120, 0, nil, 120},
		{"fast monitor hint", 480, 0, nil, 480},
		{"saved preference", 120, 144, nil, 144},
		{"fallback query failed", 120, 0, errors.New("query failed"), 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := func() (windisplay.Snapshot, error) {
				return windisplay.Snapshot{CurrentMode: windisplay.Mode{RefreshHz: 60}}, tc.queryErr
			}
			msg := superScreenRequest(true, controllerMonitor{RefreshHz: tc.monitorHz}, local, tc.savedHz)
			wantPreferred := tc.want
			if tc.savedHz != 0 {
				wantPreferred = 0
			}
			if msg.SuperScreen.PreferredRefreshHz != wantPreferred || msg.SuperScreen.RefreshHz != tc.savedHz {
				t.Fatalf("explicit=%d preferred=%d, want %d/%d", msg.SuperScreen.RefreshHz, msg.SuperScreen.PreferredRefreshHz, tc.savedHz, wantPreferred)
			}
		})
	}
}

type displayMemory struct {
	snap   windisplay.Snapshot // only accessed through the serialized Manager
	writes atomic.Int32
}

func fakeMonitor(dir string) (*windisplay.Manager, *displayMemory) {
	base := windisplay.Mode{Width: 1920, Height: 1080, RefreshHz: 60}
	small := windisplay.Mode{Width: 1280, Height: 720, RefreshHz: 120}
	mem := &displayMemory{snap: windisplay.Snapshot{
		Target: windisplay.TargetIdentity{GdiDeviceName: "synthetic"}, UserSID: "test-user", CurrentMode: base,
		SupportedModes: []windisplay.Mode{base, small}, Resolutions: []windisplay.ResolutionOption{{Width: 1920, Height: 1080, RefreshRatesHz: []uint32{60}}, {Width: 1280, Height: 720, RefreshRatesHz: []uint32{120}}},
		DPI: windisplay.DPIScaleState{Supported: true, CurrentPercent: 100, RecommendedPercent: 100, MaxRel: 2, AvailablePercents: []uint32{100, 125, 150}},
	}}
	return windisplay.NewManagerWithDeps(mem, windisplay.FileJournal{Path: filepath.Join(dir, windisplay.JournalFilename)}), mem
}
func (m *displayMemory) QueryPrimary() (windisplay.Snapshot, error) { return m.snap, nil }
func (m *displayMemory) FindTarget(t windisplay.TargetIdentity) (windisplay.Snapshot, error) {
	if m.snap.Target != t {
		return windisplay.Snapshot{}, windisplay.ErrTargetNotFound
	}
	return m.snap, nil
}
func (m *displayMemory) SetMode(_ windisplay.TargetIdentity, v windisplay.Mode) error {
	m.snap.CurrentMode = v
	m.writes.Add(1)
	return nil
}
func (m *displayMemory) SetDPI(_ windisplay.TargetIdentity, _ string, p uint32, r int32) error {
	m.snap.DPI.CurrentPercent = p
	m.snap.DPI.CurrentRel = r
	m.writes.Add(1)
	return nil
}

type displaySignal struct {
	*testSignal
	dropBye atomic.Bool
	ready   chan rendezvous.VideoReadyPayload
	offer   chan rendezvous.SDPPayload
}

func (s *displaySignal) SendRelay(to string, e rendezvous.Envelope) error {
	if e.Kind == rendezvous.KindBye && s.dropBye.Load() {
		return nil
	}
	if e.Kind == rendezvous.KindReady {
		var p rendezvous.VideoReadyPayload
		_ = json.Unmarshal(e.Payload, &p)
		s.ready <- p
	}
	if e.Kind == rendezvous.KindOffer {
		var p rendezvous.SDPPayload
		_ = json.Unmarshal(e.Payload, &p)
		s.offer <- p
	}
	return s.testSignal.SendRelay(to, e)
}
func displayAwait[T any](t *testing.T, ctx context.Context, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func checkDisplayMaintenance(t *testing.T, ctx context.Context, dir string, d *HostDaemon, duringDrain func(), wantError string) {
	t.Helper()
	release, err := acquireMaintenanceAdmissionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	s, err := d.BeginMaintenance("update_maintenance")
	if err != nil || !s.Active || s.State != "draining" {
		t.Fatal(s, err)
	}
	if duringDrain != nil {
		duringDrain()
	}
	for s.State == "draining" {
		select {
		case <-ctx.Done():
			t.Fatal("maintenance did not finish", s)
		case <-time.After(5 * time.Millisecond):
			s = d.MaintenanceStatus()
		}
	}
	if host := d.Snapshot(); !s.Active || !s.LeaseReleased || host.Ready || host.Busy {
		t.Fatal(s, host)
	}
	if wantError == "" {
		if s.State != "drained" || !s.DisplayRestored || s.Error != "" {
			t.Fatal(s)
		}
	} else if s.State != "failed" || s.DisplayRestored || !strings.Contains(s.Error, wantError) {
		t.Fatal(s)
	}
	unlock, err := acquireExclusiveSessionGuard(dir)
	if err != nil {
		t.Fatal("host still holds its session lease", err)
	}
	unlock()
}

func TestPairedDisplayLoopback(t *testing.T) {
	for _, scenario := range []string{
		"custom", "keep-clean", "follow", "unlock", "scale-table-locked", "restore", "local-disconnect", "host-exit",
		"revoke", "revoke-before-apply", "revoke-locked", "disconnect-locked", "grace", "roam", "read-only",
		"host-read-only", "picker", "factory-default", "orphan-locked", "startup", "startup-locked",
		"super-locked", "super-loss", "super-loss-persistent", "super-preempted", "super-roam", "super-unavailable", "super-fallback", "super-switch",
		"super-maintenance", "super-maintenance-fail", "maintenance-lock",
		"super-headless-auto", "super-headless-explicit", "super-third-party", "super-headless-unavailable",
	} {
		t.Run(scenario, func(t *testing.T) {
			super := strings.HasPrefix(scenario, "super-")
			screen := &fakeSuperScreen{exited: make(chan struct{}, 4), supported: super && scenario != "super-unavailable" && scenario != "super-fallback"}
			screen.noOutputs = strings.HasPrefix(scenario, "super-headless")
			if scenario == "super-headless-unavailable" {
				screen.supported = false
			}
			startup := screen.noOutputs || scenario == "super-third-party"
			firstFrame := make(chan winmedia.Sample, 1)
			var failedExits atomic.Int32
			if scenario == "super-loss-persistent" {
				screen.exitErr = errors.New("persistent topology failure")
				screen.onExit = func() { failedExits.Add(1) }
			}
			if strings.HasPrefix(scenario, "super-loss") {
				old := superScreenDisconnectGrace
				superScreenDisconnectGrace = 50 * time.Millisecond
				t.Cleanup(func() { superScreenDisconnectGrace = old })
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			host, _ := rendezvous.NewEphemeralIdentity()
			ctrl, _ := rendezvous.NewEphemeralIdentity()
			hs, cs := pairStores(t, host, ctrl)
			hc := &displaySignal{testSignal: newTestSignal(), ready: make(chan rendezvous.VideoReadyPayload, 8)}
			cc := &displaySignal{testSignal: newTestSignal(), offer: make(chan rendezvous.SDPPayload, 8)}
			hc.out, cc.out = cc.in, hc.in
			daemon := newHostDaemon(host, hs, hc)
			var locked atomic.Bool
			locked.Store(scenario == "unlock" || strings.HasSuffix(scenario, "-locked"))
			daemon.probeDesktop = func() string {
				if locked.Load() {
					return hostLoginScreen
				}
				return hostOrdinaryDesktop
			}
			ep := loopEndpoint(t)
			daemon.lanIP = ep.IP.String()
			sample := func(context.Context) (endpoint, error) { return ep, nil }
			manager, mem := fakeMonitor(filepath.Dir(hs.path))
			recovery := strings.HasPrefix(scenario, "startup")
			if recovery || scenario == "orphan-locked" {
				if _, err := manager.Apply(windisplay.ApplyRequest{DPIPercent: 150}); err != nil {
					t.Fatal(err)
				}
			}
			mode, source := "desktop", "desktop"
			if scenario == "host-read-only" {
				mode = ""
			}
			if scenario == "picker" {
				source = "picker"
			}
			hostDone := make(chan error, 1)
			ended := make(chan string, 8)
			torn := make(chan string, 8)
			hostInput := make(chan *pairedHostInput, 4)
			policy := tempPolicy(t)
			const grace = 650 * time.Millisecond
			hctx, stopHost := context.WithCancel(ctx)
			defer stopHost()
			opened, suspended, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
			changing, complete := make(chan struct{}, 1), make(chan struct{})
			if scenario == "super-switch" || strings.HasPrefix(scenario, "super-maintenance") {
				screen.onExit = func() {
					changing <- struct{}{}
					select {
					case <-complete:
					case <-hctx.Done():
					}
				}
				if scenario == "super-switch" {
					screen.onEnter = screen.onExit
				} else if scenario == "super-maintenance-fail" {
					screen.exitErr = errors.New("synthetic topology failure")
				}
			}
			go func() {
				hostDone <- daemon.Run(hctx, PairedVideoHostConfig{Source: source, ControlMode: mode, Display: manager, superScreen: screen, Policy: policy, DisableAudio: true, SampleEndpoint: sample, AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), PolicyPoll: 20 * time.Millisecond, ReconnectGrace: grace,
					LiveDevice: func() input.Device { return new(inputtest.Memory) },
					OnHostInput: func(h *pairedHostInput) {
						h.mu.Lock()
						if super && h.display != nil {
							before := h.display.onBeforeTopologyChange
							h.display.onBeforeTopologyChange = func() {
								before()
								screen.invalidated = true
							}
						}
						h.access.instance = "synthetic-login"
						h.access.session = func() string { return "synthetic-login" }
						h.mu.Unlock()
						hostInput <- h
					},
					RunSource: func(c context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
						if startup {
							if !screen.Active() || screen.enters.Load() != 1 {
								return errors.New("capture opened before virtual target")
							}
							opened <- struct{}{}
							if err := emit(winmedia.Sample{Data: pairedTestIDR(0x11)}); err != nil {
								return err
							}
						}
						if scenario == "super-switch" {
							if err := ctl.Selected(input.Rect{Width: 64, Height: 32}, input.CursorSeparate); err != nil {
								return err
							}
							opened <- struct{}{}
						}
						<-c.Done()
						if scenario == "super-switch" && ctl.NeedsSelection() {
							ctl.Suspended()
							suspended <- struct{}{}
							// Native close happens after Suspended returns.
							select {
							case <-release:
							case <-hctx.Done():
							}
						}
						return c.Err()
					},
					OnSessionState: func(peer string) { ended <- peer }, OnTearDown: func(why string) { torn <- why },
				})
			}()
			defer func() {
				cancel()
				if err := <-hostDone; err != nil {
					t.Error(err)
				}
			}()
			check := func(w, hz, p uint32, pending bool) {
				t.Helper()
				s, err := manager.Query()
				if err != nil || s.CurrentMode.Width != w || s.CurrentMode.RefreshHz != hz || s.DPI.CurrentPercent != p {
					t.Fatalf("display %+v, DPI %d, err %v", s.CurrentMode, s.DPI.CurrentPercent, err)
				}
				has, err := manager.HasPendingRestore()
				if err != nil || has != pending {
					t.Fatalf("journal %v, want %v: %v", has, pending, err)
				}
			}
			unlockAndAwaitRestore := func() {
				t.Helper()
				locked.Store(false)
				for {
					pending, err := manager.HasPendingRestore()
					if err != nil {
						t.Fatal(err)
					}
					if !pending {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatal("unlock did not heal journal")
					case <-time.After(5 * time.Millisecond):
					}
				}
			}
			if recovery {
				// The first signed READY follows startup reconciliation.
				hello, _ := rendezvous.SignEnvelope(ctrl, host.DeviceID, rendezvous.KindHello, "recovery", 1, 0, rendezvous.VideoHelloPayload{Video: true}, time.Now())
				_ = cc.SendRelay(host.DeviceID, hello)
				r := displayAwait(t, ctx, hc.ready, "legacy Ready")
				if r.Display || r.ControlMode != "desktop" {
					t.Fatal(r)
				}
				if locked.Load() {
					check(1920, 60, 150, true)
					unlockAndAwaitRestore()
				}
				check(1920, 60, 100, false)
				return
			}
			prefs := peerDisplayConfig{ResolutionMode: "custom", CustomWidth: 1280, CustomHeight: 720, RefreshHz: 120, DPIMode: "custom", CustomDPIPercent: 125}
			if scenario == "keep-clean" || scenario == "grace" || scenario == "revoke" || scenario == "local-disconnect" || scenario == "host-exit" {
				keep := false
				prefs.RestoreOnDisconnect = &keep
			}
			if scenario == "follow" {
				prefs = peerDisplayConfig{ResolutionMode: "follow_controller", DPIMode: "follow_controller"}
			}
			if scenario == "scale-table-locked" {
				prefs = peerDisplayConfig{ResolutionMode: "keep", DPIMode: "custom", DPIByResolution: map[string]uint32{"1920x1080": 125}}
			}
			if scenario == "factory-default" || scenario == "orphan-locked" {
				prefs = defaultPeerDisplayConfig()
			}
			if super {
				if scenario != "super-fallback" {
					prefs = defaultPeerDisplayConfig()
				}
				prefs.SuperScreenOnConnect = scenario != "super-switch" && scenario != "super-headless-auto"
			}
			clientCh := make(chan *controllerDisplayClient, 1)
			saved := make(chan peerDisplayConfig, 4)
			vctx, stopViewer := context.WithCancel(ctx)
			done := make(chan error, 1)
			connected := make(chan string, 4)
			results := make(chan displayWireResult, 8)
			states := make(chan displayWireState, 12)
			var out bytes.Buffer
			var moved atomic.Bool
			notify := make(chan struct{}, 1)
			viewSample := func(context.Context) (endpoint, error) {
				e := ep
				if moved.Load() {
					e.IP = netip.MustParseAddr("127.0.0.2")
				}
				return e, nil
			}
			go func() {
				done <- RunPairedVideoController(vctx, PairedVideoControllerConfig{Identity: ctrl, Store: cs, PeerID: host.DeviceID, Client: cc,
					OnDisplayClient: func(c *controllerDisplayClient) {
						c.liveLocal = func() (windisplay.Snapshot, error) { return windisplay.Snapshot{}, errors.New("DPI unavailable") }
						c.save = func(p peerDisplayConfig) error { saved <- p; return nil }
						clientCh <- c
					},
					ReadOnly: scenario == "read-only", DisplayConfig: prefs, DisplayList: true, DisableAudio: true, SampleEndpoint: viewSample, AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(),
					Out: &out, OSNotify: notify, PollInterval: 25 * time.Millisecond, DebounceWindow: 25 * time.Millisecond, RetryBackoff: 25 * time.Millisecond,
					LocalDisplay: func() (windisplay.Snapshot, error) {
						if startup {
							return windisplay.Snapshot{CurrentMode: windisplay.Mode{Width: 2560, Height: 1600, RefreshHz: 120}}, nil
						}
						return windisplay.Snapshot{CurrentMode: windisplay.Mode{Width: 3840, Height: 2160}, DPI: windisplay.DPIScaleState{Supported: true, CurrentPercent: 175}}, nil
					},
					RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
						if startup {
							select {
							case first := <-q:
								firstFrame <- first
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						<-ctx.Done()
						return ctx.Err()
					},
					OnConnected: func(_ uint64, _ videoPath, m string) { connected <- m }, OnDisplayResult: func(r displayWireResult) { results <- r }, OnDisplayState: func(s displayWireState) {
						if scenario == "revoke-before-apply" {
							if err := daemon.SetControlAllowed(ctx, false); err != nil {
								t.Error(err)
							}
						}
						states <- s
					},
				})
			}()
			viewerStopped := false
			closeViewer := func() {
				if !viewerStopped {
					stopViewer()
					if err := <-done; err != nil {
						t.Error(err)
					}
					viewerStopped = true
				}
			}
			defer closeViewer()
			gotMode := displayAwait(t, ctx, connected, "verified controller")
			ready := displayAwait(t, ctx, hc.ready, "Ready")
			offer := displayAwait(t, ctx, cc.offer, "offer")
			if scenario == "read-only" {
				mode = ""
			}
			capable := mode == "desktop" && source == "desktop"
			if ready.ControlMode != mode || gotMode != mode || ready.Display != capable || offer.Caps["display"] != capable || strings.Contains(offer.SDP, "m=application ") != (mode != "") {
				t.Fatal(ready, gotMode, offer.Caps)
			}
			if !capable {
				check(1920, 60, 100, false)
				return
			}
			if scenario == "super-headless-unavailable" {
				viewerStopped = true
				defer stopViewer()
				select {
				case err := <-done:
					if !errors.Is(err, hostVideoEnd(byeSourceFailed)) || len(opened) != 0 {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("missing source failure before first-frame timeout")
				}
				return
			}
			initial := displayAwait(t, ctx, states, "initial display_state")
			if startup {
				displayAwait(t, ctx, opened, "first capture on Super Screen")
				if !winmedia.Keyframe(displayAwait(t, ctx, firstFrame, "first IDR from Super Screen").Data) {
					t.Fatal("viewer received no usable startup keyframe")
				}
				state := displayAwait(t, ctx, states, "virtual output")
				if initial.SuperScreenActive || !state.SuperScreenActive || screen.enters.Load() != 1 {
					t.Fatal(initial, state)
				}
				if prefs.SuperScreenOnConnect && state.CurrentMode != (displayWireMode{Width: 2560, Height: 1600, RefreshHz: 120}) {
					t.Fatal(state)
				}
				closeViewer()
				displayAwait(t, ctx, screen.exited, "headless cleanup")
				return
			}
			if initial.PendingUnlock != locked.Load() {
				t.Fatal(initial)
			}
			if scenario == "super-unavailable" {
				client := displayAwait(t, ctx, clientCh, "client")
				client.mu.Lock()
				ack := client.acknowledged
				client.mu.Unlock()
				if !ack || client.SetSuperScreen(true, controllerMonitor{}) == nil {
					t.Fatal("unavailable host accepted auto-enter")
				}
				closeViewer()
				if !strings.Contains(out.String(), "display: host super screen unavailable; skipping auto-enter") {
					t.Fatal(out.String())
				}
				check(1920, 60, 100, false)
				return
			}
			if super && scenario != "super-fallback" {
				client := displayAwait(t, ctx, clientCh, "client")
				h := displayAwait(t, ctx, hostInput, "host input")
				next := func() displayWireResult { return displayAwait(t, ctx, results, "Super Screen result") }
				if scenario == "super-switch" {
					displayAwait(t, ctx, opened, "initial capture")
					for _, enable := range []bool{true, false} {
						if err := client.SetSuperScreen(enable, controllerMonitor{Width: 1600, Height: 900}); err != nil {
							t.Fatal(err)
						}
						displayAwait(t, ctx, suspended, "selection invalidation and suspension")
						select {
						case <-changing:
							t.Fatal("display mutation before capture close")
						case release <- struct{}{}:
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
						displayAwait(t, ctx, changing, "display mutation")
						if !h.needsSelection() || h.refreshAccess() != hostDesktopSwitching || h.controlAvailable() {
							t.Fatal("capture or control eligible during display mutation")
						}
						h.suspend()
						if err := h.selected(input.Rect{Width: 64, Height: 32}, input.CursorSeparate); !errors.Is(err, winmedia.ErrOrdinaryDesktopUnavailable) {
							t.Fatal("late selection accepted", err)
						}
						select {
						case <-opened:
							t.Fatal("capture reopened during display mutation")
						case complete <- struct{}{}:
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
						if r := next(); !r.OK || !r.SuperScreenChanged || r.SuperScreenActive != enable {
							t.Fatal(r)
						}
						displayAwait(t, ctx, opened, "fresh capture")
						st := displayAwait(t, ctx, states, "updated state")
						if st.SuperScreenActive != enable || h.refreshAccess() != hostOrdinaryDesktop || !h.controlAvailable() {
							t.Fatal("new capture did not restore input", st)
						}
					}
					return
				}
				first := next()
				if locked.Load() {
					if !first.OK || !first.Deferred || screen.enters.Load() != 0 {
						t.Fatal(first)
					}
					locked.Store(false)
					first = next()
				}
				if !first.OK || !first.SuperScreenChanged || !first.SuperScreenActive || first.State.CurrentMode.Width != 3840 || first.State.DPI.CurrentPercent != 175 || len(first.State.Resolutions) != 1 {
					t.Fatal(first)
				}
				check(1920, 60, 100, false)
				if strings.HasPrefix(scenario, "super-maintenance") {
					wantError := ""
					if screen.exitErr != nil {
						wantError = "超级屏"
					}
					dir := filepath.Dir(hs.path)
					checkDisplayMaintenance(t, ctx, dir, daemon, func() {
						defer close(complete)
						displayAwait(t, ctx, changing, "Super Screen exit")
						got, err := daemon.BeginMaintenance("update_maintenance")
						if err != nil || got.State != "draining" || got.LeaseReleased || got.DisplayRestored || daemon.MaintenanceStatus() != got {
							t.Fatal("invalid status during Super Screen exit", got, err)
						}
						if unlock, err := acquireExclusiveSessionGuard(dir); err == nil {
							unlock()
							t.Fatal("session lease released before Super Screen exit")
						}
					}, wantError)
					if screen.Active() != (screen.exitErr != nil) {
						t.Fatal("unexpected Super Screen state after maintenance")
					}
					return
				}
				if scenario == "super-preempted" {
					const reason = "Super Screen target disappeared. Physical displays were restored."
					h.display.mu.Lock()
					screen.active.Store(false)
					screen.pending, screen.loss = false, reason
					h.display.mu.Unlock()
					for {
						state := displayAwait(t, ctx, states, "unsolicited target loss")
						if !state.SuperScreenActive {
							if state.SuperScreenError != reason {
								t.Fatal(state)
							}
							break
						}
					}
					if err := client.SetSuperScreen(false, controllerMonitor{}); err != nil {
						t.Fatal(err)
					}
					if r := next(); !r.OK || r.State.SuperScreenError != "" {
						t.Fatal(r)
					}
					return
				}
				if strings.HasPrefix(scenario, "super-loss") {
					cc.dropBye.Store(true)
					closeViewer()
					displayAwait(t, ctx, torn, "lost epoch")
					if scenario == "super-loss-persistent" {
						// Real host reservation, including the last attempt in finish.
						// Re-arming grace on each retry would prevent this reset.
						expiry, cancel := context.WithTimeout(ctx, 2*grace)
						defer cancel()
						for displayAwait(t, expiry, ended, "original reconnect timeout") != "" {
						}
						if failedExits.Load() < 3 || !screen.Active() {
							t.Fatal("missing short retry before terminal cleanup", failedExits.Load())
						}
						return
					}
					select {
					case <-screen.exited:
					case <-time.After(grace / 2):
						t.Fatal("Super Screen survived short disconnect grace")
					}
					return
				}
				if scenario == "super-roam" {
					moved.Store(true)
					pulse(notify)
					displayAwait(t, ctx, connected, "replacement epoch")
					displayAwait(t, ctx, states, "apply state")
					st := displayAwait(t, ctx, states, "replacement display state")
					if !st.SuperScreenActive || screen.enters.Load() != 1 {
						t.Fatal(st)
					}
					return
				}
				ds := h.display
				ds.mu.Lock()
				dc := ds.dc
				replayID := ds.lastResult.RequestID
				ds.mu.Unlock()
				ds.handle(h, dc, displayWireMessage{Type: "display_super_screen_set", SuperScreen: &displayWireSuperScreen{Enabled: true}, RequestID: replayID})
				if r := next(); !r.OK || !r.SuperScreenChanged || screen.enters.Load() != 1 {
					t.Fatal(r)
				}
				if err := client.Apply(defaultPeerDisplayConfig(), controllerMonitor{}, true); err != nil {
					t.Fatal(err)
				}
				if r := next(); !r.OK || !r.SuperScreenActive {
					t.Fatal(r)
				}
				keep := false
				ds.handle(h, dc, displayWireMessage{Type: "display_apply", RequestID: "virtual-DPI", Apply: &displayWireApply{DPIByResolution: map[string]uint32{"3840x2160": 150}, RestoreOnDisconnect: &keep}})
				if r := next(); !r.OK || !r.SuperScreenActive || screen.lastDPI.Load() != 150 {
					t.Fatal(r)
				}
				ds.mu.Lock()
				kept := ds.keepOnCleanClose
				ds.mu.Unlock()
				if kept || len(saved) != 0 || mem.writes.Load() != 0 {
					t.Fatal("virtual override changed physical preferences")
				}
				check(1920, 60, 100, false)
				locked.Store(true)
				if err := client.SetSuperScreen(false, controllerMonitor{}); err != nil {
					t.Fatal(err)
				}
				if r := next(); !r.OK || r.Deferred || r.SuperScreenActive || !r.SuperScreenChanged || !r.State.PendingUnlock {
					t.Fatal(r)
				}
				locked.Store(false)
				if err := client.SetSuperScreen(true, controllerMonitor{Width: 1600, Height: 900}); err != nil {
					t.Fatal(err)
				}
				if r := next(); !r.OK || r.State.CurrentMode.Width != 1600 || r.State.DPI.CurrentPercent != 0 {
					t.Fatal(r)
				}
				if err := client.Restore(true); err != nil {
					t.Fatal(err)
				}
				if r := next(); !r.OK || r.SuperScreenActive {
					t.Fatal(r)
				}
				if p := displayAwait(t, ctx, saved, "reset preference"); !p.isNoOp() || !p.SuperScreenOnConnect {
					t.Fatal(p)
				}
				physical := defaultPeerDisplayConfig()
				physical.DPIMode = "recommended"
				if err := client.Apply(physical, controllerMonitor{}, true); err != nil {
					t.Fatal(err)
				}
				if r := next(); !r.OK {
					t.Fatal(r)
				}
				if p := displayAwait(t, ctx, saved, "physical preference"); p.DPIMode != "recommended" || !p.SuperScreenOnConnect {
					t.Fatal(p)
				}
				if err := h.localRevoke(); err != nil {
					t.Fatal(err)
				}
				ds.handle(h, dc, displayWireMessage{Type: "display_super_screen_set", RequestID: "denied", SuperScreen: &displayWireSuperScreen{Enabled: true}})
				if r := next(); r.OK || r.Error != "control revoked" || screen.enters.Load() != 2 {
					t.Fatal(r)
				}
				return
			}
			if scenario == "orphan-locked" {
				check(1920, 60, 150, true)
				locked.Store(false)
				state := displayAwait(t, ctx, states, "orphan restore during view-only display preferences")
				if state.PendingUnlock || state.HasBaseline {
					t.Fatal(state)
				}
				check(1920, 60, 100, false)
				return
			}
			if scenario == "factory-default" {
				closeViewer()
				if !strings.Contains(out.String(), "1280x720: [120] Hz") || !strings.Contains(out.String(), "[100 125 150]") {
					t.Fatal(out.String())
				}
				check(1920, 60, 100, false)
				if mem.writes.Load() != 0 {
					t.Fatal("default mutated host")
				}
				return
			}
			first := displayAwait(t, ctx, results, "apply result")
			if scenario == "revoke-before-apply" {
				if first.OK || first.Error != "control revoked" {
					t.Fatal(first)
				}
				check(1920, 60, 100, false)
				return
			}
			if !first.OK || first.Deferred != locked.Load() {
				t.Fatal(first)
			}
			h := displayAwait(t, ctx, hostInput, "host input")
			if locked.Load() {
				check(1920, 60, 100, false)
				switch scenario {
				case "disconnect-locked":
					closeViewer()
					for displayAwait(t, ctx, ended, "locked disconnect") != "" {
					}
					locked.Store(false)
					check(1920, 60, 100, false)
					if mem.writes.Load() != 0 {
						t.Fatal("disconnected apply survived")
					}
					return
				case "revoke-locked":
					if err := h.localRevoke(); err != nil {
						t.Fatal(err)
					}
				default:
					locked.Store(false)
					r := displayAwait(t, ctx, results, "unlock follow-up")
					if !r.OK || r.Deferred || !r.DPIChanged {
						t.Fatal(r)
					}
				}
			}
			if scenario == "scale-table-locked" {
				check(1920, 60, 125, true)
			} else if scenario == "revoke-locked" {
				locked.Store(false)
			} else if scenario == "follow" {
				if first.DegradedReason != "unsupported_physical_mode" || first.ResolutionChanged || !first.DPIChanged {
					t.Fatal(first)
				}
				check(1920, 60, 150, true)
			} else {
				check(1280, 120, 125, true)
				if !first.Deferred && (!first.ResolutionChanged || !first.RefreshChanged || !first.DPIChanged) {
					t.Fatal(first)
				}
			}
			switch scenario {
			case "maintenance-lock":
				locked.Store(true)
				checkDisplayMaintenance(t, ctx, filepath.Dir(hs.path), daemon, nil, "解锁")
				check(1280, 120, 125, true)
				if s := daemon.AbortMaintenance(); s.Active || s.State != "idle" {
					t.Fatal(s)
				}
				unlockAndAwaitRestore()
				check(1920, 60, 100, false)
				return
			case "local-disconnect":
				if err := daemon.DisconnectSession(ctx); err != nil {
					t.Fatal(err)
				}
			case "host-exit":
				stopHost()
				<-daemon.done
			case "restore":
				ds := h.display
				ds.mu.Lock()
				dc := ds.dc
				ds.mu.Unlock()
				ds.handle(h, dc, displayWireMessage{Type: "display_restore", RequestID: "restore-now"})
				r := displayAwait(t, ctx, results, "explicit restore")
				if !r.OK || r.State == nil || r.State.HasBaseline {
					t.Fatal(r)
				}
				check(1920, 60, 100, false)
			case "revoke":
				if err := daemon.SetControlAllowed(ctx, false); err != nil {
					t.Fatal(err)
				}
				check(1920, 60, 100, false)
				ds := h.display
				ds.mu.Lock()
				dc := ds.dc
				ds.mu.Unlock()
				ds.handle(h, dc, displayWireMessage{Type: "display_apply", RequestID: "after-revoke", Apply: &displayWireApply{DPIPercent: 150}})
				r := displayAwait(t, ctx, results, "revoked rejection")
				if r.OK || r.Error != "control revoked" {
					t.Fatal(r)
				}
			case "roam":
				moved.Store(true)
				pulse(notify)
				displayAwait(t, ctx, connected, "reconnect")
				// Wait for the new epoch's initial state after the original apply state.
				displayAwait(t, ctx, states, "apply state")
				s := displayAwait(t, ctx, states, "reconnected display state")
				if !s.HasBaseline || mem.writes.Load() != 2 {
					t.Fatal(s, mem.writes.Load())
				}
			case "grace":
				cc.dropBye.Store(true)
				closeViewer()
				displayAwait(t, ctx, torn, "link teardown")
				check(1280, 120, 125, true)
			}
			closeViewer()
			for displayAwait(t, ctx, ended, "terminal session reset") != "" {
			}
			if scenario == "keep-clean" {
				check(1280, 120, 125, false)
			} else {
				check(1920, 60, 100, false)
			}
			if scenario == "roam" && strings.Count(out.String(), "display: 1280x720 @") != 1 {
				t.Fatal(out.String())
			}
			if scenario == "revoke-locked" && mem.writes.Load() != 0 {
				t.Fatal("abandoned deferred apply mutated host")
			}
		})
	}
}

func TestReadOnlyHelloRefusesSCTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	peer, _ := rendezvous.NewEphemeralIdentity()
	hs, _ := pairStores(t, host, peer)
	sig := newTestSignal()
	daemon := newHostDaemon(host, hs, sig)
	daemon.lanIP = loopEndpoint(t).IP.String()
	daemon.probeDesktop = func() string { return hostOrdinaryDesktop }
	manager, _ := fakeMonitor(filepath.Dir(hs.path))
	rejected := make(chan string, 1)
	policy := tempPolicy(t)
	go daemon.Run(ctx, PairedVideoHostConfig{Policy: policy, ControlMode: "desktop", Source: "desktop", Display: manager, OnRejected: func(r string) { rejected <- r }})
	defer func() { cancel(); <-daemon.done }()
	send := func(kind string, p any) {
		t.Helper()
		e, err := rendezvous.SignEnvelope(peer, host.DeviceID, kind, "readonly", 1, 0, p, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		sig.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}
	}
	send(rendezvous.KindHello, rendezvous.VideoHelloPayload{Video: true, ReadOnly: true, Display: true, Clipboard: true, FileTransfer: true})
	for {
		e := displayAwait(t, ctx, sig.out, "read-only Ready").Envelope
		if e.Kind != rendezvous.KindReady {
			continue
		}
		var p rendezvous.VideoReadyPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.ControlMode != "" || p.Display || p.FileTransfer || p.Clipboard {
			t.Fatal(p, err)
		}
		break
	}
	send(rendezvous.KindOffer, rendezvous.SDPPayload{ControlMode: "", SDP: "v=0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"})
	if why := displayAwait(t, ctx, rejected, "SCTP refusal"); why != "readonly_refused_sctp" {
		t.Fatal(why)
	}
}

type fakeSuperScreen struct {
	noOutputs                               bool
	loss                                    string
	exitErr                                 error
	supported, pending, invalidated, closed bool
	enters                                  atomic.Int32
	active                                  atomic.Bool
	lastDPI                                 atomic.Uint32
	snapshot                                windisplay.Snapshot
	exited                                  chan struct{}
	recoveryDeadline                        time.Duration
	onEnter, onExit                         func()
}

func (f *fakeSuperScreen) Available() bool                  { return f.supported }
func (f *fakeSuperScreen) HasActiveOutputs() (bool, error)  { return f.Active() || !f.noOutputs, nil }
func (f *fakeSuperScreen) Active() bool                     { return f.active.Load() }
func (f *fakeSuperScreen) HasPendingRestore() (bool, error) { return f.pending, nil }
func (f *fakeSuperScreen) Status() windisplay.SuperScreenState {
	return windisplay.SuperScreenState{Supported: f.supported, Active: f.Active(), HasPendingRestore: f.pending, Snapshot: f.snapshot, LastLossReason: f.loss, DegradedReason: f.loss}
}
func (f *fakeSuperScreen) Enter(ctx context.Context, r windisplay.SuperScreenEnterRequest) (windisplay.SuperScreenState, error) {
	if !f.invalidated {
		return f.Status(), errors.New("enter before capture invalidation")
	}
	f.invalidated = false
	if f.onEnter != nil {
		f.onEnter()
	}
	f.enters.Add(1)
	f.loss = ""
	f.active.Store(true)
	f.pending = true
	// This wire fixture echoes the requested monitor metrics. The real
	// manager's driver-mode caps are exercised by TestVirtualModeRefresh.
	hz := r.RefreshHz
	if hz == 0 {
		hz = r.PreferredRefreshHz
	}
	f.snapshot = windisplay.Snapshot{CurrentMode: windisplay.Mode{Width: r.Width, Height: r.Height, RefreshHz: hz}, Resolutions: []windisplay.ResolutionOption{{Width: r.Width, Height: r.Height}}, DPI: windisplay.DPIScaleState{Supported: true, CurrentPercent: r.DPIPercent}}
	return f.Status(), nil
}
func (f *fakeSuperScreen) ApplyVirtual(ctx context.Context, r windisplay.ApplyRequest) (windisplay.ApplyResult, error) {
	f.lastDPI.Store(r.DPIPercent)
	return windisplay.ApplyResult{Snapshot: f.snapshot}, nil
}
func (f *fakeSuperScreen) Exit(context.Context) (windisplay.SuperScreenRestoreResult, error) {
	if !f.Active() && !f.pending {
		f.loss = ""
		return windisplay.SuperScreenRestoreResult{}, nil
	}
	if !f.invalidated {
		return windisplay.SuperScreenRestoreResult{}, errors.New("exit before capture invalidation")
	}
	f.invalidated = false
	if f.onExit != nil {
		f.onExit()
	}
	if f.exitErr != nil {
		return windisplay.SuperScreenRestoreResult{}, f.exitErr
	}
	f.active.Store(false)
	f.pending = false
	if f.exited != nil {
		f.exited <- struct{}{}
	}
	if f.noOutputs {
		return windisplay.SuperScreenRestoreResult{HadPending: true, Restored: true, Headless: true}, nil
	}
	return windisplay.SuperScreenRestoreResult{HadPending: true, Restored: true, PhysicalActiveCount: 1}, nil
}
func (f *fakeSuperScreen) RecoverPending(ctx context.Context) (windisplay.SuperScreenRestoreResult, error) {
	deadline, _ := ctx.Deadline()
	f.recoveryDeadline = time.Until(deadline)
	f.pending = false
	return windisplay.SuperScreenRestoreResult{HadPending: true, Restored: true}, nil
}
func (f *fakeSuperScreen) Close() error { f.closed = true; return nil }

func TestSuperScreenPreferences(t *testing.T) {
	dir, id := t.TempDir(), strings.Repeat("ab", 32)
	path, err := displayPrefsPath(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"resolutionMode":"keep","dpiMode":"keep"}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := loadPeerDisplayConfig(dir, id)
	if err != nil || !c.isNoOp() || c.hasStartupIntent() || c.SuperScreenOnConnect {
		t.Fatal(c, err)
	}
	c.SuperScreenOnConnect = true
	if err := savePeerDisplayConfig(dir, id, c); err != nil {
		t.Fatal(err)
	}
	c, err = loadPeerDisplayConfig(dir, id)
	if err != nil || !c.isNoOp() || !c.hasStartupIntent() || !c.SuperScreenOnConnect {
		t.Fatal(c, err)
	}
}

func TestSuperScreenEnterFailureLogged(t *testing.T) {
	mgr, _ := fakeMonitor(t.TempDir())
	var lines []string
	s := hostDisplaySession{
		manager: mgr, superScreen: &fakeSuperScreen{supported: true}, dc: &webrtc.DataChannel{},
		log: func(line string) { lines = append(lines, line) },
	}
	// The fake rejects Enter when capture has not been invalidated.
	s.execute(displayWireMessage{Type: "display_super_screen_set", SuperScreen: &displayWireSuperScreen{Enabled: true}}, hostOrdinaryDesktop)
	if !slices.Contains(lines, "display: Super Screen Enter requested 0x0@0Hz failed: enter before capture invalidation") {
		t.Fatalf("missing Enter failure in host log: %v", lines)
	}
}

func TestDisplayStateReportsSuperScreenLoss(t *testing.T) {
	mgr, _ := fakeMonitor(t.TempDir())
	f := &fakeSuperScreen{supported: true}
	var lines []string
	s := hostDisplaySession{manager: mgr, superScreen: f, log: func(line string) { lines = append(lines, line) }}
	for _, clearBy := range []string{"enter", "exit"} {
		f.active.Store(true)
		if state := s.state(hostOrdinaryDesktop); !state.SuperScreenActive {
			t.Fatal(state)
		}
		f.active.Store(false)
		f.loss = "Super Screen target disappeared. Physical displays were restored."
		for i := 0; i < 2; i++ {
			state := s.state(hostOrdinaryDesktop)
			if state.SuperScreenActive || state.SuperScreenError != f.loss {
				t.Fatal(state)
			}
		}
		if len(lines) != 1 || !strings.Contains(lines[0], f.loss) {
			t.Fatal(lines)
		}
		lines = nil
		if clearBy == "exit" {
			if err := s.exitSuperScreenLocked("display_super_screen_set"); err != nil {
				t.Fatal(err)
			}
		} else {
			f.invalidated = true
			if _, err := f.Enter(t.Context(), windisplay.SuperScreenEnterRequest{}); err != nil {
				t.Fatal(err)
			}
			f.pending = false
		}
		if state := s.state(hostOrdinaryDesktop); state.SuperScreenError != "" {
			t.Fatal(state)
		}
	}
}

func TestSuperScreenRestoreOrder(t *testing.T) {
	for _, action := range []string{"revoke", "finish", "clean", "retry-locked"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			mgr, _ := fakeMonitor(dir)
			if _, err := mgr.Apply(windisplay.ApplyRequest{DPIPercent: 150}); err != nil {
				t.Fatal(err)
			}
			f := &fakeSuperScreen{pending: true, onExit: func() {
				if pending, err := mgr.HasPendingRestore(); err != nil || !pending {
					t.Fatal("physical journal retired before Super Screen exit", err)
				}
			}}
			f.active.Store(action != "retry-locked")
			s := hostDisplaySession{superScreen: f, manager: mgr, ownsBaseline: true, journal: windisplay.FileJournal{Path: filepath.Join(dir, windisplay.JournalFilename)}, keepOnCleanClose: true, log: func(string) {}, onBeforeTopologyChange: func() { f.invalidated = true }}
			switch action {
			case "revoke":
				s.revoke(hostOrdinaryDesktop)
			case "finish":
				if r := s.finish("lost", hostOrdinaryDesktop); r.Err() != nil || r.Pending || r.PhysicalKept {
					t.Fatal(r)
				}
			case "clean":
				if r := s.finish("peer_bye_"+rendezvous.ByeLocalClose, hostLoginScreen); r.Err() != nil || r.Pending || !r.PhysicalKept {
					t.Fatal(r)
				}
			case "retry-locked":
				h := new(pairedHostInput)
				h.access.lastDesktop = hostLoginScreen
				s.syncDesktop(h)
			}
			if f.Active() || f.pending {
				t.Fatal("Super Screen topology stranded")
			}
			pending, err := mgr.HasPendingRestore()
			snap, queryErr := mgr.Query()
			kept := action == "clean" || action == "retry-locked"
			if err != nil || queryErr != nil || pending != (action == "retry-locked") || (snap.DPI.CurrentPercent == 150) != kept {
				t.Fatal(pending, snap.DPI, err, queryErr)
			}
		})
	}
}

func TestPairedDisplayFinishSuperScreenFailure(t *testing.T) {
	mgr, mem := fakeMonitor(t.TempDir())
	if _, err := mgr.Apply(windisplay.ApplyRequest{DPIPercent: 150}); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("could not restore topology")
	screen := &fakeSuperScreen{pending: true, exitErr: failure}
	screen.active.Store(true)
	s := hostDisplaySession{
		manager: mgr, ownsBaseline: true, keepOnCleanClose: true, superScreen: screen,
		log: func(string) {}, onBeforeTopologyChange: func() { screen.invalidated = true },
	}
	r := s.finish("update_maintenance", hostOrdinaryDesktop)
	if !errors.Is(r.Err(), failure) || !errors.Is(r.SuperScreenErr, failure) || !r.Pending {
		t.Fatalf("lost failed Super Screen exit: %+v", r)
	}
	if r.PhysicalErr != nil || r.PhysicalKept || mem.snap.DPI.CurrentPercent != 100 {
		t.Fatalf("physical restore skipped after Super Screen failure: %+v", r)
	}
	if pending, err := mgr.HasPendingRestore(); err != nil || !pending {
		t.Fatal("physical baseline retired before topology commit", err)
	}
	if idle := verifyDisplayCleanup(screen, mgr); idle.Err() == nil || !idle.Pending || idle.PhysicalErr != nil {
		t.Fatalf("idle host forgot pending topology: %+v", idle)
	}
}

// Both managers see the same output. A topology replay can change the
// physical mode even after the virtual display has been removed.
type recoveryDisplay struct {
	windisplay.TopologyBackend
	physical     *displayMemory
	virtual      bool
	removes      int
	pings        atomic.Int32
	firstPingErr error
}

func (*recoveryDisplay) Name() string    { return "synthetic" }
func (*recoveryDisplay) Available() bool { return true }
func (*recoveryDisplay) Close() error    { return nil }
func (*recoveryDisplay) Create(context.Context, windisplay.VirtualDisplaySpec) (windisplay.VirtualTarget, error) {
	return windisplay.VirtualTarget{TargetID: 2, MonitorGUID: [16]byte{2}}, nil
}
func (d *recoveryDisplay) Remove(context.Context, [16]byte) error {
	d.removes++
	return nil
}
func (*recoveryDisplay) WatchdogTimeout(context.Context) (time.Duration, error) {
	return 3 * time.Second, nil
}
func (d *recoveryDisplay) Ping(context.Context) error {
	if d.pings.Add(1) == 1 {
		return d.firstPingErr
	}
	return nil
}
func (d *recoveryDisplay) QueryActiveTopology() (windisplay.TopologySnapshot, error) {
	s := d.physical.snap
	path := windisplay.TopologyPath{IsPrimary: true, TargetIdentity: s.Target, TargetID: s.Target.TargetID, Mode: s.CurrentMode}
	if d.virtual {
		path = windisplay.TopologyPath{IsVirtual: true, IsPrimary: true, TargetID: 2}
	}
	return windisplay.TopologySnapshot{Paths: []windisplay.TopologyPath{path}}, nil
}
func (d *recoveryDisplay) ApplyVirtualOnly(windisplay.VirtualTarget, windisplay.Mode) error {
	d.virtual = true
	return nil
}
func (d *recoveryDisplay) QueryVirtualTarget(windisplay.VirtualTarget) (windisplay.Snapshot, error) {
	if !d.virtual {
		return windisplay.Snapshot{}, windisplay.ErrTargetNotFound
	}
	return d.physical.snap, nil
}
func (d *recoveryDisplay) RestoreTopology(saved windisplay.TopologySnapshot) (bool, error) {
	d.virtual = false
	d.physical.snap.CurrentMode = saved.Paths[0].Mode
	return false, nil
}

func TestSuperScreenDisconnectCaptureRetry(t *testing.T) {
	for _, name := range []string{"release after timeout", "verified replacement", "revoke while closing"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reconnect := name == "verified replacement"
				dir := t.TempDir()
				mgr, mem := fakeMonitor(dir)
				mem.snap.Target.MonitorDevicePath, mem.snap.Target.TargetID = "physical", 1
				display := &recoveryDisplay{physical: mem, firstPingErr: errors.New("transient ping failure")}
				super := windisplay.NewSuperScreenManagerWithDeps(display, display,
					windisplay.FileSuperScreenJournal{Path: filepath.Join(dir, windisplay.SuperScreenJournalFilename)})
				defer super.Close()
				if _, err := super.Enter(t.Context(), windisplay.SuperScreenEnterRequest{}); err != nil {
					t.Fatal(err)
				}
				h := new(pairedHostInput)
				h.access.lastDesktop = hostOrdinaryDesktop
				s := &hostDisplaySession{host: h, superScreen: super, manager: mgr, log: func(string) {},
					onBeforeTopologyChange: h.invalidateCaptureLocked}
				h.display = s
				synctest.Wait()
				for _, degraded := range []bool{true, false} {
					time.Sleep(time.Second)
					synctest.Wait()
					state := s.state(hostOrdinaryDesktop)
					if !state.SuperScreenActive || strings.Contains(state.SuperScreenError, "watchdog") != degraded {
						t.Fatal("watchdog status missing from display state", state)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				var starts atomic.Int32
				go h.runDesktopCapture(ctx, func(c context.Context) error {
					starts.Add(1)
					<-c.Done()
					select {
					case <-release:
					case <-ctx.Done():
					}
					return c.Err()
				})
				lost := time.Now()
				time.Sleep(superScreenDisconnectGrace)
				s.mu.Lock()
				err := s.exitSuperScreenLocked("controller_lost")
				s.mu.Unlock()
				if err == nil || display.removes != 0 || !super.Active() || s.recovery.stage != "capture release" ||
					time.Since(lost) != superScreenDisconnectGrace+captureReleaseTimeout {
					t.Fatal("exit ran before capture closed", err, display.removes)
				}
				stopped := display.pings.Load()
				paused := super.Status().Watchdog
				if !paused.Paused || paused.Generation == 0 {
					t.Fatal("capture timeout did not pause watchdog", paused)
				}
				if name == "revoke while closing" {
					h.deny()
					s.syncDesktop(h)
				}
				for range 8 {
					time.Sleep(250 * time.Millisecond)
					s.syncDesktop(h)
				}
				if display.pings.Load() != stopped || display.removes != 0 {
					t.Fatal("watchdog renewed or removed a target still held by capture")
				}
				close(release)
				synctest.Wait()
				if starts.Load() != 1 {
					t.Error("capture reacquired the output between timeout and retry")
				}
				if reconnect {
					// A verified input path is sufficient, even before display.opened.
					h.activateEpoch(input.NewHost(new(inputtest.Memory), nil))
					defer h.close()
				}
				for range 16 {
					time.Sleep(250 * time.Millisecond)
					s.syncDesktop(h)
				}
				synctest.Wait()
				pending, err := super.HasPendingRestore()
				if err != nil || pending != reconnect || super.Active() != reconnect || display.virtual != reconnect ||
					starts.Load() != 2 || h.topologySwitching != nil || s.recovery.reason != "" || time.Since(lost) >= defaultReconnectGrace {
					t.Fatal("recovery after capture release", pending, err, super.Active(), starts.Load(), time.Since(lost))
				}
				pings := display.pings.Load()
				health := super.Status().Watchdog
				if health.Paused || reconnect && health.Generation <= paused.Generation {
					t.Fatal("disconnect retained the paused watchdog", health)
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if pings == 0 || (display.pings.Load() > pings) != reconnect {
					t.Fatal("unexpected watchdog activity", pings, display.pings.Load())
				}
			})
		})
	}
}

func TestSuperScreenDisconnectRetryBackoff(t *testing.T) {
	for _, scenario := range []string{"success", "persistent", "verified", "verified during join", "inactive pending"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := new(pairedHostInput)
				f := &fakeSuperScreen{pending: true, exitErr: errors.New("transient API failure")}
				f.active.Store(true)
				var attempts []time.Duration
				time.Sleep(superScreenDisconnectGrace)
				start := time.Now()
				f.onExit = func() { attempts = append(attempts, time.Since(start)) }
				s := &hostDisplaySession{host: h, superScreen: f, log: func(string) {},
					onBeforeTopologyChange: func() { f.invalidated = true }}
				h.display = s
				if err := s.exitSuperScreenLocked("controller_lost"); !errors.Is(err, f.exitErr) {
					t.Fatal("missing initial failure", err)
				}
				switch scenario {
				case "success":
					f.exitErr = nil
				case "verified":
					h.activateEpoch(input.NewHost(new(inputtest.Memory), nil))
				case "verified during join":
					h.captureDone = make(chan struct{})
					h.captureCancel = func() {
						go func() {
							h.activateEpoch(input.NewHost(new(inputtest.Memory), nil))
							close(h.captureDone)
						}()
					}
				case "inactive pending":
					f.active.Store(false)
					f.exitErr = nil
				}
				for range 200 {
					time.Sleep(50 * time.Millisecond)
					s.syncDesktop(h)
				}
				h.close()
				switch scenario {
				case "verified", "verified during join":
					if len(attempts) != 1 || !f.Active() || h.topologySwitching != nil {
						t.Fatal("stale recovery after verification", attempts)
					}
				case "persistent":
					want := []time.Duration{0, 250, 750, 1750, 3750, 7750}
					for i := range want {
						want[i] *= time.Millisecond
					}
					if !slices.Equal(attempts, want) || !f.pending {
						t.Fatal("unbounded or missing backoff", attempts)
					}
					if s.recovery.stage != "topology" || s.recovery.backoff != 4*time.Second {
						t.Fatal("missing failure stage or retry cap", s.recovery)
					}
				default:
					if !slices.Equal(attempts, []time.Duration{0, 250 * time.Millisecond}) || f.Active() || f.pending {
						t.Fatal("recovery did not converge", attempts, f.Active(), f.pending)
					}
				}
			})
		})
	}
}

func TestSuperScreenHostExitRetriesTransientFailure(t *testing.T) {
	for _, active := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeSuperScreen{pending: true}
			f.active.Store(active)
			if result := verifyDisplayCleanup(f, nil); !result.Pending || result.SuperScreenErr == nil {
				t.Fatal("unresolved target treated as idle", result)
			}
			calls := 0
			f.onExit = func() {
				calls++
				f.exitErr = nil
				if calls == 1 {
					f.exitErr = errors.New("display API temporarily unavailable")
				}
			}
			s := hostDisplaySession{superScreen: f, log: func(string) {},
				onBeforeTopologyChange: func() { f.invalidated = true }}
			start := time.Now()
			result := s.finish("host_exit", hostOrdinaryDesktop)
			if result.Err() != nil || result.Pending || calls != 2 || f.Active() || time.Since(start) != 250*time.Millisecond {
				t.Fatal(result, calls, time.Since(start))
			}
		})
	}
}

type failFirstTopologyClear struct {
	windisplay.FileSuperScreenJournal
	failure error
}

func (j *failFirstTopologyClear) Clear() error {
	if err := j.failure; err != nil {
		j.failure = nil
		return err
	}
	return j.FileSuperScreenJournal.Clear()
}

func temporaryModeSession(t *testing.T) (*hostDisplaySession, *recoveryDisplay, *failFirstTopologyClear, windisplay.Mode) {
	t.Helper()
	dir := t.TempDir()
	mgr, mem := fakeMonitor(dir)
	mem.snap.Target.MonitorDevicePath, mem.snap.Target.TargetID = "physical", 1
	original := mem.snap.CurrentMode
	if _, err := mgr.Apply(windisplay.ApplyRequest{Width: 1280, Height: 720}); err != nil {
		t.Fatal(err)
	}
	display := &recoveryDisplay{physical: mem}
	journal := &failFirstTopologyClear{
		FileSuperScreenJournal: windisplay.FileSuperScreenJournal{Path: filepath.Join(dir, windisplay.SuperScreenJournalFilename)},
	}
	s := &hostDisplaySession{
		manager: mgr, superScreen: windisplay.NewSuperScreenManagerWithDeps(display, display, journal),
		journal:      windisplay.FileJournal{Path: filepath.Join(dir, windisplay.JournalFilename)},
		ownsBaseline: true, log: func(string) {},
	}
	t.Cleanup(func() { s.superScreen.Close() })
	if _, err := s.superScreen.Enter(t.Context(), windisplay.SuperScreenEnterRequest{}); err != nil {
		t.Fatal(err)
	}
	return s, display, journal, original
}

func TestPairedDisplayOriginalModeSurvivesTopologyReplay(t *testing.T) {
	for _, action := range []string{"finish", "restart", "revoke", "startup", "explicit restore", "clean"} {
		t.Run(action, func(t *testing.T) {
			s, display, journal, original := temporaryModeSession(t)
			mgr, super, mem := s.manager, s.superScreen, display.physical
			temporary := mem.snap.CurrentMode
			failure := errors.New("topology journal busy")
			journal.failure = failure
			keep := action == "clean"
			switch action {
			case "startup":
				if err := restoreHostSuperScreen(super, s.log); !errors.Is(err, failure) {
					t.Fatal(err)
				}
				_ = restoreHostDisplay(mgr, hostOrdinaryDesktop, s.log)
			case "revoke":
				s.revoke(hostOrdinaryDesktop)
			case "explicit restore":
				s.dc = &webrtc.DataChannel{}
				s.execute(displayWireMessage{Type: "display_restore"}, hostOrdinaryDesktop)
				if s.lastResult.Result.OK || !s.lastResult.Result.State.SuperScreenPendingRestore {
					t.Fatal(s.lastResult.Result)
				}
			default:
				s.keepOnCleanClose = keep
				r := s.finish("peer_bye_"+rendezvous.ByeLocalClose, hostOrdinaryDesktop)
				if !errors.Is(r.SuperScreenErr, failure) || !r.Pending || r.PhysicalKept != keep {
					t.Fatal(r)
				}
			}
			want := original
			if keep {
				want = temporary
			}
			if pending, err := super.HasPendingRestore(); !pending || err != nil || mem.snap.CurrentMode != want {
				t.Fatal("independent restore", mem.snap.CurrentMode, pending, err)
			}
			if rec, pending, err := mgr.Baseline(); err != nil || pending == keep || pending && rec.OriginalMode != original {
				t.Errorf("lost original mode while topology can still replay: %+v, %t, %v", rec, pending, err)
			}
			if action == "restart" {
				super.Close()
				super = windisplay.NewSuperScreenManagerWithDeps(display, display, journal.FileSuperScreenJournal)
				s.superScreen = super
				mgr = windisplay.NewManagerWithDeps(mem, s.journal)
			}
			// Exactly the two independent calls used at startup and when idle.
			if err := restoreHostSuperScreen(super, s.log); err != nil {
				t.Fatal(err)
			}
			if err := restoreHostDisplay(mgr, hostOrdinaryDesktop, s.log); err != nil {
				t.Fatal(err)
			}
			if r := verifyDisplayCleanup(super, mgr); r.Err() != nil || r.Pending || mem.snap.CurrentMode != want {
				t.Fatalf("final mode %+v, want %+v, cleanup %+v", mem.snap.CurrentMode, want, r)
			}
		})
	}
}

func TestPairedDisplayRepeatedClearFailureDoesNotCycleModes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, display, j, original := temporaryModeSession(t)
		mgr, super, mem, log := s.manager, s.superScreen, display.physical, s.log
		for i := range 10 {
			j.failure = errors.New("journal still busy")
			if err := restoreHostSuperScreen(super, log); err == nil {
				t.Fatal("uncommitted topology")
			}
			_ = restoreHostDisplay(mgr, hostOrdinaryDesktop, log)
			if pending, err := mgr.HasPendingRestore(); err != nil || !pending || mem.snap.CurrentMode != original {
				t.Fatal("original physical mode lost", i, pending, err)
			}
			time.Sleep(250 * time.Millisecond)
		}
		if mem.writes.Load() > 3 {
			t.Fatal("idle retry repeatedly switched the working display", mem.writes.Load())
		}
		j.failure = nil
		time.Sleep(30 * time.Second)
		if err := restoreHostSuperScreen(super, log); err != nil {
			t.Fatal(err)
		}
		if err := restoreHostDisplay(mgr, hostOrdinaryDesktop, log); err != nil || mem.snap.CurrentMode != original {
			t.Fatal(mem.snap.CurrentMode, err)
		}
		if r := verifyDisplayCleanup(super, mgr); r.Err() != nil || r.Pending {
			t.Fatal(r)
		}
	})
}

type unverifiedSuperScreen struct{ *fakeSuperScreen }

func (f unverifiedSuperScreen) Exit(ctx context.Context) (windisplay.SuperScreenRestoreResult, error) {
	r, err := f.fakeSuperScreen.Exit(ctx)
	r.PhysicalActiveCount = 0
	return r, err
}

func TestPairedDisplayFinishRequiresPhysicalReadback(t *testing.T) {
	f := &fakeSuperScreen{pending: true, invalidated: true}
	s := hostDisplaySession{superScreen: unverifiedSuperScreen{f}, log: func(string) {}}
	r := s.finish("update_maintenance", hostOrdinaryDesktop)
	if r.Err() == nil || r.SuperScreenErr == nil || r.Pending || f.Active() {
		t.Fatalf("clearing the journal was mistaken for successful readback: %+v", r)
	}
}

// Simulate a driver that reports success but does not apply the saved DPI.
type staleDisplayDPI struct{ *displayMemory }

func (*staleDisplayDPI) SetDPI(windisplay.TargetIdentity, string, uint32, int32) error {
	return nil
}

func TestPairedDisplayFinishPhysicalRestore(t *testing.T) {
	for _, scenario := range []string{"locked", "stale-readback", "missing-journal", "both-failed"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			mgr, mem := fakeMonitor(dir)
			if _, err := mgr.Apply(windisplay.ApplyRequest{DPIPercent: 150}); err != nil {
				t.Fatal(err)
			}
			journal := windisplay.FileJournal{Path: filepath.Join(dir, windisplay.JournalFilename)}
			s := hostDisplaySession{manager: mgr, ownsBaseline: true, keepOnCleanClose: true, log: func(string) {}}
			desktop := hostOrdinaryDesktop
			var exitErr error
			switch scenario {
			case "locked":
				desktop = hostLoginScreen
			case "stale-readback", "both-failed":
				s.manager = windisplay.NewManagerWithDeps(&staleDisplayDPI{mem}, journal)
				if scenario == "both-failed" {
					exitErr = errors.New("topology failed")
					s.superScreen = &fakeSuperScreen{pending: true, invalidated: true, exitErr: exitErr}
				}
			case "missing-journal":
				if err := journal.Clear(); err != nil {
					t.Fatal(err)
				}
			}
			r := s.finish("update_maintenance", desktop)
			if r.Err() == nil || r.PhysicalErr == nil || !errors.Is(r.Err(), r.PhysicalErr) ||
				!errors.Is(r.SuperScreenErr, exitErr) || r.PhysicalKept || mem.snap.DPI.CurrentPercent != 150 {
				t.Fatalf("failed physical restore reported incorrectly: %+v", r)
			}
			if exitErr != nil && !errors.Is(r.Err(), exitErr) {
				t.Fatalf("missing concurrent Super Screen error: %v", r.Err())
			}
			if scenario == "missing-journal" {
				return
			}
			if !r.Pending || verifyDisplayCleanup(nil, mgr).PhysicalErr == nil {
				t.Fatalf("failed to preserve pending journal: %+v", r)
			}
			if err := restoreHostDisplay(mgr, hostOrdinaryDesktop, s.log); err != nil {
				t.Fatal(err)
			}
			if idle := verifyDisplayCleanup(nil, mgr); idle.Err() != nil || idle.Pending || mem.snap.DPI.CurrentPercent != 100 {
				t.Fatalf("physical recovery failed: %+v", idle)
			}
		})
	}
}

func TestResidentRecoverPendingSuperScreen(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	f := &fakeSuperScreen{pending: true}
	recoverPendingSuperScreen(dir, func(line string) { lines = append(lines, line) }, func(path string) superScreenController {
		if path != filepath.Join(dir, windisplay.SuperScreenJournalFilename) {
			t.Fatal(path)
		}
		return f
	})
	if f.pending || !f.closed || f.recoveryDeadline <= 0 || f.recoveryDeadline > 15*time.Second || len(lines) != 1 || !strings.Contains(lines[0], "recovered pending Super Screen") {
		t.Fatal(f, lines)
	}
}

func TestSuperScreenModeDiagnostics(t *testing.T) {
	var line string
	s := hostDisplaySession{log: func(s string) { line = s }}
	s.logSuperMode("ApplyVirtual", 3840, 2400, 0, windisplay.Mode{Width: 3840, Height: 2400, RefreshHz: 60}, nil)
	if line != "display: Super Screen ApplyVirtual requested 3840x2400@0Hz observed 3840x2400@60Hz" {
		t.Fatal(line)
	}
	err := &os.PathError{Op: "open", Path: "private-directory", Err: os.ErrPermission}
	s.logSuperMode("Enter", 2560, 1600, 120, windisplay.Mode{}, err)
	if strings.Contains(line, err.Path) || !strings.Contains(line, "2560x1600@120Hz failed: open display journal") {
		t.Fatal(line)
	}
}
