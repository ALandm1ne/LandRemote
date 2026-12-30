//go:build windows && cgo

package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

func TestDirectVideoAndControlLoopback(t *testing.T) {
	runDirectControl(t, loopEndpoint(t), loopbackVideoPeerFactory())
}

func runDirectControl(t *testing.T, ep endpoint, factory func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error)) videoPath {
	t.Helper()
	f := directPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	device := new(inputtest.Memory)
	presented, edge := make(chan error, 4), make(chan error, 4)
	verified, connected := make(chan videoPath, 2), make(chan videoPath, 2)
	viewer := make(chan *pairedViewerInput, 1)
	policy := tempPolicy(t)
	fixture := &videoFixture{testRect: &input.Rect{Width: 960, Height: 720}, testDevice: device, observed: func(kind byte, err error) {
		switch kind {
		case inputwire.MsgPresented:
			select {
			case presented <- err:
			default:
			}
		case inputwire.MsgInput:
			edge <- err
		}
	}}
	hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
			Identity: f.host, Store: f.hs, Client: f.hc, Source: "pattern", ControlMode: "sim", Policy: policy, Fixture: fixture,
			SampleEndpoint: sample, NewPeer: factory, AllowLoopback: true, DisableAudio: true,
			OnVerified: func(_ uint64, peer string, path videoPath) {
				if peer != f.viewer.DeviceID {
					t.Error("wrong viewer")
				}
				verified <- path
			},
			OnRejected: func(reason string) { t.Log("host rejected", reason) },
		})
	}()
	mux := newSignalRouter(ctx, f.vc)
	go mux.Run(ctx)
	route, release, err := mux.openViewer(ctx, f.host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	go func() {
		viewerDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: f.viewer, Store: f.vs, PeerID: f.host.DeviceID, Client: route,
			SampleEndpoint: sample, NewPeer: factory, AllowLoopback: true, DisableAudio: true,
			Fixture: &videoFixture{shown: func(raw []byte, _ bool, _ winmedia.FrameTag, tagged bool) bool {
				_, ok := winmedia.ReadCounter(raw)
				return ok && tagged
			}},
			OnConnected: func(_ uint64, path videoPath, mode string) {
				if mode != "sim" {
					t.Error("missing simulated control")
				}
				connected <- path
			},
			OnViewerInput: func(v *pairedViewerInput) { viewer <- v },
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
	a, b := simAwait(t, ctx, verified), simAwait(t, ctx, connected)
	if !a.Local.IsValid() || a.Remote != b.Local || a.Local != b.Remote {
		t.Fatal("paths not reciprocal")
	}
	vi := simAwait(t, ctx, viewer)
	if err := vi.event(winmedia.ViewerEvent{Focused: true}); err != nil {
		t.Fatal(err)
	}
	if err := simAwait(t, ctx, presented); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "verified outbound connection history", func() bool {
		_, o, err := loadPeerMediaAndMetadata(filepath.Dir(f.vs.path), f.host.DeviceID)
		return err == nil && o.LastConnectedAt > 0 && o.LastRoute == connectionRoute(nil, b)
	})
	if _, o, err := loadPeerMediaAndMetadata(filepath.Dir(f.hs.path), f.viewer.DeviceID); err != nil || o.LastConnectedAt != 0 {
		t.Fatal("inbound session wrote outbound history", err)
	}
	for _, down := range []bool{true, false} {
		key := input.Event{Kind: input.Key, Code: 0x2a, Down: down}
		if err := vi.event(winmedia.ViewerEvent{Event: key}); err != nil {
			t.Fatal(err)
		}
		if err := simAwait(t, ctx, edge); err != nil || device.State().Keys[key.Code] != down {
			t.Fatal("verified input failed", err)
		}
	}
	return b
}
