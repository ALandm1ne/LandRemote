//go:build windows && cgo

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/netadapt"
	"landremote/internal/rendezvous"
	"landremote/internal/winaudio"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

func TestMaintenanceHostAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	host, _ := rendezvous.NewEphemeralIdentity()
	peer, _ := rendezvous.NewEphemeralIdentity()
	hs, _ := pairStores(t, host, peer)
	sig := newTestSignal()
	d := newHostDaemon(host, hs, sig)
	d.lanIP = loopEndpoint(t).IP.String()
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	go d.Run(ctx, PairedVideoHostConfig{Policy: tempPolicy(t), Source: "pattern"})
	defer func() { cancel(); <-d.done }()
	sharingWait(t, "host ready", func() bool { return d.Snapshot().Ready })
	send := func(kind string, epoch uint64, want string) {
		t.Helper()
		var payload any = rendezvous.VideoHelloPayload{Video: true}
		if kind == rendezvous.KindOffer {
			payload = rendezvous.SDPPayload{SDP: "unavailable"}
		}
		e, err := rendezvous.SignEnvelope(peer, host.DeviceID, kind, "maintenance", epoch, 0, payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		sig.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}
		for {
			reply := simAwait(t, ctx, sig.out).Envelope
			if reply.Kind == rendezvous.KindHostStatus {
				continue
			}
			if reply.Kind != want || reply.SessionID != e.SessionID ||
				rendezvous.VerifyEnvelope(reply, host.Public, host.DeviceID, peer.DeviceID, time.Now()) != nil {
				t.Fatalf("unexpected host response to %s: %s", kind, reply.Kind)
			}
			if reply.Kind == rendezvous.KindBye && parseHostVideoEnd(reply.Payload) != byeHostUnavailable {
				t.Fatal("unexpected rejection reason")
			}
			return
		}
	}
	send(rendezvous.KindHello, 1, rendezvous.KindReady)
	// A signed Ready predating the updater's byte-1 lock confers no lease.
	unlock, err := acquireMaintenanceAdmissionLock(filepath.Dir(hs.path))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	send(rendezvous.KindOffer, 1, rendezvous.KindBye)
	if _, err := d.BeginMaintenance("update_maintenance"); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "host drained", func() bool { return d.MaintenanceStatus().State == "drained" })
	unlock()
	send(rendezvous.KindHello, 2, rendezvous.KindBye)
	send(rendezvous.KindOffer, 2, rendezvous.KindBye)
	d.AbortMaintenance()
	send(rendezvous.KindHello, 3, rendezvous.KindReady)
}

func TestMaintenanceAbortAndFailedAgent(t *testing.T) {
	d := newHostDaemon(nil, nil, nil)
	d.BeginMaintenance("update_maintenance")
	d.AbortMaintenance()
	d.completeMaintenance(DisplayCleanupResult{}, nil)
	if s := d.MaintenanceStatus(); s.Active || s.State != "idle" {
		t.Fatal("late cleanup overwrote abort", s)
	}
	d.BeginMaintenance("update_maintenance")
	d.completeMaintenance(DisplayCleanupResult{}, errAgentExit)
	failed := d.MaintenanceStatus()
	if !failed.Active || failed.State != "failed" || !failed.LeaseReleased || !failed.DisplayRestored || !strings.Contains(failed.Error, "剪贴板") {
		t.Fatal(failed)
	}
	if retry, err := d.BeginMaintenance("update_maintenance"); err != nil || retry != failed {
		t.Fatal("duplicate begin erased failed cleanup", retry, err)
	}
}

func TestVideoRecoveryWatchdog(t *testing.T) {
	start := time.Unix(100, 0)
	v := videoRecovery{verifiedAt: start}
	v.lastRTPNano.Store(start.UnixNano())
	requests := 0
	pli := func(time.Duration) { requests++ }
	check := func(at, timeout time.Duration, suppressed bool, needKey bool, want string, count int) {
		t.Helper()
		now := start.Add(at)
		var resumeBy int64
		if suppressed {
			resumeBy = now.Add(time.Second).UnixNano()
		}
		if got := v.check(now, timeout, resumeBy, needKey, pli); got != want || requests != count {
			t.Fatalf("at %s: reason=%q requests=%d, want %q and %d", at, got, requests, want, count)
		}
	}
	check(500*time.Millisecond, defaultVideoRxTimeout, false, false, "", 1)
	check(time.Second, defaultVideoRxTimeout, false, false, "", 2)
	check(8*time.Second, defaultVideoRxTimeout, true, true, "", 2)
	check(8*time.Second, defaultVideoRxTimeout, false, false, "video_recovery_timeout", 2)
	// Unusable RTP cannot extend the deadline for the first complete IDR.
	v.lastRTPNano.Store(start.Add(8 * time.Second).UnixNano())
	check(8*time.Second, 10*time.Second, false, false, "", 3)
	check(10*time.Second, 10*time.Second, false, false, "video_recovery_timeout", 3)
	v.firstSampleAt.Store(v.lastRTPNano.Load())
	check(11*time.Second, defaultVideoRxTimeout, false, false, "", 3)
	check(12*time.Second, defaultVideoRxTimeout, false, true, "", 4)
	check(15*time.Second, defaultVideoRxTimeout, true, true, "", 4)
	check(15*time.Second, defaultVideoRxTimeout, false, false, "rtp_timeout", 4)
}

func TestVideoRecoveryResetsQtViewer(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	cfg.OnConnected(1, videoPath{}, "desktop")
	cfg.notifyTearDown("video_recovery_timeout")
	if p.state.Phase != "reconnecting" || p.state.ControlAuthorized || !p.waitIDR {
		t.Fatal("Qt did not reset stale video and control on first-frame timeout")
	}
	cfg.OnConnected(2, videoPath{}, "")
	if p.epoch != 2 || p.state.Phase != "connected" || !p.state.ReadOnly {
		t.Fatal("Qt failed to rebind the existing viewer read-only")
	}
}

func TestEndpointWatcherSameIPRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ep := endpoint{IP: netip.MustParseAddr("127.0.0.1"), Interface: "loopback", Index: 1}
		current := ep
		var sampleErr error
		notify := make(chan struct{}, 1)
		ready := make(chan struct{}, 1)
		w := newEndpointWatcher(func(context.Context) (endpoint, error) { return current, sampleErr }, time.Second, time.Minute)
		var previous, currentIP netip.Addr
		w.onAvailable = func(old, next netip.Addr) {
			previous, currentIP = old, next
			pulse(ready)
		}
		go w.Run(ctx, ep, notify)
		sample := func(e endpoint, err error, wait time.Duration) {
			synctest.Wait()
			current, sampleErr = e, err
			pulse(notify)
			time.Sleep(wait)
			synctest.Wait()
		}
		sample(ep, errors.New("transient"), time.Millisecond)
		sample(ep, nil, 2*time.Second)
		for _, err := range []error{nil, errors.New("offline")} {
			sample(endpoint{}, err, 2*time.Second)
			if len(w.Changes()) != 0 || len(ready) != 0 {
				t.Fatal("flap or invalid endpoint published")
			}
			sample(ep, nil, 2*time.Second)
			if len(ready) != 1 || len(w.Changes()) != 1 || <-w.Changes() != ep {
				t.Fatal("same-IP recovery did not wake signaling and media")
			}
			<-ready
		}
		sample(endpoint{}, errors.New("offline"), 2*time.Second)
		next := ep
		next.IP = ep.IP.Next()
		sample(next, nil, 2*time.Second)
		if len(ready) != 1 || previous != ep.IP || currentIP != next.IP {
			t.Fatal("lost the previous address across a debounced outage")
		}
	})
}

type offlineVideoSignal struct {
	*testSignal
	waiting chan struct{}
	ready   chan struct{}
	once    sync.Once
}

func (s *offlineVideoSignal) ReconnectNow() { s.once.Do(func() { close(s.ready) }) }
func (s *offlineVideoSignal) WaitConnected(ctx context.Context) error {
	pulse(s.waiting)
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPairedVideoWakeWhileWaitingForSignalAndRejectStaleEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, viewer)
	ep := loopEndpoint(t)
	sig := &offlineVideoSignal{testSignal: newTestSignal(), waiting: make(chan struct{}, 1), ready: make(chan struct{})}
	var state atomic.Int32
	dial := make(chan endpoint, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: viewer, Store: store, PeerID: host.DeviceID, Client: sig,
			PollInterval: 15 * time.Millisecond, DebounceWindow: 10 * time.Millisecond,
			SampleEndpoint: func(context.Context) (endpoint, error) {
				switch state.Load() {
				case 1:
					return ep, nil
				case 2:
					return ep, errors.New("reassociating")
				default:
					return endpoint{}, nil
				}
			},
			NewPeer: func(e endpoint, _ ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
				select {
				case dial <- e:
				default:
				}
				return nil, nil, errors.New("stop after sampling")
			},
			RunSink: func(ctx context.Context, _ bool, _ <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
				<-ctx.Done()
				return ctx.Err()
			},
		})
	}()
	defer func() { cancel(); <-done }()
	simAwait(t, ctx, sig.waiting)
	state.Store(1)
	hello := simAwait(t, ctx, sig.out).Envelope
	if hello.Kind != rendezvous.KindHello {
		t.Fatal("endpoint recovery did not wake signaling")
	}
	state.Store(2)
	ready, err := rendezvous.SignEnvelope(host, viewer.DeviceID, rendezvous.KindReady, hello.SessionID, 1, 0, rendezvous.VideoReadyPayload{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sig.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: ready}
	for _, sample := range []int32{2, 0} {
		state.Store(sample)
		select {
		case <-dial:
			t.Fatal("dialed with stale endpoint")
		case <-time.After(300 * time.Millisecond):
		}
	}
	state.Store(1)
	if got := simAwait(t, ctx, dial); got != ep {
		t.Fatal("wrong recovered endpoint", got)
	}
}

func TestPairedVideoHostAddressGap(t *testing.T) {
	ep := loopEndpoint(t)
	pc, closePeer, err := newVideoPeerWithFactory(loopbackVideoPeerFactory(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer closePeer()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	payload := rendezvous.SDPPayload{SDP: pc.LocalDescription().SDP}
	for _, end := range []string{"maintenance", "mode mismatch", "revoked", "desktop unavailable"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			host, _ := rendezvous.NewEphemeralIdentity()
			peer, _ := rendezvous.NewEphemeralIdentity()
			hs, _ := pairStores(t, host, peer)
			sig := newTestSignal()
			d := newHostDaemon(host, hs, sig)
			d.lanIP = testPrivateAddr(host, peer).String()
			changes := make(chan endpoint, 1)
			d.changes = changes
			var offline, unavailable atomic.Bool
			d.probeDesktop = func() string {
				if unavailable.Load() {
					return hostDesktopUnknown
				}
				return hostOrdinaryDesktop
			}
			go d.Run(ctx, PairedVideoHostConfig{
				Policy: tempPolicy(t), Source: "pattern", PolicyPoll: time.Hour,
				AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(),
				SampleEndpoint: func(context.Context) (endpoint, error) {
					if offline.Load() {
						return endpoint{}, errors.New("no adapter")
					}
					return ep, nil
				},
			})
			defer func() { cancel(); <-d.done }()
			exchange := func(kind string, epoch uint64, p any, want string) rendezvous.Envelope {
				t.Helper()
				e, err := rendezvous.SignEnvelope(peer, host.DeviceID, kind, "reserved", epoch, 1, p, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				sig.in <- rendezvous.RelayMessage{From: peer.DeviceID, Envelope: e}
				for {
					r := simAwait(t, ctx, sig.out).Envelope
					if r.Kind == rendezvous.KindHostStatus {
						continue
					}
					if r.Kind != want || r.SessionID != e.SessionID || rendezvous.VerifyEnvelope(r, host.Public, host.DeviceID, peer.DeviceID, time.Now()) != nil {
						t.Fatalf("epoch %d got %s (%s), want signed %s", epoch, r.Kind, parseHostVideoEnd(r.Payload), want)
					}
					return r
				}
			}
			exchange(rendezvous.KindHello, 1, rendezvous.VideoHelloPayload{Video: true}, rendezvous.KindReady)
			exchange(rendezvous.KindOffer, 1, payload, rendezvous.KindAnswer)
			changes <- endpoint{}
			simAwait(t, ctx, d.networkChanged)
			// Keep the recovery notification withheld even after sampling succeeds.
			if end == "maintenance" {
				offline.Store(true)
				if r := exchange(rendezvous.KindOffer, 2, payload, rendezvous.KindStale); r.Epoch != 2 || !d.Snapshot().Busy {
					t.Fatal("temporary adapter loss ended reservation")
				}
				offline.Store(false)
				exchange(rendezvous.KindOffer, 2, payload, rendezvous.KindStale)
			}
			if r := exchange(rendezvous.KindOffer, 3, payload, rendezvous.KindAnswer); r.Epoch != 3 || !d.Snapshot().Busy {
				t.Fatal("lost reservation during recovery")
			}
			last := payload
			want := hostVideoEnd(byeHostUnavailable)
			switch end {
			case "maintenance":
				unlock, err := acquireMaintenanceAdmissionLock(filepath.Dir(hs.path))
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			case "mode mismatch":
				last.ControlMode = "desktop"
				want = rendezvous.ByeModeMismatch
			case "revoked":
				if _, err := hs.SetRevoked(peer.DeviceID, true, 4); err != nil {
					t.Fatal(err)
				}
				want = rendezvous.ByeRevoked
			case "desktop unavailable":
				unavailable.Store(true)
				want = byeDesktopUnavailable
			}
			if r := exchange(rendezvous.KindOffer, 4, last, rendezvous.KindBye); parseHostVideoEnd(r.Payload) != want {
				t.Fatalf("wrong terminal reason %s", parseHostVideoEnd(r.Payload))
			}
			sharingWait(t, "release reservation", func() bool {
				d.mu.RLock()
				defer d.mu.RUnlock()
				return !d.status.Busy && d.inboundState == ""
			})
			unlock, err := acquireExclusiveSessionGuard(filepath.Dir(hs.path))
			if err != nil {
				t.Fatal("terminal refusal kept session lease", err)
			}
			unlock()
		})
	}
}

func TestWorkbenchViewerRequiresSignedTimeoutToRepin(t *testing.T) {
	for _, reason := range []string{rendezvous.ByeLocalClose, rendezvous.ByeRevoked, rendezvous.ByeModeMismatch, "forged", "other session", "late timeout", "grant upgrade"} {
		t.Run(reason, func(t *testing.T) {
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
			hello := func(id string) error {
				env, err := rendezvous.SignEnvelope(viewer, host.DeviceID, rendezvous.KindHello, id, 1, 0, rendezvous.VideoHelloPayload{Video: true}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				return route.SendRelay(host.DeviceID, env)
			}
			if err := hello("original"); err != nil {
				t.Fatal(err)
			}
			simAwait(t, ctx, f.signal.out)
			deliver := func(kind, sid string, payload any) {
				t.Helper()
				env, err := rendezvous.SignEnvelope(host, viewer.DeviceID, kind, sid, 1, 0, payload, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if reason == "forged" {
					env.Payload, _ = json.Marshal(rendezvous.ByePayload{Reason: rendezvous.ByeReconnectTimeout})
				}
				f.signal.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: env}
				if sid == "original" {
					simAwait(t, ctx, route.Incoming())
				} else {
					simAwait(t, ctx, f.r.router.host.Incoming())
				}
			}
			timeout := rendezvous.ByePayload{Reason: rendezvous.ByeReconnectTimeout}
			switch reason {
			case "other session":
				deliver(rendezvous.KindBye, "other", timeout)
			case "late timeout":
				deliver(rendezvous.KindBye, "original", rendezvous.ByePayload{Reason: rendezvous.ByeRevoked})
				deliver(rendezvous.KindBye, "original", timeout)
			case "grant upgrade":
				// The host selected view-only. Repeating the original, more
				// powerful request on a new SID must now fail.
				deliver(rendezvous.KindReady, "original", rendezvous.VideoReadyPayload{})
				deliver(rendezvous.KindBye, "original", timeout)
			default:
				deliver(rendezvous.KindBye, "original", rendezvous.ByePayload{Reason: reason})
			}
			if hello("replacement") == nil || len(f.signal.out) != 0 {
				t.Fatal("unauthorized replacement HELLO reached the host")
			}
		})
	}
}

// Real WebRTC loopback and a single workbench pipe. Lose verification of
// the second transport, then either deliver or lose the resulting host BYE.
func TestPairedVideoGraceExpiryReopensWorkbenchSession(t *testing.T) {
	for _, name := range []string{"delivered", "lost", "revoked during teardown"} {
		t.Run(name, func(t *testing.T) {
			drop, revoke := name == "lost", name == "revoked during teardown"
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			f := newWorkbenchFixture(t)
			host, viewer := f.peer, f.r.host.id
			store, _ := pairStores(t, host, viewer)
			ep := loopEndpoint(t)
			var moved atomic.Bool
			notify := make(chan struct{}, 1)
			hostSignal := &workbenchTestSignal{testSignal: newTestSignal()}
			hellos := make(chan rendezvous.Envelope, 8)
			timeouts := make(chan rendezvous.Envelope, 8)
			var lost atomic.Bool
			hostSignal.send = func(_ string, e rendezvous.Envelope) error {
				if e.Kind == rendezvous.KindBye && parseHostVideoEnd(e.Payload) == rendezvous.ByeReconnectTimeout {
					timeouts <- e
					if drop && !lost.Swap(true) {
						return nil
					}
				}
				f.signal.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
				return nil
			}
			f.signal.send = func(_ string, e rendezvous.Envelope) error {
				if e.Kind == rendezvous.KindHello {
					hellos <- e
				}
				if e.Kind == rendezvous.KindVideoPath && e.Epoch == 2 {
					return nil // the replacement path never verified
				}
				hostSignal.in <- rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
				return nil
			}
			f.listen(t, testPipeUser)
			route, release, err := openWorkbenchSignal(ctx, f.dial, host.DeviceID, cancel)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			policy := tempPolicy(t)
			// Exercise both viewer-requested and host-imposed read-only mode.
			if err := policy.set(!drop && !revoke); err != nil {
				t.Fatal(err)
			}
			hostDone, ctrlDone := make(chan error, 1), make(chan error, 1)
			var starts, sinks atomic.Int32
			go func() {
				hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
					Identity: host, Store: store, Client: hostSignal, AllowLoopback: true,
					NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
					DisableAudio: true, Source: "pattern", ControlMode: "desktop", Policy: policy,
					Fixture:        &videoFixture{testRect: &input.Rect{Width: 640, Height: 480}, testDevice: new(inputtest.Memory)},
					ReconnectGrace: 350 * time.Millisecond,
					OnSourceStop: func() {
						if revoke {
							if err := policy.set(true); err != nil {
								t.Error(err)
							}
						}
					},
					RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
						starts.Add(1)
						if err := emit(winmedia.Sample{Data: pairedTestIDR(0x11)}); err != nil {
							return err
						}
						<-ctx.Done()
						return ctx.Err()
					},
				})
			}()
			connected := make(chan uint64, 8)
			samples := make(chan winmedia.Sample, 8)
			go func() {
				ctrlDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
					Identity: viewer, Store: f.r.host.store, PeerID: host.DeviceID, Client: route, AllowLoopback: true,
					NewPeer: loopbackVideoPeerFactory(), DisableAudio: true, ReadOnly: drop,
					SampleEndpoint: func(context.Context) (endpoint, error) {
						if moved.Load() {
							return secondLoopEndpoint(ep), nil
						}
						return ep, nil
					},
					OSNotify: notify, PollInterval: 50 * time.Millisecond, DebounceWindow: 20 * time.Millisecond,
					RetryBackoff: 25 * time.Millisecond, OfferTimeout: 2 * time.Second,
					OnConnected: func(epoch uint64, _ videoPath, mode string) {
						if (mode == "desktop") != revoke {
							t.Errorf("unexpected control mode %q", mode)
						}
						connected <- epoch
					},
					RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
						sinks.Add(1)
						for {
							select {
							case <-ctx.Done():
								return ctx.Err()
							case sample := <-q:
								samples <- sample
							}
						}
					},
				})
			}()
			waitController := sync.OnceValue(func() error { return <-ctrlDone })
			defer func() {
				cancel()
				if err := waitController(); err != nil && !(revoke && err == hostVideoEnd(rendezvous.ByeRevoked)) {
					t.Error(err)
				}
				if err := <-hostDone; err != nil {
					t.Error(err)
				}
			}()
			first := displayAwait(t, ctx, hellos, "first HELLO")
			if displayAwait(t, ctx, connected, "first transport") != 1 || !winmedia.Keyframe(displayAwait(t, ctx, samples, "first IDR").Data) {
				t.Fatal("missing initial verified video")
			}
			if err := policy.set(false); err != nil {
				t.Fatal(err)
			}
			moved.Store(true)
			pulse(notify)
			if revoke {
				err := waitController()
				if err != hostVideoEnd(rendezvous.ByeRevoked) || len(hellos) != 0 || len(timeouts) != 0 {
					t.Fatalf("revoked session was recoverable: %v", err)
				}
				return
			}
			wantTimeouts := 1
			if drop {
				wantTimeouts++
			}
			for range wantTimeouts {
				bye := displayAwait(t, ctx, timeouts, "authenticated timeout")
				if bye.SessionID != first.SessionID || rendezvous.VerifyEnvelope(bye, host.Public, host.DeviceID, viewer.DeviceID, time.Now()) != nil {
					t.Fatal("wrong session or signature on timeout")
				}
			}
			fresh := displayAwait(t, ctx, hellos, "replacement HELLO")
			var hello rendezvous.VideoHelloPayload
			if fresh.SessionID == first.SessionID || json.Unmarshal(fresh.Payload, &hello) != nil || !hello.ReadOnly {
				t.Fatal("reused a closed session or upgraded permissions")
			}
			if displayAwait(t, ctx, connected, "reconnected transport") < 3 || !winmedia.Keyframe(displayAwait(t, ctx, samples, "recovered IDR").Data) {
				t.Fatal("missing replacement video")
			}
			if starts.Load() != 2 || sinks.Load() != 1 {
				t.Fatalf("source starts=%d viewer starts=%d", starts.Load(), sinks.Load())
			}
		})
	}
}

func TestPairedVideoWorkbenchRecovery(t *testing.T) {
	for _, scenario := range []string{"address gap", "restart viewer read-only", "restart host read-only", "restart control", "restart control withdrawn"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			f := newWorkbenchFixture(t)
			host, viewer := f.peer, f.r.host.id
			store, _ := pairStores(t, host, viewer)
			policy := tempPolicy(t)
			ep := loopEndpoint(t)
			notify := make(chan struct{}, 1)
			var moved, offline atomic.Bool
			var timeouts atomic.Int32
			hc := &workbenchTestSignal{testSignal: newTestSignal()}
			hellos, offers := make(chan rendezvous.Envelope, 8), make(chan rendezvous.Envelope, 16)
			hc.send = func(_ string, e rendezvous.Envelope) error {
				if e.Kind == rendezvous.KindHostStatus || e.Kind == rendezvous.KindBye && parseHostVideoEnd(e.Payload) == rendezvous.ByeLocalClose {
					return nil // simulate an abrupt process exit
				}
				if e.Kind == rendezvous.KindStale {
					offline.Store(false) // sampleable again, with the address notification still withheld
				}
				if e.Kind == rendezvous.KindBye && parseHostVideoEnd(e.Payload) == rendezvous.ByeReconnectTimeout &&
					timeouts.Add(1) == 1 && scenario == "restart control" {
					return nil // require the restarted host to repeat a lost timeout
				}
				f.signal.in <- rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
				return nil
			}
			f.signal.send = func(_ string, e rendezvous.Envelope) error {
				switch e.Kind {
				case rendezvous.KindHello:
					hellos <- e
				case rendezvous.KindOffer:
					offers <- e
				}
				hc.in <- rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
				return nil
			}
			f.listen(t, testPipeUser)
			route, release, err := openWorkbenchSignal(ctx, f.dial, host.DeviceID, cancel)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			verified := make(chan uint64, 4)
			changes := make(chan endpoint, 1)
			var networkChanged <-chan struct{}
			startHost := func(readOnly bool) func() {
				t.Helper()
				if err := policy.set(readOnly); err != nil {
					t.Fatal(err)
				}
				d := newHostDaemon(host, store, hc)
				d.changes = changes
				networkChanged = d.networkChanged
				d.probeDesktop = func() string { return hostOrdinaryDesktop }
				d.lanIP = testPrivateAddr(host, viewer).String()
				hctx, stop := context.WithCancel(ctx)
				display, _ := fakeMonitor(filepath.Dir(store.path))
				share, _, _ := loopSharing(t)
				go d.Run(hctx, PairedVideoHostConfig{
					Policy: policy, ControlMode: "desktop", Source: "desktop", Display: display, Sharing: share,
					// Keep reconnects on the simulated monitor even when Windows reports no outputs.
					superScreen:   &fakeSuperScreen{},
					AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(),
					SampleEndpoint: func(context.Context) (endpoint, error) {
						if offline.Load() {
							return endpoint{}, errors.New("adapter down")
						}
						return ep, nil
					},
					Fixture:     &videoFixture{testRect: &input.Rect{Width: 640, Height: 480}, testDevice: new(inputtest.Memory)},
					OnVerified:  func(epoch uint64, _ string, _ videoPath) { verified <- epoch },
					AudioPolicy: newTestHostAudioPolicy(),
					AudioCapture: func(ctx context.Context, _ winaudio.LogFunc, _ func([]float32, bool) error) error {
						<-ctx.Done()
						return ctx.Err()
					},
					RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
						if err := emit(winmedia.Sample{Data: pairedTestIDR(0x11)}); err != nil {
							return err
						}
						<-ctx.Done()
						return ctx.Err()
					},
				})
				return func() { stop(); <-d.done }
			}
			stop := startHost(scenario == "restart host read-only")
			defer func() { stop() }()
			share, _, _ := loopSharing(t)
			done := make(chan error, 1)
			connected := make(chan string, 4)
			var sinks atomic.Int32
			go func() {
				done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
					Identity: viewer, Store: f.r.host.store, Client: route, PeerID: host.DeviceID,
					ReadOnly: scenario == "restart viewer read-only", Sharing: share,
					AudioRender: func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
						return new(winaudio.RenderSink), nil
					},
					AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(),
					SampleEndpoint: func(context.Context) (endpoint, error) {
						local := ep
						if moved.Load() {
							local.Index++
						}
						return local, nil
					},
					OSNotify: notify, PollInterval: 30 * time.Millisecond, DebounceWindow: 15 * time.Millisecond,
					RetryBackoff: 25 * time.Millisecond, OfferTimeout: time.Second,
					OnConnected: func(_ uint64, _ videoPath, mode string) { connected <- mode },
					RunSink: func(ctx context.Context, _ bool, _ <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
						sinks.Add(1)
						<-ctx.Done()
						return ctx.Err()
					},
				})
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			first := simAwait(t, ctx, hellos)
			initial := simAwait(t, ctx, offers)
			control := scenario != "restart viewer read-only" && scenario != "restart host read-only"
			if (simAwait(t, ctx, connected) == "desktop") != control || simAwait(t, ctx, verified) != initial.Epoch {
				t.Fatal("unexpected original grant")
			}
			if scenario == "address gap" {
				offline.Store(true)
				changes <- endpoint{}
				simAwait(t, ctx, networkChanged)
			} else {
				stop()
				stop = startHost(scenario == "restart control withdrawn")
			}
			moved.Store(true)
			pulse(notify)
			retry := simAwait(t, ctx, offers)
			if retry.SessionID != first.SessionID || retry.Epoch <= initial.Epoch {
				t.Fatal("lost original reservation before restart was detected")
			}
			if scenario == "address gap" {
				next := simAwait(t, ctx, offers)
				if next.SessionID != first.SessionID || next.Epoch <= retry.Epoch || simAwait(t, ctx, connected) != "desktop" ||
					simAwait(t, ctx, verified) != next.Epoch || len(hellos) != 0 || sinks.Load() != 1 || timeouts.Load() != 0 {
					t.Fatal("adapter retry lost the original viewer or reservation")
				}
				return
			}
			var fresh rendezvous.Envelope
			select {
			case fresh = <-hellos:
			case <-connected:
				t.Fatal("reconnected without HELLO")
			case <-ctx.Done():
				t.Fatal("host did not request renegotiation")
			}
			var hello rendezvous.VideoHelloPayload
			if fresh.SessionID == first.SessionID || json.Unmarshal(fresh.Payload, &hello) != nil ||
				hello.ReadOnly == control || hello.Display != control || hello.Clipboard != control || hello.FileTransfer != control || !hello.Audio {
				t.Fatal("replacement HELLO exceeded or lost original capabilities")
			}
			canControl := scenario == "restart control"
			if canControl && timeouts.Load() < 2 {
				t.Fatal("lost restart timeout was not repeated")
			}
			if mode := simAwait(t, ctx, connected); (mode == "desktop") != canControl || sinks.Load() != 1 {
				t.Fatalf("replacement mode=%q sink starts=%d", mode, sinks.Load())
			}
			// ICE loss and the endpoint notification can both start attempts.
			// Inspect the offer for the transport that actually verified.
			epoch := simAwait(t, ctx, verified)
			final := simAwait(t, ctx, offers)
			for final.Epoch < epoch {
				final = simAwait(t, ctx, offers)
			}
			var sdp rendezvous.SDPPayload
			if final.SessionID != fresh.SessionID || final.Epoch != epoch || final.Epoch <= retry.Epoch || json.Unmarshal(final.Payload, &sdp) != nil ||
				!sdp.Caps["audio"] || sdp.Caps["display"] != canControl || sdp.Caps["clipboard"] != canControl ||
				sdp.Caps["file_transfer"] != canControl || strings.Contains(sdp.SDP, "m=application ") != canControl {
				t.Fatalf("unexpected replacement epoch=%d caps=%v", final.Epoch, sdp.Caps)
			}
		})
	}
}

func TestPairedVideoFirstRTPRecoveryAndSilentDecoderPLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc, vc := newTestSignal(), newTestSignal()
	hc.out, vc.out = vc.in, hc.in
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	type source struct {
		force *atomic.Bool
		emit  func(winmedia.Sample) error
	}
	sources := make(chan source, 4)
	connected := make(chan uint64, 4)
	verified := make(chan uint64, 4)
	ended := make(chan string, 4)
	request := make(chan func(), 1)
	samples := make(chan winmedia.Sample, 4)
	hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
	policy := tempPolicy(t)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
			Identity: host, Store: hs, Client: hc, AllowLoopback: true, DisableAudio: true,
			SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(),
			Source: "pattern", Fixture: &videoFixture{}, Policy: policy,
			OnVerified: func(epoch uint64, _ string, _ videoPath) { verified <- epoch },
			RunSource: func(ctx context.Context, _ string, force *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
				force.Store(false) // ignore the initial host-side request
				sources <- source{force, emit}
				<-ctx.Done()
				return ctx.Err()
			},
		})
	}()
	go func() {
		viewerDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true,
			SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), DisableAudio: true,
			OnConnected: func(epoch uint64, _ videoPath, _ string) { connected <- epoch },
			OnTearDown:  func(reason string) { ended <- reason },
			RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
				request <- ctl.RequestKey
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case s := <-q:
						samples <- s
					}
				}
			},
		})
	}()
	defer func() {
		cancel()
		if err := <-viewerDone; err != nil {
			t.Error(err)
		}
		if err := <-hostDone; err != nil {
			t.Error(err)
		}
	}()
	if simAwait(t, ctx, connected) != 1 || simAwait(t, ctx, verified) != 1 {
		t.Fatal("missing initial epoch")
	}
	src := simAwait(t, ctx, sources)
	// No OnTrack, no ReadRTP and no decoder activity. The watchdog must
	// still deliver repeated PLI to the negotiated video SSRC.
	for range 2 {
		sharingWait(t, "pre-RTP PLI", func() bool { return src.force.Swap(false) })
	}
	if reason := simAwait(t, ctx, ended); reason != "video_recovery_timeout" {
		t.Fatalf("silent epoch ended with %q", reason)
	}
	if simAwait(t, ctx, connected) != 2 || simAwait(t, ctx, verified) != 2 {
		t.Fatal("no replacement epoch")
	}
	if err := src.emit(winmedia.Sample{Data: pairedTestIDR(0x11)}); err != nil {
		t.Fatal(err)
	}
	if !winmedia.Keyframe(simAwait(t, ctx, samples).Data) {
		t.Fatal("replacement IDR lost")
	}
	src.force.Store(false)
	simAwait(t, ctx, request)()
	sharingWait(t, "decoder PLI without more RTP", func() bool { return src.force.Load() })
}

func TestRetiredTrackAfterJoin(t *testing.T) {
	for _, tc := range []struct {
		name string
		next *videoTrack
	}{{"retired", nil}, {"replacement", new(videoTrack)}} {
		t.Run(tc.name, func(t *testing.T) {
			var active atomic.Pointer[videoTrack]
			tornDown, published, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
			e := &activeVideoHostEpoch{
				track: new(videoTrack), activeTrack: &active, done: make(chan struct{}),
				cancel: func() {}, closePeer: func() {},
				onTearDown: func(string) { close(tornDown) },
			}
			go func() {
				defer close(e.done)
				<-tornDown // eager CAS has already missed this publication
				active.Store(e.track)
				close(published)
				<-finish
				e.TearDown("worker_exit")
			}()
			joined := make(chan struct{})
			go func() {
				e.clearActiveEpoch("host_exit")
				close(joined)
			}()
			<-published
			if tc.next != nil {
				active.Store(tc.next)
			}
			close(finish)
			<-joined
			s := asyncVideoSender{active: &active, wake: make(chan struct{}, 1)}
			if err := s.enqueue(winmedia.Sample{Data: pairedTestIDR(1)}); err != nil {
				t.Fatal(err)
			}
			if active.Load() != tc.next || tc.next == nil && len(s.queue) != 0 ||
				tc.next != nil && (len(s.queue) != 1 || s.queue[0].track != tc.next) {
				t.Fatalf("after join: active=%p want=%p queued=%d", active.Load(), tc.next, len(s.queue))
			}
		})
	}
}

func TestAsyncVideoSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var active atomic.Pointer[videoTrack]
		var force atomic.Bool
		first, next := new(videoTrack), new(videoTrack)
		active.Store(first)
		s := asyncVideoSender{active: &active, forceKey: &force, wake: make(chan struct{}, 1)}
		release := make(chan struct{}, 1)
		var stamps []uint32
		var logs []string
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.run(ctx, func(track *videoTrack, sample winmedia.Sample) error {
				stamps = append(stamps, sample.Stamp)
				if sample.Data[len(sample.Data)-1] != byte(sample.Stamp) {
					t.Error("queued sample aliased the encoder buffer")
				}
				if sample.Stamp == 1 || sample.Stamp == 8 || sample.Stamp == 12 {
					select {
					case <-ctx.Done():
					case <-release:
					}
				}
				if sample.Stamp == 8 {
					return errors.New("test write failed")
				}
				if sample.Stamp >= 10 && track != next {
					t.Error("wrong epoch")
				}
				return nil
			}, func(line string) { logs = append(logs, line) })
		}()
		put := func(stamp byte, key bool) {
			data := []byte{0, 0, 1, 0x41, stamp}
			if key {
				data = pairedTestIDR(stamp)
			}
			_ = s.enqueue(winmedia.Sample{Data: data, Stamp: uint32(stamp)})
			data[len(data)-1] = 0xff
		}
		put(1, true)
		synctest.Wait()
		put(2, true)
		put(3, false)
		put(4, false)
		put(5, false)
		if s.queueDrops.Load() != 3 || !force.Swap(false) {
			t.Fatal("missing overflow recovery")
		}
		// The intact prefix survives. P4 and P5 cannot follow the lost P3.
		put(6, true)
		put(7, false)
		release <- struct{}{}
		synctest.Wait()
		if !reflect.DeepEqual(stamps, []uint32{1, 2, 6, 7}) {
			t.Fatal(stamps)
		}
		put(8, false)
		synctest.Wait()
		put(9, false)
		active.Store(nil)
		put(9, true)
		active.Store(next)
		put(10, true)
		release <- struct{}{}
		synctest.Wait()
		// A late failure on the first track must not invalidate the new one.
		put(11, false)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if force.Load() || len(logs) != 1 || !strings.Contains(logs[0], "queueDrops=3 writeErrors=1") {
			t.Fatal(logs, force.Load())
		}
		put(12, false)
		synctest.Wait()
		put(13, false)
		cancel()
		<-done
		if !reflect.DeepEqual(stamps, []uint32{1, 2, 6, 7, 8, 10, 11, 12}) {
			t.Fatal(stamps)
		}
	})
}

// End-to-end Phase 2 loopback test:
//  1. Paired WSS video + P2A control ("sim") connects over direct UDP4 host/host.
//  2. Decodes real Media Foundation H.264 frames + SEI receipts, injects held key & mouse button.
//  3. Simulates controller physical IP change (127.0.0.1 -> 127.0.0.2) WHILE inputs are held:
//     - Host releases held controls fail-closed (ReleaseAll) BEFORE Epoch 2.
//     - Host SourceWithControl stays alive (sourceStarts == 1; never re-picks display).
//     - Epoch 2 reconnects automatically, resumes advancing H.264 frames, auto-resyncs focus, and accepts input.
//  4. Unpaired impostor is silently dropped without disturbing Epoch 2.
//  5. Viewer-first close sends BYE(local_close), releases held controls, and Host exits cleanly (nil).
func TestPairedVideoControlIPChangeReconnectAndFailClosedRelease(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-p2-1")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	attackerID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)

	baseEP := loopEndpoint(t)
	ctrlEP1 := baseEP
	ctrlEP2 := secondLoopEndpoint(baseEP)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctrlCtx, ctrlCancel := context.WithCancel(ctx)
	defer ctrlCancel()

	hostCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-1", Identity: hostID})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-1", Identity: ctrlID})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlCli.Close()
	attackerCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-1", Identity: attackerID})
	if err != nil {
		t.Fatal(err)
	}
	defer attackerCli.Close()

	var epMu sync.Mutex
	curCtrlEP := ctrlEP1
	sampleCtrl := func(context.Context) (endpoint, error) {
		epMu.Lock()
		defer epMu.Unlock()
		return curCtrlEP, nil
	}
	osNotify := make(chan struct{}, 8)

	dev := new(inputtest.Memory)
	rect := input.Rect{X: 160, Y: 0, Width: 960, Height: 720}
	policy := tempPolicy(t)

	cursor := new(fakeCursor)
	text := &input.CursorShape{Kind: input.CursorSystem, System: input.IBeam}
	cursor.value.Store(text)
	var showFrames atomic.Bool
	sampled := make(chan struct{}, 1)
	var sourceStarts atomic.Int32
	var lastCounter atomic.Uint32
	hostRejected := make(chan string, 16)
	ctrlConnected := make(chan uint64, 8)
	viewerInReady := make(chan *pairedViewerInput, 1)
	var epPhase atomic.Uint64
	receipt1 := make(chan struct{}, 16)
	receipt2 := make(chan struct{}, 16)
	edges := make(chan error, 32)

	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{DisableAudio: true,
			Identity:        hostID,
			Store:           hostStore,
			Client:          hostCli,
			SampleEndpoint:  func(context.Context) (endpoint, error) { return baseEP, nil },
			NewPeer:         loopbackVideoPeerFactory(),
			Source:          "pattern",
			ControlMode:     "sim",
			Policy:          policy,
			AllowLoopback:   true,
			ExitOnPeerClose: true,
			PolicyPoll:      100 * time.Millisecond,
			Out:             io.Discard,
			OnVerified:      func(ep uint64, _ string, _ videoPath) { epPhase.Store(ep) },
			OnSourceStart:   func() { sourceStarts.Add(1) },
			OnRejected: func(reason string) {
				select {
				case hostRejected <- reason:
				default:
				}
			},
			Fixture: &videoFixture{
				testRect:   &rect,
				testDevice: dev,
				cursor:     cursor,
				observed: func(kind byte, err error) {
					switch kind {
					case inputwire.MsgPresented:
						if err == nil {
							ch := receipt1
							if epPhase.Load() >= 2 {
								ch = receipt2
							}
							select {
							case ch <- struct{}{}:
							default:
							}
						}
					case inputwire.MsgInput:
						edges <- err
					}
				},
			},
		})
	}()

	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedVideoController(ctrlCtx, PairedVideoControllerConfig{
			Identity:       ctrlID,
			Store:          ctrlStore,
			PeerID:         hostID.DeviceID,
			Client:         ctrlCli,
			SampleEndpoint: sampleCtrl,
			OSNotify:       osNotify,
			NewPeer:        loopbackVideoPeerFactory(),
			Visible:        false,
			AllowLoopback:  true,
			DebounceWindow: 60 * time.Millisecond,
			PollInterval:   100 * time.Millisecond,
			RetryBackoff:   100 * time.Millisecond,
			Out:            io.Discard,
			OnConnected:    func(ep uint64, _ videoPath, _ string) { ctrlConnected <- ep },
			OnViewerInput:  func(v *pairedViewerInput) { viewerInReady <- v },
			Fixture: &videoFixture{
				shown: func(raw []byte, _ bool, _ winmedia.FrameTag, tagged bool) bool {
					if tagged && !showFrames.Load() {
						select {
						case sampled <- struct{}{}:
						default:
						}
						return false
					}
					if c, ok := winmedia.ReadCounter(raw); ok {
						lastCounter.Store(c)
						return true
					}
					return false
				},
			},
		})
	}()

	// Wait for Epoch 1 connection & viewer input router.
	ep1 := simAwait(t, ctx, ctrlConnected)
	if ep1 != 1 {
		t.Fatalf("expected epoch 1, got %d", ep1)
	}
	vi := simAwait(t, ctx, viewerInReady)
	if err := vi.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	simAwait(t, ctx, sampled)
	if v := vi.cursorView(); v.Owner != 0 {
		t.Fatal("activated before presentation", v)
	}
	showFrames.Store(true)
	simAwait(t, ctx, receipt1)
	waitCursor := func(want *input.CursorShape) input.CursorView {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			v := vi.cursorView()
			if v.Owner == input.CursorSeparate && reflect.DeepEqual(v.Shape, want) {
				return v
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("cursor did not reach %+v; snapshot=%+v", want, vi.cursorView())
		return input.CursorView{}
	}
	firstCursor := waitCursor(text)
	custom := &input.CursorShape{Kind: input.CursorRGBA, Width: 2, Height: 1, HotX: 1, RGBA: []byte{2, 3, 4, 255, 7, 8, 9, 121}}
	cursor.value.Store(custom)
	waitCursor(custom)
	hidden := &input.CursorShape{}
	cursor.value.Store(hidden)
	waitCursor(hidden)

	// Hold a key and left mouse button in Epoch 1.
	key := input.Event{Kind: input.Key, Code: 0x2a, Down: true}
	btn := input.Event{Kind: input.Button, Code: 1, Down: true, X: 300, Y: 360}
	_ = vi.event(winmedia.ViewerEvent{Event: key})
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatalf("epoch 1 key down failed: %v", err)
	}
	_ = vi.event(winmedia.ViewerEvent{Event: btn})
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatalf("epoch 1 button down failed: %v", err)
	}
	beforeSwitch := dev.State()
	if !beforeSwitch.Keys[key.Code] || !beforeSwitch.Buttons[1] {
		t.Fatalf("expected held key+button before IP switch, got %+v", beforeSwitch)
	}
	counterBefore := lastCounter.Load()
	cursor.value.Store(nil)

	// Simulate Controller physical IP change while key & button are held!
	epMu.Lock()
	curCtrlEP = ctrlEP2
	epMu.Unlock()
	osNotify <- struct{}{}

	// Wait for automatic Epoch 2 reconnect.
	ep2 := simAwait(t, ctx, ctrlConnected)
	if ep2 <= ep1 {
		t.Fatalf("expected reconnect epoch > %d, got %d", ep1, ep2)
	}
	// Verify Host kept SourceWithControl alive (never re-created / re-picked!).
	if got := sourceStarts.Load(); got != 1 {
		t.Fatalf("host source restarted across reconnect: starts=%d want=1", got)
	}
	// Verify Epoch 1 held controls were released fail-closed BEFORE Epoch 2 input.
	afterSwitch := dev.State()
	if !afterSwitch.Neutral() || afterSwitch.Releases <= beforeSwitch.Releases {
		t.Fatalf("expected fail-closed release across reconnect: before=%+v after=%+v", beforeSwitch, afterSwitch)
	}
	// Wait for fresh Epoch 2 receipt (auto-resynced focus!) & advancing H.264 frames.
	simAwait(t, ctx, receipt2)
	// A new separate-cursor policy must discard the old hidden shape. Until
	// sampling succeeds, the renderer maps the absent shape to the system Arrow.
	if v := waitCursor(nil); v.Epoch <= firstCursor.Epoch || v.Seq != 0 {
		t.Fatalf("unavailable cursor after reconnect: %+v", v)
	}
	cursor.value.Store(hidden)
	if v := waitCursor(hidden); v.Epoch <= firstCursor.Epoch || v.Seq != 1 {
		t.Fatal("missing fresh reconnect snapshot", v)
	}
	deadline := time.Now().Add(4 * time.Second)
	for lastCounter.Load() <= counterBefore && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if lastCounter.Load() <= counterBefore {
		t.Fatalf("decoded H.264 counter did not advance after reconnect: before=%d after=%d", counterBefore, lastCounter.Load())
	}

	// Inject new input in Epoch 2 (focus stayed true automatically!).
	_ = vi.event(winmedia.ViewerEvent{Event: key})
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatalf("epoch 2 key down failed after reconnect: %v", err)
	}
	if !dev.State().Keys[key.Code] {
		t.Fatal("expected key held in epoch 2")
	}

	// Unpaired impostor attempts HELLO + OFFER; Host must silently drop without disturbing Epoch 2.
	if err := attackerCli.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	impHello, _ := rendezvous.SignEnvelope(attackerID, hostID.DeviceID, rendezvous.KindHello, "imp-sess", 1, 0, rendezvous.VideoHelloPayload{Video: true}, time.Now())
	_ = attackerCli.SendRelay(hostID.DeviceID, impHello)
	if reason := simAwait(t, ctx, hostRejected); reason != "peer_not_allowed" {
		t.Fatalf("expected peer_not_allowed for impostor, got %q", reason)
	}

	// Viewer-first close: cancel controller -> sends BYE(local_close) -> Host releases held key & exits cleanly (nil).
	beforeClose := dev.State()
	ctrlCancel()
	if err := simAwait(t, ctx, ctrlDone); err != nil {
		t.Fatalf("controller clean close returned error: %v", err)
	}
	if err := simAwait(t, ctx, hostDone); err != nil {
		t.Fatalf("host failed on viewer-first clean close: %v", err)
	}
	finalState := dev.State()
	if !finalState.Neutral() || finalState.Releases <= beforeClose.Releases {
		t.Fatalf("expected fail-closed release on viewer-first close: before=%+v final=%+v", beforeClose, finalState)
	}
}

// Verify live `peers --revoke` on Host immediately releases held desktop SendInput keys,
// stops capture, sends BYE(revoked), and forces Controller to exit without reconnecting.
func TestPairedVideoPeerRevocationFailClosed(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-p2-2")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)
	ep := loopEndpoint(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	hostCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-2", Identity: hostID})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-2", Identity: ctrlID})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlCli.Close()

	records := make(chan []wininput.Action, 8)
	dev := wininput.NewSendInputWithSubmit(func(a []wininput.Action) error { records <- a; return nil })
	rect := input.Rect{Width: 1280, Height: 720}
	policy := tempPolicy(t)
	viewerInReady := make(chan *pairedViewerInput, 1)
	receipt := make(chan struct{}, 8)

	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{DisableAudio: true,
			Identity:       hostID,
			Store:          hostStore,
			Client:         hostCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:        loopbackVideoPeerFactory(),
			Source:         "pattern",
			ControlMode:    "desktop",
			Policy:         policy,
			AllowLoopback:  true,
			PolicyPoll:     80 * time.Millisecond,
			Out:            io.Discard,
			Fixture: &videoFixture{
				testRect:   &rect,
				testDevice: dev,
				observed: func(k byte, e error) {
					if k == inputwire.MsgPresented && e == nil {
						select {
						case receipt <- struct{}{}:
						default:
						}
					}
				},
			},
		})
	}()

	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity:       ctrlID,
			Store:          ctrlStore,
			PeerID:         hostID.DeviceID,
			Client:         ctrlCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
			NewPeer:        loopbackVideoPeerFactory(),
			Visible:        false,
			AllowLoopback:  true,
			RetryBackoff:   100 * time.Millisecond,
			Out:            io.Discard,
			OnViewerInput:  func(v *pairedViewerInput) { viewerInReady <- v },
			Fixture: &videoFixture{
				shown: func(b []byte, _ bool, _ winmedia.FrameTag, _ bool) bool {
					_, ok := winmedia.ReadCounter(b)
					return ok
				},
			},
		})
	}()

	vi := simAwait(t, ctx, viewerInReady)
	_ = vi.event(winmedia.ViewerEvent{Focused: true})
	simAwait(t, ctx, receipt)

	// Hold Right Ctrl (0xe4).
	_ = vi.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 0xe4, Down: true}})
	down := simAwait(t, ctx, records)
	if len(down) != 1 || down[0] != (wininput.Action{Type: 1, Scan: 0x1d, Flags: 9}) {
		t.Fatalf("unexpected key-down action: %+v", down)
	}

	// Revoke controller device in Host PeerStore (same as `landremote peers --revoke`).
	if _, err := hostStore.SetRevoked(ctrlID.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}

	// Host must release Right Ctrl fail-closed immediately.
	up := simAwait(t, ctx, records)
	if len(up) != 1 || up[0] != (wininput.Action{Type: 1, Scan: 0x1d, Flags: 11}) {
		t.Fatalf("expected fail-closed Right Ctrl release on peer revoke, got %+v", up)
	}

	// Controller must terminate fail-closed without auto-reconnecting.
	ctrlErr := simAwait(t, ctx, ctrlDone)
	if ctrlErr == nil || !strings.Contains(ctrlErr.Error(), "revoked") || !strings.Contains(ctrlErr.Error(), "auto-reconnect disabled") {
		t.Fatalf("expected controller terminal revoked error, got: %v", ctrlErr)
	}

	cancel()
	<-hostDone
}

// Verify Host local control-only revocation (sharing window "Revoke control" button)
// releases held controls immediately, keeps video streaming read-only, AND remains
// permanently read-only even after a subsequent IP-change reconnect!
func TestPairedVideoLocalControlRevokeContinuesReadOnlyAcrossReconnect(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-p2-3")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)

	baseEP := loopEndpoint(t)
	ctrlEP2 := secondLoopEndpoint(baseEP)
	var epMu sync.Mutex
	curCtrlEP := baseEP
	osNotify := make(chan struct{}, 4)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	hostCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-3", Identity: hostID})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-3", Identity: ctrlID})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlCli.Close()

	dev := new(inputtest.Memory)
	rect := input.Rect{Width: 1280, Height: 720}
	policy := tempPolicy(t)

	hostInReady := make(chan *pairedHostInput, 1)
	viewerInReady := make(chan *pairedViewerInput, 1)
	ctrlConnected := make(chan uint64, 4)
	receipt := make(chan struct{}, 8)
	edges := make(chan error, 16)
	var lastCounter atomic.Uint32

	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{DisableAudio: true,
			Identity:       hostID,
			Store:          hostStore,
			Client:         hostCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { return baseEP, nil },
			NewPeer:        loopbackVideoPeerFactory(),
			Source:         "pattern",
			ControlMode:    "sim",
			Policy:         policy,
			AllowLoopback:  true,
			Out:            io.Discard,
			OnHostInput:    func(h *pairedHostInput) { hostInReady <- h },
			Fixture: &videoFixture{
				testRect:   &rect,
				testDevice: dev,
				observed: func(k byte, e error) {
					if k == inputwire.MsgPresented && e == nil {
						select {
						case receipt <- struct{}{}:
						default:
						}
					} else if k == inputwire.MsgInput {
						edges <- e
					}
				},
			},
		})
	}()

	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity:       ctrlID,
			Store:          ctrlStore,
			PeerID:         hostID.DeviceID,
			Client:         ctrlCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { epMu.Lock(); defer epMu.Unlock(); return curCtrlEP, nil },
			OSNotify:       osNotify,
			NewPeer:        loopbackVideoPeerFactory(),
			Visible:        false,
			AllowLoopback:  true,
			DebounceWindow: 60 * time.Millisecond,
			PollInterval:   100 * time.Millisecond,
			RetryBackoff:   100 * time.Millisecond,
			Out:            io.Discard,
			OnConnected:    func(ep uint64, _ videoPath, _ string) { ctrlConnected <- ep },
			OnViewerInput:  func(v *pairedViewerInput) { viewerInReady <- v },
			Fixture: &videoFixture{
				shown: func(b []byte, _ bool, _ winmedia.FrameTag, _ bool) bool {
					if c, ok := winmedia.ReadCounter(b); ok {
						lastCounter.Store(c)
						return true
					}
					return false
				},
			},
		})
	}()

	simAwait(t, ctx, ctrlConnected)
	hi := simAwait(t, ctx, hostInReady)
	vi := simAwait(t, ctx, viewerInReady)
	_ = vi.event(winmedia.ViewerEvent{Focused: true})
	simAwait(t, ctx, receipt)
	if !hi.inputActivity().IsZero() {
		t.Fatal("focus or receipt counted as desktop input")
	}

	key := input.Event{Kind: input.Key, Code: 0x04, Down: true}
	_ = vi.event(winmedia.ViewerEvent{Event: key})
	if err := simAwait(t, ctx, edges); err != nil {
		t.Fatal(err)
	}
	if hi.inputActivity().IsZero() {
		t.Fatal("successful key injection did not advance capture activity")
	}
	beforeRevoke := dev.State()
	if !beforeRevoke.Keys[key.Code] {
		t.Fatal("expected key held before localRevoke")
	}

	// Click "Revoke control" on Host sharing window.
	if err := hi.localRevoke(); err != nil {
		t.Fatal(err)
	}
	if !dev.State().Neutral() || dev.State().Releases != beforeRevoke.Releases+1 {
		t.Fatalf("expected immediate fail-closed release on localRevoke: %+v", dev.State())
	}

	// Trigger IP change reconnect to Epoch 2; video must resume while control STAYS revoked!
	cBefore := lastCounter.Load()
	epMu.Lock()
	curCtrlEP = ctrlEP2
	epMu.Unlock()
	osNotify <- struct{}{}

	ep2 := simAwait(t, ctx, ctrlConnected)
	if ep2 < 2 {
		t.Fatalf("expected epoch >= 2, got %d", ep2)
	}
	deadline := time.Now().Add(4 * time.Second)
	for lastCounter.Load() <= cBefore && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if lastCounter.Load() <= cBefore {
		t.Fatal("video did not continue after localRevoke + IP-change reconnect")
	}
	// Verify Host never re-granted control on Epoch 2 (issue returns false, input stays neutral).
	if _, ok := hi.issue(); ok {
		t.Fatal("host issued frame tag after local control revocation on reconnect epoch")
	}
	beforeTry := dev.State()
	_ = vi.event(winmedia.ViewerEvent{Event: key})
	time.Sleep(100 * time.Millisecond)
	if dev.State() != beforeTry {
		t.Fatalf("control was accepted on epoch 2 after local revocation: %+v", dev.State())
	}

	cancel()
	<-ctrlDone
	<-hostDone
}

// Verify read-only paired video refuses SCTP and seamlessly reconnects on IP change.
func TestPairedVideoReadOnlyRefusesSCTPAndReconnects(t *testing.T) {
	wsURL, pin, _, stopSrv := startLocalRendezvous(t, "tok-p2-4")
	defer stopSrv()

	hostID, _ := rendezvous.NewEphemeralIdentity()
	ctrlID, _ := rendezvous.NewEphemeralIdentity()
	hostStore, ctrlStore := pairStores(t, hostID, ctrlID)

	baseEP := loopEndpoint(t)
	ctrlEP2 := secondLoopEndpoint(baseEP)
	var epMu sync.Mutex
	curCtrlEP := baseEP
	osNotify := make(chan struct{}, 4)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	hostCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-4", Identity: hostID})
	if err != nil {
		t.Fatal(err)
	}
	defer hostCli.Close()
	ctrlCli, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: wsURL, CertPin: pin, Token: "tok-p2-4", Identity: ctrlID})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlCli.Close()

	ctrlConnected := make(chan uint64, 4)
	var readOnlyPeer atomic.Pointer[webrtc.PeerConnection]
	hostRejected := make(chan string, 8)
	var lastCounter atomic.Uint32

	hostDone := make(chan error, 1)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{DisableAudio: true,
			Identity:       hostID,
			Store:          hostStore,
			Client:         hostCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { return baseEP, nil },
			NewPeer:        loopbackVideoPeerFactory(),
			Source:         "pattern",
			ControlMode:    "",
			Sharing:        &sharingBackend{},
			Fixture:        &videoFixture{}, // synthetic source in a headless logon
			AllowLoopback:  true,
			Out:            io.Discard,
			OnRejected: func(r string) {
				select {
				case hostRejected <- r:
				default:
				}
			},
		})
	}()

	ctrlDone := make(chan error, 1)
	go func() {
		ctrlDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity:       ctrlID,
			Store:          ctrlStore,
			PeerID:         hostID.DeviceID,
			Client:         ctrlCli,
			SampleEndpoint: func(context.Context) (endpoint, error) { epMu.Lock(); defer epMu.Unlock(); return curCtrlEP, nil },
			OSNotify:       osNotify,
			NewPeer:        loopbackVideoPeerFactory(),
			Visible:        false,
			AllowLoopback:  true,
			DebounceWindow: 60 * time.Millisecond,
			PollInterval:   100 * time.Millisecond,
			RetryBackoff:   100 * time.Millisecond,
			Out:            io.Discard,
			Sharing:        &sharingBackend{}, OnEpochPeer: func(_ uint64, p *webrtc.PeerConnection) { readOnlyPeer.Store(p) },
			OnConnected: func(ep uint64, _ videoPath, mode string) {
				pc := readOnlyPeer.Load()
				if pc == nil || pc.LocalDescription() == nil || strings.Contains(pc.LocalDescription().SDP, "m=application") {
					t.Error("read-only epoch negotiated a data channel")
				}
				if mode != "" {
					t.Errorf("expected read-only mode, got %q", mode)
				}
				ctrlConnected <- ep
			},
			Fixture: &videoFixture{
				shown: func(b []byte, _ bool, _ winmedia.FrameTag, _ bool) bool {
					if c, ok := winmedia.ReadCounter(b); ok {
						lastCounter.Store(c)
						return true
					}
					return false
				},
			},
		})
	}()

	simAwait(t, ctx, ctrlConnected)
	deadline := time.Now().Add(4 * time.Second)
	for lastCounter.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if lastCounter.Load() == 0 {
		t.Fatal("read-only epoch 1 decoded no counter frames")
	}

	// Send a rogue SCTP offer on a separate session; read-only Host must reject it.
	rogueSDP := "v=0\r\na=fingerprint:sha-256 00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=candidate:1 1 udp 2122260223 127.0.0.1 50000 typ host\r\n"
	rogueEnv, _ := rendezvous.SignEnvelope(ctrlID, hostID.DeviceID, rendezvous.KindOffer, "rogue-sctp-sess", 1, 1, rendezvous.SDPPayload{SDP: rogueSDP, ControlMode: ""}, time.Now())
	_ = ctrlCli.SendRelay(hostID.DeviceID, rogueEnv)
	if r := simAwait(t, ctx, hostRejected); r != "readonly_refused_sctp" {
		t.Fatalf("expected readonly_refused_sctp, got %q", r)
	}

	// Trigger IP change reconnect to Epoch 2; video frames must keep advancing.
	cBefore := lastCounter.Load()
	epMu.Lock()
	curCtrlEP = ctrlEP2
	epMu.Unlock()
	osNotify <- struct{}{}

	ep2 := simAwait(t, ctx, ctrlConnected)
	if ep2 < 2 {
		t.Fatalf("expected epoch >= 2, got %d", ep2)
	}
	deadline = time.Now().Add(4 * time.Second)
	for lastCounter.Load() <= cBefore && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if lastCounter.Load() <= cBefore {
		t.Fatal("read-only video did not advance after IP-change reconnect")
	}

	cancel()
	<-ctrlDone
	<-hostDone
}

func TestDisplaySourceControlBackends(t *testing.T) {
	policy := tempPolicy(t)
	for _, source := range []string{"desktop", "picker"} {
		for _, mode := range []string{"desktop", "sim"} {
			dev := new(inputtest.Memory)
			factory := func() input.Device { return dev }
			h, err := newPairedHostInput(source, mode, policy, factory, nil, func(s string) { t.Log(s) })
			if err != nil {
				t.Fatal(err)
			}
			if mode == "desktop" && h.dev != dev || mode == "sim" && h.memory == nil {
				t.Fatalf("%s/%s: wrong input device", source, mode)
			}
			h.close()
			sh, err := streamHostInput(videoOptions{source: source, ControlMode: mode, policy: policy, liveDevice: factory, log: func(s string) { t.Log(s) }})
			if err != nil {
				t.Fatal(err)
			}
			sh.close()
		}
	}
	if _, err := newPairedHostInput("pattern", "desktop", policy, nil, nil, nil); err != errControlSource {
		t.Fatalf("pattern without fixture: %v", err)
	}
}

func TestVideoV2ControlRequiresFrameProof(t *testing.T) {
	caps := hevcTestCaps(true)
	noProof := hevcTestCaps(false)
	hello := rendezvous.BuildControllerVideoOffer(caps, "hevc", true, true)
	if selectVideo(nil, caps, true, "legacy") != nil || selectedVideoFormat(nil) != rendezvous.BaselineH264VideoFormat() {
		t.Fatal("legacy selection")
	}
	for _, end := range []string{"decode", "encode", "software"} {
		offer, host := hello, caps
		switch end {
		case "decode":
			offer = rendezvous.BuildControllerVideoOffer(noProof, "hevc", true, false)
		case "encode":
			host = noProof
		case "software":
			host = (&PairedVideoHostConfig{LocalEncodeCaps: &caps, EncoderMode: "software"}).encodeCaps()
		}
		got := selectVideo(&offer, host, true, "session")
		if got == nil || got.Format != rendezvous.BaselineH264VideoFormat() {
			t.Fatalf("%s: %+v", end, got)
		}
	}
	ready := selectVideo(&hello, noProof, false, "read-only")
	if ready.Format.FrameProof || ready.Format.Codec != "hevc" || validateVideoReady(&hello, ready, true) == nil {
		t.Fatal("proofless upgrade")
	}
	ready.Format.FrameProof = true
	ready.Format.MaxFPS++
	ready.Digest = ready.Format.Digest()
	if validateVideoReady(&hello, ready, true) == nil {
		t.Fatal("accepted widened limits")
	}
}

func TestPairedVideoAdaptiveFeedback(t *testing.T) {
	const audioSSRC = 99
	start := time.Unix(100, 0)
	now := start
	ctrl := &autoBitrateController{now: func() time.Time { return now }}
	ctrl.ResetEpoch(now, testVideoSSRC)
	mode := winmedia.ActiveMediaStatus{Width: 1920, Height: 1080, EffectiveFPS: 60, MaxFPSForRes: 120}
	if nominalMediaStatus(mode, 90, 60).EffectiveFPS != 60 || nominalMediaStatus(mode, 60, 90).EffectiveFPS != 60 ||
		nominalMediaStatus(winmedia.ActiveMediaStatus{EffectiveFPS: 60}, 0, 0).EffectiveFPS != 60 {
		t.Fatal("incorrect nominal FPS limit")
	}
	ctrl.OnMediaStatus(nominalMediaStatus(mode, 60, 120))
	tr := new(videoTrack)
	rec := twcc.NewRecorder(7)
	d := rtcpDemux{ssrc: audioSSRC, direction: rtcpAudioFeedback, epoch: 1, feedback: make(chan rtcp.Packet, 8)}
	// Deliver every second transport sequence with growing delay. Pion may
	// address the entire report to the audio SSRC, even for video packets.
	for batch := range 14 {
		for i := range 100 {
			index := batch*100 + i
			seq := uint16(index)
			ctrl.OnPacketSent(seq, 1000, start.Add(time.Duration(index)*5*time.Millisecond))
			if i%2 == 0 {
				rec.Record(audioSSRC, seq, 64_000+int64(index)*6_000)
			}
		}
		now = start.Add(time.Duration(batch+1) * 600 * time.Millisecond)
		raw, err := rtcp.Marshal(rec.BuildFeedbackPacket())
		if err != nil || d.Dispatch(raw, 1) != nil || len(d.feedback) == 0 {
			t.Fatalf("missing audio TWCC report for batch %d: %v", batch, err)
		}
		for len(d.feedback) > 0 {
			cc := (<-d.feedback).(*rtcp.TransportLayerCC)
			ctrl.onHostFeedback(t.Context(), tr, testVideoSSRC, d.direction, cc)
			if cc.MediaSSRC != audioSSRC {
				t.Fatal("mutated feedback SSRC")
			}
		}
		before := ctrl.Telemetry()
		if !before.TWCCActive || tr.targetBps.Load() != before.TargetVideoBps {
			t.Fatalf("batch %d pacing target %d, telemetry %+v", batch, tr.targetBps.Load(), before)
		}
		if cap := ctrl.AdaptiveFPSCap(); cap > 0 {
			mode.EffectiveFPS = int(cap)
			mode.BitrateBps = ctrl.EncoderCap()
			ctrl.OnMediaStatus(nominalMediaStatus(mode, 60, 120))
			base := ctrl.Controller.OnRTCP(now, nil).BaseBps
			if base != winmedia.TargetBitrate(1920, 1080, 60) || ctrl.Telemetry() != before {
				t.Fatalf("applied FPS reset nominal curve or feedback: base=%d, %+v", base, ctrl.Telemetry())
			}
		}
	}
	state := ctrl.Telemetry().State
	if state != netadapt.StateAdaptivePause || ctrl.EncoderCap() != netadapt.MinAdaptiveBitrateBps || mode.EffectiveFPS != 15 {
		t.Fatalf("did not pause at the positive floor: %+v", ctrl.Telemetry())
	}
	var gate videoPauseGate
	var force atomic.Bool
	delta, key := []byte{0x32, 1, 0x30}, av1TestKey(4)
	if !gate.drop(state, "av1", delta, &force) || force.Load() || gate.drop(state, "av1", key, &force) || !gate.drop(state, "av1", delta, &force) {
		t.Fatal("pause must admit only independent pictures")
	}
	now = now.Add(6 * time.Second)
	rr := cleanVideoRR(100)
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	ctrl.onHostFeedback(stopped, tr, testVideoSSRC, rtcpToHost, rr)
	ctrl.onHostFeedback(t.Context(), tr, testVideoSSRC, rtcpAudioFeedback, rr)
	if ctrl.Telemetry().State != state {
		t.Fatal("canceled or audio receiver report resumed video")
	}
	ctrl.onHostFeedback(t.Context(), tr, testVideoSSRC, rtcpToHost, rr)
	state = ctrl.Telemetry().State
	if state != netadapt.StateAdaptiveSend || !gate.drop(state, "av1", delta, &force) || !force.Swap(false) ||
		!gate.drop(state, "av1", delta, &force) || force.Load() || gate.drop(state, "av1", key, &force) || gate.drop(state, "av1", delta, &force) {
		t.Fatal("resume must request one key and wait for it before sending deltas")
	}
}

func pairedHDRDisplay() (winmedia.OutputColorInfo, error) {
	return winmedia.OutputColorInfo{AdapterLUID: 42, TargetID: 1, SourceID: 2, HDRActive: true, TargetUnambiguous: true, ColorSpace: winmedia.ColorHDR10}, nil
}

func pairedHDRCaps() rendezvous.VideoEndpointCaps {
	c := hevcTestCaps(true)
	hevc := c.Codecs["hevc"]
	hevc.P010 = true
	c.Codecs["hevc"] = hevc
	c.Codecs["av1"] = rendezvous.VideoCodecCaps{NV12: true, P010: true, FrameProof: true}
	return c
}

func TestPairedVideoHDRSelection(t *testing.T) {
	caps := pairedHDRCaps()
	output, _ := pairedHDRDisplay()
	sdr := winmedia.OutputColorInfo{ColorSpace: winmedia.ColorSDR, BitsPerColor: 10}
	h := PairedVideoHostConfig{Source: "desktop", LocalEncodeCaps: &caps, Resident: &HostDaemon{probeDesktop: func() string { return hostOrdinaryDesktop }}}
	v := PairedVideoControllerConfig{LocalDecodeCaps: &caps, HDROutput: pairedHDRDisplay, HDR: true, Chroma444: true,
		OnNegotiatedFormat: func(uint64, rendezvous.VideoFormat) {},
		RunSink: func(context.Context, bool, <-chan winmedia.Sample, winmedia.SinkControl, winmedia.LogFunc) error {
			return nil
		}}
	for _, tc := range []struct {
		name, codec, chroma string
		hdr                 bool
	}{
		{"both", "hevc", "4:2:0", true},
		{"pref off", "av1", "4:2:0", false},
		{"SDR receiver", "av1", "4:2:0", false},
		{"no presenter", "av1", "4:2:0", false},
		{"no events", "av1", "4:2:0", false},
		{"no encoder", "av1", "4:2:0", false},
		{"software", "h264", "4:2:0", false},
		{"mobile", "hevc", "4:2:0", false},
		{"SDR host", "hevc", "4:4:4", false},
		{"fixed H264", "h264", "4:2:0", false},
		{"no explicit baseline", "av1", "4:2:0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, host, out := v, h, output
			enc, dec := pairedHDRCaps(), pairedHDRCaps()
			enc.MaxFPS, dec.MaxWidth, dec.MaxHeight = 45, 1920, 1080
			p := newVideoPreference(0, nil)
			switch tc.name {
			case "pref off":
				cfg.HDR = false
			case "SDR receiver":
				cfg.HDROutput = func() (winmedia.OutputColorInfo, error) { return sdr, nil }
			case "no presenter":
				cfg.HDROutput = nil
			case "no encoder":
				enc.Codecs["hevc"] = hevcTestCaps(true).Codecs["hevc"]
			case "software":
				p.setMedia(peerMediaConfig{EncoderMode: "software", HDR: true})
			case "SDR host":
				out = sdr
			case "fixed H264":
				cfg.VideoCodec = "h264"
			}
			offer, events, _ := cfg.videoOffer(p, dec, true, false)
			hp := rendezvous.VideoHello{VideoHelloPayload: rendezvous.VideoHelloPayload{Video: true, VideoV2: &offer, VideoColorEvents: events}}
			switch tc.name {
			case "mobile":
				hp.DesktopScope = rendezvous.DesktopScopeOrdinaryOnly
			case "no events":
				hp.VideoColorEvents = 0
			case "no explicit baseline":
				offer.Formats = offer.Formats[:len(offer.Formats)-1]
			}
			r, base, agreed := host.selectVideoForOutput(hp, enc, true, "session", out)
			if r == nil || r.Format.Codec != tc.codec || r.Format.Chroma != tc.chroma || (r.Format.ColorSpace == rendezvous.ColorSpaceHDR10) != tc.hdr {
				t.Fatalf("selection %+v from %+v", r, hp.VideoV2)
			}
			if err := validateVideoReady(&offer, r, true); err != nil {
				t.Fatal(err)
			}
			if !tc.hdr {
				if r.Format.BitDepth != 8 || !enc.Codecs["hevc"].YUV444 {
					t.Fatalf("unsafe SDR selection or mutated capability cache: %+v", r.Format)
				}
				return
			}
			f := r.Format
			if f.BitDepth != 10 || f.Level != 51 || f.MaxFPS != 45 || f.MaxWidth != 1920 || f.MaxHeight != 1080 ||
				agreed != 1 || base == nil || base.SelectionID == r.SelectionID || base.Format.MaxFPS != 45 || base.Format.MaxWidth != 1920 {
				t.Fatalf("HDR/baseline limits: %+v, %+v", r, base)
			}
			if _, err := rendezvous.VideoColorEventsEnabled(hp.VideoHelloPayload, rendezvous.VideoReadyPayload{VideoV2: r}); err == nil {
				t.Fatal("accepted HDR without signed event agreement")
			}
		})
	}
}

func TestPairedVideoHDRColorLossLoopback(t *testing.T) {
	t.Run("during playback", func(t *testing.T) { pairedHDRLossLoopback(t, false) })
	t.Run("before path verification", func(t *testing.T) { pairedHDRLossLoopback(t, true) })
}

func pairedHDRLossLoopback(t *testing.T, early bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc := &workbenchTestSignal{testSignal: newTestSignal()}
	vc := &workbenchTestSignal{testSignal: newTestSignal()}
	var lost, synced, stopped, displayChanged, recovered atomic.Bool
	var selected atomic.Pointer[rendezvous.VideoFormat]
	hc.send = func(_ string, e rendezvous.Envelope) error {
		switch e.Kind {
		case rendezvous.KindVideoPath:
			// The host has verified the viewer but the viewer hasn't yet
			// received the proof. A timeout must still trigger signed sync.
			if early && e.Epoch == 1 {
				return nil
			}
		case rendezvous.KindVideoFormatLost:
			var p rendezvous.VideoFormatLostPayload
			if !stopped.Load() || e.Epoch != 1 || json.Unmarshal(e.Payload, &p) != nil ||
				p.Reason != "source_hdr_disabled" || p.Digest != rendezvous.HDR10VideoFormat().Digest() || lost.Swap(true) {
				t.Errorf("invalid color loss %+v", p)
			}
		case rendezvous.KindVideoResume:
			var p rendezvous.VideoResumePayload
			if json.Unmarshal(e.Payload, &p) != nil || p.HighWater != 1 || p.Action != rendezvous.VideoResumeBaseline {
				t.Errorf("invalid recovery %+v", p)
			}
			synced.Store(true)
		}
		vc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
		return nil
	}
	var pinned rendezvous.Envelope
	vc.send = func(_ string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindHello {
			if pinned.SessionID == "" {
				pinned = e
			} else if e.SessionID != pinned.SessionID || e.Epoch != 2 || string(e.Payload) != string(pinned.Payload) ||
				e.Attempt != rendezvous.VideoSyncAttempt && e.Attempt != videoBaselineAttempt {
				t.Error("recovery changed signed offer or session")
			}
		}
		hc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
		return nil
	}
	ep, caps := loopEndpoint(t), pairedHDRCaps()
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	d := newHostDaemon(host, hs, hc)
	d.lanIP = ep.IP.String()
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	// Synthetic neutral Main 10 restart from winmedia's bitstream test.
	hdr, err := hex.DecodeString("0000000140010c01ffff022000000300900000030000030099ac0900000001420101022000000300900000030000030099a005020181f1ad96b4a421192c3016a122013c20000003002000000781000000014401c1f3c0cc90000000012601af0ee05e2fea8354344765c26774")
	if err != nil {
		t.Fatal(err)
	}
	h := PairedVideoHostConfig{
		Identity: host, Store: hs, Client: hc, Policy: tempPolicy(t), Source: "desktop", Resident: d,
		SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, DisableAudio: true,
		LocalEncodeCaps: &caps, PolicyPoll: 50 * time.Millisecond,
		OutputColor: func() (winmedia.OutputColorInfo, error) {
			if displayChanged.Load() {
				return winmedia.OutputColorInfo{ColorSpace: winmedia.ColorSDR}, nil
			}
			return pairedHDRDisplay()
		},
		RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
			au := hdr
			if ctl.VideoCodec == "hevc" {
				if ctl.VideoFormat != rendezvous.HDR10VideoFormat() || ctl.Chroma444 {
					t.Errorf("missing signed P010 format: %+v", ctl.VideoFormat)
				}
				defer stopped.Store(true)
				if early {
					displayChanged.Store(true)
				}
			} else {
				if ctl.VideoCodec != "h264" || !stopped.Load() || !synced.Load() || ctl.VideoFormat.BitDepth == 10 {
					t.Error("unverified or overlapping fallback")
				}
				au = pairedTestIDR(0x55)
			}
			for stamp := uint32(1); sleepContext(ctx, 35*time.Millisecond); stamp += 3150 {
				if err := emit(winmedia.Sample{Data: au, Stamp: stamp}); err != nil {
					return err
				}
			}
			return ctx.Err()
		},
	}
	ui := defaultControllerUIConfig()
	ui.ExperimentalFeatures = true
	if err := saveControllerUIConfig(filepath.Dir(vs.path), ui); err != nil {
		t.Fatal(err)
	}
	v := PairedVideoControllerConfig{
		Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true, ReadOnly: true, DisableAudio: true,
		NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalDecodeCaps: &caps, HDROutput: pairedHDRDisplay, OfferTimeout: 2 * time.Second,
		BindMedia: func(c *viewerMediaControls) {
			if c != nil {
				prefs := defaultPeerMediaConfig()
				prefs.HDR = true
				c.setMedia(prefs)
			}
		},
		OnNegotiatedFormat: func(epoch uint64, f rendezvous.VideoFormat) {
			if epoch == 1 && (early || f != rendezvous.HDR10VideoFormat()) || epoch == 2 && f != rendezvous.BaselineH264VideoFormat() || epoch > 2 {
				t.Errorf("unexpected format for epoch %d: %+v", epoch, f)
			}
			selected.Store(&f)
		},
		RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case s := <-q:
					if f := selected.Load(); f != nil && usableKeyFrame(f.Codec, s.Data) {
						if f.Codec == "h264" {
							recovered.Store(true)
							return winmedia.ErrWindowClosed
						}
						displayChanged.Store(true)
					}
				}
			}
		},
	}
	hostDone := make(chan error, 1)
	go func() { hostDone <- RunPairedVideoHost(ctx, h) }()
	err = RunPairedVideoController(ctx, v)
	expired := ctx.Err()
	cancel()
	if hostErr := <-hostDone; err != nil || hostErr != nil || expired != nil || !recovered.Load() || !lost.Load() || !synced.Load() {
		t.Fatalf("host=%v viewer=%v timeout=%v recovered=%v lost=%v synced=%v", hostErr, err, expired, recovered.Load(), lost.Load(), synced.Load())
	}
}

func TestPairedVideoDecodeLoadAndLegacyHDRLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, vs := pairStores(t, host, viewer)
	hc := &workbenchTestSignal{testSignal: newTestSignal()}
	vc := &workbenchTestSignal{testSignal: newTestSignal()}
	// Exercise the resident route, which cannot forward color events.
	router := newSignalRouter(ctx, vc)
	route, release, err := router.openViewer(ctx, host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	hc.send = func(_ string, e rendezvous.Envelope) error {
		m := rendezvous.RelayMessage{From: e.From, Envelope: e}
		router.destination(m).in <- m
		return nil
	}
	var capped, retried, restored atomic.Bool
	vc.send = func(_ string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindHello && e.Epoch > 1 {
			if e.Attempt != videoBaselineAttempt || e.Epoch != 2 || !capped.Load() {
				t.Error("unexpected fallback handshake")
			}
			retried.Store(true)
		}
		hc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
		return nil
	}
	ep, caps := loopEndpoint(t), hevcTestCaps(true)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	d := newHostDaemon(host, hs, hc)
	d.lanIP = ep.IP.String()
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	h := PairedVideoHostConfig{
		Identity: host, Store: hs, Client: hc, Policy: tempPolicy(t), Source: "desktop", Resident: d,
		SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, DisableAudio: true,
		LocalEncodeCaps: &caps, PolicyPoll: 50 * time.Millisecond,
		OutputColor: func() (winmedia.OutputColorInfo, error) {
			if capped.Load() {
				return pairedHDRDisplay()
			}
			return winmedia.OutputColorInfo{ColorSpace: winmedia.ColorSDR}, nil
		},
		RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
			au := pairedTestIDR(0x55)
			if ctl.Chroma444 {
				au = hevcTestKey(19, 300)
				ctl.OnMediaStatus(decodeStatus(60))
			} else if !retried.Load() || ctl.VideoCodec != "h264" || ctl.VideoFormat.BitDepth == 10 {
				return errors.New("expected negotiated SDR baseline")
			}
			for stamp := uint32(1); sleepContext(ctx, 17*time.Millisecond); stamp += 1500 {
				if ctl.Chroma444 && ctl.FPSCap.Load() == 24 {
					capped.Store(true) // trigger a display change after LRMP arrives
				}
				if !ctl.Chroma444 && ctl.FPSCap.Load() == 60 {
					restored.Store(true)
				}
				if err := emit(winmedia.Sample{Data: au, Stamp: stamp}); err != nil {
					return err
				}
			}
			return ctx.Err()
		},
	}
	windows := make(chan decodeLoadSample, 4)
	var seq uint32
	v := PairedVideoControllerConfig{
		Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: route, AllowLoopback: true, ReadOnly: true, DisableAudio: true,
		NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalDecodeCaps: &caps,
		BindMedia: func(c *viewerMediaControls) {
			if c != nil {
				p := defaultPeerMediaConfig()
				p.FPSCap, p.Chroma444 = 60, true
				c.setMedia(p)
			}
		},
		decodeLoad: func(epoch uint64) <-chan decodeLoadSample {
			if epoch != 1 {
				t.Error("load monitor survived 4:4:4 epoch")
			}
			return windows
		},
		onApplied: func(status winmedia.ActiveMediaStatus) {
			if status.Chroma == rendezvous.Chroma444 && status.EffectiveFPS == 60 {
				seq++
				w := decodeWindow(60, 24, 40000)
				w.WindowSeq, w.QueueEnd = seq, 2
				select {
				case windows <- w:
				case <-ctx.Done():
				}
			}
		},
		RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case s := <-q:
					if restored.Load() && usableKeyFrame("h264", s.Data) {
						return winmedia.ErrWindowClosed
					}
				}
			}
		},
	}
	hostDone := make(chan error, 1)
	go func() { hostDone <- RunPairedVideoHost(ctx, h) }()
	err = RunPairedVideoController(ctx, v)
	expired := ctx.Err()
	cancel()
	if hostErr := <-hostDone; err != nil || hostErr != nil || expired != nil || !capped.Load() || !retried.Load() || !restored.Load() {
		t.Fatalf("host=%v viewer=%v timeout=%v capped=%v retried=%v restored=%v", hostErr, err, expired, capped.Load(), retried.Load(), restored.Load())
	}
}

func TestAV1Negotiation(t *testing.T) {
	caps := baselineVideoCaps()
	caps.Codecs["av1"] = rendezvous.VideoCodecCaps{NV12: true, FrameProof: true}
	offer := rendezvous.BuildControllerVideoOffer(caps, "auto", false, true)
	ready := selectVideo(&offer, caps, true, "session")
	if ready == nil || ready.Format.Codec != "av1" || !ready.Format.FrameProof || validateVideoReady(&offer, ready, true) != nil {
		t.Fatalf("AV1 negotiation: %+v", ready)
	}
	const sdp = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=video 9 UDP/TLS/RTP/SAVPF 100\r\n" +
		"a=rtpmap:100 AV1/90000\r\na=rtcp-fb:100 nack\r\na=rtcp-fb:100 nack pli\r\na=recvonly\r\n"
	payload := rendezvous.SDPPayload{SDP: sdp, VideoV2: (*rendezvous.VideoSDPV2)(ready)}
	if err := verifyVideoSDP(ready, payload, "recvonly"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(sdp, "AV1", "H265", 1), strings.ReplaceAll(sdp, "100", "98"),
		sdp + "a=fmtp:100 profile=1\r\n", strings.Replace(sdp, " nack pli", " nack", 1),
	} {
		payload.SDP = bad
		if verifyVideoSDP(ready, payload, "recvonly") == nil {
			t.Fatalf("accepted SDP %q", bad)
		}
	}
	for _, change := range []func(*rendezvous.VideoFormat){
		func(f *rendezvous.VideoFormat) { f.Framing = rendezvous.FramingAnnexB },
		func(f *rendezvous.VideoFormat) { f.BitDepth = 10 },
		func(f *rendezvous.VideoFormat) { f.Profile = "high" },
		func(f *rendezvous.VideoFormat) { f.Chroma = rendezvous.Chroma444 },
		func(f *rendezvous.VideoFormat) { f.ColorSpace = rendezvous.ColorSpaceHDR10 },
	} {
		f := ready.Format
		change(&f)
		if liveVideoFormat(f) {
			t.Fatalf("unsupported AV1 format %+v", f)
		}
	}
	mobile := videoCapsForHello(caps, rendezvous.VideoHello{DesktopScope: rendezvous.DesktopScopeOrdinaryOnly, FrameGeometryV1: true})
	if !caps.Codecs["av1"].NV12 || mobile.Codecs["av1"].NV12 {
		t.Fatal("mobile guard leaked across sessions")
	}
	for _, pair := range [][2]rendezvous.VideoEndpointCaps{
		{caps, mobile}, {caps, baselineVideoCaps()}, {baselineVideoCaps(), caps},
		{caps, (&PairedVideoHostConfig{LocalEncodeCaps: &caps, EncoderMode: "software"}).encodeCaps()},
	} {
		hello := rendezvous.BuildControllerVideoOffer(pair[0], "av1", false, true)
		got := selectVideo(&hello, pair[1], true, "session")
		if got == nil || got.Format != rendezvous.BaselineH264VideoFormat() || validateVideoReady(&hello, got, true) != nil {
			t.Fatalf("missing H.264 fallback: %+v", got)
		}
	}
}

func TestPairedVideoAV1RuntimeFallback(t *testing.T) {
	for _, failure := range []string{"encoder open", "presentation stall"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			host, _ := rendezvous.NewEphemeralIdentity()
			viewer, _ := rendezvous.NewEphemeralIdentity()
			hs, vs := pairStores(t, host, viewer)
			hc := &workbenchTestSignal{testSignal: newTestSignal()}
			vc := &workbenchTestSignal{testSignal: newTestSignal()}
			hc.send = func(_ string, e rendezvous.Envelope) error {
				vc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
				return nil
			}
			var pinned rendezvous.Envelope
			vc.send = func(_ string, e rendezvous.Envelope) error {
				if e.Kind == rendezvous.KindHello {
					if pinned.SessionID == "" {
						pinned = e
					} else if e.Epoch != 2 || e.Attempt != videoBaselineAttempt || e.SessionID != pinned.SessionID || string(e.Payload) != string(pinned.Payload) {
						t.Error("fallback changed the signed offer or session")
					}
				}
				hc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
				return nil
			}
			ep := loopEndpoint(t)
			sample := func(context.Context) (endpoint, error) { return ep, nil }
			caps := baselineVideoCaps()
			caps.Codecs["av1"] = rendezvous.VideoCodecCaps{NV12: true, FrameProof: true}
			var observer atomic.Pointer[twccSendObserver]
			var verified atomic.Uint64
			h := PairedVideoHostConfig{
				Identity: host, Store: hs, Client: hc, Policy: tempPolicy(t), Source: "pattern",
				SampleEndpoint: sample, AllowLoopback: true, DisableAudio: true, LocalEncodeCaps: &caps, ReconnectGrace: 8 * time.Second,
				NewPeer: func(ep endpoint, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error) {
					pc, closePeer, err := loopbackVideoPeerFactory()(ep, opts...)
					if err == nil {
						if prior := observer.Load(); prior != nil && prior.onSent.Load() != nil {
							t.Error("previous epoch still observes sends")
						}
						value, ok := twccSendObservers.Load(pc.ID())
						if !ok || value.(*twccSendObserver).onSent.Load() != nil {
							t.Error("unexpected observer before verification")
						} else {
							observer.Store(value.(*twccSendObserver))
						}
					}
					return pc, closePeer, err
				},
				OnVerified: func(epoch uint64, _ string, _ videoPath) {
					if o := observer.Load(); o == nil || o.onSent.Load() == nil {
						t.Errorf("missing TWCC observer for epoch %d", epoch)
					}
					verified.Store(epoch)
				},
				RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
					au := pairedTestIDR(0x55)
					if ctl.VideoCodec == "av1" {
						if failure == "encoder open" {
							return errors.New("AV1 encoder unavailable")
						}
						au = av1TestKey(32)
						ctl.OnMediaStatus(winmedia.ActiveMediaStatus{Width: 640, Height: 360, EffectiveFPS: 30, MaxFPSForRes: 60})
					}
					tick := time.NewTicker(40 * time.Millisecond)
					defer tick.Stop()
					for stamp := uint32(1); ; stamp += 3600 {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-tick.C:
							if err := emit(winmedia.Sample{Data: au, Stamp: stamp}); err != nil {
								return err
							}
						}
					}
				},
			}
			var applied, received atomic.Bool
			var negotiated atomic.Pointer[rendezvous.VideoFormat]
			v := PairedVideoControllerConfig{
				Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true, ReadOnly: true, DisableAudio: true,
				NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalDecodeCaps: &caps, VideoCodec: "av1",
				OnNegotiatedFormat: func(epoch uint64, f rendezvous.VideoFormat) {
					if epoch == 1 && f.Codec != "av1" || epoch == 2 && f != rendezvous.BaselineH264VideoFormat() || epoch > 2 {
						t.Errorf("unexpected format for epoch %d: %+v", epoch, f)
					}
					negotiated.Store(&f)
				},
				onApplied: func(s winmedia.ActiveMediaStatus) {
					if s.Codec == "av1" && s.H264Level == 0 && s.EffectiveFPS == 30 && s.MaxFPSForRes == 60 {
						applied.Store(true)
					}
				},
				presentationStalled: func(epoch uint64, _ time.Time) bool {
					return epoch == 1 && applied.Load() && received.Load()
				},
				RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
					for {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case s := <-q:
							if f := negotiated.Load(); f != nil && usableKeyFrame(f.Codec, s.Data) {
								if f.Codec == "h264" {
									return winmedia.ErrWindowClosed
								}
								received.Store(true)
							}
						}
					}
				},
			}
			hostDone := make(chan error, 1)
			go func() { hostDone <- RunPairedVideoHost(ctx, h) }()
			err := RunPairedVideoController(ctx, v)
			expired := ctx.Err()
			cancel()
			if hostErr := <-hostDone; hostErr != nil || err != nil || expired != nil || verified.Load() != 2 {
				t.Fatalf("host=%v viewer=%v timeout=%v verified=%d applied=%v received=%v", hostErr, err, expired, verified.Load(), applied.Load(), received.Load())
			}
			if o := observer.Load(); o == nil || o.onSent.Load() != nil {
				t.Fatal("TWCC observer retained after host shutdown")
			}
		})
	}
}

func TestPairedVideoV2SignedLoopback(t *testing.T) {
	for _, scenario := range []string{"legacy", "HEVC control", "AV1 control", "offer digest", "answer selection", "answer codec"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			host, _ := rendezvous.NewEphemeralIdentity()
			viewer, _ := rendezvous.NewEphemeralIdentity()
			hs, vs := pairStores(t, host, viewer)
			hc := &workbenchTestSignal{testSignal: newTestSignal()}
			vc := &workbenchTestSignal{testSignal: newTestSignal()}
			legacy := scenario == "legacy"
			tamper := !legacy && scenario != "HEVC control" && scenario != "AV1 control"
			// Re-sign altered payloads as the paired endpoint: envelope integrity
			// alone must not authorize a different media format.
			var changed atomic.Bool
			var selection atomic.Pointer[rendezvous.VideoReadyV2]
			relay := func(from, to *rendezvous.Identity, dst *testSignal) func(string, rendezvous.Envelope) error {
				return func(_ string, e rendezvous.Envelope) error {
					if err := rendezvous.VerifyEnvelope(e, from.Public, from.DeviceID, to.DeviceID, time.Now()); err != nil {
						t.Error(err)
						return err
					}
					var rewrite any
					switch e.Kind {
					case rendezvous.KindHello:
						var hello rendezvous.VideoHelloPayload
						if json.Unmarshal(e.Payload, &hello) != nil || hello.VideoV2 == nil {
							t.Error("missing controller capabilities")
						}
						if legacy {
							// Simulate the old controller's wire Hello. The new viewer also
							// exercises its legacy-host path by receiving a v1 Ready.
							hello.VideoV2 = nil
							rewrite = hello
						}
					case rendezvous.KindReady:
						var ready rendezvous.VideoReadyPayload
						if json.Unmarshal(e.Payload, &ready) != nil || (ready.VideoV2 == nil) != legacy {
							t.Error("incorrect Ready extension")
						}
						selection.Store(ready.VideoV2)
					case rendezvous.KindOffer, rendezvous.KindAnswer:
						var payload rendezvous.SDPPayload
						if json.Unmarshal(e.Payload, &payload) != nil || rendezvous.VerifyVideoSDPAgreement(selection.Load(), payload.VideoV2) != nil {
							t.Error("missing or mismatched echo")
						}
						if e.Kind == rendezvous.KindOffer && scenario == "offer digest" && payload.VideoV2 != nil {
							payload.VideoV2.Digest = "invalid"
							rewrite = payload
						}
						if e.Kind == rendezvous.KindAnswer {
							if scenario == "answer selection" && payload.VideoV2 != nil {
								payload.VideoV2.SelectionID += "other"
								rewrite = payload
							}
							if scenario == "answer codec" {
								payload.SDP = strings.Replace(payload.SDP, "H265/90000", "H264/90000", 1)
								rewrite = payload
							}
						}
					}
					if rewrite != nil {
						var err error
						e, err = rendezvous.SignEnvelope(from, to.DeviceID, e.Kind, e.SessionID, e.Epoch, e.Attempt, rewrite, time.Now())
						if err != nil {
							return err
						}
						changed.Store(true)
					}
					dst.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
					return nil
				}
			}
			hc.send = relay(host, viewer, vc.testSignal)
			vc.send = relay(viewer, host, hc.testSignal)
			ep := loopEndpoint(t)
			sample := func(context.Context) (endpoint, error) { return ep, nil }
			caps := hevcTestCaps(true)
			codec, profile, chroma := "hevc", "main_444", rendezvous.Chroma444
			if scenario == "AV1 control" {
				caps.Codecs["av1"] = rendezvous.VideoCodecCaps{NV12: true, FrameProof: true}
				codec, profile, chroma = "av1", "main", rendezvous.Chroma420
			}
			policy := tempPolicy(t)
			received := make(chan error, 1)
			fixture := &videoFixture{testRect: &input.Rect{Width: 960, Height: 720}, testDevice: new(inputtest.Memory),
				observed: func(kind byte, err error) {
					if kind == inputwire.MsgPresented {
						select {
						case received <- err:
						default:
						}
					}
				}}
			hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
			var negotiated atomic.Pointer[rendezvous.VideoFormat]
			go func() {
				hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
					Identity: host, Store: hs, Client: hc, Policy: policy, Source: "pattern", ControlMode: "sim", Fixture: fixture,
					NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AllowLoopback: true, DisableAudio: true, LocalEncodeCaps: &caps,
					RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
						want := selectedVideoFormat(selection.Load())
						if ctl.VideoCodec != want.Codec || ctl.Chroma444 != (want.Chroma == rendezvous.Chroma444) || (ctl.MaxH264Level != 0) != legacy || ctl.OnCaptureDamage == nil || ctl.AutoFPSCap == nil {
							t.Error("source format mismatch")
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
								au := hevcTestKey(19, 3*videoMTU)
								if legacy {
									au = pairedTestIDR(0x33)
								} else if codec == "av1" {
									au = av1TestKey(3 * videoMTU)
								}
								// The first v2 AU is independent but belongs to a stale transport.
								if !legacy && stamp == 0 {
									tag.Epoch -= 1 << 32
								}
								data, err := winmedia.AttachFrameTagForCodec(ctl.VideoCodec, au, tag)
								if err != nil {
									return err
								}
								stamp += 4500
								if err := emit(winmedia.Sample{Data: data, Stamp: stamp}); err != nil {
									return err
								}
							}
						}
					},
				})
			}()
			go func() {
				viewerDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
					Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true, DisableAudio: true,
					NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalDecodeCaps: &caps, VideoCodec: codec, Chroma444: true,
					Fixture: &videoFixture{shown: func([]byte, bool, winmedia.FrameTag, bool) bool { return true }},
					OnNegotiatedFormat: func(epoch uint64, f rendezvous.VideoFormat) {
						if epoch != 1 || f != selectedVideoFormat(selection.Load()) || !f.FrameProof || (!legacy && (f.Codec != codec || f.Profile != profile || f.Chroma != chroma)) {
							t.Errorf("wrong epoch %d format %+v", epoch, f)
						}
						negotiated.Store(&f)
					},
					RunSink: func(ctx context.Context, _ bool, q <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
						if err := ctl.Event(winmedia.ViewerEvent{Focused: true}); err != nil {
							return err
						}
						for {
							select {
							case <-ctx.Done():
								return ctx.Err()
							case sample := <-q:
								format := negotiated.Load()
								if format == nil {
									return errors.New("received AU before format")
								}
								clean, tag, ok, err := winmedia.ExtractFrameTagForCodec(format.Codec, sample.Data)
								if err != nil || !ok || tag.Epoch>>32 != 1 || !usableKeyFrame(format.Codec, clean) {
									return errors.New("invalid tagged keyframe")
								}
								if err := ctl.Frame(nil, true, tag, true); err != nil {
									return err
								}
							}
						}
					},
				})
			}()
			defer func() { cancel(); <-hostDone }()
			if tamper {
				err := simAwait(t, ctx, viewerDone)
				if err == nil || !changed.Load() || negotiated.Load() != nil {
					t.Fatalf("accepted alteration: %v", err)
				}
				return
			}
			select {
			case err := <-viewerDone:
				t.Fatalf("viewer ended before a valid receipt: %v", err)
			case err := <-received:
				cancel()
				<-viewerDone
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				<-viewerDone
				t.Fatal("no presentation receipt")
			}
		})
	}
}

func TestAudioUnverifiedOfferReleasesReservation(t *testing.T) {
	ep := loopEndpoint(t)
	pc, closePeer, err := newVideoPeerWithFactory(loopbackVideoPeerFactory(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer closePeer()
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gather := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	simAwait(t, ctx, gather)
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	hs, _ := pairStores(t, host, viewer)
	sig := newTestSignal()
	authority := newTestHostAudioPolicy()
	cfg := PairedVideoHostConfig{
		Identity: host, Store: hs, Client: sig, Source: "pattern", Policy: tempPolicy(t),
		AudioPolicy: authority, AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(),
		SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
		SetupTimeout:   100 * time.Millisecond, ReconnectGrace: time.Hour,
	}
	done := make(chan error, 1)
	go func() { done <- RunPairedVideoHost(ctx, cfg) }()
	defer func() { cancel(); <-done }()
	send := func(kind string, payload any, want string) {
		t.Helper()
		e, err := rendezvous.SignEnvelope(viewer, host.DeviceID, kind, "unverified", 1, 1, payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		sig.in <- rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
		if r := simAwait(t, ctx, sig.out).Envelope; r.Kind != want {
			t.Fatal("unexpected response", r.Kind)
		}
	}
	send(rendezvous.KindHello, rendezvous.VideoHelloPayload{Video: true, Audio: true, ReadOnly: true}, rendezvous.KindReady)
	send(rendezvous.KindOffer, rendezvous.SDPPayload{SDP: pc.LocalDescription().SDP, Caps: map[string]bool{"audio": true}}, rendezvous.KindAnswer)
	// Never install the answer or sign a path. Local Bind alone is insufficient.
	if r := simAwait(t, ctx, sig.out).Envelope; r.Kind != rendezvous.KindBye {
		t.Fatal("unverified offer retained", r.Kind)
	}
	sharingWait(t, "unverified reservation release", func() bool {
		release, err := acquireExclusiveSessionGuard(filepath.Dir(hs.path))
		if err != nil {
			return false
		}
		release()
		return true
	})
	if authority.generation.Load() != 0 {
		t.Fatal("grant acquired before path verification")
	}
}

func TestAudioCeilingCannotWiden(t *testing.T) {
	t.Run("pending Hello", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		host, _ := rendezvous.NewEphemeralIdentity()
		viewer, _ := rendezvous.NewEphemeralIdentity()
		hs, _ := pairStores(t, host, viewer)
		sig := newTestSignal()
		policy := newTestHostAudioPolicy()
		var generation atomic.Uint64
		generation.Store(1)
		policy.readPolicy = func() hostAudioCeiling {
			return hostAudioCeiling{Enabled: true, Mode: hostAudioEndpoint, PolicyGeneration: generation.Load(), OwnerGeneration: 1}
		}
		rejected := make(chan string, 4)
		done := make(chan error, 1)
		cfg := PairedVideoHostConfig{
			Identity: host, Store: hs, Client: sig, Source: "pattern", Fixture: &videoFixture{}, Policy: tempPolicy(t),
			AudioPolicy: policy, OnRejected: func(reason string) { rejected <- reason },
		}
		go func() { done <- RunPairedVideoHost(ctx, cfg) }()
		defer func() { cancel(); <-done }()
		send := func(sid, kind string, payload any) {
			t.Helper()
			e, err := rendezvous.SignEnvelope(viewer, host.DeviceID, kind, sid, 1, 1, payload, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			sig.in <- rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
		}
		hello := func(sid string, request, want bool) {
			t.Helper()
			send(sid, rendezvous.KindHello, rendezvous.VideoHelloPayload{Video: true, Audio: request, ReadOnly: true})
			e := simAwait(t, ctx, sig.out).Envelope
			var r rendezvous.VideoReady
			if e.Kind != rendezvous.KindReady || e.SessionID != sid ||
				rendezvous.VerifyEnvelope(e, host.Public, host.DeviceID, viewer.DeviceID, time.Now()) != nil ||
				json.Unmarshal(e.Payload, &r) != nil || r.Audio != want {
				t.Fatalf("session %s requested %t, got %s audio=%t, want signed Ready audio=%t", sid, request, e.Kind, r.Audio, want)
			}
		}
		hello("initially-off", false, false)
		hello("initially-off", true, false)
		hello("narrowed", true, true)
		hello("narrowed", false, false)
		hello("narrowed", true, false)
		hello("replacement", true, true)
		send("narrowed", rendezvous.KindOffer, rendezvous.SDPPayload{SDP: "must be rejected before SDP processing"})
		if got := simAwait(t, ctx, rejected); got != "offer_"+rendezvous.ErrSessionClosed.Error() {
			t.Fatalf("late Offer reached a retired SID: %s", got)
		}
		hello("replacement", true, true)
		generation.Store(2)
		hello("replacement", true, false)
		generation.Store(1)
		hello("replacement", true, false)
		hello("fresh", true, true)
	})

	t.Run("baseline after revocation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		host, _ := rendezvous.NewEphemeralIdentity()
		viewer, _ := rendezvous.NewEphemeralIdentity()
		hs, vs := pairStores(t, host, viewer)
		hc := &workbenchTestSignal{testSignal: newTestSignal()}
		vc := &workbenchTestSignal{testSignal: newTestSignal()}
		ep, caps := loopEndpoint(t), hevcTestCaps(true)
		sample := func(context.Context) (endpoint, error) { return ep, nil }
		policy := newTestHostAudioPolicy()
		var off atomic.Bool
		initial := policy.readPolicy()
		policy.readPolicy = func() hostAudioCeiling {
			if off.Load() {
				return hostAudioCeiling{Mode: hostAudioOff}
			}
			return initial
		}
		ready := make(chan rendezvous.VideoReady, 4)
		hc.send = func(_ string, e rendezvous.Envelope) error {
			if e.Kind == rendezvous.KindReady {
				var r rendezvous.VideoReady
				if err := json.Unmarshal(e.Payload, &r); err != nil {
					return err
				}
				ready <- r
				if e.Attempt == videoBaselineAttempt {
					// Even restoring the exact original policy before the next
					// Offer cannot resurrect a revoked grant for this SID.
					off.Store(false)
				}
			}
			if e.Kind == rendezvous.KindAnswer && e.Epoch == 2 {
				var p rendezvous.SDPPayload
				if err := json.Unmarshal(e.Payload, &p); err != nil {
					return err
				}
				if _, sending := parseAudioSection(p.SDP, false); sending {
					t.Error("baseline Answer reopened the revoked sender")
				}
			}
			vc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
			return nil
		}
		vc.send = func(_ string, e rendezvous.Envelope) error {
			if e.Kind == rendezvous.KindOffer {
				var p rendezvous.SDPPayload
				if err := json.Unmarshal(e.Payload, &p); err != nil {
					return err
				}
				if _, ok := hostAudioOffer(p.SDP); !ok || !p.Caps["audio"] {
					t.Errorf("epoch %d lost the viewer audio request", e.Epoch)
				}
			}
			hc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
			return nil
		}
		started, stopped := make(chan struct{}, 4), make(chan struct{}, 4)
		verified, connected, rejected := make(chan uint64, 4), make(chan uint64, 4), make(chan uint64, 1)
		h := PairedVideoHostConfig{
			Identity: host, Store: hs, Client: hc, Policy: tempPolicy(t), Source: "pattern", Fixture: &videoFixture{},
			NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AllowLoopback: true, LocalEncodeCaps: &caps,
			ReconnectGrace: 8 * time.Second, AudioPolicy: policy,
			AudioCapture: func(ctx context.Context, _ winaudio.LogFunc, _ func([]float32, bool) error) error {
				started <- struct{}{}
				<-ctx.Done()
				stopped <- struct{}{}
				return ctx.Err()
			},
			RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, _ func(winmedia.Sample) error, _ winmedia.LogFunc, _ winmedia.SourceControl) error {
				<-ctx.Done()
				return ctx.Err()
			},
			OnVerified: func(epoch uint64, _ string, _ videoPath) { verified <- epoch },
		}
		v := PairedVideoControllerConfig{
			Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true, ReadOnly: true,
			NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, LocalDecodeCaps: &caps, VideoCodec: "hevc",
			formatRejected: rejected, OnConnected: func(epoch uint64, _ videoPath, _ string) { connected <- epoch },
			AudioRender: func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
				return new(winaudio.RenderSink), nil
			},
			RunSink: func(ctx context.Context, _ bool, _ <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}
		hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
		go func() { hostDone <- RunPairedVideoHost(ctx, h) }()
		go func() { viewerDone <- RunPairedVideoController(ctx, v) }()
		defer func() { cancel(); <-viewerDone; <-hostDone }()
		first := simAwait(t, ctx, ready)
		if !first.Audio || selectedVideoFormat(first.VideoV2).Codec != "hevc" ||
			simAwait(t, ctx, verified) != 1 || simAwait(t, ctx, connected) != 1 {
			t.Fatalf("missing verified HEVC audio session: %+v", first)
		}
		simAwait(t, ctx, started)
		off.Store(true)
		simAwait(t, ctx, stopped) // policy re-verification, while the original PC is still live
		rejected <- 1
		next := simAwait(t, ctx, ready)
		if !next.SameBaselineSessionScope(first) || next.VideoV2 == nil || next.VideoV2.Format.Codec != "h264" ||
			simAwait(t, ctx, verified) != 2 || simAwait(t, ctx, connected) != 2 {
			t.Fatalf("fallback lost video or changed signed consent: %+v", next)
		}
		if off.Load() || policy.generation.Load() != 1 || len(started) != 0 {
			t.Fatal("baseline renegotiation attempted another audio grant")
		}
	})
}
