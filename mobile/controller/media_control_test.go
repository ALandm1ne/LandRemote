package controller

import (
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"landremote/internal/clientcore"
)

type mediaTestEvents struct{}

func (mediaTestEvents) OnState(string)                {}
func (mediaTestEvents) OnVideoConfig(string, string)  {}
func (mediaTestEvents) OnVideoAU([]byte) int32        { return 0 }
func (mediaTestEvents) OnError(string, string)        {}

func TestMediaPrefsPacketsAndValidation(t *testing.T) {
	prefs := newMediaPrefs()
	if pkts, ok := prefs.packets(12345); ok || len(pkts) != 0 {
		t.Fatal("unconfigured prefs should not emit packets")
	}

	b8 := uint32(14)
	f60 := uint32(60)
	if !prefs.set(&b8, &f60) {
		t.Fatal("expected valid 14Mbps / 60fps prefs")
	}
	pkts, ok := prefs.packets(0x11223344)
	if !ok || len(pkts) != 2 {
		t.Fatalf("expected 2 RTCP APP packets, got ok=%v len=%d", ok, len(pkts))
	}
	lrbr := pkts[0].(*rtcp.ApplicationDefined)
	lrmp := pkts[1].(*rtcp.ApplicationDefined)
	if lrbr.Name != "LRBR" || lrbr.SSRC != 0x11223344 || len(lrbr.Data) != 8 {
		t.Fatalf("bad LRBR packet: %+v", lrbr)
	}
	if seq := binary.BigEndian.Uint32(lrbr.Data[0:4]); seq != 1 {
		t.Fatalf("expected seq=1, got %d", seq)
	}
	if bps := binary.BigEndian.Uint32(lrbr.Data[4:8]); bps != 14_000_000 {
		t.Fatalf("expected 14_000_000 bps, got %d", bps)
	}
	if lrmp.Name != "LRMP" || lrmp.SSRC != 0x11223344 || len(lrmp.Data) != 8 {
		t.Fatalf("bad LRMP packet: %+v", lrmp)
	}
	if lrmp.Data[4] != 60 || lrmp.Data[5] != 0 || binary.BigEndian.Uint16(lrmp.Data[6:8]) != 0 {
		t.Fatalf("bad LRMP payload: %x", lrmp.Data)
	}

	badBitrate := uint32(301)
	if prefs.set(&badBitrate, nil) {
		t.Fatal("bitrate > 300 must be rejected")
	}
	badFPS := uint32(120)
	if prefs.set(nil, &badFPS) {
		t.Fatal("fps > 60 must be rejected on mobile")
	}
	lowFPS := uint32(10)
	if prefs.set(nil, &lowFPS) {
		t.Fatal("fps < 15 (non-zero) must be rejected")
	}
	zero := uint32(0)
	if !prefs.set(&zero, &zero) {
		t.Fatal("auto (0, 0) must be accepted")
	}
}

func TestParseLRMSValidation(t *testing.T) {
	const ssrc = 0xabcdef01
	var last uint32

	makePkt := func(seq uint32, fps, limit, level, path byte) *rtcp.ApplicationDefined {
		d := binary.BigEndian.AppendUint32(nil, seq)
		d = append(d, fps, limit, level, path)
		return &rtcp.ApplicationDefined{Name: "LRMS", SSRC: ssrc, Data: d}
	}

	hs, ok := parseLRMS(makePkt(1, 60, 60, 51, 1), ssrc, &last)
	if !ok || hs.effectiveFPS != 60 || hs.maxFPSForRes != 60 || hs.h264Level != 51 || hs.capturePath != "dxgi-vp" || last != 1 {
		t.Fatalf("unexpected LRMS parse result: ok=%v hs=%+v last=%d", ok, hs, last)
	}
	// Stale seq rejected.
	if _, ok := parseLRMS(makePkt(1, 30, 60, 51, 1), ssrc, &last); ok {
		t.Fatal("stale LRMS seq must be rejected")
	}
	// Wrong SSRC rejected.
	wrongSSRC := makePkt(2, 30, 60, 51, 1)
	wrongSSRC.SSRC = ssrc + 1
	if _, ok := parseLRMS(wrongSSRC, ssrc, &last); ok {
		t.Fatal("wrong SSRC must be rejected")
	}
	// Invalid level rejected.
	if _, ok := parseLRMS(makePkt(2, 30, 60, 40, 1), ssrc, &last); ok {
		t.Fatal("invalid H264 level must be rejected")
	}
	// Invalid capture path rejected.
	if _, ok := parseLRMS(makePkt(2, 30, 60, 52, 9), ssrc, &last); ok {
		t.Fatal("invalid capture path must be rejected")
	}
	// Valid update accepted.
	hs, ok = parseLRMS(makePkt(3, 30, 60, 52, 3), ssrc, &last)
	if !ok || hs.effectiveFPS != 30 || hs.h264Level != 52 || hs.capturePath != "wgc-vp" || last != 3 {
		t.Fatalf("unexpected LRMS update: ok=%v hs=%+v last=%d", ok, hs, last)
	}
}

func TestClientStatsAndSetMediaPrefsRequests(t *testing.T) {
	c := newClient(mediaTestEvents{}, clientcore.Ports{})
	defer c.Close()

	// Status response JSON shape must remain strictly backward-compatible.
	var statusFields map[string]any
	if err := json.Unmarshal([]byte(c.Request(`{"command":"status"}`)), &statusFields); err != nil {
		t.Fatal(err)
	}
	if len(statusFields) != 6 {
		t.Fatalf("status JSON must keep exact 6 fields, got %v", statusFields)
	}

	// Idle stats snapshot.
	var st sessionStatsResponse
	if err := json.Unmarshal([]byte(c.Request(`{"command":"stats"}`)), &st); err != nil {
		t.Fatal(err)
	}
	if !st.OK || st.Active || st.RTTMs != -1 || st.TargetBitrateMbps != 0 || st.RequestedFPSCap != 0 {
		t.Fatalf("unexpected idle stats: %+v", st)
	}

	// Update media prefs.
	raw := c.Request(`{"command":"set_media_prefs","target_bitrate_mbps":30,"max_fps":60}`)
	var prefResp struct {
		OK                bool `json:"ok"`
		TargetBitrateMbps int  `json:"target_bitrate_mbps"`
		RequestedFPSCap   int  `json:"requested_fps_cap"`
	}
	if err := json.Unmarshal([]byte(raw), &prefResp); err != nil || !prefResp.OK || prefResp.TargetBitrateMbps != 30 || prefResp.RequestedFPSCap != 60 {
		t.Fatalf("unexpected set_media_prefs response: %s (%v)", raw, err)
	}

	// Invalid media prefs rejected cleanly.
	for _, bad := range []string{
		`{"command":"set_media_prefs"}`,
		`{"command":"set_media_prefs","target_bitrate_mbps":999}`,
		`{"command":"set_media_prefs","max_fps":144}`,
		`{"command":"set_media_prefs","unknown":1}`,
		`{"command":"stats","extra":true}`,
	} {
		if resp := c.Request(bad); resp != invalid {
			t.Fatalf("expected invalid for %s, got %s", bad, resp)
		}
	}

	// Verify telemetry rolling calculation handles packet gaps cleanly.
	tel := newPeerTelemetry()
	tel.recordPacket(100, 1200)
	tel.recordPacket(102, 1200) // 1 packet lost (seq 101)
	tel.windowAt = time.Now().Add(-2 * time.Second)
	tel.recordFrame()
	if tel.rxBitrateBps <= 0 || tel.lossPct <= 0 {
		t.Fatalf("expected non-zero bitrate & loss after roll, got bps=%d loss=%v", tel.rxBitrateBps, tel.lossPct)
	}
}
