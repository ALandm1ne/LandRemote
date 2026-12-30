package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/Microsoft/go-winio"
	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/winaudio"
	"landremote/internal/windisplay"
	"landremote/internal/winmedia"
)

func TestQtViewerCursorForView(t *testing.T) {
	for _, tc := range []struct {
		name string
		view input.CursorView
		want qtCursorMsg
	}{
		{"separate without shape", input.CursorView{Owner: input.CursorSeparate}, qtCursorMsg{Visible: true, System: input.Arrow}},
		{"separate hidden", input.CursorView{Owner: input.CursorSeparate, Shape: &input.CursorShape{Kind: input.CursorHidden}}, qtCursorMsg{}},
		{"embedded", input.CursorView{Owner: input.CursorInVideo, Shape: &input.CursorShape{Kind: input.CursorSystem, System: input.Hand}}, qtCursorMsg{InVideo: true}},
		{"unset owner", input.CursorView{}, qtCursorMsg{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := qtCursorForView(tc.view)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("cursor = %+v, want %+v", got, tc.want)
			}
			encoded := qtJSON(qtCursor, got).data
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &payload); err != nil {
				t.Fatal(err)
			}
			inVideo, present := payload["inVideo"]
			if present != tc.want.InVideo || (present && string(inVideo) != "true") {
				t.Fatalf("unexpected inVideo field in %s", encoded)
			}
		})
	}
}

func TestQtViewerFrameCodec(t *testing.T) {
	a, b, enabled := 0.25, 0.75, true
	for _, tt := range []struct {
		kind qtFrameType
		msg  any
	}{
		{qtHello, &qtHelloMsg{Version: 1, Token: strings.Repeat("de", 32), controllerMonitor: controllerMonitor{1280, 720, 125, 120}}},
		{qtPresent, &qtPresentMsg{Shown: true, Tagged: true, Active: true, Seq: 13, ReceivedNS: 1796700000000000000, Width: 1280, Height: 720}},
		{qtKey, &qtKeyMsg{Usage: 4, Down: true, LockMask: input.CapsLock, HasLockMask: true}},
		{qtPointer, &qtPointerMsg{Kind: "wheel", X: &a, Y: &b, WheelX: -120, WheelY: 120}},
		{qtClearInput, &struct{}{}},
		{qtSendSAS, &struct{}{}},
		{qtSetAudioMute, &qtMuteMsg{Muted: &enabled}},
		{qtDisplayApply, &qtApplyMsg{peerDisplayConfig: defaultPeerDisplayConfig(), SavePreference: &enabled}},
		{qtSuperScreenSet, &qtSuperScreenSetMsg{Enabled: true, controllerMonitor: controllerMonitor{1920, 1080, 125, 144}}},
		{qtDisplayRestore, &qtRestoreMsg{ResetPreference: true}},
		{qtFileDrop, &qtDropMsg{Paths: []string{"C:/文件.txt"}, X: &a, Y: &b}},
		{qtKeyframeRequest, &struct{}{}},
		{qtCloseSession, &struct{}{}},
		{qtSetClipboardSync, &struct {
			Enabled bool `json:"enabled"`
		}{true}},
		{qtClipboardState, &qtClipboardMsg{Enabled: true, Reason: "secure_desktop"}},
		{qtCursor, &qtCursorMsg{Visible: true, Width: 1, Height: 1, RGBA: []byte{1, 2, 3, 4}}},
		{qtSessionState, &qtSessionMsg{Phase: "reconnecting", Reason: "ip_changed", ReadOnly: true}},
		{qtDisplayState, &qtDisplayMsg{Preference: peerDisplayConfig{SuperScreenOnConnect: true}, State: &displayWireState{SuperScreenSupported: true, SuperScreenActive: true, SuperScreenPendingRestore: true, SuperScreenError: "fixture"}, Result: &displayWireResult{OK: true, SuperScreenChanged: true, SuperScreenActive: true}}},
		{qtTelemetry, &qtTelemetryMsg{FPS: 59.94, BitrateKbps: 1234.5, RTTMs: 0.5, PipeDrops: 11}},
		{qtControlCommand, &qtCommandMsg{Action: "reveal"}},
	} {
		var wire bytes.Buffer
		f := qtJSON(tt.kind, tt.msg)
		if err := writeQtFrame(&wire, f); err != nil {
			t.Fatalf("type %d: %v", tt.kind, err)
		}
		if h := wire.Bytes()[:8]; binary.LittleEndian.Uint32(h[:4]) != uint32(len(f.data)) || h[4] != byte(tt.kind) || h[5]|h[6]|h[7] != 0 {
			t.Fatalf("type %d header: %x", tt.kind, h)
		}
		decoded, err := readQtFrame(&wire, func(k qtFrameType) bool { return k == tt.kind })
		got := reflect.New(reflect.TypeOf(tt.msg).Elem()).Interface()
		if err != nil || decoded.kind != tt.kind || decodeQtJSON(decoded.data, got) != nil || !reflect.DeepEqual(got, tt.msg) {
			t.Fatalf("type %d: got %+v want %+v, err %v", tt.kind, got, tt.msg, err)
		}
	}
	var hdr [8]byte
	for _, tt := range []struct {
		length uint32
		kind   qtFrameType
		res    byte
	}{
		{1 << 31, qtHello, 0}, {1, qtKey, 0}, {qtVideoPrefix, qtVideoAU, 0},
		{qtVideoPrefix + winmedia.MaxAU + 1, qtVideoAU, 0}, {2, 30, 0}, {2, qtHello, 1},
	} {
		binary.LittleEndian.PutUint32(hdr[:4], tt.length)
		binary.LittleEndian.PutUint16(hdr[4:], uint16(tt.kind))
		hdr[6] = tt.res
		if _, err := readQtFrame(bytes.NewReader(hdr[:]), func(qtFrameType) bool { return true }); err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("invalid header was not rejected before reading payload: %+v, %v", tt, err)
		}
	}
	for _, raw := range []string{"null", "[]", "{", "{}{}", "{\"unknown\":true}", "{\"usage\":65536}"} {
		if decodeQtJSON([]byte(raw), &qtKeyMsg{}) == nil {
			t.Fatalf("accepted malformed key %q", raw)
		}
	}
}

func TestQtSuperScreenDisconnected(t *testing.T) {
	if qtSuperScreenSet != 23 {
		t.Fatal(qtSuperScreenSet)
	}
	p := &qtViewerPipe{displayClient: &controllerDisplayClient{}}
	for _, raw := range []string{`{}`, `{"enabled":null}`, `{"enabled":"true"}`, `{"enabled":true,"extra":0}`} {
		if err := p.handle(qtFrame{kind: qtSuperScreenSet, data: []byte(raw)}, &qtPresentation{}, winmedia.SinkControl{}, false); err == nil {
			t.Fatal(raw)
		}
	}
	if err := p.handle(qtJSON(qtSuperScreenSet, qtSuperScreenSetMsg{Enabled: true}), &qtPresentation{}, winmedia.SinkControl{}, false); err != nil || p.display.Result == nil || p.display.Result.Error != "display control unavailable" {
		t.Fatal(err, p.display.Result)
	}
}

func TestQtSuperScreenBeforeSinkStarts(t *testing.T) {
	p := &qtViewerPipe{in: make(chan qtFrame, 1)}
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.read(server, func() {}, make(chan struct{}))
	}()
	if err := writeQtFrame(client, qtJSON(qtSuperScreenSet, qtSuperScreenSetMsg{Enabled: true})); err != nil {
		t.Fatal(err)
	}
	client.Close()
	<-done
	if len(p.in) != 0 || p.display.Result == nil || p.display.Result.Error != "display control unavailable" {
		t.Fatal("command retained before a connected session", p.display.Result)
	}
}

func TestQtViewerPipeDisplayBounds(t *testing.T) {
	state := &displayWireState{SuperScreenSupported: true}
	for i := uint32(0); ; i++ {
		state.Resolutions = append(state.Resolutions, windisplay.ResolutionOption{Width: 1280 + i, Height: 720, RefreshRatesHz: []uint32{60, 120}})
		if i%32 == 0 {
			b, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if len(b) >= 35<<10 {
				if len(b) > 37<<10 {
					t.Fatal(len(b))
				}
				break
			}
		}
	}
	p := newQtViewerPipe(nil, qtViewerSession{})
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	c := &controllerDisplayClient{saved: defaultPeerDisplayConfig(), config: defaultPeerDisplayConfig(), log: func(string) {}}
	cfg.OnDisplayClient(c)
	cfg.OnConnected(1, videoPath{}, "desktop")
	result := &displayWireResult{OK: true, State: state}
	for _, msg := range []displayWireMessage{
		{Type: "display_result", RequestID: "A", Result: result},
		{Type: "display_state", State: state},
	} {
		raw, err := json.Marshal(msg)
		if err != nil || len(raw) > maxDisplayMessage {
			t.Fatalf("host message %d: %v", len(raw), err)
		}
		p.controls = nil
		c.handle(nil, msg)
		f, _ := p.next()
		var out qtDisplayMsg
		if f.kind != qtDisplayState || decodeQtJSON(f.data, &out) != nil || !reflect.DeepEqual(out.State, state) || result.State != state {
			t.Fatalf("invalid forwarded %s (%d bytes)", msg.Type, len(f.data))
		}
		if msg.Result != nil {
			if out.Result == nil || !out.Result.OK || out.Result.State != nil {
				t.Fatal("result missing or duplicated state")
			}
		} else if out.Result != nil {
			t.Fatal("state echoed the last completion")
		}
	}
	huge := &displayWireState{SuperScreenError: strings.Repeat("x", maxDisplayMessage)}
	f := qtDisplayFrame(qtDisplayMsg{State: huge, Preference: c.saved, Result: &displayWireResult{OK: true, State: huge}}, true)
	var out qtDisplayMsg
	if f.kind != qtDisplayState || decodeQtJSON(f.data, &out) != nil || out.Result == nil || out.Result.OK || out.Result.Error == "" || out.State != nil || !bytes.Contains(f.data, []byte("\"superScreenChanged\":false")) {
		t.Fatal("no explicit compact switch failure")
	}
}

func TestQtViewerPipeQueuedOperations(t *testing.T) {
	// Use ordered local WebRTC channels. Only take commands out of p.in
	// after advancing the session, then fence each negative check on the wire.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wire := make(chan displayWireMessage, 16)
	open := func() *webrtc.DataChannel {
		t.Helper()
		ep := loopEndpoint(t)
		host, viewer := simPeer(t, ep), simPeer(t, ep)
		host.OnDataChannel(func(dc *webrtc.DataChannel) {
			dc.OnMessage(func(raw webrtc.DataChannelMessage) {
				var m displayWireMessage
				if err := json.Unmarshal(raw.Data, &m); err != nil {
					t.Error(err)
				}
				wire <- m
			})
		})
		dc, err := viewer.CreateDataChannel(displayChannelLabel, nil)
		if err != nil {
			t.Fatal(err)
		}
		opened := make(chan struct{})
		dc.OnOpen(func() { close(opened) })
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		done := make(chan error, 1)
		go func() { done <- negotiate(ctx, newWire(ctx, a, a), host, false, ep.IP, ep.IP) }()
		if err := negotiate(ctx, newWire(ctx, b, b), viewer, true, ep.IP, ep.IP); err != nil {
			t.Fatal(err)
		}
		if err := simAwait(t, ctx, done); err != nil {
			t.Fatal(err)
		}
		simAwait(t, ctx, opened)
		return dc
	}
	one, two := open(), open()
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: strings.Repeat("a", 64)})
	cfg := PairedVideoControllerConfig{PeerID: p.session.DeviceID}
	p.configure(&cfg, t.TempDir())
	c := &controllerDisplayClient{saved: defaultPeerDisplayConfig(), config: defaultPeerDisplayConfig(), log: func(string) {}}
	cfg.OnDisplayClient(c)
	state := &displayWireState{SuperScreenSupported: true}
	bind := func(epoch uint64, dc *webrtc.DataChannel) *sharingEpoch {
		s := newSharingEpoch(t.Context(), nil, p.clipboardPrefs, func() uint64 { return 1 }, false, true, true)
		t.Cleanup(s.stop)
		s.fileDC = dc
		s.active.Store(true)
		cfg.OnSharing(s)
		cfg.OnConnected(epoch, videoPath{}, "desktop")
		c.handle(dc, displayWireMessage{Type: "display_state", State: state})
		return s
	}
	queue := func(generation uint64) {
		server, client := net.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); p.read(server, func() {}, make(chan struct{})) }()
		save := false
		for _, f := range []qtFrame{
			qtJSON(qtDisplayApply, qtApplyMsg{Generation: generation, peerDisplayConfig: peerDisplayConfig{ResolutionMode: "custom", CustomWidth: 1280, CustomHeight: 720, DPIMode: "keep"}, SavePreference: &save}),
			qtJSON(qtDisplayRestore, qtRestoreMsg{Generation: generation}),
			qtJSON(qtSuperScreenSet, qtSuperScreenSetMsg{Generation: generation, Enabled: true, controllerMonitor: controllerMonitor{1280, 720, 100, 60}}),
			qtJSON(qtFileDrop, qtDropMsg{Generation: generation, Paths: []string{"C:/fixture.txt"}}),
		} {
			if err := writeQtFrame(client, f); err != nil {
				t.Fatal(err)
			}
		}
		client.Close()
		<-done
	}
	consume := func() {
		t.Helper()
		if len(p.in) != 4 {
			t.Fatalf("queued %d operations", len(p.in))
		}
		for range 4 {
			// Simulate the sink having observed connected before the swap.
			if err := p.handle(<-p.in, &qtPresentation{}, winmedia.SinkControl{}, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	queue(0)
	if len(p.in) != 0 {
		t.Fatal("queued while offline")
	}
	old := bind(1, one)
	queue(1)
	cfg.OnTearDown("link_lost")
	c.detach()
	next := bind(3, two) // an unverified transport was skipped
	consume()
	queue(1) // stale bytes buffered in Qt's write queue
	if len(p.in) != 0 {
		t.Fatal("accepted previous viewer generation")
	}
	if err := sendDisplay(two, displayWireMessage{Type: "fence"}); err != nil {
		t.Fatal(err)
	}
	if got := simAwait(t, ctx, wire); got.Type != "fence" || len(next.viewerRequests) != 0 || len(old.viewerRequests) != 0 {
		t.Fatal("old operation crossed epoch", got.Type)
	}
	p.controls = nil
	queue(2)
	consume()
	for range 3 {
		f, _ := p.next()
		var receipt qtDisplayMsg
		if f.kind != qtDisplayState || decodeQtJSON(f.data, &receipt) != nil || receipt.State != nil || receipt.Result == nil || !receipt.Result.Deferred || !receipt.Result.OK {
			t.Fatalf("missing ordered receipt: %s", f.data)
		}
	}
	if len(next.viewerRequests) != 1 {
		t.Fatal("missing fresh file drop")
	}
	var apply, switchID string
	for _, kind := range []string{"display_apply", "display_restore", "display_super_screen_set"} {
		m := simAwait(t, ctx, wire)
		if m.Type != kind || m.RequestID == "" {
			t.Fatalf("wanted %s, got %s", kind, m.Type)
		}
		if m.Type == "display_apply" {
			apply = m.RequestID
		}
		switchID = m.RequestID
	}
	reply := func(id string, r *displayWireResult, matched bool) {
		t.Helper()
		p.controls = nil
		c.handle(two, displayWireMessage{Type: "display_result", RequestID: id, Result: r})
		f, _ := p.next()
		if f.kind != qtDisplayState || bytes.Contains(f.data, []byte("superScreenChanged")) != matched || bytes.Contains(f.data, []byte("\"result\"")) != matched {
			t.Fatalf("incorrect completion: %s", f.data)
		}
	}
	reply(apply, &displayWireResult{OK: true, State: state}, false)
	p.controls = nil
	c.update() // preference save echo
	if f, _ := p.next(); bytes.Contains(f.data, []byte("result")) {
		t.Fatal("preference completed switch")
	}
	reply(switchID, &displayWireResult{OK: true, Deferred: true}, false)
	reply(switchID, &displayWireResult{Error: "switch failed"}, true)
	reply(switchID, &displayWireResult{OK: true}, false)
	if p.pendingDisplay != 0 || c.config.hasStartupIntent() {
		t.Fatal("completed switch retained for replay")
	}

	// An older ordinary edit and a duplicate switch result cannot finish
	// a new ordinary edit. Only its own final response carries a result.
	restore := qtJSON(qtDisplayRestore, qtRestoreMsg{})
	restore.target = &qtTarget{epoch: 3, display: two}
	if err := p.handle(restore, &qtPresentation{}, winmedia.SinkControl{}, true); err != nil {
		t.Fatal(err)
	}
	edit := simAwait(t, ctx, wire)
	reply(apply, &displayWireResult{OK: true}, false)
	reply(switchID, &displayWireResult{Error: "late"}, false)
	reply(edit.RequestID, &displayWireResult{Deferred: true}, false)
	p.controls = nil
	c.handle(two, displayWireMessage{Type: "display_result", RequestID: edit.RequestID, Result: &displayWireResult{OK: true}})
	fresh, _ := p.next()
	var out qtDisplayMsg
	if fresh.kind != qtDisplayState || decodeQtJSON(fresh.data, &out) != nil || out.Result == nil || !out.Result.OK || bytes.Contains(fresh.data, []byte("superScreenChanged")) || p.pendingDisplay != 0 {
		t.Fatal("missing final ordinary result", string(fresh.data))
	}

	// Lose the generation during a monitor query, after the channel
	// check but before the actual write. Keep the old channel open.
	c.liveLocal = func() (windisplay.Snapshot, error) {
		cfg.OnTearDown("ip_changed")
		return windisplay.Snapshot{}, nil
	}
	f := qtJSON(qtSuperScreenSet, qtSuperScreenSetMsg{Enabled: true})
	f.target = &qtTarget{epoch: 3, display: two}
	if err := p.handle(f, &qtPresentation{}, winmedia.SinkControl{}, true); err != nil {
		t.Fatal(err)
	}
	if err := sendDisplay(two, displayWireMessage{Type: "fence"}); err != nil {
		t.Fatal(err)
	}
	if got := simAwait(t, ctx, wire); got.Type != "fence" || p.pendingDisplay != 0 {
		t.Fatal("sent after teardown", got.Type)
	}
	p.controls = nil
	c.handle(two, displayWireMessage{Type: "display_result", RequestID: switchID, Result: &displayWireResult{OK: true, State: state}})
	if len(p.controls) != 0 || p.displayDC != nil {
		t.Fatal("late callback restored the detached display")
	}
}

func TestQtViewerPipeRejectsHandshake(t *testing.T) {
	p, err := openQtViewerPipe("host", "Host", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	go p.serve(cancel)
	defer p.finish("test")
	dial := func() net.Conn {
		t.Helper()
		c, err := winio.DialPipeContext(ctx, p.session.PipeName)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		deadline, _ := ctx.Deadline()
		_ = c.SetDeadline(deadline)
		return c
	}
	for _, hello := range []qtHelloMsg{
		{Version: 1, Token: strings.Repeat("0", 64)},
		{Version: 2, Token: p.session.Token},
		{Version: 1, Token: p.session.Token[:32]},
	} {
		bad := dial()
		if err := writeQtFrame(bad, qtJSON(qtHello, hello)); err != nil {
			t.Fatal(err)
		}
		if n, err := bad.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Fatalf("untrusted Hello received %d bytes, %v", n, err)
		}
		_ = bad.Close()
		select {
		case <-p.ready:
			t.Fatal("invalid Hello acquired viewer")
		default:
		}
	}
	c := dial()
	if err := writeQtFrame(c, qtJSON(qtHello, qtHelloMsg{Version: 1, Token: p.session.Token})); err != nil {
		t.Fatal(err)
	}
	frame, err := readQtFrame(c, qtServerMessage)
	if err != nil || frame.kind != qtSessionState {
		t.Fatal(frame.kind, err)
	}
}

func qtServerMessage(k qtFrameType) bool {
	return k >= qtVideoAU && k <= qtMsgMediaState || k == qtClipboardState || k == qtAudioOutputState
}

func TestQtViewerPresentationStall(t *testing.T) {
	for _, outcome := range []string{"reconnect", "advanced", "hidden", "inactive", "clear", "idle", "paused delivery"} {
		t.Run(outcome, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				p := newQtViewerPipe(nil, qtViewerSession{})
				var cfg PairedVideoControllerConfig
				p.configure(&cfg, dir)
				p.state.Phase, p.epoch = "connected", 1
				q := qtPresentation{epoch: 1}
				var requests, renewals, withdrawals, frames int
				ctl := winmedia.SinkControl{
					RequestKey: func() { requests++ },
					Visibility: func(shown bool) error {
						if shown {
							renewals++
						} else {
							withdrawals++
						}
						return nil
					},
					Frame: func([]byte, bool, winmedia.FrameTag, bool) error {
						frames++
						return nil
					},
				}
				send := func(seq uint64) {
					p.history[seq] = qtVideoMeta{seq: seq, received: int64(seq)}
					p.videoSent(seq, time.Now())
				}
				receipt := func(seq uint64, shown, active bool) {
					t.Helper()
					msg := qtPresentMsg{Seq: seq, ReceivedNS: int64(seq), Shown: shown, Active: active, Width: 800, Height: 600}
					if err := p.presentation(&q, msg, ctl); err != nil {
						t.Fatal(err)
					}
				}
				send(1)
				receipt(1, true, true)
				time.Sleep(time.Hour)
				receipt(1, true, true)
				if renewals != 1 || requests != 0 || frames != 1 {
					t.Fatal("idle duplicate did not renew visibility exactly once")
				}
				switch outcome {
				case "hidden":
					receipt(1, false, false)
				case "inactive":
					receipt(1, true, false)
				case "clear":
					if err := p.handle(qtJSON(qtClearInput, struct{}{}), &q, ctl, true); err != nil {
						t.Fatal(err)
					}
				}
				send(2)
				for i := 1; i <= 5; i++ {
					time.Sleep(time.Second)
					if outcome != "idle" && (outcome != "paused delivery" || i <= 2) {
						send(uint64(i + 2))
					}
					if i == 2 {
						receipt(1, true, true) // duplicate races the guard tick
					}
					if err := p.guardPresentation(&q, ctl, time.Now()); err != nil {
						t.Fatal(err)
					}
					if i < 5 && cfg.presentationStalled(1, time.Now()) {
						t.Fatal("early reconnect")
					}
					if i == 3 && outcome == "advanced" {
						receipt(5, true, true)
					}
				}
				switch outcome {
				case "idle", "hidden", "inactive", "clear":
					if requests != 0 || withdrawals != 0 || cfg.presentationStalled(1, time.Now()) {
						t.Fatal("idle or inactive presentation triggered recovery")
					}
					return
				}
				if requests != 1 || withdrawals != 1 || renewals != 1 {
					t.Fatalf("key requests=%d, withdrawals=%d, renewals=%d", requests, withdrawals, renewals)
				}
				if cfg.presentationStalled(2, time.Now()) || cfg.presentationStalled(1, time.Now()) != (outcome == "reconnect") {
					t.Fatal("wrong presentation timeout or epoch")
				}
				if outcome == "advanced" {
					if !q.active || frames != 2 {
						t.Fatal("new presentation did not restore input")
					}
					return
				}
				receipt(1, true, true)
				if q.active || renewals != 1 || frames != 1 {
					t.Fatal("duplicate reauthorized stale input")
				}
				cfg.notifyTearDown("presentation_timeout")
				p.videoSent(7, time.Now())
				if p.state.Phase != "reconnecting" || p.progress != (qtVideoProgress{}) || !p.waitIDR {
					t.Fatal("presentation timeout did not reset the epoch")
				}
			})
		})
	}
}

func TestQtViewerPipeBackpressure(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.controls = nil
	p.state.Phase, p.epoch = "connected", 1
	c, client := net.Pipe()
	defer client.Close()
	defer c.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	done := make(chan struct{})
	go func() { defer close(done); p.write(c) }()
	idr := []byte{0, 0, 0, 1, 0x65, 0x55}
	delta := []byte{0, 0, 0, 1, 0x61, 0x55}
	proof := winmedia.FrameTag{Epoch: 1 << 32, Serial: 5}
	get := func() qtFrame {
		t.Helper()
		f, err := readQtFrame(client, qtServerMessage)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	p.queueAU(idr, 250, proof, true, true, 1)
	sharingWait(t, "blocked AU write", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.history[1].seq == 1
	})
	// A blocked write must absorb a 120 fps repair burst with room to spare.
	sent := 0
	for _, want := range []int{24, 48} {
		for ; sent < want; sent++ {
			p.queueAU(delta, int64(sent), proof, true, false, 1)
		}
		p.mu.Lock()
		queued, drops, wait, key := len(p.video), p.pipeDrops, p.waitIDR, p.needKey
		p.mu.Unlock()
		if queued != want || drops != 0 || wait || key {
			t.Fatalf("burst of %d: queued %d, drops %d, waiting for IDR %t, requesting key %t", want, queued, drops, wait, key)
		}
	}
	p.queueAU(delta, qtVideoDepth, proof, true, false, 1)   // overflow
	p.queueAU(delta, qtVideoDepth+1, proof, true, false, 1) // still waiting for IDR
	if !p.reveal(context.Background()) {
		t.Fatal("video write blocked reveal producer")
	}
	p.updateDisplay(nil, defaultPeerDisplayConfig(), &displayWireResult{OK: true})
	p.mu.Lock()
	p.cursor = qtJSON(qtCursor, qtCursorMsg{Reset: true})
	p.telemetry = qtJSON(qtTelemetry, qtTelemetryMsg{PipeDrops: p.pipeDrops})
	queued, drops, needIDR := len(p.video), p.pipeDrops, p.waitIDR && p.needKey
	p.mu.Unlock()
	if queued != 0 || drops != qtVideoDepth+2 || !needIDR {
		t.Fatalf("overflow: queued %d, drops %d, recovery %t", queued, drops, needIDR)
	}
	p.queueAU(idr, 300, proof, true, true, 1)
	for _, kind := range []qtFrameType{qtVideoAU, qtControlCommand, qtDisplayState, qtCursor, qtTelemetry, qtVideoAU} {
		f := get()
		if f.kind != kind {
			t.Fatalf("want %d got %d", kind, f.kind)
		}
		if kind == qtVideoAU {
			if !bytes.Equal(f.data[qtVideoPrefix:], idr) || f.data[24] != 3 || !bytes.Equal(f.data[25:32], make([]byte, 7)) ||
				binary.LittleEndian.Uint64(f.data[8:16]) == 0 || binary.LittleEndian.Uint64(f.data[16:24]) == 0 {
				t.Fatal("video binary layout or recovery payload is invalid", f.data)
			}
		}
	}
	p.mu.Lock()
	p.closing = true
	p.notify()
	p.mu.Unlock()
	<-done
}

// This fixture runs the real bridge, local pipe, signed WSS negotiation and
// WebRTC channels. The test client substitutes deterministic presentation
// receipts for the Phase 2 Qt decoder and treats all devices as memory fixtures.
func TestQtViewerPairedLoopback(t *testing.T) {
	runQtViewerPairedLoopback(t, false)
}

func TestWorkbenchPairedLoopback(t *testing.T) {
	runQtViewerPairedLoopback(t, true)
}

func runQtViewerPairedLoopback(t *testing.T, service bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	const token = "qt-pipe-loopback"
	url, pin, _, stop := startLocalRendezvous(t, token)
	defer stop()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	incoming, _ := rendezvous.NewEphemeralIdentity()
	hostStore, viewerStore := pairStores(t, host, viewer)
	asHost, inboundStore := pairStores(t, viewer, incoming)
	rec, _, err := asHost.CheckAllowed(incoming.DeviceID)
	if err != nil || viewerStore.Upsert(rec) != nil {
		t.Fatal("could not pair incoming fixture", err)
	}
	client := func(id *rendezvous.Identity) *rendezvous.Client {
		t.Helper()
		c, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.WaitConnected(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	hc, vc, ic := client(host), client(viewer), client(incoming)
	router := newSignalRouter(ctx, vc)
	tracker := newPeerStatusTracker(viewer, viewerStore, router.status)
	go router.Run(ctx)
	go tracker.Run(ctx)
	ep := loopEndpoint(t)
	backend, _, files := loopSharing(t)
	viewSharing, _, _ := loopSharing(t)
	manager, _ := fakeMonitor(filepath.Dir(hostStore.path))
	dev := new(inputtest.Memory)
	cursorSource := new(fakeCursor)
	cursorSource.value.Store(&input.CursorShape{Kind: input.CursorRGBA, Width: 1, Height: 1, RGBA: []byte{128, 196, 255, 255}})
	var sas atomic.Int32
	rect := input.Rect{Width: 640, Height: 480}
	forceIDR := make(chan struct{}, 1)
	var remoteSource atomic.Pointer[winmedia.SourceControl]
	source := func(c context.Context, name string, force *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
		if name == "desktop" {
			remoteSource.Store(&ctl)
		}
		timer := time.NewTicker(20 * time.Millisecond)
		defer timer.Stop()
		var i uint32
		for {
			select {
			case <-c.Done():
				return c.Err()
			case <-timer.C:
				i++
				if name == "desktop" && ctl.OnMediaStatus != nil {
					fps := winmedia.EffectiveCaptureFPSForLevel(2560, 1600, ctl.FPSCap.Load(), ctl.MaxH264Level)
					ctl.OnMediaStatus(winmedia.ActiveMediaStatus{EffectiveFPS: fps, MaxFPSForRes: winmedia.CaptureFPSForLevel(2560, 1600, ctl.MaxH264Level), H264Level: ctl.MaxH264Level, CapturePath: winmedia.CaptureDXGIVP})
				}
				nal := byte(0x61)
				if force.Swap(false) {
					if name == "desktop" {
						pulse(forceIDR)
					}
					nal = 0x65
				}
				if i == 1 || i%15 == 0 {
					nal = 0x65
				}
				b := []byte{0, 0, 0, 1, nal, 0x55}
				if nal == 0x65 {
					b = videoTestIDR(1) // Include parameter sets required by the RTP recovery gate.
				}
				if ctl.Issue != nil {
					if ctl.NeedsSelection() {
						_ = ctl.Selected(rect, input.CursorSeparate)
					}
					if tag, ok := ctl.Issue(); ok {
						b, err := winmedia.AttachFrameTag(b, tag)
						if err != nil {
							return err
						}
						if err := emit(winmedia.Sample{Data: b, Stamp: i * 1800}); err != nil {
							return err
						}
						continue
					}
				}
				if err := emit(winmedia.Sample{Data: b, Stamp: i * 1800}); err != nil {
					return err
				}
			}
		}
	}
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	makeHost := func(id *rendezvous.Identity, store *localPeerStore, c signalTransport) *HostDaemon {
		d := newHostDaemon(id, store, c)
		d.probeDesktop = func() string { return hostOrdinaryDesktop }
		d.lanIP = testPrivateAddr(host, viewer).String()
		return d
	}
	remoteReady := make(chan rendezvous.VideoReadyPayload, 4)
	remote := makeHost(host, hostStore, &qtSignalTrace{signalTransport: hc, ready: remoteReady})
	local := makeHost(viewer, viewerStore, router.host)
	screen := &fakeSuperScreen{supported: true}
	go remote.Run(ctx, PairedVideoHostConfig{
		superScreen: screen,
		OnHostInput: func(h *pairedHostInput) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.display != nil {
				before := h.display.onBeforeTopologyChange
				h.display.onBeforeTopologyChange = func() { before(); screen.invalidated = true }
			}
		},
		Source: "desktop", ControlMode: "desktop", Display: manager, Sharing: backend, Policy: tempPolicy(t),
		SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), RunSource: source, AllowLoopback: true,
		Fixture: &videoFixture{testRect: &rect, testDevice: dev, cursor: cursorSource},
		AudioCapture: func(c context.Context, _ winaudio.LogFunc, _ func([]float32, bool) error) error {
			<-c.Done()
			return c.Err()
		},
		SendSAS: func(context.Context) error { sas.Add(1); return nil },
	})
	go local.Run(ctx, PairedVideoHostConfig{
		Source: "pattern", Policy: tempPolicy(t), SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(),
		RunSource: source, AllowLoopback: true, DisableAudio: true,
	})
	defer func() { cancel(); <-local.done; <-remote.done }()
	var inboundFrames atomic.Int32
	inboundDone := make(chan error, 1)
	go func() {
		inboundDone <- RunPairedVideoController(ctx, PairedVideoControllerConfig{
			Identity: incoming, Store: inboundStore, Client: ic, PeerID: viewer.DeviceID, ReadOnly: true, DisableAudio: true,
			SampleEndpoint: sample, NewPeer: loopbackVideoPeerFactory(), AllowLoopback: true,
			RunSink: func(c context.Context, _ bool, q <-chan winmedia.Sample, _ winmedia.SinkControl, _ winmedia.LogFunc) error {
				for {
					select {
					case <-c.Done():
						return c.Err()
					case <-q:
						inboundFrames.Add(1)
					}
				}
			},
		})
	}()
	defer func() { cancel(); <-inboundDone }()
	sharingWait(t, "active incoming session", func() bool { return local.Snapshot().Busy && inboundFrames.Load() > 0 })

	dir := filepath.Dir(viewerStore.path)
	worker := &residentRun{ctx: ctx, client: vc, host: local, tracker: tracker, router: router}
	o := residentOptions{dir: dir}
	var bridge *desktopBridge
	if service {
		stop, err := listenWorkbench(ctx, dir, worker, testPipeUser)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		bridge = newServiceBridge(ctx, o, workbenchDial(dir, testPipeUser))
		bridge.model.id = viewer // same ephemeral key as the loopback WSS client
	} else {
		bridge = &desktopBridge{model: &trayModel{ctx: ctx, cancel: cancel, id: viewer, o: o, qtViewers: true, r: worker}}
	}
	defer bridge.Close()
	model := bridge.model
	model.outputs.enumerate = func() ([]winaudio.OutputDevice, error) {
		return []winaudio.OutputDevice{{ID: "test-output", Name: "Synthetic", Active: true, IsDefault: true}}, nil
	}
	defer func() { cancel(); model.workers.Wait() }()
	sessions := make(chan rendezvous.SDPPayload, 4)
	outgoingByes := make(chan rendezvous.Envelope, 4)
	var controllerSharing atomic.Pointer[sharingEpoch]
	model.runController = func(c context.Context, cfg PairedVideoControllerConfig) error {
		if cfg.DisplayConfig.SuperScreenOnConnect == cfg.ReadOnly {
			return errors.New("incorrect per-session Super Screen startup policy")
		}
		cfg.SampleEndpoint, cfg.NewPeer, cfg.AllowLoopback = sample, loopbackVideoPeerFactory(), true
		cfg.Sharing = viewSharing
		onSharing := cfg.OnSharing
		cfg.OnSharing = func(s *sharingEpoch) { onSharing(s); controllerSharing.Store(s) }
		cfg.AudioRender = func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
			return nil, nil
		}
		trace := &qtSignalTrace{signalTransport: cfg.Client, byes: outgoingByes}
		cfg.Client = trace
		onConnected := cfg.OnConnected
		cfg.OnConnected = func(epoch uint64, path videoPath, mode string) {
			onConnected(epoch, path, mode)
			sessions <- trace.offer
		}
		return RunPairedVideoController(c, cfg)
	}
	op := func(q desktopRequest) desktopReply {
		t.Helper()
		r := bridge.handle(ctx, q)
		if !r.OK {
			t.Fatal(q.Op, r.Code, r.Message)
		}
		return r
	}
	start := func(readOnly bool) net.Conn {
		t.Helper()
		sharingWait(t, "outgoing peer readiness", func() bool {
			for _, row := range op(desktopRequest{Op: "snapshot"}).Devices {
				if row.DeviceID == host.DeviceID && row.Phase == "ready" {
					return true
				}
			}
			return false
		})
		session := op(desktopRequest{Op: "start", DeviceID: host.DeviceID, ReadOnly: readOnly}).ViewerSession
		if session == nil || !session.AudioOutputControls || !session.ClipboardControls || session.State != "connecting" || session.ReadOnly != readOnly || len(session.Token) != 64 || session.DeviceID != host.DeviceID || session.DeviceName == "" {
			t.Fatalf("start descriptor: %+v", session)
		}
		if current := op(desktopRequest{Op: "snapshot"}).ViewerSession; current == nil || !reflect.DeepEqual(current, session) {
			t.Fatalf("active snapshot descriptor: %+v", current)
		}
		r := bridge.handle(ctx, desktopRequest{Op: "start", DeviceID: host.DeviceID})
		if r.Code != "viewer-busy" {
			t.Fatal("accepted another start", r.Code)
		}
		c, err := winio.DialPipeContext(ctx, session.PipeName)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		until, _ := ctx.Deadline()
		_ = c.SetDeadline(until)
		if err := writeQtFrame(c, qtJSON(qtHello, qtHelloMsg{Version: 1, Token: session.Token, AudioOutputControls: !readOnly, ClipboardControls: !readOnly, MediaControls: true, AppliedMedia: true, controllerMonitor: controllerMonitor{1440, 900, 125, 120}})); err != nil {
			t.Fatal(err)
		}
		return c
	}
	var display qtDisplayMsg
	var startupResult *displayWireResult
	read := func(c net.Conn) qtFrame {
		t.Helper()
		f, err := readQtFrame(c, qtServerMessage)
		if err != nil {
			t.Fatal("read pipe:", err)
		}
		if f.kind == qtDisplayState {
			display = qtDisplayMsg{}
			if err := decodeQtJSON(f.data, &display); err != nil {
				t.Fatal(err)
			}
			if startupResult == nil && display.Result != nil {
				startupResult = display.Result
			}
		}
		return f
	}
	send := func(c net.Conn, typ qtFrameType, value any) {
		t.Helper()
		if err := writeQtFrame(c, qtJSON(typ, value)); err != nil {
			t.Fatal(typ, err)
		}
	}
	await := func(c net.Conn, kind qtFrameType, value any, check func() bool) {
		t.Helper()
		for {
			f := read(c)
			if f.kind != kind {
				continue
			}
			reflect.ValueOf(value).Elem().SetZero()
			if err := decodeQtJSON(f.data, value); err != nil {
				t.Fatal(kind, err)
			}
			if check() {
				return
			}
		}
	}
	present := func(c net.Conn, tagged bool) qtPresentMsg {
		t.Helper()
		for {
			f := read(c)
			if f.kind != qtVideoAU || tagged && f.data[24]&1 == 0 {
				continue
			}
			au, _, tagLeaked, err := winmedia.ExtractFrameTag(f.data[qtVideoPrefix:])
			if err != nil || tagLeaked || len(au) == 0 {
				t.Fatal("invalid decoder AU", err)
			}
			r := qtPresentMsg{
				Shown: true, Active: true, Tagged: f.data[24]&1 != 0, Width: 640, Height: 480,
				ReceivedNS: int64(binary.LittleEndian.Uint64(f.data[8:])), Seq: binary.LittleEndian.Uint64(f.data[16:]),
			}
			send(c, qtPresent, r)
			return r
		}
	}
	startup := defaultPeerDisplayConfig()
	startup.SuperScreenOnConnect = true
	if err := savePeerDisplayConfig(dir, host.DeviceID, startup); err != nil {
		t.Fatal(err)
	}
	c := start(false)
	var output qtOutputState
	await(c, qtAudioOutputState, &output, func() bool { return len(output.Outputs) != 0 })
	if !output.Supported || output.Override || len(output.Outputs) != 1 {
		t.Fatal("wrong initial output state")
	}
	var media qtMediaState
	await(c, qtMsgMediaState, &media, func() bool { return true })
	if media != makeQtMediaState(defaultPeerMediaConfig(), defaultControllerUIConfig(), "") {
		t.Fatal(media)
	}
	var state qtSessionMsg
	await(c, qtSessionState, &state, func() bool { return state.Phase == "connected" && state.AudioAvailable })
	var clip qtClipboardMsg
	for _, on := range []bool{false, true} {
		send(c, qtSetClipboardSync, map[string]bool{"enabled": on})
		await(c, qtClipboardState, &clip, func() bool { return clip.Enabled == on && clip.Effective == on && clip.Available })
		if !on && clip.Reason != "disabled_local" {
			t.Fatal(clip)
		}
	}
	saved := peerMediaConfig{BitrateMbps: 24, FPSCap: 30, EncoderMode: "software", AudioBitrateKbps: 96, AudioJitterMode: "smooth"}
	send(c, qtMsgSetMediaPrefs, projectMedia(saved))
	await(c, qtMsgMediaState, &media, func() bool { return media.qtMediaPrefs == projectMedia(saved) })
	send(c, qtMsgSetAudioVolume, map[string]int{"volume": 48})
	await(c, qtMsgMediaState, &media, func() bool { return media.AudioVolume == 48 })
	send(c, qtMsgSetHudPrefs, map[string]any{"visible": false, "expanded": true, "posX": 0.25, "posY": 0.75})
	await(c, qtMsgMediaState, &media, func() bool {
		return media.HudVisible && media.HudExpanded && media.HudPosX == .25 && media.HudPosY == .75
	})
	send(c, qtMsgSetAudioVolume, map[string]int{"volume": 101})
	await(c, qtMsgMediaState, &media, func() bool { return media.Notice != "" })
	if media.AudioVolume != 48 {
		t.Fatal("invalid volume applied", media)
	}

	checkHostMedia := func() {
		t.Helper()
		sharingWait(t, "SRTCP preferences on host", func() bool {
			src := remoteSource.Load()
			return src != nil && src.FPSCap.Load() == saved.FPSCap && src.EncoderMode.Load() == winmedia.EncoderModeSoftware && src.Bitrate() == saved.BitrateMbps*winmedia.Mbps
		})
	}
	checkHostMedia()
	ready := displayAwait(t, ctx, remoteReady, "controllable READY")
	offer := displayAwait(t, ctx, sessions, "controllable offer")
	if ready.ControlMode != "desktop" || !ready.Display || !ready.Clipboard || !ready.FileTransfer || !offer.Caps["display"] {
		t.Fatal("controllable session missing capabilities", ready, offer.Caps)
	}
	superResult := func(active bool) bool {
		return display.State != nil && display.State.SuperScreenActive == active && display.Result != nil &&
			display.Result.OK && display.Result.SuperScreenChanged && display.Result.SuperScreenActive == active
	}
	if startupResult == nil {
		await(c, qtDisplayState, &display, func() bool { return startupResult != nil })
	}
	if !startupResult.OK || !startupResult.SuperScreenActive || display.State == nil || !display.State.SuperScreenActive {
		t.Fatal("startup did not enter Super Screen", startupResult)
	}
	if !display.Preference.SuperScreenOnConnect || display.State.CurrentMode.Width != 1440 || display.State.CurrentMode.Height != 900 || display.State.CurrentMode.RefreshHz != 120 || display.State.DPI.CurrentPercent != 125 {
		t.Fatal("startup Hello monitor", display.State, display.Preference)
	}
	for _, enabled := range []bool{false, true, false} {
		send(c, qtSuperScreenSet, qtSuperScreenSetMsg{Enabled: enabled, controllerMonitor: controllerMonitor{1600, 900, 150, 144}})
		await(c, qtDisplayState, &display, func() bool { return superResult(enabled) })
		if enabled && (display.State.CurrentMode.Width != 1600 || display.State.CurrentMode.Height != 900 || display.State.CurrentMode.RefreshHz != 144 || display.State.DPI.CurrentPercent != 150) {
			t.Fatal("live monitor", display.State)
		}
	}
	send(c, qtKey, qtKeyMsg{Usage: 4, Down: true})
	send(c, qtSendSAS, struct{}{})
	present(c, false) // activates canvas focus; the host can then issue a proof
	receipt := present(c, true)
	var cursor qtCursorMsg
	await(c, qtCursor, &cursor, func() bool { return cursor.Visible && cursor.System == 0 })
	if cursor.Width != 1 || cursor.Height != 1 || !bytes.Equal(cursor.RGBA, []byte{128, 196, 255, 255}) {
		t.Fatal("cursor shape mismatch", cursor)
	}
	if dev.State().Applied != 0 || sas.Load() != 0 {
		t.Fatal("input reached the host before presentation")
	}
	send(c, qtPresent, receipt)
	x, y := 0.25, 0.75
	muted := true
	send(c, qtKey, qtKeyMsg{Usage: 4, Down: true, HasLockMask: true, LockMask: input.NumLock})
	send(c, qtPointer, qtPointerMsg{Kind: "move", X: &x, Y: &y})
	send(c, qtPointer, qtPointerMsg{Kind: "button", X: &x, Y: &y, Button: 5, Down: true})
	send(c, qtPointer, qtPointerMsg{Kind: "wheel", X: &x, Y: &y, WheelX: 120, WheelY: -120})
	send(c, qtSendSAS, struct{}{})
	send(c, qtSetAudioMute, qtMuteMsg{Muted: &muted})
	sharingWait(t, "forwarded key, pointer, wheel and SAS", func() bool {
		s := dev.State()
		return s.Keys[4] && s.Buttons[5] && s.X > 16000 && s.Y > 49000 && s.WheelX == 120 && s.WheelY == -120 && s.Locks == input.NumLock && sas.Load() == 1
	})
	if !op(desktopRequest{Op: "snapshot"}).AudioMuted {
		t.Fatal("pipe mute did not update paired playout")
	}
	sharingWait(t, "file channel and remote geometry", func() bool {
		s := controllerSharing.Load()
		if s == nil || !s.fileReady() {
			return false
		}
		g := s.remoteGeometry.Load()
		return g != nil && g.Width > 0 && g.Height > 0 && g.Video.Width > 0 && g.Video.Height > 0
	})
	path := filepath.Join(t.TempDir(), "qt-drop.txt")
	if err := os.WriteFile(path, []byte("pipe drop"), 0600); err != nil {
		t.Fatal(err)
	}
	present(c, true)
	send(c, qtFileDrop, qtDropMsg{Paths: []string{path}, X: &x, Y: &y})
	drop := displayAwait(t, ctx, files.offers, "Qt file drop")
	if drop.TargetKind != transfer.Drop || !drop.HasDropPoint || drop.DropX != 160 || drop.DropY != 359 {
		t.Fatal(drop)
	}
	send(c, qtClearInput, struct{}{})
	sharingWait(t, "clear releases keys and buttons", func() bool { return dev.State().Neutral() })
	send(c, qtKey, qtKeyMsg{Usage: 5, Down: true})

	if display.State == nil {
		await(c, qtDisplayState, &display, func() bool { return display.State != nil })
	}
	follow := qtApplyMsg{
		peerDisplayConfig: peerDisplayConfig{ResolutionMode: "follow_controller", DPIMode: "follow_controller"},
		controllerMonitor: controllerMonitor{Width: 1280, Height: 720, DPIPercent: 150},
	}
	op(desktopRequest{Op: "set-super-screen-on-connect", DeviceID: host.DeviceID, Enabled: false})
	send(c, qtDisplayApply, follow)
	await(c, qtDisplayState, &display, func() bool {
		return display.Result != nil && !display.Result.Deferred && display.Result.OK && display.State.CurrentMode.Width == 1280 && display.State.DPI.CurrentPercent == 150
	})
	pref, err := loadPeerDisplayConfig(dir, host.DeviceID)
	if err != nil || pref.SuperScreenOnConnect || display.Preference.SuperScreenOnConnect || pref.ResolutionMode != "follow_controller" || pref.DPIMode != "follow_controller" || !pref.restoreOnDisconnect() {
		t.Fatal(pref, err)
	}

	send(c, qtDisplayApply, qtApplyMsg{peerDisplayConfig: defaultPeerDisplayConfig()})
	await(c, qtDisplayState, &display, func() bool {
		return display.Result != nil && !display.Result.Deferred && display.Result.OK && display.State.CurrentMode.Width == 1920 && display.State.DPI.CurrentPercent == 100
	})
	pref, err = loadPeerDisplayConfig(dir, host.DeviceID)
	if err != nil || !pref.isNoOp() || !pref.restoreOnDisconnect() {
		t.Fatal(pref, err)
	}
	follow.controllerMonitor = controllerMonitor{Width: 1600, Height: 900, DPIPercent: 125}
	send(c, qtDisplayApply, follow)
	await(c, qtDisplayState, &display, func() bool {
		return display.Result != nil && !display.Result.Deferred && display.Result.OK && display.Result.DegradedReason == "unsupported_physical_mode" && display.State.DPI.CurrentPercent == 125
	})
	send(c, qtDisplayRestore, qtRestoreMsg{ResetPreference: true})
	await(c, qtDisplayState, &display, func() bool {
		return display.Result != nil && !display.Result.Deferred && display.Result.OK && display.Result.DegradedReason == "" && display.State.DPI.CurrentPercent == 100
	})
	pref, err = loadPeerDisplayConfig(dir, host.DeviceID)
	if err != nil || !pref.isNoOp() || !pref.restoreOnDisconnect() {
		t.Fatal(pref, err)
	}
	save := false
	follow.SavePreference = &save
	follow.controllerMonitor = controllerMonitor{Width: 1280, Height: 720, DPIPercent: 150}
	send(c, qtDisplayApply, follow)
	await(c, qtDisplayState, &display, func() bool {
		return display.Result != nil && !display.Result.Deferred && display.Result.OK && display.State.CurrentMode.Width == 1280 && display.State.DPI.CurrentPercent == 150
	})
	pref, err = loadPeerDisplayConfig(dir, host.DeviceID)
	if err != nil || !pref.isNoOp() || pref.RestoreOnDisconnect == nil || !*pref.RestoreOnDisconnect {
		t.Fatal("temporary apply changed the saved keep preference", pref, err)
	}
	if !dev.State().Neutral() {
		t.Fatal("ClearInput allowed a new key without a presentation")
	}
	select {
	case <-forceIDR:
	default:
	}
	send(c, qtKeyframeRequest, struct{}{})
	displayAwait(t, ctx, forceIDR, "WebRTC keyframe feedback")
	op(desktopRequest{Op: "reveal", DeviceID: host.DeviceID})
	var control qtCommandMsg
	await(c, qtControlCommand, &control, func() bool { return control.Action == "reveal" })
	var telemetry qtTelemetryMsg
	await(c, qtTelemetry, &telemetry, func() bool {
		return telemetry.BitrateKbps > 0 && telemetry.Width == 640 && telemetry.AudioTargetMs == 100 && telemetry.RequestedFPSCap == saved.FPSCap && telemetry.RequestedBitrateMbps == saved.BitrateMbps && telemetry.Transport == "LAN"
	})

	// Keep the extra local round trips outside the timed presentation/input checks.
	send(c, qtSetAudioOutput, map[string]any{"requestId": 1, "audioOutputDeviceId": "test-output"})
	await(c, qtAudioOutputState, &output, func() bool { return output.RequestID == 1 && output.Status == "unavailable" })
	if !output.Override || output.OverrideID != "test-output" || output.Effective != "test-output" {
		t.Fatal("lost viewer override")
	}
	send(c, qtMsgSetMediaPrefs, projectMedia(saved))
	await(c, qtMsgMediaState, &media, func() bool { return media.qtMediaPrefs == projectMedia(saved) })
	send(c, qtListAudioOutputs, struct{}{})
	await(c, qtAudioOutputState, &output, func() bool { return output.RequestID == 1 })
	if !output.Override || output.Effective != "test-output" {
		t.Fatal("legacy edit changed output")
	}
	persisted, err := loadPeerMediaConfig(dir, host.DeviceID)
	if err != nil || persisted.AudioOutputDeviceID == nil || *persisted.AudioOutputDeviceID != "test-output" {
		t.Fatal("override not persisted", err)
	}
	send(c, qtSetAudioOutput, map[string]any{"requestId": 2, "audioOutputDeviceId": nil})
	await(c, qtAudioOutputState, &output, func() bool { return output.RequestID == 2 && !output.Override })

	checkStopped := func() {
		t.Helper()
		sharingWait(t, "released outgoing session", func() bool { return op(desktopRequest{Op: "snapshot"}).ViewerSession == nil })
		bye := displayAwait(t, ctx, outgoingByes, "signed outgoing BYE")
		var reason rendezvous.ByePayload
		if err := rendezvous.VerifyEnvelope(bye, viewer.Public, viewer.DeviceID, host.DeviceID, time.Now()); err != nil ||
			json.Unmarshal(bye.Payload, &reason) != nil || reason.Reason != rendezvous.ByeLocalClose {
			t.Fatal("expected signed local_close BYE", reason, err)
		}
		sharingWait(t, "remote host cleared its outgoing peer", func() bool { return !remote.Snapshot().Busy })
		previous := inboundFrames.Load()
		sharingWait(t, "existing inbound sharing survived", func() bool { return local.Snapshot().Busy && inboundFrames.Load() > previous })
	}
	send(c, qtCloseSession, struct{}{})
	await(c, qtSessionState, &state, func() bool { return state.Phase == "closed" })
	await(c, qtControlCommand, &control, func() bool { return control.Action == "close" })
	_ = c.Close()
	checkStopped()
	snap, err := manager.Query()
	if err != nil || snap.CurrentMode.Width != 1920 || snap.DPI.CurrentPercent != 100 {
		t.Fatal("live adjustment survived outgoing disconnect", snap.CurrentMode, snap.DPI, err)
	}

	op(desktopRequest{Op: "set-super-screen-on-connect", DeviceID: host.DeviceID, Enabled: true})
	c = start(true)
	await(c, qtMsgMediaState, &media, func() bool { return true })
	if media.qtMediaPrefs != projectMedia(saved) || media.AudioVolume != 48 || !media.HudVisible ||
		!media.HudExpanded || media.HudPosX != .25 || media.HudPosY != .75 {
		t.Fatal("read-only startup", media)
	}
	await(c, qtSessionState, &state, func() bool { return state.Phase == "connected" })
	checkHostMedia()
	auto := saved
	auto.FPSCap = 0
	send(c, qtMsgSetMediaPrefs, projectMedia(auto))
	await(c, qtTelemetry, &telemetry, func() bool {
		return telemetry.RequestedFPSCap == 0 && telemetry.EffectiveFPSCap == 120 && telemetry.MonitorRefreshHz == 120
	})
	send(c, qtMonitorMetrics, map[string]uint32{"controllerRefreshHz": 165})
	await(c, qtTelemetry, &telemetry, func() bool {
		return telemetry.RequestedFPSCap == 0 && telemetry.MonitorRefreshHz == 165 && telemetry.EffectiveFPSCap == 129 && telemetry.MaxFPSForRes == 129 && telemetry.H264Level == 52 && telemetry.CapturePath == "dxgi-vp"
	})
	if got := remoteSource.Load().FPSCap.Load(); got != 165 {
		t.Fatal("host LRMP", got)
	}
	ready = displayAwait(t, ctx, remoteReady, "read-only READY")
	offer = displayAwait(t, ctx, sessions, "read-only offer")
	if !state.ReadOnly || state.ControlAuthorized || ready.ControlMode != "" || ready.Display || ready.Clipboard || ready.FileTransfer ||
		strings.Contains(offer.SDP, "m=application ") || offer.Caps["display"] || offer.Caps["clipboard"] || offer.Caps["file_transfer"] {
		t.Fatal("read-only session negotiated control", state, ready, offer.Caps)
	}
	if r := present(c, false); r.Tagged {
		t.Fatal("read-only video carried a control proof")
	}
	send(c, qtKey, qtKeyMsg{Usage: 4, Down: true})
	send(c, qtDisplayApply, follow)
	await(c, qtDisplayState, &display, func() bool { return display.Result != nil && display.Result.Error == "display control unavailable" })
	send(c, qtSuperScreenSet, qtSuperScreenSetMsg{Enabled: true})
	await(c, qtDisplayState, &display, func() bool { return display.Result != nil && display.Result.Error == "display control unavailable" })
	if !dev.State().Neutral() || sas.Load() != 1 {
		t.Fatal("read-only pipe enabled control")
	}
	op(desktopRequest{Op: "stop-viewer"})
	await(c, qtControlCommand, &control, func() bool { return control.Action == "close" })
	_ = c.Close()
	checkStopped()

	c = start(true)
	await(c, qtSessionState, &state, func() bool { return state.Phase == "connected" })
	_ = c.Close() // simulate Qt exit without a close command
	checkStopped()
}

type qtSignalTrace struct {
	signalTransport
	ready chan<- rendezvous.VideoReadyPayload
	offer rendezvous.SDPPayload
	byes  chan<- rendezvous.Envelope
}

func (s *qtSignalTrace) SendRelay(to string, e rendezvous.Envelope) error {
	if e.Kind == rendezvous.KindOffer {
		_ = json.Unmarshal(e.Payload, &s.offer)
	}
	if e.Kind == rendezvous.KindReady && s.ready != nil {
		var payload rendezvous.VideoReadyPayload
		_ = json.Unmarshal(e.Payload, &payload)
		s.ready <- payload
	}
	err := s.signalTransport.SendRelay(to, e)
	if err == nil && e.Kind == rendezvous.KindBye && s.byes != nil {
		s.byes <- e
	}
	return err
}

func TestQtMediaStateWireContract(t *testing.T) {
	ui := controllerUIConfig{
		ThemeMode:           "dark",
		CloseModeConfigured: true,
		AudioVolume:         72,
		HudVisible:          true,
		HudExpanded:         true,
		HudPosX:             0.25,
		HudPosY:             0.75,
	}
	frame := qtJSON(qtMsgMediaState, makeQtMediaState(defaultPeerMediaConfig(), ui, "ready"))
	if frame.kind != qtMsgMediaState {
		t.Fatalf("unexpected frame kind: %v", frame.kind)
	}
	var got map[string]any
	if err := json.Unmarshal(frame.data, &got); err != nil {
		t.Fatalf("unmarshal media state: %v", err)
	}
	wantKeys := []string{
		"bitrateMbps", "fpsCap", "encoderMode", "audioBitrateKbps", "audioJitterMode",
		"audioVolume", "hudVisible", "hudExpanded", "hudPosX", "hudPosY", "notice",
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("qtMediaState key count = %d, want %d; raw=%s", len(got), len(wantKeys), string(frame.data))
	}
	for _, k := range wantKeys {
		if _, ok := got[k]; !ok {
			t.Fatalf("qtMediaState missing key %q; raw=%s", k, string(frame.data))
		}
	}
	for _, forbidden := range []string{"themeMode", "closeModeConfigured"} {
		if _, ok := got[forbidden]; ok {
			t.Fatalf("qtMediaState leaked workbench key %q; raw=%s", forbidden, string(frame.data))
		}
	}
}

func TestQtSetHudPrefsPreservesVisibilityDefault(t *testing.T) {
	ui := defaultControllerUIConfig()
	ui.HudVisible = false
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.updateUI = func(edit func(*controllerUIConfig)) error {
		edit(&ui)
		return nil
	}
	layout := map[string]any{"expanded": true, "posX": .25, "posY": .75}
	if err := p.handleMedia(qtJSON(qtMsgSetHudPrefs, layout)); err == nil {
		t.Fatal("accepted HUD layout without required visible field")
	}
	layout["visible"] = true
	if err := p.handleMedia(qtJSON(qtMsgSetHudPrefs, layout)); err != nil {
		t.Fatal(err)
	}
	if ui.HudVisible || !ui.HudExpanded || ui.HudPosX != .25 || ui.HudPosY != .75 {
		t.Fatal("unexpected HUD preferences", ui)
	}
}

func TestQtViewerMediaTelemetry(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	now := time.Now()
	cfg.OnConnected(1, videoPath{}, "")
	p.connectedAt = now.Add(-3 * time.Second)
	if p.transport != "LAN" {
		t.Fatal("missing legacy LAN label")
	}
	p.pipeDrops = 4
	cfg.OnVideoMetrics(12345, 9, 2.5)
	p.media.BitrateMbps, p.media.FPSCap = 18, 30
	m := p.telemetryMsg(now, 24, 6500)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(p.telemetryFrame(m).data, &fields); err != nil || len(fields) != 7 {
		t.Fatal("legacy telemetry", fields, err)
	}
	p.mediaControls = true
	if err := json.Unmarshal(p.telemetryFrame(m).data, &fields); err != nil || len(fields) != 16 {
		t.Fatal("previous enhanced telemetry", fields, err)
	}
	p.appliedMedia = true
	if err := json.Unmarshal(p.telemetryFrame(m).data, &fields); err != nil || len(fields) != 21 {
		t.Fatal("enhanced telemetry", fields, err)
	}
	if m.SessionSeconds != 3 || m.Transport != "LAN" || m.Codec != "H.264" || !m.RTTKnown || m.RTTMs != 2.5 || m.FPS != 24 || m.UpstreamDrops != 9 || m.PipeDrops != 4 || m.RequestedBitrateMbps != 18 || m.RequestedFPSCap != 30 {
		t.Fatal(m)
	}
	cfg.OnTearDown("ip_changed")
	m = p.telemetryMsg(now, 24, 6500)
	if m.FPS != 0 || m.BitrateKbps != 0 || m.RTTKnown || m.RTTMs != 0 || m.SessionSeconds != 3 || m.Transport != "" {
		t.Fatal(m)
	}
	for _, f := range []qtFrame{{kind: qtMsgSetMediaPrefs, data: []byte(`{}`)}, {kind: qtMsgSetAudioVolume, data: []byte(`{"volume":null}`)}, {kind: qtMsgSetHudPrefs, data: []byte(`{"visible":false,"expanded":false,"posX":2,"posY":0}`)}} {
		if err := p.handleMedia(f); err == nil || err.Error() == "media settings unavailable" {
			t.Fatal("invalid settings reached setter", f)
		}
	}
}

func TestQtClipboardContract(t *testing.T) {
	if qtSetClipboardSync != 25 || qtClipboardState != 26 {
		t.Fatal("unexpected IDs")
	}
	dir := t.TempDir()
	id := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: id, ClipboardControls: true})
	cfg := PairedVideoControllerConfig{PeerID: other}
	p.configure(&cfg, dir)
	cfg.OnConnected(1, videoPath{}, "desktop")
	for _, f := range p.controls {
		if f.kind == qtClipboardState {
			t.Fatal("state before negotiation")
		}
	}
	off := []byte(`{"enabled":false}`)
	if p.handleClipboardSync(off) == nil {
		t.Fatal("unnegotiated toggle")
	}
	p.clipboardControls = true
	for _, bad := range []string{`{}`, `{"enabled":null}`, `{"Enabled":false}`, `{"enabled":false,"enabled":true}`, `{"enabled":1}`, `{"enabled":false,"deviceId":"x"}`} {
		if p.handleClipboardSync([]byte(bad)) == nil {
			t.Fatal("invalid setting accepted")
		}
	}
	if err := p.handleClipboardSync(off); err != nil {
		t.Fatal(err)
	}
	waitClipboardEdit(t, p)
	own, err := preferencesFor(dir, id).read()
	if err != nil || own.Clipboard || !own.Files {
		t.Fatal("wrong preference")
	}
	if alt, _, _ := preferencesFor(dir, other).snapshot(); !alt.Clipboard {
		t.Fatal("unbound peer changed")
	}
	cfg.OnTearDown("ip_changed")
	assert := func(reason string) {
		f := p.controls[len(p.controls)-1]
		var m qtClipboardMsg
		var keys map[string]any
		if f.kind != qtClipboardState || decodeSettings(f.data, &m, "enabled", "effective", "available", "reason") != nil || json.Unmarshal(f.data, &keys) != nil || len(keys) != 4 || m.Reason != reason || m.Effective {
			t.Fatal("clipboard state", m)
		}
	}
	assert("reconnecting")
	cfg.OnConnected(2, videoPath{}, "")
	assert("readonly")
	if err := p.handleClipboardSync([]byte(`{"enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	assert("readonly")
}

func waitClipboardEdit(t *testing.T, p *qtViewerPipe) {
	t.Helper()
	sharingWait(t, "clipboard writer", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.clipboardEdit == nil
	})
}

func clipboardViewer(t *testing.T) *qtViewerPipe {
	t.Helper()
	p := newQtViewerPipe(nil, qtViewerSession{ClipboardControls: true})
	p.clipboardControls = true
	p.clipboardPrefs = preferencesFor(t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	p.state = qtSessionMsg{Phase: "connected", ControlAuthorized: true}
	backend, _, _ := loopSharing(t)
	s := newSharingEpoch(t.Context(), backend, p.clipboardPrefs, func() uint64 { return 1 }, true, false, true)
	s.active.Store(true)
	s.remotePolicy.Store(&clipboardPolicy{Generation: 1, Clipboard: true})
	g := s.clipboardGrant()
	s.applied.Store(&g)
	p.sharing = s
	t.Cleanup(s.close)
	return p
}

func clipboardReply(t *testing.T, p *qtViewerPipe) qtClipboardMsg {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var m qtClipboardMsg
	last := p.controls[len(p.controls)-1]
	if last.kind != qtClipboardState || json.Unmarshal(last.data, &m) != nil {
		t.Fatal("missing clipboard state")
	}
	return m
}

func TestQtClipboardPersistenceRetry(t *testing.T) {
	p := clipboardViewer(t)
	path := p.clipboardPrefs.path
	p.clipboardPrefs.path = ""
	off := []byte(`{"enabled":false}`)
	if err := p.handleClipboardSync(off); err != nil {
		t.Fatal(err)
	}
	waitClipboardEdit(t, p)
	if m := clipboardReply(t, p); !m.Available || !m.Enabled || !m.Effective || m.Reason != "" || p.closing {
		t.Fatal(m)
	}
	p.clipboardPrefs.path = path
	if err := p.handleClipboardSync(off); err != nil {
		t.Fatal(err)
	}
	waitClipboardEdit(t, p)
	if m := clipboardReply(t, p); !m.Available || m.Enabled || m.Effective || m.Reason != "disabled_local" {
		t.Fatal(m)
	}
	if v, err := p.clipboardPrefs.read(); err != nil || v.Clipboard {
		t.Fatal("retry not persisted", err)
	}
}

func TestQtClipboardRejectIneligible(t *testing.T) {
	for _, state := range []qtSessionMsg{
		{Phase: "connected", ReadOnly: true, ControlAuthorized: true},
		{Phase: "connected"}, {Phase: "connecting"}, {Phase: "reconnecting"}, {Phase: "closed"},
	} {
		p := clipboardViewer(t)
		p.state = state
		if err := p.handle(qtJSON(qtSetClipboardSync, map[string]bool{"enabled": false}), &qtPresentation{}, winmedia.SinkControl{}, state.Phase == "connected"); err != nil {
			t.Fatal(err)
		}
		if m := clipboardReply(t, p); m.Available || m.Effective || !m.Enabled {
			t.Fatal(state, m)
		}
		if _, err := os.Stat(p.clipboardPrefs.path); !os.IsNotExist(err) {
			t.Fatal("ineligible toggle persisted", state)
		}
	}
}

func TestQtClipboardSlowWriteDoesNotBlockInput(t *testing.T) {
	p := clipboardViewer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan winmedia.ViewerEvent, 1)
	done := make(chan error, 1)
	p.clipboardPrefs.mu.Lock()
	defer p.clipboardPrefs.mu.Unlock()
	go func() {
		done <- p.runSink(ctx, false, nil, winmedia.SinkControl{Event: func(v winmedia.ViewerEvent) error { events <- v; return nil }}, nil)
	}()
	server, client := net.Pipe()
	defer client.Close()
	defer server.Close()
	_ = client.SetDeadline(time.Now().Add(time.Second))
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); p.read(server, cancel, make(chan struct{})) }()
	if err := writeQtFrame(client, qtJSON(qtSetClipboardSync, map[string]bool{"enabled": false})); err != nil {
		t.Fatal(err)
	}
	if err := writeQtFrame(client, qtJSON(qtKey, qtKeyMsg{HasLockMask: true})); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		if e.LockState == nil {
			t.Fatal("missing keyboard event")
		}
	case err := <-done:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("input blocked by preference mutex")
	}
	p.mu.Lock()
	if p.clipboardEdit == nil {
		p.mu.Unlock()
		t.Fatal("expected blocked writer")
	}
	p.closing = true
	p.mu.Unlock()
	client.Close()
	<-readerDone
	<-done
	waitClipboardEdit(t, p)
	if v, _, _ := p.clipboardPrefs.snapshot(); !v.Clipboard {
		t.Fatal("closed viewer committed pending change")
	}
}

func TestQtClipboardQueuedEditRechecksSession(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		p := clipboardViewer(t)
		p.clipboardPrefs.mu.Lock()
		err := p.handleClipboardSync([]byte(`{"enabled":false}`))
		if reconnect {
			p.mu.Lock()
			p.epoch++
			p.mu.Unlock()
		} else if err == nil {
			err = p.handleClipboardSync([]byte(`{"enabled":true}`))
		}
		p.clipboardPrefs.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		waitClipboardEdit(t, p)
		if m := clipboardReply(t, p); !m.Enabled || !m.Available {
			t.Fatal(m)
		}
		if reconnect {
			if _, err := os.Stat(p.clipboardPrefs.path); !os.IsNotExist(err) {
				t.Fatal("stale epoch published")
			}
		} else if v, err := p.clipboardPrefs.read(); err != nil || !v.Clipboard {
			t.Fatal("coalesced toggle lost")
		}
	}
}

func TestQtAudioOutputProtocol(t *testing.T) {
	if qtSetAudioMute != 7 || qtMsgSetAudioVolume != 14 || qtSetAudioOutput != 27 || qtAudioOutputState != 28 || qtListAudioOutputs != 29 {
		t.Fatal("wire ids")
	}
	p := newQtViewerPipe(nil, qtViewerSession{AudioOutputControls: true})
	listed := 0
	p.listOutputs = func() { listed++ }
	list := qtJSON(qtListAudioOutputs, struct{}{})
	if p.handleOutput(list) || listed != 0 {
		t.Fatal("capability bypass")
	}
	p.audioOutputControls = true
	if !p.handleOutput(list) || listed != 1 {
		t.Fatal("refresh")
	}
	for _, id := range []any{nil, "", "local"} {
		called := false
		p.setOutput = func(got *string, n uint64) error {
			called = true
			if n != 123 || (got == nil) != (id == nil) || got != nil && *got != id {
				t.Fatal("bad selection")
			}
			return nil
		}
		if !p.handleOutput(qtJSON(qtSetAudioOutput, map[string]any{"audioOutputDeviceId": id, "requestId": 123})) || !called {
			t.Fatal("switch")
		}
	}
	for _, bad := range []string{`{"requestId":1}`, `{"audioOutputDeviceId":false,"requestId":1}`, `{"audioOutputDeviceId":null,"requestId":-1}`} {
		if p.handleOutput(qtFrame{kind: qtSetAudioOutput, data: []byte(bad)}) {
			t.Fatal("malformed switch")
		}
	}
	media := defaultPeerMediaConfig()
	id := "local"
	media.AudioOutputDeviceID = &id
	if p.handleMedia(qtJSON(qtMsgSetMediaPrefs, media)) == nil {
		t.Fatal("accepted extended legacy frame")
	}
	if bytes.Contains(qtJSON(qtMsgMediaState, makeQtMediaState(media, defaultControllerUIConfig(), "")).data, []byte("audioOutput")) {
		t.Fatal("legacy output leak")
	}
}

func TestQtAudioOutputProtocolStrict(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.audioOutputControls = true
	var id *string
	var request uint64
	p.setOutput = func(value *string, n uint64) error {
		id, request = value, n
		return nil
	}
	send := func(data string) bool { return p.handleOutput(qtFrame{kind: qtSetAudioOutput, data: []byte(data)}) }
	const prefix = `{"audioOutputDeviceId":null,"requestId":`
	for _, raw := range []string{"0", "-0", "-1", "+1", "01", "1e1", "1.0", "true", "null", `"1"`, "9223372036854775808", "18446744073709551616"} {
		if send(prefix + raw + "}") {
			t.Errorf("accepted invalid requestId %s", raw)
		}
	}
	for _, bad := range []string{
		`{}`, `{"audioOutputDeviceId":""}`, `{"requestId":1}`,
		prefix + `1,"requestId":2}`, prefix + `1,"request\u0049d":2}`,
		prefix + `1,"audioOutputDeviceId":""}`, prefix + `1,"extra":null}`,
		prefix + `1}{}`, prefix + `1}x`, prefix + "1}\x00", prefix + "1}\n",
		`{"requestID":1,"audioOutputDeviceId":null}`,
		`{"requestId":1,"audioOutputDeviceId":"\ud800"}`,
		`{"requestId":1,"audioOutputDeviceId":"\udfff"}`,
		`{"requestId":1,"audioOutputDeviceId":"\ud800\u005a"}`,
		`{"requestId":1,"audioOutputDeviceId":"\u0000"}`,
		`{"requestId":1,"audioOutputDeviceId":"` + "\xff" + `"}`,
		`{"requestId":1,"audioOutputDeviceId":"` + strings.Repeat("界", 171) + `"}`,
	} {
		if send(bad) {
			t.Errorf("accepted malformed switch %q", bad)
		}
	}
	if request != 0 {
		t.Fatal("malformed request reached callback")
	}
	if !send(`{"requestId":9007199254740993,"audioOutputDeviceId":"\ud83c\udfa7\\ud800"}`) ||
		id == nil || *id != `🎧\ud800` || request != 9007199254740993 {
		t.Fatal("escaped or non-BMP endpoint lost")
	}
	if !send(`{"requestId":9223372036854775807,"audioOutputDeviceId":"`+strings.Repeat("🎧", 128)+`"}`) ||
		request != 9223372036854775807 || id == nil || len(*id) != 512 {
		t.Fatal("lost valid boundary values")
	}
	p.listOutputs = func() { t.Fatal("invalid list command reached callback") }
	for _, line := range []string{"null", "{}{}", `{"requestId":1}`} {
		if p.handleOutput(qtFrame{kind: qtListAudioOutputs, data: []byte(line)}) {
			t.Fatal(line)
		}
	}
	p.setVolume = func(volume int) error {
		if volume != 0 {
			t.Fatal(volume)
		}
		return nil
	}
	for _, bad := range []string{`{"volume":1,"volume":0}`, `{"Volume":0}`, `{"volume":null}`, `{"volume":-0}`, `{"volume":0.0}`} {
		if p.handleMedia(qtFrame{kind: qtMsgSetAudioVolume, data: []byte(bad)}) == nil {
			t.Fatal(bad)
		}
	}
	if err := p.handleMedia(qtFrame{kind: qtMsgSetAudioVolume, data: []byte(`{"volume":0}`)}); err != nil {
		t.Fatal(err)
	}
}

func TestQtAudioOutputProtocolBoundedState(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.authed, p.audioOutputControls, p.controls = true, true, nil
	v := &localViewer{qt: p, outputRequestID: 9223372036854775807}
	list := outputList{Supported: true}
	longName := strings.Repeat("耳", 42) + "🎧"
	for i := range 500 {
		list.Devices = append(list.Devices, audioOutput{ID: fmt.Sprintf("%04d", i) + strings.Repeat("<", 508), Name: longName})
	}
	last := list.Devices[len(list.Devices)-1].ID
	v.media.AudioOutputDeviceID = &last
	v.output = audioOutputState{RequestedID: last, Status: "switching"}
	late := v.outputNotice(list)
	v.output.ActiveID, v.output.Status = last, "active"
	v.outputNotice(list)()
	late()
	frame, _ := p.next()
	var state qtOutputState
	if frame.kind != qtAudioOutputState || len(frame.data) > 60<<10 || !utf8.Valid(frame.data) || decodeQtJSON(frame.data, &state) != nil ||
		qtAudioOutputState.sizeOK(65537) || !qtAudioOutputState.sizeOK(65536) {
		t.Fatalf("invalid state frame %d (%d bytes)", frame.kind, len(frame.data))
	}
	if state.RequestID != v.outputRequestID || state.Status != "playing" || !state.Override || state.OverrideID != last ||
		state.ActiveID != last || state.Effective != last || state.ActiveName != strings.Repeat("耳", 42) ||
		len(state.Outputs) == 0 || len(state.Outputs) >= len(list.Devices) || state.Outputs[0].ID != last ||
		state.Outputs[0].Name != state.ActiveName || list.Devices[0].Name != longName || len(p.controls) != 0 {
		t.Fatal("lost selection, split UTF-8, mutated catalog or replayed late state")
	}
}

func TestQtAudioOutputProtocolLogon(t *testing.T) {
	sid, err := qtViewerLogonSID()
	if err != nil || !strings.HasPrefix(sid, "S-1-5-5-") {
		t.Fatal("missing per-logon identity", err)
	}
	p, err := openQtViewerPipe("test", "name", true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.ln.Close()
	if tok, err := hex.DecodeString(p.session.Token); err != nil || len(tok) != 32 {
		t.Fatal("expected 32 bytes of authentication material")
	}
}

func qtHEVC444() rendezvous.VideoFormat {
	return rendezvous.BuildControllerVideoOffer(hevcTestCaps(true), "hevc", true, true).Formats[0]
}

// NVENC Main 640x360 sequence header and a synthetic key frame OBU.
func av1TestKey(size int) []byte {
	tu := []byte{0x0a, 0x0e, 0, 0, 0, 0x46, 0x62, 0x7f, 0xb3, 0x80, 0x43, 0x32, 2, 2, 2, 8, 0x32}
	tu = binary.AppendUvarint(tu, uint64(size))
	tu = append(tu, 0x10)
	return append(tu, bytes.Repeat([]byte{0x55}, size-1)...)
}

func TestViewerPipeViewportGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "viewer-pipe-v2-viewport-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ProtocolVersion int
		MessageIDs      map[string]qtFrameType
		Cases           map[string]struct {
			Type           qtFrameType
			JSON, FrameHex string
		}
	}
	ids := map[string]qtFrameType{"viewportState": qtViewportState, "setViewportPrefs": qtSetViewportPrefs}
	if json.Unmarshal(raw, &fixture) != nil || fixture.ProtocolVersion != 2 ||
		!reflect.DeepEqual(fixture.MessageIDs, ids) || len(fixture.Cases) != len(ids) {
		t.Fatal("viewport fixture schema")
	}
	const revision = 9007199254740999
	for name, kind := range ids {
		c := fixture.Cases[name]
		wire, err := hex.DecodeString(c.FrameHex)
		if err != nil || c.Type != kind {
			t.Fatalf("%s: %v", name, err)
		}
		buf := bytes.NewReader(wire)
		f, err := readQtFrame(buf, func(k qtFrameType) bool { return k == kind })
		if err != nil || buf.Len() != 0 || string(f.data) != c.JSON {
			t.Fatal("viewport framing", err)
		}
		if kind == qtViewportState {
			var msg qtViewportStateMsg
			if decodeQtJSON(f.data, &msg) != nil || msg.Revision != revision ||
				msg.Result != "ok" || !msg.Global.EdgePanEnabled || msg.Effective.EdgePanEnabled ||
				msg.Override.EdgePanEnabled == nil || msg.Effective.SavedWindowRect == nil ||
				msg.Effective.SavedWindowRect.X != -1810 {
				t.Fatalf("invalid snapshot %s", f.data)
			}
			f = qtJSON(kind, msg)
		} else {
			edit, err := decodeQtViewportEdit(f.data, viewportScopePeer)
			if err != nil || edit.revision != revision || edit.patch.EdgePanEnabled == nil ||
				*edit.patch.EdgePanEnabled || !reflect.DeepEqual(edit.patch.ResetFields, []string{"scaleMode", "savedWindowRect"}) {
				t.Fatal("invalid patch", err)
			}
		}
		var out bytes.Buffer
		if err := writeQtFrame(&out, f); err != nil || !bytes.Equal(out.Bytes(), wire) {
			t.Fatalf("viewport encoding %s: %v", name, err)
		}
	}
}

func TestViewerPipeLegacyDescriptorRejectsEnhancedHello(t *testing.T) {
	token := strings.Repeat("ab", 32)
	for _, cap := range []string{"", "viewportControls", "frameGeometryV1", "renderResizeV1", "mappedFileDropV1", "present3", "gamingInputV1"} {
		t.Run(cap, func(t *testing.T) {
			p := newQtViewerPipe(nil, qtViewerSession{Token: token})
			server, client := net.Pipe()
			defer server.Close()
			defer client.Close()
			hello := map[string]any{"version": 2, "token": token}
			if cap != "" {
				hello["capabilities"] = map[string]bool{cap: true}
			}
			sent := make(chan error, 1)
			go func() { sent <- writeQtFrame(client, qtJSON(qtHello, hello)) }()
			_, ok := p.authenticate(server)
			if err := <-sent; err != nil || ok != (cap == "") {
				t.Fatalf("capability %q authenticated=%t, write=%v", cap, ok, err)
			}
		})
	}
}

func TestViewerPipeViewportEnvelopes(t *testing.T) {
	const valid = `{"scope":"peer","expectedRevision":"1","patch":{"defaultWindowed":true}}`
	for _, bad := range []string{
		`"0"`, `"01"`, `"-1"`, `1`, `1.0`, `"1e0"`, `"18446744073709551616"`,
		`"\u0031"`, `null`, `"1","expectedRevision":"2"`,
	} {
		if _, err := decodeQtViewportEdit([]byte(strings.Replace(valid, `"1"`, bad, 1)), viewportScopePeer); err == nil {
			t.Fatalf("revision %s accepted", bad)
		}
	}
	for _, bad := range []string{
		`"global"`, `"peer","peer":"chosen"`, `"peer","deviceId":"chosen"`, `"peer","stateDir":"chosen"`,
		`"peer","legacyViewport":{}`, `"peer","scope":"peer"`, `"peer","patch":{}`,
	} {
		if _, err := decodeQtViewportEdit([]byte(strings.Replace(valid, `"peer"`, bad, 1)), viewportScopePeer); err == nil {
			t.Fatalf("unexpected scope %s", bad)
		}
	}
	if _, err := decodeQtViewportEdit([]byte(valid), viewportScopeGlobal); err == nil {
		t.Fatal("peer patch accepted by global entry point")
	}
	for _, invalid := range []string{`{"viewportControls":null}`, `{"viewportControls":1}`,
		`{"viewportControls":true,"viewportControls":false}`, `{"unknown":true}`} {
		data := []byte(`{"version":2,"capabilities":` + invalid + `}`)
		var h qtHelloMsg
		if decodeQtJSON(data, &h) == nil && validateQtHello(data, h) {
			t.Fatal("bad capability accepted", invalid)
		}
	}
}

func TestViewerPipeV2Golden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "viewer-pipe-v2-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ProtocolVersion int
		MessageIDs      map[string]qtFrameType
		Cases           map[string]struct {
			Type       qtFrameType
			JSON       string
			Expected   json.RawMessage
			WireBase64 []byte
		}
		InvalidFrames []struct {
			Name       string
			WireBase64 []byte
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	ids := map[string]qtFrameType{"hello": qtHello, "videoConfig": qtVideoConfig, "videoAU2": qtVideoAU2, "configAck": qtConfigAck, "present2": qtPresent2, "pathStats": qtPathStats}
	if fixture.ProtocolVersion != 2 || !reflect.DeepEqual(fixture.MessageIDs, ids) || len(fixture.Cases) != 6 || len(fixture.InvalidFrames) < 6 {
		t.Fatal("fixture schema")
	}
	const epoch = 9007199254740999
	const seq = 9007199254740995
	const capture = 1734864000123456789
	const received = 1734864000223456789
	rtt := 2.5
	expected := map[string]any{
		"videoConfig_hevc_444":    qtConfigFor(7, epoch, qtHEVC444()),
		"configAck_ok":            qtConfigAckMsg{7, epoch, true, ""},
		"configAck_rejected":      qtConfigAckMsg{7, epoch, false, "unsupported_format"},
		"present2_lossless_64bit": qtPresent2Msg{true, true, true, 64, 64, seq, capture, received, epoch, 7},
		"pathStats_lan":           qtPathStatsMsg{Epoch: epoch, Route: "lan", Family: "ipv4", RTTKnown: true, RTTMs: &rtt, VideoKbps: 6500},
	}
	for name, c := range fixture.Cases {
		t.Run(name, func(t *testing.T) {
			buf := bytes.NewReader(c.WireBase64)
			frame, err := readQtFrame(buf, func(k qtFrameType) bool { return k == c.Type })
			if err != nil || buf.Len() != 0 {
				t.Fatalf("framing: %v", err)
			}
			var out qtFrame
			if name == "videoAU2_hevc_keyframe" {
				var fields struct {
					CaptureNS       int64  `json:"captureNs,string"`
					ReceivedNS      int64  `json:"receivedNs,string"`
					Seq             uint64 `json:"seq,string"`
					Flags, Codec    byte
					PrefixBytes     uint16
					ConfigID        uint32
					Epoch           uint64 `json:"epoch,string"`
					RTPTimestamp90k uint32
					AUBytes         int
					AUHex           string
				}
				if err := decodeQtJSON(c.Expected, &fields); err != nil {
					t.Fatal(err)
				}
				au, err := hex.DecodeString(fields.AUHex)
				if err != nil || !usableKeyFrame("hevc", au) || fields.AUBytes != len(au) || fields.PrefixBytes != 48 {
					t.Fatal("invalid HEVC fixture")
				}
				want := qtVideoAU2Msg{capture, received, seq, 3, 2, 7, epoch, 321654987, au}
				got, err := decodeQtVideoAU2(frame.data, winmedia.MaxAU)
				if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(got, qtVideoAU2Msg{fields.CaptureNS, fields.ReceivedNS, fields.Seq, fields.Flags, fields.Codec, fields.ConfigID, fields.Epoch, fields.RTPTimestamp90k, au}) {
					t.Fatalf("AU: %+v %v", got, err)
				}
				out.kind = qtVideoAU2
				out.data, err = encodeQtVideoAU2(want, winmedia.MaxAU)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				want, ok := expected[name]
				if !ok {
					t.Fatal("unknown case")
				}
				var compact bytes.Buffer
				if json.Compact(&compact, c.Expected) != nil || compact.String() != c.JSON || c.JSON != string(frame.data) {
					t.Fatal("golden JSON mismatch")
				}
				var got any
				switch frame.kind {
				case qtConfigAck:
					got, err = decodeQtAck(frame.data)
				case qtPresent2:
					got, err = decodeQtPresent2(frame.data)
				case qtVideoConfig:
					var v qtVideoConfigMsg
					err = decodeQtJSON(frame.data, &v)
					got = v
				case qtPathStats:
					var v qtPathStatsMsg
					err = decodeQtJSON(frame.data, &v)
					got = v
				default:
					t.Fatal(frame.kind)
				}
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("got %+v, want %+v: %v", got, want, err)
				}
				out = qtJSON(c.Type, want)
			}
			var wire bytes.Buffer
			if err := writeQtFrame(&wire, out); err != nil || !bytes.Equal(wire.Bytes(), c.WireBase64) {
				t.Fatalf("wire mismatch %v: %s", err, base64.StdEncoding.EncodeToString(wire.Bytes()))
			}
		})
	}
	for _, c := range fixture.InvalidFrames {
		t.Run(c.Name, func(t *testing.T) {
			f, err := readQtFrame(bytes.NewReader(c.WireBase64), func(k qtFrameType) bool { return k == qtVideoAU2 || k == qtPresent2 })
			if err == nil {
				switch f.kind {
				case qtVideoAU2:
					_, err = decodeQtVideoAU2(f.data, winmedia.MaxAU)
				case qtPresent2:
					_, err = decodeQtPresent2(f.data)
				}
			}
			if err == nil {
				t.Fatal("accepted invalid frame")
			}
		})
	}
}

func TestViewerPipeV2AUBounds(t *testing.T) {
	m := qtVideoAU2Msg{Seq: 1, Epoch: 1, ConfigID: 1, Codec: 1, AU: []byte{1, 2}}
	b, err := encodeQtVideoAU2(m, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeQtVideoAU2(b, 1); err == nil {
		t.Fatal("accepted over negotiated limit")
	}
	for _, n := range []int{0, 1, 47, 48, 49} {
		if _, err := decodeQtVideoAU2(b[:n], 2); err == nil {
			t.Fatal("truncated", n)
		}
	}
	if _, err := encodeQtVideoAU2(m, 1); err == nil {
		t.Fatal("encoded over negotiated limit")
	}
	for _, n := range []int{0, winmedia.MaxAU + 1} {
		m.AU = make([]byte, n)
		if _, err := encodeQtVideoAU2(m, winmedia.MaxAU); err == nil {
			t.Fatal("invalid AU", n)
		}
	}
}

func TestViewerPipeV2HelloValidation(t *testing.T) {
	for _, raw := range []string{
		`{"version":0}`, `{"version":3}`, `{"version":1,"decodeCaps":{}}`, `{"version":1,"decodeCaps":null}`,
		`{"version":2,"version":1}`, `{"version":2,"decodeCaps":{"codecs":{"vp9":{"nv12":true}}}}`,
		`{"version":2,"decodeCaps":{"maxWidth":16385}}`, `{"version":2,"decodeCaps":{"maxHeight":-1}}`,
		`{"version":2,"decodeCaps":{"maxFps":4294967295}}`, `{"version":2,"decodeCaps":{"codecs":{"hevc":{"nv12":null}}}}`,
		`{"version":2,"decodeCaps":{"codecs":{"hevc":{"NV12":true}}}}`,
		`{"version":1,"capabilities":{"gamingInputV1":true}}`,
		`{"version":2,"capabilities":{"gamingInputV1":null}}`,
		`{"version":2,"capabilities":{"gamingInputV1":true,"gamingInputV1":false}}`,
	} {
		var h qtHelloMsg
		if decodeQtJSON([]byte(raw), &h) == nil && validateQtHello([]byte(raw), h) {
			t.Fatal("accepted", raw)
		}
	}
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.version = 1
	p.media.videoCodec, p.media.chroma444 = "hevc", true
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	if !reflect.DeepEqual(cfg.decodeCaps(), baselineVideoCaps()) || cfg.VideoCodec != "h264" || cfg.Chroma444 {
		t.Fatal("legacy offer escaped H.264")
	}
}

type qtSessionVideo struct {
	codec, chroma, active, label string
	id                           byte
	key, delta                   []byte
}

func TestViewerPipeV2Session(t *testing.T) {
	testViewerPipeV2Session(t, qtSessionVideo{
		codec: "hevc", chroma: "4:4:4", active: "hevc", label: "HEVC 4:4:4", id: 2,
		key: hevcTestKey(19, 32), delta: []byte{0, 0, 1, 2, 1, 1},
	})
}

func TestQtViewerPipeV2AV1Session(t *testing.T) {
	testViewerPipeV2Session(t, qtSessionVideo{
		codec: "av1", chroma: "4:2:0", active: "AV1", label: "AV1", id: 3,
		key: av1TestKey(32), delta: []byte{0x32, 1, 0x30},
	})
}

func testViewerPipeV2Session(t *testing.T, video qtSessionVideo) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	id := strings.Repeat("ab", 32)
	p, err := openQtViewerPipe(id, "Host", false)
	if err != nil {
		t.Fatal(err)
	}
	session := p.snapshot()
	dir := t.TempDir()
	media := defaultPeerMediaConfig()
	media.VideoCodec, media.Chroma444 = video.codec, video.chroma == rendezvous.Chroma444
	if err := savePeerMediaConfig(dir, id, media); err != nil {
		t.Fatal(err)
	}
	v := &localViewer{qt: p, peer: id, media: media, ui: defaultControllerUIConfig()}
	v.ui.ExperimentalFeatures = true
	model := &trayModel{o: residentOptions{dir: dir}, viewer: v}
	p.media = makeQtMediaState(media, v.ui, "")
	p.setMedia = func(c peerMediaConfig) error { return model.setMediaPrefs(id, c, false) }
	go p.serve(cancel)
	defer p.finish("test")
	c, err := winio.DialPipeContext(ctx, session.PipeName)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	send := func(k qtFrameType, value any) {
		t.Helper()
		if err := writeQtFrame(c, qtJSON(k, value)); err != nil {
			t.Fatal(err)
		}
	}
	read := func() qtFrame {
		t.Helper()
		f, err := readQtFrame(c, func(k qtFrameType) bool {
			return qtServerMessage(k) || k == qtVideoConfig || k == qtVideoAU2 || k == qtPathStats
		})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	until := func(kind qtFrameType) qtFrame {
		t.Helper()
		for {
			f := read()
			if f.kind == kind {
				return f
			}
			if f.kind == qtVideoAU || f.kind == qtVideoAU2 {
				t.Fatal("unexpected video")
			}
		}
	}
	send(qtHello, qtHelloMsg{Version: 2, Token: session.Token, DecodeCaps: &qtDecodeCapsMsg{
		Codecs:   map[string]qtCodecFormatCaps{"h264": {NV12: true}, "hevc": {NV12: true, YUV444: true}, "av1": {NV12: true, P010: true}},
		MaxWidth: 1920, MaxHeight: 1080, MaxFPS: 60}})
	if f := read(); f.kind != qtSessionState {
		t.Fatal("first reply", f.kind)
	}
	if f := read(); f.kind != qtMsgMediaState || !bytes.Contains(f.data, []byte(`"activeCodec":""`)) || !bytes.Contains(f.data, []byte(`"experimentalFeatures":true`)) {
		t.Fatal("initial media", string(f.data))
	}
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, dir)
	caps := cfg.decodeCaps()
	if caps.MaxWidth != 1920 || caps.MaxHeight != 1080 || caps.MaxFPS != 60 ||
		!caps.Codecs["h264"].FrameProof || !caps.Codecs["hevc"].FrameProof || !caps.Codecs["hevc"].YUV444 ||
		!caps.Codecs["av1"].FrameProof || !caps.Codecs["av1"].NV12 || !caps.Codecs["av1"].P010 ||
		cfg.VideoCodec != video.codec || cfg.Chroma444 != media.Chroma444 {
		t.Fatalf("controller offer %+v", caps)
	}
	const epoch = 42
	const seq = 9007199254740995
	p.mu.Lock()
	p.seq = seq - 1
	p.mu.Unlock()
	format := rendezvous.BuildControllerVideoOffer(caps, cfg.VideoCodec, cfg.Chroma444, true).Formats[0]
	if format.Codec != video.codec || format.Chroma != video.chroma || !format.FrameProof {
		t.Fatalf("unexpected control offer %+v", format)
	}
	cfg.OnNegotiatedFormat(epoch, format)
	cfg.OnConnected(epoch, videoPath{}, "desktop")
	config := until(qtVideoConfig)
	want := qtConfigFor(1, epoch, format)
	if video.codec == "av1" && (want.Codec != "av1" || want.Framing != "obu-size" || want.Profile != "main" || want.Tier != "main" || want.BitDepth != 8) {
		t.Fatalf("AV1 decoder config %+v", want)
	}
	if !bytes.Equal(config.data, qtJSON(qtVideoConfig, want).data) {
		t.Fatal(string(config.data))
	}
	state := until(qtMsgMediaState)
	if !bytes.Contains(state.data, []byte(`"activeChroma":"`+video.chroma+`"`)) ||
		!bytes.Contains(state.data, []byte(`"videoCodec":"`+video.codec+`"`)) {
		t.Fatal(string(state.data))
	}
	samples := make(chan winmedia.Sample, 4)
	keys := make(chan struct{}, 4)
	presented := make(chan winmedia.FrameTag, 4)
	var visible atomic.Int32
	ctl := winmedia.SinkControl{RequestKey: func() { keys <- struct{}{} }, Frame: func(_ []byte, shown bool, tag winmedia.FrameTag, tagged bool) error {
		if !shown || !tagged {
			return errors.New("lost proof")
		}
		presented <- tag
		return nil
	}, Visibility: func(shown bool) error {
		if shown {
			visible.Add(1)
		}
		return nil
	}}
	end := make(chan error, 1)
	go func() { end <- cfg.RunSink(ctx, true, samples, ctl, nil) }()
	defer func() { cancel(); <-end }()
	tag := winmedia.FrameTag{Epoch: epoch<<32 | 3, Serial: 9, Proof: [16]byte{42}}
	tagged, err := winmedia.AttachFrameTagForCodec(video.codec, video.key, tag)
	if err != nil {
		t.Fatal(err)
	}
	samples <- winmedia.Sample{Data: tagged, Stamp: 8}
	send(qtConfigAck, qtConfigAckMsg{2, epoch, true, ""})
	send(qtConfigAck, qtConfigAckMsg{1, epoch - 1, false, "unsupported"})
	send(qtConfigAck, qtConfigAckMsg{1, epoch, true, ""})
	simAwait(t, ctx, keys)
	samples <- winmedia.Sample{Data: video.delta, Stamp: 10}
	samples <- winmedia.Sample{Data: tagged, Stamp: 11}
	frame, err := decodeQtVideoAU2(until(qtVideoAU2).data, format.MaxAU)
	if err != nil || frame.Seq != seq || frame.Epoch != epoch || frame.ConfigID != 1 || frame.RTPTimestamp90k != 11 || frame.Codec != video.id || frame.Flags != 3 || !bytes.Equal(frame.AU, video.key) {
		t.Fatalf("wrong AU %+v %v", frame, err)
	}
	receipt := qtPresent2Msg{true, true, true, 1280, 720, frame.Seq, 0, frame.ReceivedNS, epoch, 1}
	stale := receipt
	stale.Epoch--
	send(qtPresent2, stale)
	stale = receipt
	stale.ConfigID++
	send(qtPresent2, stale)
	stale = receipt
	stale.Seq++
	send(qtPresent2, stale)
	send(qtPresent2, receipt)
	if got := simAwait(t, ctx, presented); got != tag {
		t.Fatal(got)
	}
	send(qtPresent2, stale)
	send(qtPresent2, receipt)
	sharingWait(t, "visible repeat", func() bool { return visible.Load() > 0 })
	if visible.Load() != 1 || len(presented) != 0 {
		t.Fatal("stale receipt granted or renewed input")
	}
	cfg.onApplied(winmedia.ActiveMediaStatus{H264Level: 52})
	cfg.OnVideoMetrics(4096, 1, 2.5)
	telemetry := until(qtTelemetry)
	if !bytes.Contains(telemetry.data, []byte(`"codec":"`+video.label+`"`)) || !bytes.Contains(telemetry.data, []byte(`"h264Level":0`)) {
		t.Fatal(string(telemetry.data))
	}
	stats := until(qtPathStats)
	if !bytes.Contains(stats.data, []byte(`"epoch":"42"`)) || !bytes.Contains(stats.data, []byte(`"rttMs":2.5`)) || !bytes.Contains(stats.data, []byte(`"rxKbps":null`)) {
		t.Fatal(string(stats.data))
	}
	send(qtMsgSetMediaPrefs, struct {
		qtMediaPrefs
		Codec  string `json:"videoCodec"`
		Chroma bool   `json:"chroma444"`
	}{projectMedia(media), "h264", false})
	state = until(qtMsgMediaState)
	if !bytes.Contains(state.data, []byte(`"videoCodec":"h264"`)) || !bytes.Contains(state.data, []byte(`"activeCodec":"`+video.active+`"`)) {
		t.Fatal(string(state.data))
	}
	if got, err := loadPeerMediaConfig(dir, id); err != nil || got.VideoCodec != "h264" || got.Chroma444 {
		t.Fatal(got, err)
	}
	cfg.OnTearDown("ip_changed")
	cfg.OnNegotiatedFormat(epoch+1, format)
	cfg.OnConnected(epoch+1, videoPath{}, "desktop")
	if f := until(qtVideoConfig); !bytes.Contains(f.data, []byte(`"configId":2`)) {
		t.Fatal(string(f.data))
	}
	send(qtConfigAck, qtConfigAckMsg{2, epoch + 1, true, ""})
	send(qtPresent2, receipt)
	receipt.Epoch, receipt.ConfigID = epoch+1, 2
	send(qtPresent2, receipt)
	send(qtKeyframeRequest, qtKeyframeMsg{})
	simAwait(t, ctx, keys)
	simAwait(t, ctx, keys)
	if visible.Load() != 1 || len(presented) > 0 {
		t.Fatal("old history survived epoch change")
	}
	send(qtPresent, qtPresentMsg{})
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("legacy receipt not rejected")
	}
}

func TestViewerPipeV2Fallback(t *testing.T) {
	for _, failure := range []string{"negative", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			p := newQtViewerPipe(nil, qtViewerSession{})
			p.version, p.decodeCaps = 2, hevcTestCaps(true)
			var cfg PairedVideoControllerConfig
			p.configure(&cfg, t.TempDir())
			now := time.Now()
			start := func(epoch uint64, format rendezvous.VideoFormat) {
				cfg.OnNegotiatedFormat(epoch, format)
				cfg.OnConnected(epoch, videoPath{}, "")
				for {
					f, _ := p.next()
					if f.kind == qtVideoConfig {
						break
					}
					if f.kind == 0 {
						t.Fatal("missing configuration")
					}
				}
				p.ackDeadline = now.Add(qtAckLimit)
			}
			start(1, qtHEVC444())
			p.queueAU(hevcTestKey(19, 16), 1, winmedia.FrameTag{}, false, true, 1)
			if len(p.video) > 0 || !p.waitIDR {
				t.Fatal("pre-ack AU escaped")
			}
			if err := p.checkAckTimeout(now.Add(2*time.Second - time.Nanosecond)); err != nil || !p.ackPending {
				t.Fatal("early timeout", err)
			}
			reject := func(id uint32) error {
				if failure == "timeout" {
					return p.checkAckTimeout(now.Add(2 * time.Second))
				}
				return p.acknowledge(qtConfigAckMsg{id, uint64(id), false, "unsupported"}, nil, now)
			}
			if err := reject(1); err != nil {
				t.Fatal(err)
			}
			if err := reject(1); err != nil {
				t.Fatal(err)
			}
			select {
			case e := <-cfg.formatRejected:
				if e != 1 {
					t.Fatal(e)
				}
			default:
				t.Fatal("missing fallback")
			}
			cfg.OnTearDown("format_rejected")
			start(2, rendezvous.BaselineH264VideoFormat())
			if err := reject(2); err == nil {
				t.Fatal("baseline failure ignored")
			}
			if len(cfg.formatRejected) != 0 || p.acked {
				t.Fatal("repeated fallback")
			}
		})
	}
}

func TestViewerPipeV2SignedFallback(t *testing.T) {
	testViewerPipeV2SignedFallback(t, "hevc", hevcTestKey(19, 64))
}

func TestQtViewerPipeV2AV1SignedFallback(t *testing.T) {
	testViewerPipeV2SignedFallback(t, "av1", av1TestKey(64))
}

func testViewerPipeV2SignedFallback(t *testing.T, codec string, key []byte) {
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
	var hellos atomic.Int32
	var first rendezvous.Envelope
	vc.send = func(_ string, e rendezvous.Envelope) error {
		if e.Kind == rendezvous.KindHello {
			switch hellos.Add(1) {
			case 1:
				first = e
			case 2:
				if first.SessionID != e.SessionID || !bytes.Equal(first.Payload, e.Payload) || e.Epoch != 2 || e.Attempt != videoBaselineAttempt {
					t.Error("changed the pinned Hello or session")
				}
			default:
				t.Error("fallback loop")
			}
		}
		hc.in <- rendezvous.RelayMessage{From: e.From, Envelope: e}
		return nil
	}
	ep := loopEndpoint(t)
	sample := func(context.Context) (endpoint, error) { return ep, nil }
	caps := hevcTestCaps(true)
	caps.Codecs["av1"] = rendezvous.VideoCodecCaps{NV12: true, FrameProof: true}
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: host.DeviceID, ReadOnly: true})
	p.version, p.decodeCaps = 2, caps
	p.media.experimentalFeatures = true
	p.media.videoCodec, p.media.chroma444 = codec, codec == "hevc"
	format := rendezvous.BuildControllerVideoOffer(caps, codec, p.media.chroma444, false).Formats[0]
	if format.Codec != codec {
		t.Fatalf("unexpected offer %+v", format)
	}
	hostDone, viewerDone := make(chan error, 1), make(chan error, 1)
	cfg := PairedVideoControllerConfig{Identity: viewer, Store: vs, PeerID: host.DeviceID, Client: vc, AllowLoopback: true, DisableAudio: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample}
	p.configure(&cfg, t.TempDir())
	policy := tempPolicy(t)
	go func() {
		hostDone <- RunPairedVideoHost(ctx, PairedVideoHostConfig{
			Identity: host, Store: hs, Client: hc, Policy: policy, Source: "pattern", NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: sample, AllowLoopback: true, DisableAudio: true, LocalEncodeCaps: &caps, ReconnectGrace: 8 * time.Second,
			RunSource: func(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
				au := pairedTestIDR(0x55)
				if ctl.VideoCodec == codec {
					au = key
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
		})
	}()
	go func() { viewerDone <- RunPairedVideoController(ctx, cfg) }()
	defer func() { cancel(); <-hostDone }()
	for _, want := range []qtVideoConfigMsg{qtConfigFor(1, 1, format), qtConfigFor(2, 2, rendezvous.BaselineH264VideoFormat())} {
		for {
			f, _ := p.next()
			if f.kind == qtVideoConfig {
				var got qtVideoConfigMsg
				if err := decodeQtJSON(f.data, &got); err != nil || got != want {
					t.Fatalf("got %+v want %+v: %v", got, want, err)
				}
				p.in <- qtJSON(qtConfigAck, qtConfigAckMsg{got.ConfigID, uint64(got.ConfigID), false, "unsupported_format"})
				break
			}
			if f.kind == qtVideoAU || f.kind == qtVideoAU2 {
				t.Fatal("AU before positive ack")
			}
			if f.kind != 0 {
				continue
			}
			select {
			case <-p.wake:
			case err := <-viewerDone:
				t.Fatalf("viewer ended before config %d: %v", want.ConfigID, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	if err := simAwait(t, ctx, viewerDone); err == nil || !strings.Contains(err.Error(), "decoder rejected h264") || hellos.Load() != 2 {
		t.Fatalf("terminal baseline failure: %v, hellos %d", err, hellos.Load())
	}
	if p.media.videoCodec != codec {
		t.Fatalf("fallback replaced %q preference with %q", codec, p.media.videoCodec)
	}
}

func TestViewerPipeV2VersionFence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   int
		caps      *qtDecodeCapsMsg
		forbidden qtFrameType
	}{
		{"zero", 0, nil, 0}, {"unknown", 3, nil, 0},
		{"bad caps", 2, &qtDecodeCapsMsg{MaxWidth: 1 << 30}, 0},
		{"legacy caps", 1, &qtDecodeCapsMsg{}, 0},
		{"legacy ack", 1, nil, qtConfigAck}, {"legacy present2", 1, nil, qtPresent2},
		{"optional caps", 2, nil, qtPresent}, {"wrong direction", 2, nil, qtVideoConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := openQtViewerPipe("host", "Host", true)
			if err != nil {
				t.Fatal(err)
			}
			session := p.snapshot()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			go p.serve(cancel)
			defer p.finish("test")
			c, err := winio.DialPipeContext(ctx, session.PipeName)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			deadline, _ := ctx.Deadline()
			_ = c.SetDeadline(deadline)
			if err := writeQtFrame(c, qtJSON(qtHello, qtHelloMsg{Version: tc.version, Token: session.Token, DecodeCaps: tc.caps})); err != nil {
				t.Fatal(err)
			}
			if tc.forbidden == 0 {
				if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
					t.Fatal("reply to invalid Hello")
				}
				select {
				case <-p.ready:
					t.Fatal("accepted invalid Hello")
				default:
				}
			} else {
				if f, err := readQtFrame(c, qtServerMessage); err != nil || f.kind != qtSessionState {
					t.Fatal("handshake", f.kind, err)
				}
				<-p.ready
				if !reflect.DeepEqual(p.decodeCaps, baselineVideoCaps()) {
					t.Fatal("no caps must mean baseline")
				}
				// A forbidden type must close the connection before the body is read.
				var header [8]byte
				binary.LittleEndian.PutUint32(header[:], 64)
				binary.LittleEndian.PutUint16(header[4:], uint16(tc.forbidden))
				if _, err := c.Write(header[:]); err != nil {
					t.Fatal(err)
				}
			}
			<-ctx.Done()
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatal("pipe did not close")
			}
		})
	}
}

func TestViewerPipeExtensionClosesChannel(t *testing.T) {
	valid := string(qtJSON(qtPresent3, qtPresent3Msg{
		qtPresent2Msg: qtPresent2Msg{Shown: true, Width: 800, Height: 600, Seq: 1, Epoch: 1, ConfigID: 1},
		PresentID:     1, SourceRevision: 1, DisplayRevision: 1, GeometryRevision: 1,
		WindowGeneration: 1, VisibilityEpoch: 1, FocusGeneration: 1, AUSeq: 1,
	}).data)
	if _, err := decodeQtPresent3([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		enabled, acked bool
		kind           qtFrameType
		size           uint32
		payload        string
	}{
		{"unnegotiated", false, true, qtPresent3, 1024, ""},
		{"unnegotiated game mode", false, true, qtGamingModeRequest, 128, ""},
		{"unnegotiated game report", false, true, qtGamingInputBatch, 128, ""},
		{"wrong direction", true, true, qtFrameGeometry, 512, ""},
		{"reserved", true, true, 42, 128, ""},
		{"oversize", true, true, qtPresent3, 1025, ""},
		{"before ConfigAck", true, false, qtPresent3, uint32(len(valid)), valid},
		{"malformed", true, true, qtPresent3, 3, "{ }"},
		{"legacy receipt after upgrade", true, true, qtPresent2, 256, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newQtViewerPipe(nil, qtViewerSession{})
			p.version, p.capabilities.Present3, p.acked = 2, tc.enabled, tc.acked
			server, peer := net.Pipe()
			defer peer.Close()
			defer server.Close()
			_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
			done := make(chan struct{})
			go p.read(server, func() { close(done) }, make(chan struct{}))
			var header [8]byte
			binary.LittleEndian.PutUint32(header[:], tc.size)
			binary.LittleEndian.PutUint16(header[4:], uint16(tc.kind))
			if _, err := peer.Write(append(header[:], tc.payload...)); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.Read(header[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("expected immediate close, got %v", err)
			}
			<-done
			if len(p.in) != 0 {
				t.Fatal("queued invalid frame")
			}
		})
	}
}

func TestViewerPipeV2AckDeadline(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: strings.Repeat("ab", 32)})
	p.version, p.decodeCaps = 2, hevcTestCaps(true)
	var cfg PairedVideoControllerConfig
	p.configure(&cfg, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server, client := net.Pipe()
	defer client.Close()
	deadline, _ := ctx.Deadline()
	_ = client.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); p.write(server) }()
	defer func() {
		server.Close()
		p.mu.Lock()
		p.closing = true
		p.notify()
		p.mu.Unlock()
		<-done
	}()
	cfg.OnNegotiatedFormat(1, qtHEVC444())
	cfg.OnConnected(1, videoPath{}, "")
	sink := make(chan error, 1)
	go func() { sink <- cfg.RunSink(ctx, false, nil, winmedia.SinkControl{}, nil) }()
	defer func() { cancel(); <-sink }()
	start := time.Now()
	for {
		f, err := readQtFrame(client, func(qtFrameType) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		if f.kind == qtVideoConfig {
			break
		}
	}
	select {
	case epoch := <-cfg.formatRejected:
		if epoch != 1 || time.Since(start) < 2*time.Second {
			t.Fatal("early or incorrect rejection")
		}
	case <-ctx.Done():
		t.Fatal("missing ConfigAck deadline")
	}
}

func TestQtViewerGamePipeNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		offer, readOnly, ephemeral, enabled bool
	}{
		{"paired", true, false, false, true},
		{"old viewer", false, false, false, false},
		{"read only", true, true, false, false},
		{"assistance", true, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p, err := openQtViewerPipe(strings.Repeat("c", 64), "host", tc.readOnly)
			if err != nil {
				t.Fatal(err)
			}
			p.parent = localViewerTestIdentity(t)
			p.session.ServerPID, p.session.Ephemeral = uint32(os.Getpid()), tc.ephemeral
			s := p.snapshot()
			go p.serve(cancel)
			defer p.finish("test")
			c, err := winio.DialPipeContext(ctx, s.PipeName)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			deadline, _ := ctx.Deadline()
			_ = c.SetDeadline(deadline)
			hello := qtHelloMsg{Version: 2, Token: s.Token}
			if tc.offer {
				hello.Capabilities = &qtWireCapabilities{GamingInputV1: true}
			}
			if err := writeQtFrame(c, qtJSON(qtHello, hello)); err != nil {
				t.Fatal(err)
			}
			if f, err := readQtFrame(c, qtServerMessage); err != nil || f.kind != qtSessionState {
				t.Fatal("first reply", f.kind, err)
			}
			<-p.ready
			for _, k := range []qtFrameType{qtGamingModeRequest, qtGamingInputBatch, qtGamingInputState} {
				fromQt := k != qtGamingInputState
				if p.permitsFrame(k, fromQt) != tc.enabled || p.permitsFrame(k, !fromQt) {
					t.Fatalf("incorrect game negotiation or direction for kind %d", k)
				}
			}
			if !tc.enabled {
				return
			}

			// Stale writes must be dropped by the reader before taking up
			// space in the input queue for the new attachment.
			p.mu.Lock()
			p.state.Phase, p.state.ControlAuthorized = "connected", true
			p.generation, p.epoch, p.acked = 2, 7, true
			p.mu.Unlock()
			for _, gen := range []int{1, 2} {
				mode := qtJSON(qtGamingModeRequest, map[string]any{"type": "relative_mouse_mode", "generation": gen, "enabled": true})
				if err := writeQtFrame(c, mode); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case f := <-p.in:
				if f.kind != qtGamingModeRequest || f.target == nil || f.target.epoch != 7 || !bytes.Contains(f.data, []byte(`"generation":2`)) {
					t.Fatalf("unexpected queued game frame: %+v %s", f.target, f.data)
				}
			case <-ctx.Done():
				t.Fatal("missing current generation", ctx.Err())
			}
		})
	}
}

const (
	qtTestGameLock  = `{"type":"relative_mouse_mode","generation":1,"enabled":true}`
	qtTestGameDelta = `{"type":"relative_mouse_delta","generation":1,"dx":-32767,"dy":32767,"buttons":31,"wheelX":-1200,"wheelY":1200}`
	qtTestGamePad   = `{"type":"gamepad_state","generation":1,"connected":true,"buttons":0,"lt":0,"rt":0,"lx":0,"ly":0,"rx":0,"ry":0}`
)

func TestQtViewerGamePipeJSON(t *testing.T) {
	p := &qtViewerPipe{version: 2, gamingInput: true}
	for k, limit := range map[qtFrameType]uint32{qtGamingModeRequest: 1024, qtGamingInputBatch: 1024, qtGamingInputState: 2048} {
		if !k.validSize(limit) || k.validSize(limit+1) || k.validSize(2) || (k + 256).validSize(128) {
			t.Fatalf("invalid frame bounds for %d", k)
		}
	}
	// Even during reconnect, consume well-formed messages and reject
	// malformed ones before they can reach a newly attached controller.
	check := func(k qtFrameType, raw string, valid bool) {
		t.Helper()
		err := p.handle(qtFrame{kind: k, data: []byte(raw)}, &qtPresentation{}, winmedia.SinkControl{}, false)
		if (err == nil) != valid {
			t.Fatalf("kind %d %s: %v", k, raw, err)
		}
	}
	check(qtGamingModeRequest, qtTestGameLock, true)
	check(qtGamingInputBatch, qtTestGameDelta, true)
	check(qtGamingInputBatch, qtTestGamePad, true)
	check(qtGamingInputBatch, strings.Replace(qtTestGamePad, "true", "false", 1), true)
	check(qtGamingInputBatch, `{"type":"gamepad_state","generation":1,"connected":true,"buttons":4096,"lt":255,"rt":1,"lx":-32768,"ly":32767,"rx":1,"ry":-1}`, true)
	check(qtGamingInputBatch, `{"type":"relative_mouse_delta","generation":1,"dx":0,"dy":0,"buttons":0}`, true)
	check(qtGamingModeRequest, qtTestGameDelta, false)
	check(qtGamingInputBatch, qtTestGameLock, false)
	check(qtGamingInputBatch, `{"type":"gamepad_rumble","generation":1}`, false)
	for _, tc := range []struct{ base, old, replacement string }{
		{qtTestGameLock, `"generation":1`, `"generation":0`},
		{qtTestGameLock, `"enabled":true`, `"enabled":null`},
		{qtTestGameLock, `"enabled":true`, `"enabled":true,"enabled":false`},
		{qtTestGameLock, `"enabled":true`, `"Enabled":true`},
		{qtTestGameLock, `,"enabled":true`, ``},
		{qtTestGameDelta, `"dx":-32767`, `"dx":-32768`},
		{qtTestGameDelta, `"dy":32767`, `"dy":1.5`},
		{qtTestGameDelta, `"buttons":31`, `"buttons":32`},
		{qtTestGameDelta, `"wheelY":1200`, `"wheelY":1201`},
		{qtTestGameDelta, `"wheelX":-1200`, `"connected":true`},
		{qtTestGamePad, `,"ry":0`, ``},
		{qtTestGamePad, `"buttons":0`, `"buttons":1024`},
		{qtTestGamePad, `"buttons":0`, `"buttons":3`},
		{qtTestGamePad, `"lt":0`, `"lt":256`},
		{qtTestGamePad, `"ry":0`, `"ry":32768`},
		{qtTestGamePad, `true,"buttons":0`, `false,"buttons":4096`},
	} {
		kind := qtGamingInputBatch
		if tc.base == qtTestGameLock {
			kind = qtGamingModeRequest
		}
		check(kind, strings.Replace(tc.base, tc.old, tc.replacement, 1), false)
	}
}

func TestQtViewerGamePairedAttachment(t *testing.T) {
	const epoch = 7
	p := newQtViewerPipe(nil, qtViewerSession{DeviceID: strings.Repeat("a", 64)})
	p.version, p.gamingInput = 2, true
	var original *pairedViewerInput
	cfg := PairedVideoControllerConfig{OnViewerInput: func(in *pairedViewerInput) { original = in }}
	p.configure(&cfg, t.TempDir())
	router := newPairedViewerInput()
	cfg.OnViewerInput(router)
	if original != router || p.gameRouter != router {
		t.Fatal("viewer input callback was not chained")
	}
	var sent [][]byte
	v := &viewerInput{gameChannel: true, transportEpoch: epoch, connected: func() bool { return true }, send: func(b []byte) error {
		sent = append(sent, bytes.Clone(b))
		return nil
	}}
	router.Attach(v, func(err error) { t.Error(err) })
	defer router.Detach(v)
	ctl := winmedia.SinkControl{Event: router.event, Visibility: router.visibility,
		Frame: func(_ []byte, shown bool, tag winmedia.FrameTag, tagged bool) error {
			return router.presented(shown, tag, tagged)
		}}
	cfg.OnNegotiatedFormat(epoch, rendezvous.BaselineH264VideoFormat())
	cfg.OnConnected(epoch, videoPath{}, "desktop")
	q := qtPresentation{epoch: epoch}
	handle := func(f qtFrame) {
		t.Helper()
		if err := p.handle(f, &q, ctl, true); err != nil {
			t.Fatal(err)
		}
	}
	mode := qtFrame{kind: qtGamingModeRequest, data: []byte(qtTestGameLock)}
	handle(mode)
	if v.game != nil || len(sent) != 0 {
		t.Fatal("input before ConfigAck")
	}
	// Drain the config as the writer would, acknowledge it, and present
	// one tagged AU through the normal sink callbacks.
	for f, _ := p.next(); f.kind != 0; f, _ = p.next() {
	}
	if err := p.acknowledge(qtConfigAckMsg{Epoch: epoch, ConfigID: p.configID, OK: true}, nil, time.Now()); err != nil || !p.acked {
		t.Fatal("config", err)
	}
	tag := winmedia.FrameTag{Epoch: epoch<<32 | 3, Serial: 1, Proof: [16]byte{1}}
	p.queueAU([]byte{0, 0, 1, 0x65, 1}, 123, tag, true, true, epoch)
	if f, _ := p.next(); f.kind != qtVideoAU2 {
		t.Fatal("missing video", f.kind)
	}
	p.videoSent(1, time.Now())
	receipt := qtJSON(qtPresent2, qtPresent2Msg{Epoch: epoch, ConfigID: p.configID, Seq: 1, ReceivedNS: 123, Shown: true, Active: true, Tagged: true, Width: 640, Height: 480})
	handle(receipt)
	handle(receipt)
	if v.game == nil || len(sent) != 2 || sent[0][0] != inputwire.MsgView || sent[1][0] != inputwire.MsgPresented {
		t.Fatalf("sent extra bytes before host advertisement: %x", sent)
	}
	sent = nil
	p.controls = nil
	caps := append([]byte{gameCapsKind, gameVersion, inputwire.GameMaskMouseKeyboard}, "vigembus_not_installed"...)
	if err := v.game.receive(webrtc.DataChannelMessage{Data: caps}); err != nil {
		t.Fatal(err)
	}
	state, _ := p.next()
	var status qtGameCapabilities
	want := qtGameCapabilities{Type: "game_capabilities", Generation: 1, RelativeMouseSupported: true, GamepadReason: "vigembus_not_installed"}
	if state.kind != qtGamingInputState || decodeQtJSON(state.data, &status) != nil || status != want {
		t.Fatalf("unexpected capabilities: %s", state.data)
	}
	handle(qtFrame{kind: qtGamingInputBatch, data: []byte(qtTestGamePad)})
	handle(qtFrame{kind: qtGamingInputBatch, data: []byte(qtTestGameDelta)})
	handle(qtFrame{kind: qtGamingModeRequest, data: []byte(`{"type":"relative_mouse_mode","generation":2,"enabled":true}`)})
	p.state.ReadOnly = true
	handle(mode)
	p.state.ReadOnly = false
	v.transportEpoch++
	handle(mode)
	v.transportEpoch--
	if len(sent) != 0 {
		t.Fatalf("unavailable or stale input sent %x", sent)
	}
	handle(mode)
	if len(sent) != 1 {
		t.Fatalf("mouse request sent %x", sent)
	}
	open, err := inputwire.DecodeGame(inputwire.GameRoute{Label: inputwire.Label, Direction: inputwire.GameToHost}, false, sent[0])
	if err != nil || open.Op != inputwire.GameOpen || open.Mask != inputwire.GameMaskMouseKeyboard {
		t.Fatal("mouse request", open, err)
	}
	handle(qtFrame{kind: qtGamingModeRequest, data: []byte(`{"type":"relative_mouse_mode","generation":1,"enabled":false}`)})
	if v.game.busy() {
		t.Fatal("escape left mouse preparation armed")
	}
	caps = []byte{gameCapsKind, gameVersion, inputwire.GameMaskMouseKeyboard | inputwire.GameMaskGamepad}
	if err := v.game.receive(webrtc.DataChannelMessage{Data: caps}); err != nil {
		t.Fatal(err)
	}
	sent = nil
	handle(qtFrame{kind: qtGamingInputBatch, data: []byte(qtTestGamePad)})
	if len(sent) != 1 {
		t.Fatalf("pad request sent %x", sent)
	}
	open, err = inputwire.DecodeGame(inputwire.GameRoute{Label: inputwire.Label, Direction: inputwire.GameToHost}, false, sent[0])
	if err != nil || open.Op != inputwire.GameOpen || open.Mask != inputwire.GameMaskGamepad {
		t.Fatal("pad request", open, err)
	}

	// Rumble and capability updates must remain tied to the generation
	// that installed their callback, even across a late driver response.
	p.controls = nil
	motor := input.GamepadMotor{Low: 16383, High: 1234, DurationMS: 150}
	v.game.rumble(motor)
	state, _ = p.next()
	var rumble qtGameRumble
	if state.kind != qtGamingInputState || decodeQtJSON(state.data, &rumble) != nil || rumble != (qtGameRumble{"gamepad_rumble", 1, 16383, 1234, 150}) {
		t.Fatalf("unexpected rumble: %s", state.data)
	}
	if !state.ageRumble(state.rumbleUntil.Add(-29*time.Millisecond)) || decodeQtJSON(state.data, &rumble) != nil ||
		rumble.DurationMS != 29 || state.ageRumble(state.rumbleUntil) {
		t.Fatal("pipe backlog extended rumble")
	}
	v.game.rumble(motor)
	v.game.rumble(motor)
	v.game.rumble(input.GamepadMotor{})
	if len(p.controls) != 1 || !p.controls[0].rumbleUntil.IsZero() ||
		decodeQtJSON(p.controls[0].data, &rumble) != nil || rumble.DurationMS != 0 {
		t.Fatal("motor stop queued behind stale vibration")
	}
	v.game.rumble(motor)
	handle(qtJSON(qtClearInput, struct{}{}))
	if v.game.busy() || q.active || v.focused {
		t.Fatal("focus loss left game request armed")
	}
	cfg.OnTearDown("link_lost")
	cfg.OnNegotiatedFormat(epoch+1, rendezvous.BaselineH264VideoFormat())
	cfg.OnConnected(epoch+1, videoPath{}, "desktop")
	v.game.rumble(motor)
	v.game.publish()
	for _, f := range p.controls {
		if f.kind == qtGamingInputState {
			t.Fatalf("old game state survived reconnect: %s", f.data)
		}
	}
}
