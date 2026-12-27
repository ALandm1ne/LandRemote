package audio

import "errors"

type ResampleConfig struct {
	SrcRate, DstRate     int
	SrcLayout, DstLayout ChannelLayout
}

// SourcePosition is the next source time, Frame + Rem/phaseDen.
type SourcePosition struct {
	Frame int64
	Rem   uint64
}

type ResampleResult struct {
	AcceptedFrames, ProducedFrames, NeedInputFrames int
	RetainFromFrame                                 int64
}

var (
	ErrResamplerDrained = errors.New("audio: reset required after flush")
	errResampleFormat   = errors.New("audio: unsupported rate or layout conversion")
	errResampleBuffers  = errors.New("audio: incomplete, overlapping or undersized resampler buffers")
)

// Resampler converts interleaved PCM on a single owner thread. dst's length
// is the writable space. ProcessWithPositions needs one additional boundary
// beyond that many output frames. All frame counts are per channel.
type Resampler interface {
	SetDriftPPM(ppm int)
	Process(src, dst []float32) (ResampleResult, error)
	ProcessWithPositions(src, dst []float32, edges []SourcePosition) (ResampleResult, error)
	Flush(dst []float32) (ResampleResult, error)
	Reset()
	DelayFrames() int
	Position() SourcePosition
}

// NewResampler selects a calibrated filter where available. Only the legacy
// device rates below retain linear interpolation, without a quality guarantee.
func NewResampler(cfg ResampleConfig) (Resampler, error) {
	if _, ok := filterFor(cfg.SrcRate, cfg.DstRate); ok {
		r, err := NewSincResampler(cfg)
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	if !validLayouts(cfg) || cfg.SrcRate != SampleRate && cfg.DstRate != SampleRate {
		return nil, errResampleFormat
	}
	deviceRate := cfg.DstRate
	if deviceRate == SampleRate {
		deviceRate = cfg.SrcRate
	}
	switch deviceRate {
	case 8000, 16000, 22050, 24000, 32000, 88200, 176400:
		stream := newResampleStream(cfg)
		stream.linear = NewLinearResampler(cfg.SrcRate, stream.in, cfg.DstRate, stream.out)
		return &linearAdapter{stream}, nil
	}
	return nil, errResampleFormat
}

// The adapter reuses the legacy ratio and interpolation kernel. The shared
// stream owns buffering and phase so even a partial write has exact edges.
type linearAdapter struct{ resampleStream }

var _ Resampler = (*linearAdapter)(nil)

// LinearResampler accepts complete interleaved source frames. phase measures
// the next output position from the previous source frame in 1/dstRate units.
// Both rates are scaled by a million for fractional drift correction.
type LinearResampler struct {
	srcRate, dstRate, step   int64
	srcChannels, dstChannels int
	previous, current        []float32
	phase                    int64
	started                  bool
}

func NewLinearResampler(srcRate, srcChannels, dstRate, dstChannels int) *LinearResampler {
	if srcRate <= 0 || dstRate <= 0 || srcChannels <= 0 || dstChannels <= 0 {
		panic("audio: invalid PCM format")
	}
	return &LinearResampler{
		srcRate: int64(srcRate) * 1_000_000, dstRate: int64(dstRate) * 1_000_000,
		step:        int64(srcRate) * 1_000_000,
		srcChannels: srcChannels, dstChannels: dstChannels,
		previous: make([]float32, dstChannels), current: make([]float32, dstChannels),
	}
}

// SetDriftPPM changes the source increment without resetting interpolation
// history. Call on the Process thread. Zero restores the negotiated ratio.
func (r *LinearResampler) SetDriftPPM(ppm int) {
	ppm = max(-maxDriftPPM, min(maxDriftPPM, ppm))
	r.step = r.srcRate + (r.srcRate/1_000_000)*int64(ppm)
}

func (r *LinearResampler) Reset() {
	r.started = false
	r.phase = 0
	clear(r.previous)
	clear(r.current)
}

func remix(src, dst []float32) {
	if len(src) == len(dst) {
		copy(dst, src)
		return
	}
	clear(dst)
	left := src[0]
	right := left
	if len(src) >= 2 {
		right = src[1]
	}
	if len(dst) == 2 && len(src) >= 6 {
		center := src[2] * 0.7071
		left = min(1, max(-1, left+center))
		right = min(1, max(-1, right+center))
	}
	if len(dst) == 1 {
		dst[0] = (left + right) * 0.5
		return
	}
	copy(dst, src)
	dst[0], dst[1] = left, right
}

func (r *LinearResampler) interpolate(dst, previous, current []float32, fraction float32) {
	for ch := range r.dstChannels {
		dst[ch] = previous[ch] + fraction*(current[ch]-previous[ch])
	}
}

// Process reuses dst's capacity. src and dst must not overlap.
func (r *LinearResampler) Process(src, dst []float32) []float32 {
	dst = dst[:0]
	if len(src)%r.srcChannels != 0 {
		panic("audio: incomplete interleaved source frame")
	}
	if !r.started && r.step == r.dstRate && r.srcChannels == r.dstChannels {
		return append(dst, src...)
	}
	for len(src) > 0 {
		remix(src[:r.srcChannels], r.current)
		src = src[r.srcChannels:]
		if !r.started {
			dst = append(dst, r.current...)
			r.phase = r.step
			r.started = true
		} else {
			for r.phase <= r.dstRate {
				if r.phase == r.dstRate {
					dst = append(dst, r.current...)
				} else {
					fraction := float32(float64(r.phase) / float64(r.dstRate))
					i := len(dst)
					dst = append(dst, r.current...)
					r.interpolate(dst[i:], r.previous, r.current, fraction)
				}
				r.phase += r.step
			}
			r.phase -= r.dstRate
		}
		r.previous, r.current = r.current, r.previous
	}
	return dst
}

// FrameAccumulator's zero value is ready for use. Frames are borrowed only
// for the duration of the callback.
type FrameAccumulator struct {
	frame [FrameFloats]float32
	size  int // interleaved floats; zero selects the default 20 ms frame
	used  int
}

// NewFrameAccumulator selects a frame size in 48 kHz samples per channel.
func NewFrameAccumulator(samplesPerChannel int) (*FrameAccumulator, error) {
	switch samplesPerChannel {
	case FrameSamples, 480, 160:
		return &FrameAccumulator{size: samplesPerChannel * Channels}, nil
	default:
		return nil, errors.New("audio: unsupported frame size")
	}
}

func (a *FrameAccumulator) buffer() []float32 {
	if a.size == 0 {
		return a.frame[:]
	}
	return a.frame[:a.size:a.size]
}

func (a *FrameAccumulator) Reset() {
	clear(a.frame[:])
	a.used = 0
}

func (a *FrameAccumulator) PendingFrames() int { return a.used / Channels }

// PadSilence completes the current frame with zeros. If the buffer is empty,
// it emits one whole silent frame for the idle playout clock.
func (a *FrameAccumulator) PadSilence(onFrame func([]float32) error) error {
	frame := a.buffer()
	clear(frame[a.used:])
	a.used = 0
	return onFrame(frame)
}

func (a *FrameAccumulator) Push(pcm []float32, onFrame func([]float32) error) error {
	frame := a.buffer()
	for len(pcm) > 0 {
		n := copy(frame[a.used:], pcm)
		a.used += n
		pcm = pcm[n:]
		if a.used == len(frame) {
			a.used = 0
			if err := onFrame(frame); err != nil {
				return err
			}
		}
	}
	return nil
}

func IsSilent(pcm []float32) bool {
	for _, s := range pcm {
		if !(s >= -1e-6 && s <= 1e-6) {
			return false
		}
	}
	return true
}

// IsExactSilence preserves subnormal values and single-LSB PCM on production
// paths. IsSilent remains the legacy threshold-based level check.
func IsExactSilence(pcm []float32) bool {
	for _, x := range pcm {
		if x != 0 {
			return false
		}
	}
	return true
}
