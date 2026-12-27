package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"
	"landremote/internal/audio"
	"landremote/internal/winaudio"
)

type captureAudio func(context.Context, winaudio.LogFunc, func([]float32, bool) error) error
type renderAudio func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error)

// At path verification the remote SDP has configured the receivers, even
// when the sender is silent and OnTrack has not delivered a packet yet.
func pairedAudioAvailable(pc *webrtc.PeerConnection) bool {
	if pc != nil {
		for _, rx := range pc.GetReceivers() {
			if track := rx.Track(); track != nil && track.Kind() == webrtc.RTPCodecTypeAudio {
				return true
			}
		}
	}
	return false
}

// Accept only lifecycle events, numeric formats and sanitized WASAPI diagnostics.
func audioEndpointLog(logLine func(string)) winaudio.LogFunc {
	return func(format string, args ...any) {
		switch format {
		case "audio %s: opened (%d Hz, %d ch)":
			if len(args) == 3 {
				rate, okRate := args[1].(int)
				channels, okChannels := args[2].(int)
				if okRate && okChannels {
					logLine(fmt.Sprintf("audio: endpoint opened (%d Hz, %d ch)", rate, channels))
				}
			}
		case "audio render: retrying (%v)", "audio render: default unavailable (%v)":
			if len(args) == 1 {
				if err, ok := args[0].(error); ok {
					event := "retry"
					if format == "audio render: default unavailable (%v)" {
						event = "default unavailable"
					}
					logLine("audio: render " + event + " " + winaudio.OutputDiagnostic(err))
				}
			}
		case "audio %s: default device unavailable or changed; reopening":
			logLine("audio: endpoint unavailable; reopening")
		}
	}
}

func sendEpochAudio(ctx context.Context, track *audioTrack, capture captureAudio, audioBitrateBps *atomic.Uint32, logLine func(string)) {
	encoder, err := audio.NewEncoder(audio.DefaultBitrate)
	if err != nil {
		logLine("audio: encoder unavailable")
		return
	}
	if capture == nil {
		capture = winaudio.RunLoopbackCapture
	}
	var packet [audio.MaxPacketBytes]byte
	var silentFrames uint64
	err = capture(ctx, audioEndpointLog(logLine), func(pcm []float32, silent bool) error {
		if audioBitrateBps != nil {
			bps := int(audioBitrateBps.Load())
			if bps >= audio.MinBitrate && bps <= audio.MaxBitrate && bps != encoder.Bitrate() {
				if err := encoder.SetBitrate(bps); err != nil {
					return err
				}
			}
		}
		if silent {
			silentFrames++
			if silentFrames > 5 {
				track.advanceSilence(audio.FrameSamples)
				return nil
			}
		} else {
			silentFrames = 0
		}
		n, err := encoder.Encode(pcm, packet[:])
		if err != nil {
			return err
		}
		return track.write(packet[:n], audio.FrameSamples)
	})
	if err != nil && ctx.Err() == nil {
		logLine("audio: capture or encode stopped")
	}
}

// The render thread lives across epochs. mu protects the codec, jitter lifecycle
// and content boundary. It is never held across an RTP read or a native call.
type pairedPlayout struct {
	control     *audioControl
	output      *outputWorker
	sink        *winaudio.RenderSink
	diagnostics *audioDiagnostics

	mu        sync.Mutex
	jitter    *audio.JitterBuffer
	decoder   *audio.Decoder
	epoch     uint64
	boundary  atomic.Uint64
	plcStreak int
	wasSilent bool
	routeFade bool
	previous  audio.JitterStats
}

func (p *pairedPlayout) open(ctx context.Context, render renderAudio, logLine func(string)) {
	c := p.control
	decoder, err := audio.NewDecoder()
	for retry := 0; err != nil && retry < 2 && ctx.Err() == nil; retry++ {
		decoder, err = audio.NewDecoder()
	}
	if err != nil {
		c.mu.Lock()
		c.state = winaudio.PlaybackDecoderUnavailable
		c.mu.Unlock()
		logLine("audio: decoder unavailable")
		return
	}
	p.decoder, p.wasSilent = decoder, true
	if render != nil {
		// A deterministic test clock may drive pull itself and return nil, nil.
		c.setSession(true)
		p.sink, err = render(ctx, audioEndpointLog(logLine), p.pull)
		c.mu.Lock()
		c.state = winaudio.PlaybackInjected
		if err == nil && p.sink != nil {
			p.sink.SetMuted(c.current.Load().Muted)
		}
	} else {
		var onEvent func(winaudio.RenderEvent)
		if p.diagnostics != nil {
			go p.diagnostics.collect(ctx)
			onEvent = p.diagnostics.enqueue
		}
		// Only argument validation and control-block allocation are synchronous.
		// Serializing attachment prevents a fence from missing a newborn sink.
		c.mu.Lock()
		c.state = winaudio.PlaybackStarting
		a := c.current.Load()
		p.sink, err = winaudio.OpenRoutedRenderSink(ctx, winaudio.RoutedRenderOptions{
			Initial:       winaudio.RouteIntent{Seq: a.RouteSeq, DeviceID: a.RequestedID},
			Authorization: c.current.Load,
			PullFrame:     p.pullFrame,
			Reprime:       p.reprime,
			SetMuted:      c.setMuted,
			OnEvent:       onEvent,
		})
		if err == nil {
			c.state = winaudio.PlaybackManaged
			go watchAudioSession(ctx, c)
		}
	}
	c.sink = p.sink
	if err != nil {
		c.state = winaudio.PlaybackBackendFailed
	}
	c.mu.Unlock()
	if err != nil {
		logLine("audio: render unavailable " + winaudio.OutputDiagnostic(err))
	}
}

func (p *pairedPlayout) pull(dst []float32) bool {
	return p.pullFrame(dst, p.control.current.Load()).HavePCM
}

func (p *pairedPlayout) pullFrame(dst []float32, a *winaudio.PlaybackAuthorization) winaudio.PulledFrame {
	clear(dst)
	frame := winaudio.PulledFrame{}
	if a == nil || !a.MediaAllowed || !a.SessionAllowed || !a.PreferenceVerified || a.Closing {
		return frame
	}
	p.mu.Lock()
	if p.control.current.Load() == a && a.MediaEpoch == p.epoch && p.decoder != nil {
		frame.Identity = winaudio.FrameIdentity{Revision: a.Revision, Barrier: a.Barrier, MediaEpoch: a.MediaEpoch, RouteSeq: a.RouteSeq}
		frame.Kind, frame.HavePCM = p.decodeLocked(dst, a)
	}
	p.mu.Unlock()
	if p.control.current.Load() != a {
		clear(dst)
		return winaudio.PulledFrame{}
	}
	return frame
}

func (p *pairedPlayout) decodeLocked(dst []float32, a *winaudio.PlaybackAuthorization) (winaudio.FrameKind, bool) {
	payload, action := p.jitter.Pop()
	var n int
	var err error
	var kind winaudio.FrameKind
	switch action {
	case audio.PopSilence:
		p.plcStreak = 0
		p.wasSilent = true
		return winaudio.FrameSilence, false
	case audio.PopDecode:
		p.plcStreak = 0
		kind = winaudio.FrameDecoded
		n, err = p.decoder.Decode(payload, dst)
	case audio.PopFEC:
		p.plcStreak = 0
		kind = winaudio.FrameFEC
		n, err = p.decoder.DecodeFEC(payload, dst)
	case audio.PopPLC:
		if p.wasSilent {
			p.plcStreak = 0
			return winaudio.FrameSilence, false
		}
		kind = winaudio.FramePLC
		n, err = p.decoder.DecodePLC(dst)
	}
	if a.Muted || a.Volume == 0 || err != nil || n == 0 {
		clear(dst)
		p.wasSilent = true
		return winaudio.FrameSilence, false
	}
	frame := dst[:n*audio.Channels]
	if action == audio.PopPLC {
		gains := [...]float32{1, .85, .40, .10, 0}
		p.plcStreak++
		applyStereoRamp(frame, gains[p.plcStreak-1], gains[p.plcStreak])
		p.wasSilent = p.plcStreak == len(gains)-1
	} else {
		silent := audio.IsSilent(frame)
		if p.wasSilent && !silent && !p.routeFade {
			const fadeFrames = audio.SampleRate * 3 / 1000
			applyStereoRamp(frame[:min(n, fadeFrames)*audio.Channels], 0, 1)
		}
		if !silent {
			p.routeFade = false // the renderer owns the first 5 ms after recovery
		}
		p.wasSilent = silent
	}
	if a.Volume < 100 {
		gain := float32(a.Volume) / 100
		for i := range frame {
			frame[i] *= gain
		}
	}
	return kind, true
}

func (p *pairedPlayout) SetJitterMode(mode string) {
	if cfg, ok := audio.JitterPolicyConfig(mode); ok && p.jitter != nil {
		p.jitter.SetConfig(cfg)
	}
}
func (p *pairedPlayout) liveStats() (targetMs int, plcFrames, fecFrames uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jitter == nil {
		return
	}
	s := p.jitter.Snapshot()
	return s.CurrentTargetFrames * 20, p.previous.PLCFrames + s.PLCFrames, p.previous.FECFrames + s.FECFrames
}

func applyStereoRamp(pcm []float32, start, end float32) {
	frames := len(pcm) / audio.Channels
	for i := range frames {
		gain := start + (end-start)*float32(i)/float32(max(1, frames-1))
		pcm[2*i] *= gain
		pcm[2*i+1] *= gain
	}
}

func (p *pairedPlayout) stats() audio.JitterStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statsLocked()
}

func (p *pairedPlayout) statsLocked() audio.JitterStats {
	s := p.jitter.Stats()
	s.PacketsReceived += p.previous.PacketsReceived
	s.PacketsPlayed += p.previous.PacketsPlayed
	s.FECFrames += p.previous.FECFrames
	s.PLCFrames += p.previous.PLCFrames
	s.SilenceFrames += p.previous.SilenceFrames
	s.DroppedLate += p.previous.DroppedLate
	s.DroppedDuplicate += p.previous.DroppedDuplicate
	s.DroppedOverrun += p.previous.DroppedOverrun
	return s
}

func (p *pairedPlayout) resetHistoryLocked() {
	p.boundary.Add(1)
	p.plcStreak = 0
	p.wasSilent = true
	if p.decoder != nil {
		p.decoder.Reset()
	}
}

func (p *pairedPlayout) reprime(epoch, barrier uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.control.current.Load()
	if a.MediaEpoch != epoch || a.Barrier != barrier {
		return false
	}
	p.jitter.Reprime()
	p.resetHistoryLocked()
	p.routeFade = true
	return true
}

func (p *pairedPlayout) resetEpochLocked() {
	p.previous = p.statsLocked()
	p.jitter.Reset()
	p.resetHistoryLocked()
	p.epoch = 0
}

func (p *pairedPlayout) close() {
	p.control.close()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != 0 {
		p.resetEpochLocked()
	}
}

// Each connection attempt reserves a unique token, even if its replacement
// negotiates video only. Actual permission waits for verified Opus OnTrack.
func (p *pairedPlayout) beginEpoch(epoch uint64) mediaReadToken {
	if p.jitter == nil {
		return mediaReadToken{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.control.reserveEpoch(epoch) {
		return mediaReadToken{}
	}
	if p.epoch != 0 {
		p.resetEpochLocked()
	}
	p.epoch = epoch
	return mediaReadToken{epoch}
}

func (p *pairedPlayout) revoke(token mediaReadToken) {
	if !p.control.authorize(token, false) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch == token.Epoch {
		p.resetEpochLocked()
	}
}

func (p *pairedPlayout) push(ctx context.Context, token mediaReadToken, boundary uint64, packet audio.Packet) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.control.current.Load()
	if ctx.Err() != nil || p.epoch != token.Epoch || a.MediaEpoch != token.Epoch || !a.MediaAllowed {
		return false
	}
	if boundary == p.boundary.Load() {
		p.jitter.Push(packet)
	}
	return true
}

func (p *pairedPlayout) receive(ctx context.Context, token mediaReadToken, incoming <-chan *webrtc.TrackRemote) {
	defer p.revoke(token)
	select {
	case <-ctx.Done():
		return
	case track := <-incoming:
		if ctx.Err() != nil || !p.control.authorize(token, true) {
			return
		}
		for ctx.Err() == nil {
			boundary := p.boundary.Load()
			pkt, _, err := track.ReadRTP()
			if err != nil || ctx.Err() != nil {
				return
			}
			if !p.push(ctx, token, boundary, audio.Packet{Seq: pkt.SequenceNumber, Timestamp: pkt.Timestamp, Payload: pkt.Payload}) {
				return
			}
		}
	}
}
