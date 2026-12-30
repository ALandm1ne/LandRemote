//go:build windows && cgo

package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/windisplay"
	"landremote/internal/winmedia"
)

func TestRemoteUpdateDisplayGate(t *testing.T) {
	screen := &fakeSuperScreen{}
	display, _ := fakeMonitor(t.TempDir())
	d := &HostDaemon{probeDesktop: func() string { return hostOrdinaryDesktop }}
	cfg := PairedVideoHostConfig{ControlMode: "desktop", Source: "desktop", Policy: tempPolicy(t), Resident: d, Display: display}
	if !cfg.remoteDesktopReady(screen) {
		t.Fatal("idle physical display rejected")
	}
	screen.active.Store(true)
	if cfg.remoteDesktopReady(screen) {
		t.Fatal("active Super Screen accepted")
	}
	screen.active.Store(false)
	screen.pending = true
	if cfg.remoteDesktopReady(screen) {
		t.Fatal("pending topology restore accepted")
	}
	screen.pending = false
	d.probeDesktop = func() string { return hostLoginScreen }
	if cfg.remoteDesktopReady(screen) {
		t.Fatal("login desktop accepted")
	}
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	cfg.Fixture = &videoFixture{}
	if cfg.remoteDesktopReady(screen) {
		t.Fatal("synthetic fixture accepted")
	}
	cfg.Fixture = nil
	if _, err := display.Apply(windisplay.ApplyRequest{DPIPercent: 150}); err != nil {
		t.Fatal(err)
	}
	if cfg.remoteDesktopReady(screen) {
		t.Fatal("unrecovered physical display accepted")
	}
}

// Real Pion transports, signed signaling and verified frame acknowledgments.
// The only install authority is a fake service that checks the drain order.
func TestRemoteUpdateSignedLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc := &workbenchTestSignal{testSignal: newTestSignal()}
	vc := &workbenchTestSignal{testSignal: newTestSignal()}
	d := newHostDaemon(host, hs, hc)
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	ep := loopEndpoint(t)
	d.lanIP = ep.IP.String()
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	manager, _ := fakeMonitor(filepath.Dir(hs.path))
	op := operationID()
	hellos := make(chan rendezvous.Envelope, 8)
	vc.send = func(_ string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindHello {
			hellos <- e
		}
		hc.in <- rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
		return nil
	}
	var committed atomic.Bool
	hc.send = func(_ string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindBye {
			var bye rendezvous.ByePayload
			if json.Unmarshal(e.Payload, &bye) == nil && bye.Reason == rendezvous.ByeHostUpdating {
				if !committed.Load() || bye.UpdateID != op {
					t.Error("premature update BYE")
				}
				d.AbortMaintenance(op) // stand in for a restarted service
			}
		}
		vc.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
		return nil
	}
	candidate := remoteUpdateCandidate{"99.0.0", operationID(), true}
	service := &remoteUpdateHostService{
		Candidate: func(context.Context) (remoteUpdateCandidate, error) { return candidate, nil },
		Request: func(_ context.Context, got remoteUpdateCandidate, id, sid string, live func() bool) (string, error) {
			if got != candidate || id != viewer.DeviceID || sid == "" || !live() {
				t.Error("invalid prepared candidate or grant")
			}
			return op, nil
		},
		Commit: func(_ context.Context, id string) error {
			status := d.MaintenanceStatus()
			if id != op || status.ID != id || status.State != "drained" || !status.DisplayRestored || !status.LeaseReleased || committed.Swap(true) {
				t.Error("invalid or duplicate commit")
			}
			return nil
		},
		Abort: func(string) { t.Error("unexpected abort") },
	}
	receipt := make(chan struct{}, 1)
	caps := baselineVideoCaps()
	cfg := PairedVideoHostConfig{Source: "desktop", ControlMode: "desktop", Policy: tempPolicy(t), RemoteUpdate: service,
		Display: manager, superScreen: &fakeSuperScreen{}, DisableAudio: true, AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalEncodeCaps: &caps,
		LiveDevice: func() input.Device { return new(inputtest.Memory) },
		OnHostInput: func(h *pairedHostInput) {
			h.access.instance = op
			h.access.session = func() string { return op }
			h.observed = func(kind byte, err error) {
				if kind == inputwire.MsgPresented && err == nil {
					select {
					case receipt <- struct{}{}:
					default:
					}
				}
			}
		},
		RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
			if err := ctl.Selected(input.Rect{Width: 640, Height: 480}, input.CursorSeparate); err != nil {
				return err
			}
			tick := time.NewTicker(50 * time.Millisecond)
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
					au, err := winmedia.AttachFrameTag(pairedTestIDR(0x33), tag)
					if err != nil {
						return err
					}
					stamp += 4500
					if err := emit(winmedia.Sample{Data: au, Stamp: stamp}); err != nil {
						return err
					}
				}
			}
		},
	}
	go d.Run(ctx, cfg)
	requests := make(chan func(string) error, 2)
	states := make(chan remoteHostUpdateStatus, 16)
	connected := make(chan uint64, 4)
	done := make(chan error, 1)
	go func() {
		done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc,
			LocalDecodeCaps: &caps, DisableAudio: true, Visible: true, AllowLoopback: true, SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(),
			OnConnected: func(epoch uint64, _ videoPath, _ string) { connected <- epoch },
			BindRemoteHostUpdate: func(request func(string) error) {
				if request != nil {
					requests <- request
				}
			},
			OnRemoteHostUpdate: func(s remoteHostUpdateStatus) { states <- s },
			RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
				if err := ctl.Event(winmedia.ViewerEvent{Focused: true}); err != nil {
					return err
				}
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case sample := <-q:
						_, tag, ok, err := winmedia.ExtractFrameTag(sample.Data)
						if err != nil {
							return err
						}
						if ok {
							if err := ctl.Frame(nil, true, tag, true); err != nil {
								return err
							}
						}
					}
				}
			},
		})
	}()
	defer func() {
		cancel()
		<-d.done
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	first := simAwait(t, ctx, hellos)
	simAwait(t, ctx, connected)
	request := simAwait(t, ctx, requests)
	simAwait(t, ctx, receipt)
	if request("1.2.3") == nil || request(candidate.TargetVersion) != nil || request("") == nil {
		t.Fatal("request was not single-use or version-bound")
	}
	for _, want := range []string{"available", "requesting", "updating", "reconnecting"} {
		if got := simAwait(t, ctx, states); got.State != want {
			t.Fatalf("got %+v want %s", got, want)
		}
	}
	second := simAwait(t, ctx, hellos)
	var hello rendezvous.VideoHello
	if second.SessionID == first.SessionID || rendezvous.DecodeVideoLeg(second.Payload, &hello) != nil || hello.ResumeUpdateID != op ||
		hello.FileTransfer || hello.Clipboard || hello.Display || hello.HostUpdate != 0 {
		t.Fatal("invalid update replacement")
	}
	if next := simAwait(t, ctx, connected); next <= 1 || !committed.Load() {
		t.Fatal("fresh verified connection missing")
	}
	if status := simAwait(t, ctx, states); status.State != "failed" {
		t.Fatal("old version after reconnect misreported as installed")
	}
}

func TestRemoteUpdateWorkbenchReservesOneNewSession(t *testing.T) {
	for _, tc := range []string{"authorized", "bad id", "wrong epoch", "forged", "expanded", "no capability"} {
		t.Run(tc, func(t *testing.T) {
			f := newWorkbenchFixture(t)
			f.listen(t, testPipeUser)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			host, viewer := f.peer, f.r.host.id
			route, release, err := openWorkbenchSignal(ctx, f.dial, host.DeviceID, cancel)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			original, next, op := operationID(), operationID(), operationID()
			send := func(kind, sid string, epoch uint64, payload any) error {
				t.Helper()
				e, err := rendezvous.SignEnvelope(viewer, host.DeviceID, kind, sid, epoch, 0, payload, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if err := route.SendRelay(host.DeviceID, e); err != nil {
					return err
				}
				simAwait(t, ctx, f.signal.out)
				return nil
			}
			deliver := func(kind string, epoch uint64, payload any) {
				t.Helper()
				e, err := rendezvous.SignEnvelope(host, viewer.DeviceID, kind, original, epoch, 0, payload, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if tc == "forged" && kind == rendezvous.KindBye {
					e.Sig = ""
				}
				f.signal.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
				simAwait(t, ctx, route.Incoming())
			}
			hello := rendezvous.VideoHello{HostUpdate: 1, VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, Display: true}}
			if err := send(rendezvous.KindHello, original, 1, hello); err != nil {
				t.Fatal(err)
			}
			deliver(rendezvous.KindReady, 1, rendezvous.VideoReady{HostUpdate: 1, HostVersion: "1.2.3", AppVersion: "1.2.3", RemoteUpdateVersion: "1.2.4", RemoteUpdateEligible: true, VideoReadyPayload: rendezvous.VideoReadyPayload{ControlMode: "desktop", Display: true}})
			if err := send(rendezvous.KindOffer, original, 3, rendezvous.SDPPayload{ControlMode: "desktop", Caps: map[string]bool{rendezvous.CapHostUpdate: tc != "no capability"}}); err != nil {
				t.Fatal(err)
			}
			terminal := uint64(4)
			if tc == "wrong epoch" {
				terminal++
			}
			deliver(rendezvous.KindBye, terminal, rendezvous.ByePayload{Reason: rendezvous.ByeHostUpdating, UpdateID: op, TargetVersion: "1.2.4", RetryAfterMS: 2000})
			hello.HostUpdate = 0
			hello.ResumeUpdateID = op
			hello.Display = tc == "expanded"
			if tc == "bad id" {
				hello.ResumeUpdateID = operationID()
			}
			err = send(rendezvous.KindHello, next, 1, hello)
			if tc == "authorized" {
				if err != nil {
					t.Fatal(err)
				}
				if send(rendezvous.KindHello, operationID(), 1, hello) == nil {
					t.Fatal("second replacement allowed")
				}
			} else if err == nil {
				t.Fatal("unauthorized replacement reached the host")
			}
		})
	}
}
