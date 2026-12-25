// Package audio implements LandRemote's interleaved stereo PCM and Opus playout pipeline.
package audio

import (
	"errors"
	"sync"
	"time"

	"github.com/thesyncim/gopus"
)

const (
	SampleRate     = 48000
	Channels       = 2
	FrameDuration  = 20 * time.Millisecond
	FrameSamples   = 960 // per channel
	FrameFloats    = FrameSamples * Channels
	DefaultBitrate = 128000
	MinBitrate     = 32000
	MaxBitrate     = 510000
	MaxPacketBytes = 1500
	OpusClockRate  = 48000
)

type Encoder struct {
	mu    sync.Mutex
	codec *gopus.Encoder
}

// NewEncoder uses DefaultBitrate when bitrate is zero.
func NewEncoder(bitrate int) (*Encoder, error) {
	if bitrate == 0 {
		bitrate = DefaultBitrate
	}
	e, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: SampleRate, Channels: Channels, Application: gopus.ApplicationAudio})
	if err != nil {
		return nil, err
	}
	if err := e.SetBitrate(bitrate); err != nil {
		return nil, err
	}
	e.SetVBR(true)
	if err := e.SetBandwidth(gopus.BandwidthFullband); err != nil {
		return nil, err
	}
	e.SetFEC(true)
	if err := e.SetPacketLoss(5); err != nil {
		return nil, err
	}
	return &Encoder{codec: e}, nil
}

func (e *Encoder) Encode(pcm []float32, dst []byte) (int, error) {
	if len(pcm) != FrameFloats {
		return 0, errors.New("audio: expected one 20 ms stereo PCM frame")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.codec.Encode(pcm, dst[:min(len(dst), MaxPacketBytes)])
}

func (e *Encoder) Bitrate() int { e.mu.Lock(); defer e.mu.Unlock(); return e.codec.Bitrate() }
func (e *Encoder) Reset()       { e.mu.Lock(); defer e.mu.Unlock(); e.codec.Reset() }

func (e *Encoder) SetBitrate(bps int) error {
	if bps < MinBitrate || bps > MaxBitrate {
		return errors.New("audio: bitrate must be 32000..510000 bps")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.codec.SetBitrate(bps)
}

type Decoder struct {
	codec *gopus.Decoder
	clip  [Channels]float32
}

func NewDecoder() (*Decoder, error) {
	d, err := gopus.NewDecoder(gopus.DefaultDecoderConfig(SampleRate, Channels))
	if err != nil {
		return nil, err
	}
	return &Decoder{codec: d}, nil
}

// Decode returns samples per channel. The caller provides room for one frame.
func (d *Decoder) Decode(packet []byte, dst []float32) (int, error) {
	return d.decode(packet, dst, false)
}

func (d *Decoder) DecodePLC(dst []float32) (int, error) { return d.decode(nil, dst, false) }

func (d *Decoder) DecodeFEC(nextPacket []byte, dst []float32) (int, error) {
	if !gopus.PacketHasLBRR(nextPacket) {
		return d.DecodePLC(dst)
	}
	return d.decode(nextPacket, dst, true)
}

func (d *Decoder) decode(packet []byte, dst []float32, fec bool) (int, error) {
	if len(dst) < FrameFloats {
		return 0, gopus.ErrBufferTooSmall
	}
	n, err := d.codec.DecodeWithFEC(packet, dst[:FrameFloats], fec)
	if err == nil {
		gopus.PCMSoftClip(dst[:n*Channels], Channels, d.clip[:])
	}
	return n, err
}

func (d *Decoder) Reset() {
	d.codec.Reset()
	clear(d.clip[:])
}
