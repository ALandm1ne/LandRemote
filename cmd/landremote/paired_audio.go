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

// The render thread lives across epochs. Only the current verified reader can push.
type pairedPlayout struct {
	output    *outputWorker
	mu        sync.Mutex
	jitter    *audio.JitterBuffer
	decoder   *audio.Decoder
	sink      *winaudio.RenderSink
	muted     *atomic.Bool
	volume    *atomic.Uint32
	plcStreak int
	wasSilent bool
	previous  audio.JitterStats
}

func (p *pairedPlayout) open(ctx context.Context, render renderAudio, logLine func(string)) {
	decoder, err := audio.NewDecoder()
	if err != nil {
		logLine("audio: decoder unavailable")
		return
	}
	p.decoder = decoder
	p.wasSilent = true
	if render == nil {
		render = winaudio.OpenRenderSink
	}
	sink, err := render(ctx, audioEndpointLog(logLine), p.pull)
	if err != nil {
		logLine("audio: render unavailable " + winaudio.OutputDiagnostic(err))
		return
	}
	p.mu.Lock()
	p.sink = sink
	if sink != nil {
		sink.SetMuted(p.muted.Load())
	}
	p.mu.Unlock()
}

func (p *pairedPlayout) toggle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		old := p.muted.Load()
		if p.muted.CompareAndSwap(old, !old) {
			if p.sink != nil {
				p.sink.SetMuted(!old)
			}
			return !old
		}
	}
}

func (p *pairedPlayout) pull(dst []float32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	muted := p.muted.Load()
	if p.sink != nil {
		p.sink.SetMuted(muted)
	}
	clear(dst)
	if p.output != nil && !p.output.ready.Load() {
		return false
	}
	payload, action := p.jitter.Pop()
	var n int
	var err error
	switch action {
	case audio.PopSilence:
		p.plcStreak = 0
		p.wasSilent = true
		return false
	case audio.PopDecode:
		p.plcStreak = 0
		n, err = p.decoder.Decode(payload, dst)
	case audio.PopFEC:
		p.plcStreak = 0
		n, err = p.decoder.DecodeFEC(payload, dst)
	case audio.PopPLC:
		if p.wasSilent {
			p.plcStreak = 0
			return false
		}
		n, err = p.decoder.DecodePLC(dst)
	}
	if muted || err != nil {
		clear(dst)
		if muted {
			p.wasSilent = true
		}
		return false
	}
	if n == 0 {
		return false
	}
	frame := dst[:n*audio.Channels]
	if action == audio.PopPLC {
		gains := [...]float32{1, .85, .40, .10, 0}
		p.plcStreak++
		applyStereoRamp(frame, gains[p.plcStreak-1], gains[p.plcStreak])
		p.wasSilent = p.plcStreak == len(gains)-1
	} else {
		silent := audio.IsSilent(frame)
		if p.wasSilent && !silent {
			const fadeFrames = audio.SampleRate * 3 / 1000
			applyStereoRamp(frame[:min(n, fadeFrames)*audio.Channels], 0, 1)
		}
		p.wasSilent = silent
	}
	if p.volume != nil {
		volume := p.volume.Load()
		if volume == 0 {
			clear(dst)
			return false
		}
		if volume < 100 {
			gain := float32(volume) / 100
			for i := range frame {
				frame[i] *= gain
			}
		}
	}
	return true
}
func (p *pairedPlayout) SetVolume(volume int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.volume == nil {
		p.volume = new(atomic.Uint32)
	}
	p.volume.Store(uint32(max(0, min(100, volume))))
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

func (p *pairedPlayout) resetEpoch() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.previous = p.stats()
	p.jitter.Reset()
	p.plcStreak = 0
	p.wasSilent = true
	if p.decoder != nil {
		p.decoder.Reset()
	}
}

func (p *pairedPlayout) receive(ctx context.Context, incoming <-chan *webrtc.TrackRemote) {
	select {
	case <-ctx.Done():
		return
	case track := <-incoming:
		for ctx.Err() == nil {
			pkt, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			p.jitter.Push(audio.Packet{Seq: pkt.SequenceNumber, Timestamp: pkt.Timestamp, Payload: pkt.Payload})
		}
	}
}
