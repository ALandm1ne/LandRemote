package main

import (
	"bytes"
	"encoding/binary"
	"testing"

	"landremote/internal/winmedia"
)

func TestViewerPipeRegistry(t *testing.T) {
	// Positive entries originate at Qt, negative at Go. Zero is reserved.
	const k = 1024
	sizes := [64]int{
		0, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k,
		64 * k, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k, 64 * k,
		-winmedia.MaxAU - 32, -128 * k, -64 * k, -64 * k, -64 * k, -64 * k, -64 * k, 64 * k,
		64 * k, 64 * k, -64 * k, 64 * k, -64 * k, 64 * k, -64 * k, -winmedia.MaxAU - 48,
		64 * k, 64 * k, -64 * k, k, 2 * k, k, -2 * k, k,
		4 * k, -8 * k, 0, 0, -64 * k, -k, k, 0,
		0, 0, -8 * k, 4 * k, 512, -k, -k, -k,
		512, 64 * k, -2 * k, 0, k, 0, 0, 0,
	}
	for id, signed := range sizes {
		fromQt := signed > 0
		want := max(signed, -signed)
		if limit, ok := viewerPipeLimit(byte(id), fromQt); limit != want || ok != (want != 0) {
			t.Errorf("kind %d limit=(%d,%t), expected %d", id, limit, ok, want)
		}
		if limit, ok := viewerPipeLimit(byte(id), !fromQt); ok || limit != 0 {
			t.Errorf("wrong direction accepted for %d", id)
		}
		kind := qtFrameType(id)
		if kind.sizeOK(0) || kind.sizeOK(uint32(want+1)) || kind.sizeOK(uint32(want)) != (want != 0) {
			t.Errorf("size boundary %d", id)
		}
		for _, n := range []int{0, want + 1} {
			var header [8]byte
			binary.LittleEndian.PutUint32(header[:], uint32(n))
			binary.LittleEndian.PutUint16(header[4:], uint16(id))
			r := bytes.NewBuffer(header[:])
			r.WriteString("sentinel")
			if _, err := readQtFrame(r, func(qtFrameType) bool { return true }); err == nil || r.String() != "sentinel" {
				t.Errorf("kind %d read invalid body %d", id, n)
			}
		}
	}
	for _, id := range []qtFrameType{64, 255, 257, 65535} {
		if id.sizeOK(16) {
			t.Errorf("narrowed wire id %d", id)
		}
	}
	caps := viewerPipeCapabilities{Present3: true}
	for _, tc := range []struct {
		version int
		offer   viewerPipeCapabilities
		hello   *viewerPipeCapabilities
		enabled bool
	}{
		{1, caps, &caps, false}, {2, caps, nil, false}, {2, viewerPipeCapabilities{}, &caps, false},
		{2, caps, &viewerPipeCapabilities{}, false}, {2, caps, &caps, true},
	} {
		p := newQtViewerPipe(nil, qtViewerSession{Capabilities: tc.offer})
		p.version = tc.version
		p.capabilities = p.session.Capabilities.intersect(p.version, tc.hello)
		if p.permits(qtPresent3, true) != tc.enabled || p.permits(qtPresent3, false) ||
			p.permits(qtPresent2, true) != (tc.version == 2 && !tc.enabled) ||
			p.permits(qtPresent, true) != (tc.version == 1) || p.permits(qtHello, true) {
			t.Fatalf("version/capability %+v", tc)
		}
		for kind := qtSurfaceVisibility; kind < 64; kind++ {
			if kind != qtPresent3 && (p.permits(kind, true) || p.permits(kind, false) || p.enqueueControl(qtFrame{kind: kind})) {
				t.Errorf("registration enabled %d", kind)
			}
		}
	}
}

func TestViewerPipePresent3(t *testing.T) {
	const epoch = 9007199254740999
	msg := qtPresent3Msg{
		qtPresent2Msg: qtPresent2Msg{Shown: true, Active: true, Tagged: true, Width: 1280, Height: 720, Seq: 1, ReceivedNS: 9, Epoch: epoch, ConfigID: 7},
		PresentID:     1, SourceRevision: epoch, DisplayRevision: 2, GeometryRevision: 3,
		WindowGeneration: 4, VisibilityEpoch: 5, FocusGeneration: 6, AUSeq: 1,
	}
	raw := qtJSON(qtPresent3, msg).data
	if got, err := decodeQtPresent3(raw); err != nil || got != msg {
		t.Fatalf("lost metadata: %+v %v", got, err)
	}
	for _, bad := range []string{`"01"`, `"0"`, `1`, `"1e1"`, `"18446744073709551616"`, `"1","presentId":"1"`, `null`} {
		if _, err := decodeQtPresent3(bytes.Replace(raw, []byte(`"presentId":"1"`), []byte(`"presentId":`+bad), 1)); err == nil {
			t.Fatalf("invalid identity %s", bad)
		}
	}
	p := newQtViewerPipe(nil, qtViewerSession{})
	p.version, p.epoch, p.configID, p.acked, p.state.Phase = 2, epoch, 7, true, "connected"
	p.history[1] = qtVideoMeta{seq: 1, received: 9, tagged: true}
	q := qtPresentation{epoch: epoch}
	grants := 0
	ctl := winmedia.SinkControl{Frame: func([]byte, bool, winmedia.FrameTag, bool) error { grants++; return nil }}
	accept := func(m qtPresent3Msg) error { return p.handle(qtJSON(qtPresent3, m), &q, ctl, true) }
	if accept(msg) == nil {
		t.Fatal("unnegotiated presentation")
	}
	p.capabilities.Present3 = true
	if err := accept(msg); err != nil {
		t.Fatal(err)
	}
	invalid := msg
	invalid.PresentID += 10
	invalid.ReceivedNS++
	if accept(invalid) == nil || q.lastSwap != msg {
		t.Fatal("invalid AU advanced the swap high-water mark")
	}
	moved := msg
	moved.PresentID++
	moved.GeometryRevision++
	if err := accept(moved); err != nil {
		t.Fatal(err)
	}
	if err := accept(moved); err != nil {
		t.Fatal(err)
	}
	if grants != 1 || q.frames != 1 || q.lastSwap != moved || accept(msg) == nil {
		t.Fatal("same AU must not grant a second proof or accept an older layout")
	}
	moved.GeometryRevision++
	if accept(moved) == nil {
		t.Fatal("conflicting identity")
	}
}
