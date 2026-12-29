package controller

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

const (
	maxMobileBitrateMbps = 300
	minMobileFPSCap      = 15
	maxMobileFPSCap      = 60
	mbpsBps              = 1_000_000
)

type hostMediaStatus struct {
	effectiveFPS int
	maxFPSForRes int
	h264Level    int
	capturePath  string
}

type mediaPrefs struct {
	mu                sync.Mutex
	configured        bool
	targetBitrateMbps uint32
	maxFPS            uint32
	seq               uint32
	changed           chan struct{}
}

func newMediaPrefs() *mediaPrefs {
	return &mediaPrefs{changed: make(chan struct{}, 1)}
}

func validMobileMediaPrefs(bitrateMbps, maxFPS uint32) bool {
	if bitrateMbps > maxMobileBitrateMbps {
		return false
	}
	if maxFPS != 0 && (maxFPS < minMobileFPSCap || maxFPS > maxMobileFPSCap) {
		return false
	}
	return true
}

func (m *mediaPrefs) set(bitrateMbps *uint32, maxFPS *uint32) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	nextBitrate := m.targetBitrateMbps
	if bitrateMbps != nil {
		nextBitrate = *bitrateMbps
	}
	nextFPS := m.maxFPS
	if maxFPS != nil {
		nextFPS = *maxFPS
	}
	if !validMobileMediaPrefs(nextBitrate, nextFPS) {
		return false
	}
	changed := !m.configured || nextBitrate != m.targetBitrateMbps || nextFPS != m.maxFPS
	m.configured = true
	m.targetBitrateMbps = nextBitrate
	m.maxFPS = nextFPS
	if changed {
		m.seq++
		select {
		case m.changed <- struct{}{}:
		default:
		}
	}
	return true
}

func (m *mediaPrefs) snapshot() (configured bool, bitrateMbps, maxFPS, seq uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configured, m.targetBitrateMbps, m.maxFPS, m.seq
}

func (m *mediaPrefs) packets(ssrc uint32) ([]rtcp.Packet, bool) {
	configured, bitrateMbps, maxFPS, seq := m.snapshot()
	if !configured || ssrc == 0 || seq == 0 {
		return nil, false
	}
	// LRBR: seq (uint32 BE) | targetBitrateBps (uint32 BE)
	brData := make([]byte, 8)
	binary.BigEndian.PutUint32(brData[0:4], seq)
	binary.BigEndian.PutUint32(brData[4:8], bitrateMbps*mbpsBps)

	// LRMP: seq (uint32 BE) | fpsCap (uint8) | encoderMode=0 (uint8) | audioKbps=0 (uint16 BE)
	mpData := make([]byte, 8)
	binary.BigEndian.PutUint32(mpData[0:4], seq)
	mpData[4] = byte(maxFPS)
	mpData[5] = 0
	binary.BigEndian.PutUint16(mpData[6:8], 0)

	return []rtcp.Packet{
		&rtcp.ApplicationDefined{SSRC: ssrc, Name: "LRBR", Data: brData},
		&rtcp.ApplicationDefined{SSRC: ssrc, Name: "LRMP", Data: mpData},
	}, true
}

func capturePathName(code byte) string {
	switch code {
	case 1:
		return "dxgi-vp"
	case 2:
		return "dxgi-cpu"
	case 3:
		return "wgc-vp"
	case 4:
		return "wgc-cpu"
	default:
		return "unknown"
	}
}

func parseLRMS(packet rtcp.Packet, ssrc uint32, last *uint32) (hostMediaStatus, bool) {
	a, ok := packet.(*rtcp.ApplicationDefined)
	if !ok || a.Name != "LRMS" || a.SubType != 0 || a.SSRC != ssrc || len(a.Data) != 8 {
		return hostMediaStatus{}, false
	}
	seq := binary.BigEndian.Uint32(a.Data[0:4])
	fps := int(a.Data[4])
	limit := int(a.Data[5])
	level := int(a.Data[6])
	path := a.Data[7]
	if seq <= *last || (level != 51 && level != 52) || fps < minMobileFPSCap || fps > limit || limit > 240 || path > 4 {
		return hostMediaStatus{}, false
	}
	*last = seq
	return hostMediaStatus{
		effectiveFPS: fps,
		maxFPSForRes: limit,
		h264Level:    level,
		capturePath:  capturePathName(path),
	}, true
}

type peerTelemetry struct {
	mu           sync.Mutex
	startedAt    time.Time
	windowAt     time.Time
	windowBytes  uint64
	windowFrames uint64
	windowPkts   uint64
	windowLost   uint64
	rxBitrateBps int64
	rxFPS        float64
	lossPct      float64
	seqInit      bool
	nextSeq      uint16
	transport    string
	hostStatus   atomic.Pointer[hostMediaStatus]
}

func newPeerTelemetry() *peerTelemetry {
	now := time.Now()
	return &peerTelemetry{startedAt: now, windowAt: now}
}

func (t *peerTelemetry) recordPacket(seq uint16, payloadBytes int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seqInit {
		diff := int16(seq - t.nextSeq)
		if diff > 0 {
			t.windowLost += uint64(diff)
			t.nextSeq = seq + 1
		} else if diff == 0 {
			t.nextSeq = seq + 1
		}
	} else {
		t.seqInit = true
		t.nextSeq = seq + 1
	}
	t.windowPkts++
	if payloadBytes > 0 {
		t.windowBytes += uint64(payloadBytes)
	}
	t.rollLocked(time.Now())
}

func (t *peerTelemetry) recordFrame() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.windowFrames++
	t.rollLocked(time.Now())
}

func (t *peerTelemetry) rollLocked(now time.Time) {
	dt := now.Sub(t.windowAt)
	if dt < time.Second {
		return
	}
	sec := dt.Seconds()
	if sec <= 0 {
		return
	}
	t.rxBitrateBps = int64(math.Round(float64(t.windowBytes*8) / sec))
	t.rxFPS = math.Round((float64(t.windowFrames)/sec)*10) / 10
	total := t.windowPkts + t.windowLost
	if total > 0 {
		t.lossPct = math.Round((float64(t.windowLost)*100.0/float64(total))*100) / 100
	} else {
		t.lossPct = 0
	}
	t.windowAt = now
	t.windowBytes = 0
	t.windowFrames = 0
	t.windowPkts = 0
	t.windowLost = 0
}

func (t *peerTelemetry) setTransport(addr netip.Addr) {
	label := "LAN"
	switch {
	case addr.IsLoopback():
		label = "Loopback"
	case addr.Is6():
		label = "IPv6"
	}
	t.mu.Lock()
	t.transport = label
	t.mu.Unlock()
}

type sessionStatsResponse struct {
	OK                bool    `json:"ok"`
	Active            bool    `json:"active"`
	DurationMs        int64   `json:"duration_ms"`
	RTTMs             int64   `json:"rtt_ms"`
	RxBitrateBps      int64   `json:"rx_bitrate_bps"`
	LossPct           float64 `json:"loss_pct"`
	RxFPS             float64 `json:"rx_fps"`
	EffectiveFPSCap   int     `json:"effective_fps_cap"`
	MaxFPSForRes      int     `json:"max_fps_for_res"`
	H264Level         int     `json:"h264_level"`
	CapturePath       string  `json:"capture_path"`
	Codec             string  `json:"codec"`
	TransportPath     string  `json:"transport_path"`
	TargetBitrateMbps int     `json:"target_bitrate_mbps"`
	RequestedFPSCap   int     `json:"requested_fps_cap"`
	AudioEnabled      bool    `json:"audio_enabled"`
	AudioActive       bool    `json:"audio_active"`
	AudioMuted        bool    `json:"audio_muted"`
}

func (p *videoPeer) stats(prefs *mediaPrefs, audioEnabled, audioMuted bool) sessionStatsResponse {
	_, targetMbps, reqFPS, _ := prefs.snapshot()
	resp := sessionStatsResponse{
		OK:                true,
		Active:            true,
		RTTMs:             -1,
		H264Level:         p.level,
		Codec:             "h264",
		TargetBitrateMbps: int(targetMbps),
		RequestedFPSCap:   int(reqFPS),
		AudioEnabled:      audioEnabled,
		AudioActive:       p.audioActive.Load(),
		AudioMuted:        audioMuted,
	}
	if p.telemetry != nil {
		p.telemetry.mu.Lock()
		p.telemetry.rollLocked(time.Now())
		resp.DurationMs = time.Since(p.telemetry.startedAt).Milliseconds()
		resp.RxBitrateBps = p.telemetry.rxBitrateBps
		resp.RxFPS = p.telemetry.rxFPS
		resp.LossPct = p.telemetry.lossPct
		resp.TransportPath = p.telemetry.transport
		p.telemetry.mu.Unlock()
		if hs := p.telemetry.hostStatus.Load(); hs != nil {
			resp.EffectiveFPSCap = hs.effectiveFPS
			resp.MaxFPSForRes = hs.maxFPSForRes
			resp.H264Level = hs.h264Level
			resp.CapturePath = hs.capturePath
		}
	}
	if p.pc != nil {
		for _, stat := range p.pc.GetStats() {
			pair, ok := stat.(webrtc.ICECandidatePairStats)
			if ok && pair.State == webrtc.StatsICECandidatePairStateSucceeded && pair.Nominated && pair.CurrentRoundTripTime > 0 {
				resp.RTTMs = int64(math.Round(pair.CurrentRoundTripTime * 1000))
				break
			}
		}
	}
	return resp
}

// Sole RTCP reader for the negotiated video receiver (shared across read-only
// and control sessions so LRLS and LRMS never spawn competing ReadRTCP loops).
func (p *videoPeer) readRTCP(r *webrtc.RTPReceiver, onLease func(*rtcp.ApplicationDefined) bool) {
	if onLease != nil {
		defer p.stop()
	}
	var lastLRMS uint32
	for {
		packets, _, err := r.ReadRTCP()
		if err != nil {
			return
		}
		t := p.track.Load()
		if t == nil {
			return
		}
		ssrc := uint32(t.SSRC())
		for _, packet := range packets {
			a, ok := packet.(*rtcp.ApplicationDefined)
			if !ok {
				continue
			}
			switch a.Name {
			case "LRLS":
				if onLease != nil && !onLease(a) {
					return
				}
			case "LRMS":
				if hs, valid := parseLRMS(a, ssrc, &lastLRMS); valid && p.telemetry != nil {
					copied := hs
					p.telemetry.hostStatus.Store(&copied)
				}
			}
		}
	}
}

func (c *Client) sessionStats() string {
	c.mu.Lock()
	prefs := c.mediaPrefs
	ports := c.ports
	audioEnabled := c.audioEnabled
	audioMuted := c.audioMuted
	c.mu.Unlock()

	if ports != nil {
		if vp := ports.activePeer.Load(); vp != nil {
			b, _ := json.Marshal(vp.stats(prefs, audioEnabled, audioMuted))
			return string(b)
		}
	}
	_, targetMbps, reqFPS, _ := prefs.snapshot()
	b, _ := json.Marshal(sessionStatsResponse{
		OK:                true,
		Active:            false,
		RTTMs:             -1,
		TargetBitrateMbps: int(targetMbps),
		RequestedFPSCap:   int(reqFPS),
		AudioEnabled:      audioEnabled,
		AudioMuted:        audioMuted,
	})
	return string(b)
}

func (c *Client) setMediaPrefs(fields map[string]json.RawMessage) string {
	if len(fields) == 0 || len(fields) > 2 {
		return invalid
	}
	var bitratePtr *uint32
	var fpsPtr *uint32
	for k, raw := range fields {
		switch k {
		case "target_bitrate_mbps":
			var v int64
			if json.Unmarshal(raw, &v) != nil || v < 0 || v > maxMobileBitrateMbps {
				return invalid
			}
			u := uint32(v)
			bitratePtr = &u
		case "max_fps":
			var v int64
			if json.Unmarshal(raw, &v) != nil || (v != 0 && (v < minMobileFPSCap || v > maxMobileFPSCap)) {
				return invalid
			}
			u := uint32(v)
			fpsPtr = &u
		default:
			return invalid
		}
	}
	c.mu.Lock()
	prefs := c.mediaPrefs
	c.mu.Unlock()
	if !prefs.set(bitratePtr, fpsPtr) {
		return invalid
	}
	_, targetMbps, reqFPS, _ := prefs.snapshot()
	b, _ := json.Marshal(struct {
		OK                bool `json:"ok"`
		TargetBitrateMbps int  `json:"target_bitrate_mbps"`
		RequestedFPSCap   int  `json:"requested_fps_cap"`
	}{true, int(targetMbps), int(reqFPS)})
	return string(b)
}

func (c *Client) setAudio(fields map[string]json.RawMessage) string {
	if len(fields) == 0 || len(fields) > 2 {
		return invalid
	}
	var enabledPtr, mutedPtr *bool
	for k, raw := range fields {
		switch k {
		case "enabled":
			var v bool
			if json.Unmarshal(raw, &v) != nil {
				return invalid
			}
			enabledPtr = &v
		case "muted":
			var v bool
			if json.Unmarshal(raw, &v) != nil {
				return invalid
			}
			mutedPtr = &v
		default:
			return invalid
		}
	}
	c.mu.Lock()
	if enabledPtr != nil {
		c.audioEnabled = *enabledPtr
	}
	if mutedPtr != nil {
		c.audioMuted = *mutedPtr
	}
	enabled, muted := c.audioEnabled, c.audioMuted
	ports := c.ports
	c.mu.Unlock()
	if ports != nil {
		ports.audioMuted.Store(muted)
	}
	b, _ := json.Marshal(struct {
		OK      bool `json:"ok"`
		Enabled bool `json:"enabled"`
		Muted   bool `json:"muted"`
	}{true, enabled, muted})
	return string(b)
}

func (p *videoPeer) runMediaFeedback(prefs *mediaPrefs) {
	if prefs == nil {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	send := func() {
		t := p.track.Load()
		if t == nil {
			return
		}
		if pkts, ok := prefs.packets(uint32(t.SSRC())); ok {
			_ = p.pc.WriteRTCP(pkts)
		}
	}
	send()
	for {
		select {
		case <-p.stopped:
			return
		case <-prefs.changed:
			send()
		case <-tick.C:
			send()
		}
	}
}
