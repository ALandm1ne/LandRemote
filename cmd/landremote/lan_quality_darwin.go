package main

import (
	"errors"
	"sync"
	"time"
)

// The Windows host still controls the encoder, its resource limits and idle
// pacing. Use the ordinary authenticated RTCP preferences, including in watch mode.
func lanMedia(rate uint32) (peerMediaConfig, error) {
	c := defaultPeerMediaConfig()
	switch rate {
	case 0, 20, 40, 65:
	default:
		return c, errors.New("unknown LAN quality")
	}
	c.FPSCap = 60
	c.BitrateMbps = rate
	return c, validatePeerMediaConfig(c)
}

// Each sample is cumulative. Use two-second windows to distinguish a
// delayed burst from the normal low bitrate of an idle desktop. Only the
// high-quality LAN preset adapts. Manual and host-auto selections are untouched.
type lanPacer struct {
	start            time.Time
	bytes, drops     int64
	highRTT, healthy int
}

func (s *lanPacer) next(now time.Time, bytes, drops int64, rtt float64, rate uint32) uint32 {
	if s.start.IsZero() || bytes < s.bytes || drops < s.drops || now.Sub(s.start) > 5*time.Second {
		*s = lanPacer{start: now, bytes: bytes, drops: drops}
		return rate
	}
	if rtt >= 55 {
		s.highRTT++
	} else {
		s.highRTT = 0
	}
	elapsed := now.Sub(s.start)
	if elapsed < 2*time.Second {
		return rate
	}
	mbps := float64(bytes-s.bytes) * 8 / elapsed.Seconds() / 1e6
	missed := drops - s.drops
	s.start, s.bytes, s.drops = now, bytes, drops
	congested := missed >= 5 || (s.highRTT >= 3 && mbps >= 6)
	s.highRTT = 0
	if congested {
		s.healthy = 0
		return max(20, rate-10)
	}
	if missed <= 1 && rtt > 0 && rtt < 35 {
		s.healthy++
	} else {
		s.healthy = 0
	}
	if s.healthy >= 6 {
		s.healthy = 0
		return min(40, rate+5)
	}
	return rate
}

type lanQuality struct {
	mu       sync.Mutex
	pipe     *qtViewerPipe
	active   *viewerMediaControls
	selected peerMediaConfig
	adaptive bool
	pacer    lanPacer
}

func setupLANQuality(pipe *qtViewerPipe, rate uint32) (*lanQuality, error) {
	selected, err := lanMedia(rate)
	if err != nil {
		return nil, err
	}
	q := &lanQuality{pipe: pipe, selected: selected, adaptive: rate == 40}
	pipe.media = makeQtMediaState(selected, defaultControllerUIConfig(), "")
	pipe.setMedia = q.edit
	return q, nil
}

func (q *lanQuality) bind(v *viewerMediaControls) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.active = v
	if v != nil {
		v.setMedia(q.selected)
	}
}

func (q *lanQuality) edit(edit peerMediaConfig) error {
	next, err := lanMedia(edit.BitrateMbps)
	if err != nil || edit.FPSCap != 60 {
		return errors.New("invalid LAN quality")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.adaptive = edit.BitrateMbps == 40
	q.pacer = lanPacer{}
	next.VideoCodec = q.selected.VideoCodec
	next.Chroma444 = q.selected.Chroma444
	q.selected = next
	q.publishLocked()
	return nil
}
func (q *lanQuality) publishLocked() {
	if q.active != nil {
		q.active.setMedia(q.selected)
	}
	q.pipe.mu.Lock()
	q.pipe.media.qtMediaPrefs = projectMedia(q.selected)
	q.pipe.mu.Unlock()
}

func (q *lanQuality) observe(bytes, drops int64, rtt float64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.adaptive || q.active == nil {
		return
	}
	current := q.selected.BitrateMbps
	if next := q.pacer.next(time.Now(), bytes, drops, rtt, current); next != current {
		q.selected.BitrateMbps = next
		q.publishLocked()
	}
}

// The native renderer chooses the highest successfully probed mode. Only
// negotiate complete modes including their signed presentation receipts.
func macVideoOffer(p *qtViewerPipe, q *lanQuality, codec string) qtDecodeCapsMsg {
	caps := qtDecodeCapsMsg{Codecs: map[string]qtCodecFormatCaps{"h264": {NV12: true}}, MaxFPS: 60}
	q.selected.VideoCodec = "h264"
	if codec == "hevc444" || codec == "hevc" {
		caps.Codecs["hevc"] = qtCodecFormatCaps{NV12: true, YUV444: codec == "hevc444"}
		q.selected.VideoCodec = "hevc"
		q.selected.Chroma444 = codec == "hevc444"
	}
	p.media.videoCodec = q.selected.VideoCodec
	p.media.experimentalFeatures = q.selected.Chroma444
	p.media.chroma444 = q.selected.Chroma444
	return caps
}
