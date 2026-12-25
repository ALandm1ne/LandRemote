//go:build windows && cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// Exercise the Qt client's Go RPC, not a Qt window. Only window visibility and
// focus are modeled: frame pixels and SEI tags come out of the native decoder.
func TestDesktopBridgeHeadlessInput(t *testing.T) {
	if os.Getenv("LANDREMOTE_QT_BRIDGE_INPUT_LOOPBACK") != "1" {
		t.Skip("opt-in headless Windows media + memory-input loopback")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	const token = "qt-input-test"
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	t.Setenv("LANDREMOTE_SIGNAL_TOKEN", token)
	ctrlDir := t.TempDir()
	ctrl, err := rendezvous.LoadOrCreateIdentity(ctrlDir)
	if err != nil {
		t.Fatal(err)
	}
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	hs, cs := pairStores(t, host, ctrl)
	row, _, err := cs.CheckAllowed(host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := rendezvous.NewPeerStore(ctrlDir).Upsert(row); err != nil {
		t.Fatal(err)
	}
	hc, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: host})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	d := newHostDaemon(host, hs, hc)
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	d.lanIP = testPrivateAddr(host, ctrl).String()
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	dev := new(inputtest.Memory)
	receipt := make(chan struct{}, 1)
	var wireEdges atomic.Int32
	hostConfig := PairedVideoHostConfig{DisableAudio: true,
		Source: "pattern", ControlMode: "desktop", Policy: tempPolicy(t), Redact: true,
		SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true,
		Fixture: &videoFixture{testDevice: dev, testRect: &input.Rect{Width: 640, Height: 480}, observed: func(k byte, err error) {
			switch k {
			case inputwire.MsgPresented:
				if err == nil {
					pulse(receipt)
				}
			case inputwire.MsgInput:
				wireEdges.Add(1)
			}
		}},
	}
	go d.Run(ctx, hostConfig)
	defer func() { cancel(); <-d.done }()

	model, err := newTrayModel(ctx, residentOptions{dir: ctrlDir, signal: url, pin: pin, policy: policyForStateDir(ctrlDir), redact: true})
	if err != nil {
		t.Fatal(err)
	}
	displayCfg := defaultPeerDisplayConfig()
	displayCfg.DPIMode = "recommended"
	if err := savePeerDisplayConfig(ctrlDir, host.DeviceID, displayCfg); err != nil {
		t.Fatal(err)
	}
	picture := make(chan winmedia.SinkControl, 1)
	model.runController = func(c context.Context, cfg PairedVideoControllerConfig) error {
		if cfg.DisplayConfig.DPIMode != "recommended" {
			t.Error("viewer did not load the paired host display preferences")
		}
		cfg.AllowLoopback = true
		cfg.NewPeer = loopbackVideoPeerFactory()
		cfg.SampleEndpoint = sample
		cfg.OSNotify = nil
		cfg.RunSink = func(c context.Context, visible bool, frames <-chan winmedia.Sample, ctl winmedia.SinkControl, log winmedia.LogFunc) error {
			if !visible || ctl.Mode != winmedia.ViewerControlLive || ctl.KeyboardActive == nil || ctl.Event == nil || ctl.Frame == nil {
				t.Error("expected tray control viewer callbacks")
				return errors.New("missing control viewer callbacks")
			}
			headless := winmedia.SinkControl{Mode: ctl.Mode, TagReceived: ctl.TagReceived, RequestKey: ctl.RequestKey}
			var first sync.Once
			headless.Frame = func(raw []byte, _ bool, tag winmedia.FrameTag, tagged bool) error {
				_, shown := winmedia.ReadCounter(raw) // present only a recognizable decoded pattern
				if err := ctl.Frame(raw, shown, tag, tagged); err != nil {
					return err
				}
				if shown {
					first.Do(func() { picture <- ctl })
				}
				return nil
			}
			// Never pass the requested visibility or any input/window callback to user32.
			return winmedia.SinkWithControl(c, false, frames, headless, log)
		}
		return RunPairedVideoController(c, cfg) // keep runViewer's OnViewerInput intact
	}

	client, server := net.Pipe()
	deadline, _ := ctx.Deadline()
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- serveDesktopModel(ctx, model, server, server); server.Close() }()
	defer func() {
		client.Close()
		if err := <-bridgeDone; err != nil && !t.Failed() {
			t.Error(err)
		}
	}()
	enc, dec := json.NewEncoder(client), json.NewDecoder(client)
	call := func(op, id string) desktopReply {
		t.Helper()
		if err := enc.Encode(desktopRequest{Version: 1, Op: op, DeviceID: id}); err != nil {
			t.Fatal(op, err)
		}
		var r desktopReply
		if err := dec.Decode(&r); err != nil {
			t.Fatal(op, err)
		}
		if !r.OK {
			t.Fatal(op, r.Code)
		}
		return r
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for !ok() {
			if !sleepContext(ctx, 10*time.Millisecond) {
				t.Fatal("timed out waiting for", what)
			}
		}
	}
	wait("paired host ready", func() bool {
		rows := call("snapshot", "").Devices
		return len(rows) == 1 && rows[0].DeviceID == host.DeviceID && rows[0].Phase == "ready"
	})
	call("start", host.DeviceID)
	ctl := simAwait(t, ctx, picture)
	wait("bound control channel", func() bool { return strings.Contains(call("snapshot", "").Message, "通道：已绑定") })
	event := func(e winmedia.ViewerEvent) {
		t.Helper()
		if err := ctl.Event(e); err != nil {
			t.Fatal(err)
		}
	}
	key := winmedia.ViewerEvent{Event: input.Event{Kind: input.Key, Code: 4, Down: true}}
	event(key) // attempt while video is visible but unfocused; must not reach the wire
	msg := call("snapshot", "").Message
	if ctl.KeyboardActive() || dev.State().Applied != 0 || !strings.Contains(msg, "回执：未发") || !strings.Contains(msg, "按键：已见未发") {
		t.Fatal("unfocused video enabled input or lost the suppressed edge:", msg)
	}

	event(winmedia.ViewerEvent{Focused: true})
	simAwait(t, ctx, receipt) // host verified the proof from an actual tagged, decoded picture
	if wireEdges.Load() != 0 || !ctl.KeyboardActive() {
		t.Fatalf("first focus grant: pre-grant wire edges=%d, keyboard active=%t", wireEdges.Load(), ctl.KeyboardActive())
	}
	event(key)
	event(winmedia.ViewerEvent{Event: input.Event{Kind: input.Button, Code: 1, Down: true, X: 300, Y: 240}})
	wait("host memory key and button down", func() bool { s := dev.State(); return s.Keys[4] && s.Buttons[1] })
	event(winmedia.ViewerEvent{Focused: false})
	wait("host release on blur", func() bool { return dev.State().Neutral() })
	msg = call("snapshot", "").Message
	for _, local := range []string{"通道：已绑定", "带标记帧：已呈现", "回执：已发", "鼠标按钮：已发", "按键：已发"} {
		if !strings.Contains(msg, local) {
			t.Fatalf("after blur, bridge omitted %q: %s", local, msg)
		}
	}
	if ctl.KeyboardActive() || strings.Contains(msg, "被控端输入") {
		t.Fatal("blur retained control or bridge attributed local sends to the host:", msg)
	}
	call("quit", "")
}
