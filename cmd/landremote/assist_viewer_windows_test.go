package main

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

// Exercise the same v2 pipe, config acknowledgment and presentation receipt
// as the native window, without requiring a desktop or hardware decoder.
type assistTestViewer struct {
	conn  net.Conn
	state qtSessionMsg
}

func openAssistTestViewer(t *testing.T, s qtViewerSession) *assistTestViewer {
	t.Helper()
	if !s.Ephemeral || !strings.HasPrefix(s.DeviceID, "assist:") || s.ServerPID != uint32(os.Getpid()) ||
		s.ViewportState == nil || s.ViewportState.Revision == 0 || !slices.Contains(s.PipeVersions, 2) ||
		s.HostUpdateControls || s.RemoteHostUpdate != nil || s.ClipboardControls || s.AudioOutputControls {
		t.Fatal("unexpected assistance viewer descriptor")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := winio.DialPipeContext(ctx, s.PipeName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	v := &assistTestViewer{conn: c}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	v.send(t, qtHello, qtHelloMsg{
		Version: 2, Token: s.Token, Capabilities: &qtWireCapabilities{ViewportControls: true},
		DecodeCaps: &qtDecodeCapsMsg{Codecs: map[string]qtCodecFormatCaps{"h264": {NV12: true}}},
		// A client asking for unsupported extensions cannot enable them.
		HostUpdateControls: true, ClipboardControls: true, AudioOutputControls: true,
	})
	if f := v.read(t); f.kind != qtSessionState || v.state.PeerID != s.DeviceID || v.state.Phase != "connecting" {
		t.Fatal("missing initial Qt session state")
	}
	return v
}

func (v *assistTestViewer) send(t *testing.T, kind qtFrameType, msg any) {
	t.Helper()
	if err := writeQtFrame(v.conn, qtJSON(kind, msg)); err != nil {
		t.Fatalf("write Qt frame %d: %v", kind, err)
	}
}

func (v *assistTestViewer) read(t *testing.T) qtFrame {
	t.Helper()
	f, err := readQtFrame(v.conn, func(k qtFrameType) bool {
		switch k {
		case qtSessionState, qtVideoConfig, qtVideoAU2, qtTelemetry, qtCursor, qtViewportState, qtMsgMediaState, qtPathStats:
			return true
		}
		return false
	})
	if err != nil {
		t.Fatalf("read assistance viewer: %v (phase %s)", err, v.state.Phase)
	}
	switch f.kind {
	case qtSessionState:
		if decodeQtJSON(f.data, &v.state) != nil || v.state.AudioAvailable || v.state.ControlAuthorized && v.state.ReadOnly {
			t.Fatalf("invalid assistance session state %s", f.data)
		}
	case qtVideoConfig:
		var cfg qtVideoConfigMsg
		if decodeQtJSON(f.data, &cfg) != nil || cfg.Codec != "h264" || cfg.ConfigID != 1 || cfg.Epoch != "1" {
			t.Fatalf("invalid assistance video config %s", f.data)
		}
		v.send(t, qtConfigAck, qtConfigAckMsg{ConfigID: 1, Epoch: 1, OK: true})
	}
	return f
}

func (v *assistTestViewer) waitVideo(t *testing.T, tagged bool) {
	t.Helper()
	_ = v.conn.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		f := v.read(t)
		if f.kind != qtVideoAU2 {
			continue
		}
		au, err := decodeQtVideoAU2(f.data, winmedia.MaxAU)
		if err != nil || au.Codec != 1 || au.ConfigID != 1 || au.Epoch != 1 {
			t.Fatalf("invalid Qt access unit: %v", err)
		}
		if _, _, exposed, err := winmedia.ExtractFrameTag(au.AU); err != nil || exposed {
			t.Fatal("decoder received malformed video or private input proof")
		}
		present := qtPresent2Msg{
			Shown: true, Active: true, Tagged: au.Flags&1 != 0, Width: 640, Height: 480,
			ReceivedNS: au.ReceivedNS, Seq: au.Seq, ConfigID: au.ConfigID, Epoch: au.Epoch,
		}
		// The first untagged receipt sends focus. Only a later tagged
		// receipt can authorize the keyboard for that same focused view.
		v.send(t, qtPresent2, present)
		if !tagged || present.Tagged {
			if v.state.Phase != "connected" || tagged && !v.state.ControlAuthorized {
				t.Fatalf("unexpected Qt session during presentation: %+v", v.state)
			}
			return
		}
	}
}

func (v *assistTestViewer) key(t *testing.T, code int, down bool) {
	t.Helper()
	v.send(t, qtKey, qtKeyMsg{Usage: uint16(code), Down: down})
}

func (v *assistTestViewer) waitReadOnly(t *testing.T) {
	t.Helper()
	_ = v.conn.SetDeadline(time.Now().Add(5 * time.Second))
	for v.state.Phase != "connected" || v.state.ControlAuthorized || !v.state.ReadOnly {
		v.read(t)
	}
}

func TestAssistViewerPinnedCapabilities(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := initTrayModel(ctx, residentOptions{dir: t.TempDir()}, nil, nil)
	defer m.close()
	m.qtLaunch = &qtViewerLaunch{parent: localViewerTestIdentity(t), enhanced: true}
	v, err := newAssistViewer(ctx, m, "123456789", false, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer v.close()
	if _, err = newAssistViewer(ctx, m, "234567890", false, cancel); !errors.Is(err, errAssistViewerBusy) {
		t.Fatal("accepted another viewer", err)
	}
	client := openAssistTestViewer(t, v.snapshot())
	p := v.local.qt
	p.mu.Lock()
	unsafe := p.hostUpdate.negotiated || p.clipboardControls || p.audioOutputControls ||
		p.sharing != nil || p.displayClient != nil || p.setMedia != nil || p.hostUpdate.request != nil
	p.mu.Unlock()
	if unsafe {
		t.Fatal("viewer hello granted a paired capability")
	}
	// An update command must be rejected by the pipe before dispatch.
	client.send(t, qtHostUpdateCommand, map[string]any{"v": 1})
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("unnegotiated host update command accepted")
	}
}

func TestAssistViewerControlNeverSendsSASOrRegrants(t *testing.T) {
	p := newQtViewerPipe(nil, qtViewerSession{Ephemeral: true})
	p.state.Phase = "connected"
	v := &assistViewer{model: new(trayModel), local: &localViewer{qt: p}}
	var messages []byte
	vi := &viewerInput{focused: true, epoch: 1, send: func(msg []byte) error {
		messages = append(messages, msg[0])
		return nil
	}}
	v.setControl(true)
	ctl := v.sinkControl(vi)
	handle := func(frame qtFrame) {
		t.Helper()
		if err := p.handle(frame, &qtPresentation{active: true}, ctl, true); err != nil {
			t.Fatal(err)
		}
	}
	key := qtJSON(qtKey, qtKeyMsg{Usage: 4, Down: true})
	handle(qtJSON(qtSendSAS, struct{}{}))
	handle(key)
	v.setControl(false)
	v.setControl(true)
	handle(key)
	if !slices.Equal(messages, []byte{inputwire.MsgInput}) || !p.state.ReadOnly || p.state.ControlAuthorized {
		t.Fatalf("unexpected input after revoke or SAS: %v", messages)
	}
}
