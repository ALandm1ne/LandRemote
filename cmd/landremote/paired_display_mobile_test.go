package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/winmedia"
)

func TestMobileDisplayRequestsOnlyAffectVirtualOutputs(t *testing.T) {
	enter := displayWireSuperScreen{Enabled: true, Width: 1260, Height: 2800, DPIRecommended: true}
	apply := displayWireApply{Width: 2800, Height: 1260, DPIPercent: 150}
	if !validMobileDisplayRequest(displayWireMessage{Type: "display_super_screen_set", SuperScreen: &enter}, false) ||
		!validMobileDisplayRequest(displayWireMessage{Type: "display_apply", Apply: &apply}, true) ||
		validMobileDisplayRequest(displayWireMessage{Type: "display_apply", Apply: &apply}, false) {
		t.Fatal("mobile request accepted for the wrong target")
	}
	for _, mutate := range []func(*displayWireApply){
		func(a *displayWireApply) { a.RestoreOnDisconnect = new(false) },
		func(a *displayWireApply) { a.DPIByResolution = map[string]uint32{"2800x1260": 125} },
		func(a *displayWireApply) { a.DPIAllowNearest = true },
		func(a *displayWireApply) { a.AllowUnsupportedResolutionFallback = true },
		func(a *displayWireApply) { a.DPIRecommended = true },
		func(a *displayWireApply) { a.DPIPercent = 275 },
		func(a *displayWireApply) { a.Width = 3841 },
		func(a *displayWireApply) { a.Height = 2161 },
		func(a *displayWireApply) { a.Width = 0 },
	} {
		a := apply
		mutate(&a)
		if validMobileDisplayRequest(displayWireMessage{Type: "display_apply", Apply: &a}, true) {
			t.Fatalf("accepted unsafe apply %+v", a)
		}
	}
	state := &displayWireState{
		SuperScreenActive: true, CurrentMode: displayWireMode{Width: apply.Width, Height: apply.Height},
		DPI: displayWireDPI{Supported: true, CurrentPercent: 125, RecommendedPercent: 125},
	}
	msg := displayWireMessage{Type: "display_apply", Apply: &apply}
	if !errors.Is(verifyMobileDisplay(msg, state), windisplay.ErrUnsupportedDPI) {
		t.Fatal("acknowledged recommended scale instead of requested pin")
	}
	apply.DPIPercent, apply.DPIRecommended = 0, true
	if err := verifyMobileDisplay(msg, state); err != nil {
		t.Fatal(err)
	}
	state.CurrentMode.Width++
	if verifyMobileDisplay(msg, state) == nil {
		t.Fatal("acknowledged the wrong virtual output size")
	}
	s := hostDisplaySession{startup: make(chan struct{}), superScreen: &fakeSuperScreen{supported: true, noOutputs: true},
		host: &pairedHostInput{scope: rendezvous.MobileScope{OrdinaryOnly: true, Display: true}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.prepareCapture(ctx); err != nil || s.superScreen.Active() {
		t.Fatal("negotiating mobile display must not wait for startup intent or start a headless virtual output", err)
	}
}

type mobileVirtualScreen struct {
	fakeSuperScreen
	failEnter bool
}

func (s *mobileVirtualScreen) Enter(ctx context.Context, req windisplay.SuperScreenEnterRequest) (windisplay.SuperScreenState, error) {
	if s.failEnter {
		return s.Status(), windisplay.ErrVirtualDisplayUnavailable
	}
	if req.DPIRecommended {
		req.DPIPercent = 125
	}
	_, err := s.fakeSuperScreen.Enter(ctx, req)
	s.snapshot.DPI.RecommendedPercent = 125
	return s.Status(), err
}

func (s *mobileVirtualScreen) ApplyVirtual(_ context.Context, req windisplay.ApplyRequest) (windisplay.ApplyResult, error) {
	if !s.invalidated || !s.Active() {
		return windisplay.ApplyResult{}, errors.New("virtual apply without a capture barrier")
	}
	// This simulated driver requires a fresh target for the rotated mode.
	if req.Width > req.Height {
		return windisplay.ApplyResult{Snapshot: s.snapshot}, windisplay.ErrUnsupportedMode
	}
	s.invalidated = false
	s.snapshot.CurrentMode.Width, s.snapshot.CurrentMode.Height = req.Width, req.Height
	s.snapshot.DPI.CurrentPercent = req.DPIPercent
	return windisplay.ApplyResult{Snapshot: s.snapshot, ResolutionChanged: true, DPIChanged: true}, nil
}

// Keep the encoded picture fixed even as the virtual capture changes. The
// sink observes the real RTP-carried geometry after each source restart.
func (s *mobileVirtualScreen) capture(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
	rect := input.Rect{Width: 1920, Height: 1080}
	if s.Active() {
		rect.Width, rect.Height = int32(s.snapshot.CurrentMode.Width), int32(s.snapshot.CurrentMode.Height)
	}
	if err := ctl.SelectedGeometry(hostaccess.UserDesktop, input.Rect{Width: 640, Height: 480}, input.CursorSeparate, rect, 640, 480); err != nil {
		return err
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var stamp uint32
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			tag, ok := ctl.Issue()
			if !ok {
				continue
			}
			g, ok := ctl.Geometry(tag)
			if !ok {
				continue
			}
			data, err := media.AttachSourceGeometry(pairedTestIDR(0x33), g)
			if err != nil {
				return err
			}
			data, err = media.AttachFrameTag(data, tag)
			if err != nil {
				return err
			}
			stamp += 1800
			if err := emit(winmedia.Sample{Data: data, Stamp: stamp}); err != nil {
				return err
			}
		}
	}
}

func TestMobileDisplaySignedLoopback(t *testing.T) {
	for _, scenario := range []string{"restore", "normal disconnect", "lost bye", "driver unavailable", "failed enter"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			host, _ := rendezvous.NewEphemeralIdentity()
			viewer, _ := rendezvous.NewEphemeralIdentity()
			hs, vs := pairStores(t, host, viewer)
			noDriver := scenario == "driver unavailable"
			hc := &mobileSignal{testSignal: newTestSignal(), sender: host, recipient: viewer, display: true, noDriver: noDriver}
			vc := &mobileSignal{testSignal: newTestSignal(), sender: viewer, recipient: host, display: true, dropBye: scenario == "lost bye"}
			hc.to, vc.to = vc.testSignal, hc.testSignal
			ep := loopEndpoint(t)
			sample := func(context.Context) (endpoint, error) { return ep, nil }
			daemon := newHostDaemon(host, hs, hc)
			daemon.probeDesktop = func() string { return hostOrdinaryDesktop }
			daemon.lanIP = ep.IP.String()
			manager, physical := fakeMonitor(t.TempDir())
			screen := &mobileVirtualScreen{fakeSuperScreen: fakeSuperScreen{supported: !noDriver}, failEnter: scenario == "failed enter"}
			// A replacement target can be created inside the same capture barrier.
			screen.onExit = func() { screen.invalidated = true }
			policy := tempPolicy(t)
			started, ended := make(chan bool, 1), make(chan struct{}, 1)
			workers.Go(func() {
				err := daemon.Run(ctx, PairedVideoHostConfig{
					Source: "desktop", ControlMode: "desktop", DisableAudio: true, Policy: policy, Display: manager, superScreen: screen,
					Fixture:       &videoFixture{testDevice: new(inputtest.Memory), testRect: &input.Rect{Width: 640, Height: 480}, mobileSetup: func(*mobileGeneration) {}},
					AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, RunSource: screen.capture, ReconnectGrace: 300 * time.Millisecond,
					OnHostInput: func(h *pairedHostInput) {
						if h.display != nil {
							before := h.display.onBeforeTopologyChange
							h.display.onBeforeTopologyChange = func() { before(); screen.invalidated = true }
						}
						started <- h.display != nil && h.scope.Display
					},
					OnSessionState: func(peer string) {
						if peer == "" {
							select {
							case ended <- struct{}{}:
							default:
							}
						}
					},
					OnRejected: func(reason string) { t.Log(reason) },
				})
				if err != nil {
					t.Error(err)
				}
			})
			connected := make(chan *webrtc.PeerConnection, 1)
			frames := make(chan media.SourceGeometry, 8)
			vctx, stopViewer := context.WithCancel(ctx)
			defer stopViewer()
			workers.Go(func() {
				var pc *webrtc.PeerConnection
				err := RunPairedVideoController(vctx, PairedVideoControllerConfig{
					Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, SampleEndpoint: sample, AllowLoopback: true, DisableAudio: true, VideoCodec: "h264",
					NewPeer: func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
						p, closePeer, err := loopbackVideoPeerFactory()(ep, opts...)
						pc = p
						return p, closePeer, err
					},
					OnConnected: func(epoch uint64, _ videoPath, mode string) {
						if epoch != 1 || mode != "desktop" {
							t.Errorf("control reconnected or disabled: %d %s", epoch, mode)
							return
						}
						connected <- pc
					},
					Fixture: &videoFixture{shown: func([]byte, bool, winmedia.FrameTag, bool) bool { return true }},
					RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
						if err := ctl.Event(winmedia.ViewerEvent{Focused: true}); err != nil {
							return err
						}
						var last uint64
						for {
							select {
							case <-ctx.Done():
								return ctx.Err()
							case sample := <-q:
								clean, tag, ok, err := media.ExtractFrameTag(sample.Data)
								if !ok || err != nil {
									return errors.New("missing tag")
								}
								_, g, ok, err := media.ExtractSourceGeometry(clean)
								if !ok || err != nil {
									return errors.New("missing geometry")
								}
								if g.DisplayRevision > last {
									if err := ctl.Frame(nil, true, tag, true); err != nil {
										return err
									}
									last = g.DisplayRevision
									frames <- g
								}
							}
						}
					},
				})
				if err != nil {
					t.Error(err)
				}
			})
			pc := displayAwait(t, ctx, connected, "both signed paths")
			if displayAwait(t, ctx, started, "display scope") == noDriver {
				t.Fatal("display availability disagrees with answer")
			}
			frame := displayAwait(t, ctx, frames, "initial frame")
			if frame.CaptureW != 1920 || screen.Active() {
				t.Fatal("automatic Super Screen entry")
			}
			if !noDriver {
				dc, err := pc.CreateDataChannel(displayChannelLabel, nil)
				if err != nil {
					t.Fatal(err)
				}
				messages := make(chan displayWireMessage, 16)
				dc.OnMessage(func(raw webrtc.DataChannelMessage) {
					var msg displayWireMessage
					if err := json.Unmarshal(raw.Data, &msg); err != nil {
						t.Error(err)
						return
					}
					messages <- msg
				})
				next := func(kind string) displayWireMessage {
					t.Helper()
					m := displayAwait(t, ctx, messages, kind)
					if m.Type != kind {
						t.Fatalf("want %s, got %+v", kind, m)
					}
					return m
				}
				initial := next("display_state")
				if initial.StartupPending || initial.State == nil || !initial.State.SuperScreenSupported || initial.State.SuperScreenActive {
					t.Fatal(initial)
				}
				send := func(m displayWireMessage) {
					t.Helper()
					if err := sendDisplay(dc, m); err != nil {
						t.Fatal(err)
					}
				}
				send(displayWireMessage{Type: "display_apply", RequestID: "physical", Apply: &displayWireApply{Width: 1280, Height: 720, DPIPercent: 125}})
				if r := next("display_result").Result; r == nil || r.OK {
					t.Fatal("physical mode accepted")
				}
				change := func(m displayWireMessage, w, h, dpi uint32, active bool) {
					t.Helper()
					send(m)
					next("display_switching")
					resume := next("display_resuming")
					result := next("display_result")
					state := next("display_state").State
					if result.RequestID != m.RequestID || result.Result == nil || result.Result.OK == screen.failEnter ||
						screen.failEnter && result.Result.Error == "" || state == nil || state.SuperScreenActive != active ||
						state.CurrentMode.Width != w || state.CurrentMode.Height != h || state.DPI.CurrentPercent != dpi {
						t.Fatalf("result %+v state %+v", result.Result, state)
					}
					g := displayAwait(t, ctx, frames, "new geometry")
					if g.CaptureW != w || g.CaptureH != h || g.EncodedW != 640 || g.EncodedH != 480 ||
						g.DisplayRevision <= frame.DisplayRevision || g.SourceRevision <= frame.SourceRevision ||
						g.DisplayRevision != resume.DisplayRevision || g.SourceRevision != resume.SourceRevision {
						t.Fatalf("geometry %+v resume %+v", g, resume)
					}
					frame = g
				}
				enter := displayWireMessage{Type: "display_super_screen_set", RequestID: "enter",
					SuperScreen: &displayWireSuperScreen{Enabled: true, Width: 1260, Height: 2800, DPIRecommended: true}}
				if screen.failEnter {
					change(enter, 1920, 1080, 100, false)
				} else {
					change(enter, 1260, 2800, 125, true)
				}
				if scenario == "restore" {
					change(displayWireMessage{Type: "display_apply", RequestID: "resize", Apply: &displayWireApply{Width: 1260, Height: 2720, DPIPercent: 150}}, 1260, 2720, 150, true)
					change(displayWireMessage{Type: "display_apply", RequestID: "rotate", Apply: &displayWireApply{Width: 2800, Height: 1260, DPIPercent: 175}}, 2800, 1260, 175, true)
					change(displayWireMessage{Type: "display_restore", RequestID: "restore"}, 1920, 1080, 100, false)
				}
			}
			stopViewer()
			displayAwait(t, ctx, ended, "disconnect cleanup")
			if screen.Active() || physical.writes.Load() != 0 {
				t.Fatal("display recovery left an active virtual output or changed the physical mode")
			}
		})
	}
}
