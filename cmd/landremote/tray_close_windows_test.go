//go:build windows && cgo

package main

import (
	"context"
	"encoding/base64"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// No system input, desktop capture, saved identity, foreground window, registry
// write or external server. A second signed-in client observes the host on a
// private loopback WSS. Real two-machine media is a separate acceptance test.
func TestTrayCloseLoopbackPresence(t *testing.T) {
	if os.Getenv("LANDREMOTE_TRAY_LOOPBACK") != "1" {
		t.Skip("opt-in hidden Windows tray + loopback WSS")
	}
	for _, how := range []string{"tray-exit", "configured-manager-close"} {
		t.Run(how, func(t *testing.T) {
			token, err := rendezvous.RandomHex(16)
			if err != nil {
				t.Fatal(err)
			}
			url, pin, _, stop := startLocalRendezvous(t, token)
			defer stop()
			t.Setenv("LANDREMOTE_SIGNAL_TOKEN", token)
			ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
			defer cancel()
			dir := t.TempDir()
			host, err := rendezvous.LoadOrCreateIdentity(dir)
			if err != nil {
				t.Fatal(err)
			}
			ctrl, err := rendezvous.NewEphemeralIdentity()
			if err != nil {
				t.Fatal(err)
			}
			revoked := false
			err = rendezvous.NewPeerStore(dir).Upsert(rendezvous.PeerRecord{DeviceID: ctrl.DeviceID, PubKey: base64.StdEncoding.EncodeToString(ctrl.Public), Role: rendezvous.RoleController, PairedAt: time.Now().Unix(), Revoked: &revoked})
			if err != nil {
				t.Fatal(err)
			}
			opts := residentOptions{dir: dir, policy: policyForStateDir(dir), signal: url, pin: pin, background: true}
			ready, stopped := make(chan uintptr, 1), make(chan struct{})
			var login memoryLogin
			var runErr error
			go func() {
				defer close(stopped)
				runErr = runTrayWindow(ctx, opts, &login, func(h uintptr) { ready <- h })
			}()
			defer func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(4 * time.Second):
					t.Error("tray did not stop")
				}
			}()
			var h uintptr
			select {
			case h = <-ready:
			case <-stopped:
				t.Fatalf("tray failed to start: %v", runErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// The post-close observer has no cached status for this host.
			send(h, wmClose, 0, 0)
			if valid, _, _ := trayUser.NewProc("IsWindow").Call(h); valid == 0 {
				t.Fatal("default close exited (working Windows notification area required)")
			}
			if visible, _, _ := trayUser.NewProc("IsWindowVisible").Call(h); visible != 0 {
				t.Fatal("manager is visible after hide")
			}
			peer, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: ctrl})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			peer.Watch(host.DeviceID)
			next := func(want rendezvous.ClientEventType) {
				t.Helper()
				for {
					select {
					case ev := <-peer.Events():
						if ev.Type == want && ev.Peer == host.DeviceID {
							return
						}
					case <-ctx.Done():
						t.Fatalf("observer timed out waiting for %s", want)
					}
				}
			}
			next(rendezvous.EventPeerOnline)
			query := func(epoch uint64) {
				t.Helper()
				e, err := rendezvous.SignEnvelope(ctrl, host.DeviceID, rendezvous.KindStatusReq, statusSession, epoch, 0, rendezvous.StatusReqPayload{}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if err = peer.SendRelay(host.DeviceID, e); err != nil {
					t.Fatal(err)
				}
			}
			query(1)
			msg := simAwait(t, ctx, peer.Incoming())
			if msg.From != host.DeviceID {
				t.Fatal("unexpected status sender")
			}
			if _, err := rendezvous.OpenHostStatus(ctrl, host.Public, msg.Envelope, time.Now()); err != nil {
				t.Fatalf("hidden host did not supply a verifiable status: %v", err)
			}
			if how == "tray-exit" {
				send(h, wmCommand, idExit, 0)
			} else {
				combo, _, _ := trayUser.NewProc("GetDlgItem").Call(h, idManagerClose)
				if combo == 0 {
					t.Fatal("close setting missing")
				}
				send(combo, cbSetCurSel, uintptr(quitManager), 0)
				send(h, wmCommand, 1<<16|idManagerClose, combo)
				if mode, err := managerCloseSetting(dir); err != nil || mode != quitManager {
					t.Fatal("UI did not persist exit setting", err)
				}
				send(h, wmClose, 0, 0)
			}
			simAwait(t, ctx, stopped)
			if runErr != nil {
				t.Fatal(runErr)
			}
			next(rendezvous.EventPeerOffline)
			query(2)
			next(rendezvous.EventRelayOffline)
		})
	}
}

// The icon is not proof of shutdown. Exercise the same model.close invoked by
// both Windows exit paths with a live synthetic video + memory-input session.
func TestTrayQuitEndsPairedSyntheticSession(t *testing.T) {
	if os.Getenv("LANDREMOTE_TRAY_LOOPBACK") != "1" {
		t.Skip("opt-in paired media loopback")
	}
	token, err := rendezvous.RandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctrl, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	hs, cs := pairStores(t, host, ctrl)
	client := func(id *rendezvous.Identity) *rendezvous.Client {
		t.Helper()
		c, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: id})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hc, cc := client(host), client(ctrl)
	defer hc.Close()
	defer cc.Close()
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	d := newHostDaemon(host, hs, hc)
	d.lanIP = testPrivateAddr(host, ctrl).String()
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	hctx, hcancel := context.WithCancel(ctx)
	r := &residentRun{host: d, ctx: hctx, cancel: hcancel, client: hc}
	model := &trayModel{ctx: hctx, cancel: hcancel, r: r}
	defer model.close()
	presented, edge := make(chan struct{}, 1), make(chan error, 4)
	var sourceStopped atomic.Bool
	dev := new(inputtest.Memory)
	rect := input.Rect{Width: 640, Height: 480}
	policy := tempPolicy(t)
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		_ = d.Run(hctx, PairedVideoHostConfig{DisableAudio: true, Source: "pattern", ControlMode: "desktop", Policy: policy, SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, OnSourceStop: func() { sourceStopped.Store(true) }, Fixture: &videoFixture{testRect: &rect, testDevice: dev, observed: func(k byte, err error) {
			switch k {
			case inputwire.MsgPresented:
				if err == nil {
					pulse(presented)
				}
			case inputwire.MsgInput:
				edge <- err
			}
		}}})
	}()
	viewIn, done := make(chan *pairedViewerInput, 1), make(chan error, 1)
	go func() {
		done <- RunPairedVideoController(ctx, PairedVideoControllerConfig{Identity: ctrl, Store: cs, Client: cc, PeerID: host.DeviceID, SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true, RetryBackoff: 50 * time.Millisecond, OnViewerInput: func(v *pairedViewerInput) { viewIn <- v }, Fixture: &videoFixture{shown: func([]byte, bool, winmedia.FrameTag, bool) bool { return true }}})
	}()
	v := simAwait(t, ctx, viewIn)
	v.event(winmedia.ViewerEvent{Focused: true})
	simAwait(t, ctx, presented)
	v.event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 4, Down: true}})
	if err := simAwait(t, ctx, edge); err != nil || !dev.State().Keys[4] {
		t.Fatal("synthetic key was not held", err)
	}
	model.close()
	if err := simAwait(t, ctx, done); err != nil || ctx.Err() != nil {
		t.Fatal("viewer did not end on host quit", err, ctx.Err())
	}
	if hc.Connected() || !dev.State().Neutral() || !sourceStopped.Load() || d.input.Load() != nil || d.Snapshot().Ready {
		t.Fatal("quit left a live route, source, input or ready state")
	}
}
