package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"landremote/internal/rendezvous"
	"landremote/internal/winmedia"
)

// Media preference, never an input capability. RTCP APP uses the existing SRTCP
// path; read-only SDP still has no application m-line. Reannounce on loss and
// bind each receiver's sequence floor to its own verified peer connection.
type videoPreference struct {
	mu                    sync.Mutex
	requestedFPS, refresh uint32
	codec                 string
	chroma444, hdr        bool
	decodeCap             uint32 // temporary viewer ceiling, never saved to preferences
	load                  *decodeLoadPolicy
	media                 uint32 // packed FPS, encoder mode and Opus kbps
	value                 atomic.Uint64
	changed               chan struct{}
	report                func(string)
}

func newVideoPreference(b uint32, report func(string)) *videoPreference {
	p := &videoPreference{changed: make(chan struct{}, 1), report: report}
	p.value.Store(1<<32 | uint64(b))
	return p
}
func (p *videoPreference) step(dir int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publish(winmedia.StepBitrate(p.current(), dir), p.media)
}
func (p *videoPreference) current() uint32 { return uint32(p.value.Load()) }
func (p *videoPreference) set(bps uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publish(bps, p.media)
}
func (p *videoPreference) setMedia(c peerMediaConfig) {
	mode, _ := winmedia.ParseEncoderMode(c.EncoderMode) // validated when selected
	bps, media := c.BitrateMbps*winmedia.Mbps, mode<<16|c.AudioBitrateKbps
	p.mu.Lock()
	defer p.mu.Unlock()
	p.codec, p.chroma444, p.hdr = c.VideoCodec, c.Chroma444, c.HDR
	if p.load != nil && (p.requestedFPS != c.FPSCap || p.media&0xffffff != media || p.current() != bps) {
		p.load.cancelRequest()
		p.decodeCap = p.load.confirmedCap
	}
	p.requestedFPS = c.FPSCap
	p.publish(bps, p.resolvedFPS()<<24|media)
}

// Snapshot user intent only at negotiation time. LRMP remains v1.
func (p *videoPreference) videoOffer(caps rendezvous.VideoEndpointCaps, codec string, chroma444, control bool) rendezvous.VideoHelloV2 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if codec == "" {
		codec = p.codec
	}
	if p.media>>16&255 == winmedia.EncoderModeSoftware {
		caps.Codecs = baselineVideoCaps().Codecs
	}
	return rendezvous.BuildControllerVideoOffer(caps, codec, chroma444 || p.chroma444, control)
}

func (p *videoPreference) baseFPS() uint32 {
	if p.requestedFPS != 0 || p.refresh == 0 {
		return p.requestedFPS
	}
	return max(winmedia.MinFPSCap, min(winmedia.MaxFPSCap, p.refresh))
}
func (p *videoPreference) resolvedFPS() uint32 {
	return minNonZeroFPS(p.baseFPS(), p.decodeCap)
}
func (p *videoPreference) setRefresh(hz uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refresh == hz {
		return
	}
	p.refresh = hz
	if p.load != nil && p.requestedFPS == 0 {
		p.load.cancelRequest()
		p.decodeCap = p.load.confirmedCap
	}
	media := p.resolvedFPS()<<24 | p.media&0xffffff
	if media == p.media {
		p.wake()
		return
	}
	p.publish(p.current(), media)
}

// Only an ACKed software decoder can supply load windows. Each epoch uses a
// separate local channel and a fresh LRMS sequence space, including read-only.
func (p *videoPreference) beginDecodeLoad(epoch uint64, ssrc uint32, f rendezvous.VideoFormat, source func(uint64) <-chan decodeLoadSample) <-chan decodeLoadSample {
	if source == nil || epoch == 0 || f.Codec != rendezvous.VideoCodecHEVC || f.Chroma != rendezvous.Chroma444 || f.BitDepth != 8 {
		return nil
	}
	ch := source(epoch)
	if ch != nil {
		p.mu.Lock()
		p.load = &decodeLoadPolicy{epoch: epoch, ssrc: ssrc, negotiated: f.MaxFPS}
		p.mu.Unlock()
	}
	return ch
}

func (p *videoPreference) endDecodeLoad() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load = nil
	p.setDecodeCap(0)
}

// Called under mu. LRMP carries the lower ceiling, and the host still applies
// its independent BWE AutoFPSCap. Neither affects the user's requested FPS.
func (p *videoPreference) setDecodeCap(cap uint32) {
	if cap != p.decodeCap {
		p.decodeCap = cap
		p.publish(p.current(), p.resolvedFPS()<<24|p.media&0xffffff)
	}
}

func (p *videoPreference) observeDecodeLoad(s decodeLoadSample, now time.Time) {
	var limited bool
	p.mu.Lock()
	if d := p.load; d != nil {
		wasLimited := d.limited
		d.observe(s, now, p.baseFPS())
		limited = d.limited && !wasLimited
		p.setDecodeCap(d.cap())
	}
	p.mu.Unlock()
	if limited && p.report != nil {
		p.report("decode load: overloaded at minimum FPS")
	}
}

func (p *videoPreference) tickDecodeLoad(now time.Time) {
	var status string
	p.mu.Lock()
	if d := p.load; d != nil {
		status = d.tick(now, p.baseFPS())
		p.setDecodeCap(d.cap())
	}
	p.mu.Unlock()
	if status != "" && p.report != nil {
		p.report("decode load: " + status)
	}
}

func (p *videoPreference) decodeApplied(ssrc, seq uint32, status winmedia.ActiveMediaStatus, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := p.load; d != nil {
		d.applied(ssrc, seq, status, now)
		p.setDecodeCap(d.cap())
	}
}

// Called under mu so both APP packets describe the same selection.
func (p *videoPreference) publish(b, media uint32) {
	old := p.value.Load()
	if uint32(old) == b && p.media == media {
		return
	}
	p.media = media
	seq := uint32(old>>32) + 1
	p.value.Store(uint64(seq)<<32 | uint64(b))
	p.wake()
	if uint32(old) != b {
		p.status()
	}
}
func (p *videoPreference) wake() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}
func (p *videoPreference) packets(ssrc uint32) []rtcp.Packet {
	packets, _ := p.packetBatch(ssrc)
	return packets
}
func (p *videoPreference) packetBatch(ssrc uint32) ([]rtcp.Packet, uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	value := p.value.Load()
	data := binary.BigEndian.AppendUint32(nil, uint32(value>>32))
	data = binary.BigEndian.AppendUint32(data, p.media)
	return []rtcp.Packet{bitratePacket(ssrc, value), &rtcp.ApplicationDefined{SSRC: ssrc, Name: "LRMP", Data: data}}, uint32(value >> 32)
}
func applyMediaPacket(packet rtcp.Packet, last *uint32, fpsCap, encoderMode, audioBitrate *atomic.Uint32) bool {
	return applyEpochMediaPacket(packet, last, fpsCap, encoderMode, audioBitrate, rendezvous.VideoFormat{}, 0)
}

func limitVideoFPS(fps, limit uint32) uint32 {
	if limit != 0 && limit < winmedia.MaxFPSCap && (fps == 0 || fps > limit) {
		return limit
	}
	return fps
}

func applyEpochMediaPacket(packet rtcp.Packet, last *uint32, fpsCap, encoderMode, audioBitrate *atomic.Uint32, format rendezvous.VideoFormat, hostMode uint32) bool {
	p, ok := packet.(*rtcp.ApplicationDefined)
	if !ok || p.Name != "LRMP" || p.SubType != 0 || len(p.Data) != 8 {
		return false
	}
	seq := binary.BigEndian.Uint32(p.Data)
	fps, mode, kbps := uint32(p.Data[4]), uint32(p.Data[5]), uint32(binary.BigEndian.Uint16(p.Data[6:]))
	if seq <= *last || !winmedia.ValidFPSCap(fps) || !winmedia.ValidEncoderMode(mode) || !validAudioRate(kbps) {
		return false
	}
	*last = seq
	// A v1 edit cannot switch a running HEVC epoch to a software codec.
	if format.Codec == "hevc" {
		mode = winmedia.EncoderModeAuto
	} else if hostMode == winmedia.EncoderModeSoftware {
		mode = hostMode
	}
	fpsCap.Store(limitVideoFPS(fps, format.MaxFPS))
	encoderMode.Store(mode)
	if kbps == 0 {
		kbps = 128
	}
	audioBitrate.Store(kbps * 1000)
	return true
}
func (p *videoPreference) status() {
	if p.report != nil {
		p.report("bitrate: " + winmedia.FormatBitrate(uint32(p.value.Load())))
	}
}

// LRMS is scoped to the verified video SSRC and uses an epoch-local sequence.
func appliedPacket(ssrc, seq uint32, s winmedia.ActiveMediaStatus) *rtcp.ApplicationDefined {
	data := binary.BigEndian.AppendUint32(nil, seq)
	data = append(data, byte(s.EffectiveFPS), byte(s.MaxFPSForRes), byte(s.H264Level), byte(s.CapturePath))
	return &rtcp.ApplicationDefined{Name: "LRMS", SSRC: ssrc, Data: data}
}
func readApplied(packet rtcp.Packet, ssrc uint32, last *uint32) (winmedia.ActiveMediaStatus, bool) {
	return readAppliedForFormat(packet, ssrc, last, rendezvous.VideoFormat{})
}

func readAppliedForFormat(packet rtcp.Packet, ssrc uint32, last *uint32, format rendezvous.VideoFormat) (winmedia.ActiveMediaStatus, bool) {
	p, ok := packet.(*rtcp.ApplicationDefined)
	if !ok || p.Name != "LRMS" || p.SSRC != ssrc || p.SubType != 0 || len(p.Data) != 8 {
		return winmedia.ActiveMediaStatus{}, false
	}
	seq := binary.BigEndian.Uint32(p.Data)
	fps, limit, level, path := int(p.Data[4]), int(p.Data[5]), int(p.Data[6]), winmedia.CapturePath(p.Data[7])
	// The v1 level byte describes H.264 only. Preserve its validation on
	// that path and never report an HEVC level as an H.264 one.
	if format.Codec == "hevc" {
		level = 0
	} else if level != 51 && level != 52 {
		return winmedia.ActiveMediaStatus{}, false
	}
	if seq <= *last || fps < winmedia.MinFPSCap || fps > limit || limit > winmedia.MaxFPSCap || (format.MaxFPS != 0 && fps > int(format.MaxFPS)) || path > winmedia.CaptureWGCCPU {
		return winmedia.ActiveMediaStatus{}, false
	}
	*last = seq
	return winmedia.ActiveMediaStatus{Codec: format.Codec, Chroma: format.Chroma, EffectiveFPS: fps, MaxFPSForRes: limit, H264Level: level, CapturePath: path}, true
}

type appliedMediaReporter struct {
	current atomic.Pointer[winmedia.ActiveMediaStatus]
	changed chan struct{}
}

func (r *appliedMediaReporter) update(s winmedia.ActiveMediaStatus) {
	if prior := r.current.Load(); prior != nil && *prior == s {
		return
	}
	r.current.Store(&s)
	select {
	case r.changed <- struct{}{}:
	default:
	}
}
func (r *appliedMediaReporter) send(ctx context.Context, pc *webrtc.PeerConnection, ssrc uint32, track *videoTrack) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var seq uint32
	for {
		if s := r.current.Load(); s != nil {
			track.setFPS(s.EffectiveFPS)
			seq++
			_ = pc.WriteRTCP([]rtcp.Packet{appliedPacket(ssrc, seq, *s)})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.changed:
		}
	}
}
func printBitrate(s string) { fmt.Println(s) }
func bitratePacket(ssrc uint32, value uint64) *rtcp.ApplicationDefined {
	return &rtcp.ApplicationDefined{SSRC: ssrc, Name: "LRBR", Data: binary.BigEndian.AppendUint64(nil, value)}
}
func applyBitratePacket(packet rtcp.Packet, last *uint32, target *atomic.Uint32) bool {
	p, ok := packet.(*rtcp.ApplicationDefined)
	if !ok || p.Name != "LRBR" || p.SubType != 0 || len(p.Data) != 8 {
		return false
	}
	seq := binary.BigEndian.Uint32(p.Data)
	b := binary.BigEndian.Uint32(p.Data[4:])
	if seq <= *last || b%winmedia.Mbps != 0 || b > winmedia.MaxBitrate {
		return false
	}
	*last = seq
	target.Store(b)
	return true
}
func (p *videoPreference) feedback(ctx context.Context, pc *webrtc.PeerConnection, rx *webrtc.RTPReceiver) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	p.status()
	for {
		if t := rx.Track(); t != nil && t.SSRC() != 0 {
			ssrc := uint32(t.SSRC())
			packets, version := p.packetBatch(ssrc)
			if pc.WriteRTCP(packets) == nil {
				p.mu.Lock()
				if p.load != nil && version == uint32(p.value.Load()>>32) {
					p.load.sent(ssrc, time.Now())
				}
				p.mu.Unlock()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-p.changed:
		case <-tick.C:
		}
	}
}
