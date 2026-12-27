package audio

import (
	"math/bits"
	"unsafe"
)

const (
	phaseRateLCM  uint64 = 14_112_000
	phaseScale    int64  = 1_000_000_000
	phaseDen      uint64 = phaseRateLCM * uint64(phaseScale)
	slewPerSecond        = 5_000_000 // milli-ppm
	fadeFrames           = 48
	ringFrames           = 4096
)

// A full step and rem*512 both fit uint64 for the selected rates. Only
// whole source frames accumulate over the lifetime of a stream.
type sampleClock struct {
	pos                      SourcePosition
	base                     uint64
	rate                     int64
	current, target, slewRem int64
}

func (c *sampleClock) advance(n uint64) {
	if c.current != c.target {
		// Slewing paths always advance one output at a time.
		c.slewRem += slewPerSecond
		delta := c.slewRem / c.rate
		c.slewRem %= c.rate
		c.current += max(-delta, min(delta, c.target-c.current))
	}
	step := c.base * uint64(phaseScale+c.current)
	if n == 1 {
		sum := c.pos.Rem + step
		c.pos.Frame += int64(sum / phaseDen)
		c.pos.Rem = sum % phaseDen
		return
	}
	// Batch constant-rate progress without overflowing a single product.
	hi, lo := bits.Mul64(n, step)
	lo, carry := bits.Add64(lo, c.pos.Rem, 0)
	frames, rem := bits.Div64(hi+carry, lo, phaseDen)
	c.pos.Frame += int64(frames)
	c.pos.Rem = rem
}

type resampleStream struct {
	cfg     ResampleConfig
	in, out int
	table   *sincTable
	linear  *LinearResampler
	clock   sampleClock

	// Mirrored interleaved frames, after layout conversion. Every FIR window
	// is contiguous, including at the wrap and across the initial left zeros.
	ring               []float32
	accepted           int64
	draining, bypassed bool
	fade               int
	stats              ResamplerStats
}

type SincResampler struct{ resampleStream }

var _ Resampler = (*SincResampler)(nil)

func validLayouts(cfg ResampleConfig) bool {
	return cfg.SrcLayout.Channels() > 0 && cfg.DstLayout.Channels() > 0 &&
		(cfg.SrcLayout == cfg.DstLayout || cfg.SrcLayout.Channels() <= 2 || cfg.DstLayout.Channels() <= 2)
}

func newResampleStream(cfg ResampleConfig) resampleStream {
	s := resampleStream{cfg: cfg, in: cfg.SrcLayout.Channels(), out: cfg.DstLayout.Channels()}
	s.clock = sampleClock{base: uint64(cfg.SrcRate) * (phaseRateLCM / uint64(cfg.DstRate)), rate: int64(cfg.DstRate)}
	s.ring = make([]float32, 2*ringFrames*s.out)
	return s
}

func NewSincResampler(cfg ResampleConfig) (*SincResampler, error) {
	key, ok := filterFor(cfg.SrcRate, cfg.DstRate)
	if !ok || !validLayouts(cfg) {
		return nil, errResampleFormat
	}
	table, err := sharedTables.get(key)
	if err != nil {
		return nil, err
	}
	stream := newResampleStream(cfg)
	stream.table = table
	return &SincResampler{stream}, nil
}

func (s *resampleStream) Position() SourcePosition { return s.clock.pos }
func (s *resampleStream) Stats() ResamplerStats    { return s.stats }

func (s *resampleStream) SetDriftPPM(ppm int) {
	ppm = max(-maxDriftPPM, min(maxDriftPPM, ppm))
	s.clock.target = int64(ppm) * 1000
	if s.linear != nil {
		s.linear.SetDriftPPM(ppm)
		s.clock.current = (s.linear.step - s.linear.srcRate) * 1000 / int64(s.cfg.SrcRate)
	}
}

func (s *resampleStream) DelayFrames() int {
	if s.linear != nil {
		// A large downsampling step may span more source than the
		// interpolation needs. Keep its committed edge within accepted
		// input too, so a device change can always restore that edge.
		step := s.clock.base * uint64(phaseScale+s.clock.current)
		advance := int((s.clock.pos.Rem + step) / phaseDen)
		if s.clock.pos.Rem != 0 {
			return max(1, advance-1)
		}
		return max(0, advance-1)
	}
	if s.cfg.SrcRate == s.cfg.DstRate && s.cfg.SrcLayout == s.cfg.DstLayout &&
		s.clock.current == 0 && s.clock.target == 0 && s.clock.pos.Rem == 0 && s.fade == 0 {
		return 0
	}
	return s.table.key.taps / 2
}

func (s *resampleStream) Reset() {
	clear(s.ring)
	if s.linear != nil {
		s.linear.Reset()
		s.linear.SetDriftPPM(0)
	}
	*s = resampleStream{
		cfg: s.cfg, in: s.in, out: s.out, ring: s.ring, table: s.table, linear: s.linear,
		clock: sampleClock{base: s.clock.base, rate: s.clock.rate},
	}
}

// RestoreResampler primes a replacement with the retained source frames
// [start, pos.Frame). The caller subsequently supplies the unwritten tail
// starting at pos.Frame, even when pos has a fractional part.
func RestoreResampler(r Resampler, pos SourcePosition, start int64, history []float32) error {
	var s *resampleStream
	switch v := r.(type) {
	case *SincResampler:
		if v == nil {
			return errResampleFormat
		}
		s = &v.resampleStream
	case *linearAdapter:
		if v == nil {
			return errResampleFormat
		}
		s = &v.resampleStream
	default:
		return errResampleFormat
	}
	if start < 0 || pos.Frame < start || pos.Rem >= phaseDen || len(history)%s.in != 0 ||
		pos.Frame-start != int64(len(history)/s.in) {
		return errResampleBuffers
	}
	s.Reset()
	if len(history) > maxTaps*s.in {
		history = history[len(history)-maxTaps*s.in:]
	}
	s.clock.pos = pos
	s.accepted = pos.Frame - int64(len(history)/s.in)
	s.accept(history)
	return nil
}

// accept writes bounded batches, preserving the last 192 frames even during
// bypass. Space after the newest sample is reserved for a terminal Flush.
func (s *resampleStream) accept(src []float32) {
	for len(src) != 0 {
		offset := int(s.accepted & (ringFrames - 1))
		n := min(len(src)/s.in, ringFrames-offset)
		i, j := offset*s.out, (offset+n)*s.out
		dst := s.ring[i:j]
		if s.cfg.SrcLayout == s.cfg.DstLayout {
			s.stats.input(src[:n*s.in], dst)
		} else {
			var clean [8]float32
			for f := range n {
				s.stats.input(src[f*s.in:(f+1)*s.in], clean[:s.in])
				convertFrame(clean[:s.in], dst[f*s.out:(f+1)*s.out], s.cfg.SrcLayout)
			}
		}
		copy(s.ring[ringFrames*s.out+i:], dst)
		src = src[n*s.in:]
		s.accepted += int64(n)
	}
}

func overlapping(src, dst []float32) bool {
	if len(src) == 0 || len(dst) == 0 {
		return false
	}
	a, b := uintptr(unsafe.Pointer(unsafe.SliceData(src))), uintptr(unsafe.Pointer(unsafe.SliceData(dst)))
	return a < b+uintptr(len(dst))*4 && b < a+uintptr(len(src))*4
}

func (s *resampleStream) Process(src, dst []float32) (ResampleResult, error) {
	return s.process(src, dst, nil, false)
}

func (s *resampleStream) ProcessWithPositions(src, dst []float32, edges []SourcePosition) (ResampleResult, error) {
	if len(edges) <= len(dst)/s.out {
		return ResampleResult{}, errResampleBuffers
	}
	return s.process(src, dst, edges, false)
}

func (s *resampleStream) Flush(dst []float32) (ResampleResult, error) {
	return s.process(nil, dst, nil, true)
}

func (s *resampleStream) process(src, dst []float32, edges []SourcePosition, flush bool) (ResampleResult, error) {
	var result ResampleResult
	if len(src)%s.in != 0 || len(dst)%s.out != 0 || overlapping(src, dst) {
		return result, errResampleBuffers
	}
	if s.draining && !flush {
		return result, ErrResamplerDrained
	}
	if flush && !s.draining {
		s.draining = true
		for i := range int64(maxTaps / 2) {
			j := int((s.accepted+i)&(ringFrames-1)) * s.out
			clear(s.ring[j : j+s.out])
			clear(s.ring[ringFrames*s.out+j : ringFrames*s.out+j+s.out])
		}
	}
	if edges != nil {
		edges[0] = s.clock.pos
	}
	for {
		if len(src) > 0 {
			room := ringFrames - 2*maxTaps - int(s.accepted-s.clock.pos.Frame)
			n := min(len(src)/s.in, room)
			s.accept(src[:n*s.in])
			result.AcceptedFrames += n
			src = src[n*s.in:]
		}
		for len(dst) > 0 {
			delay := s.DelayFrames()
			available := int(s.accepted - s.clock.pos.Frame)
			if flush {
				if available <= 0 {
					break
				}
			} else if available <= delay {
				if len(src) == 0 {
					result.NeedInputFrames = delay + 1 - available
				}
				break
			}
			n := 1
			if delay == 0 && s.linear == nil {
				n = min(available, len(dst)/s.out)
				i := int(s.clock.pos.Frame&(ringFrames-1)) * s.out
				copy(dst[:n*s.out], s.ring[i:i+n*s.out])
				s.bypassed = true
				if edges != nil {
					for j := range n {
						edges[result.ProducedFrames+j+1] = SourcePosition{Frame: s.clock.pos.Frame + int64(j) + 1}
					}
				}
				s.clock.advance(uint64(n))
			} else {
				s.sample(dst[:s.out])
				s.clock.advance(1)
				if edges != nil {
					edges[result.ProducedFrames+1] = s.clock.pos
				}
			}
			dst = dst[n*s.out:]
			result.ProducedFrames += n
		}
		if len(src) == 0 || len(dst) == 0 {
			break
		}
	}
	result.RetainFromFrame = max(0, s.clock.pos.Frame-maxTaps)
	return result, nil
}

func (s *resampleStream) sample(dst []float32) {
	pos := s.clock.pos
	i := int(pos.Frame&(ringFrames-1)) * s.out
	if s.linear != nil {
		if pos.Rem == 0 {
			copy(dst, s.ring[i:i+s.out])
		} else {
			s.linear.interpolate(dst, s.ring[i:], s.ring[i+s.out:], float32(float64(pos.Rem)/float64(phaseDen)))
		}
	} else {
		taps := s.table.key.taps
		start := int((pos.Frame-int64(taps/2)+1)&(ringFrames-1)) * s.out
		q := pos.Rem * sincPhases
		p, a := int(q/phaseDen), float64(q%phaseDen)/float64(phaseDen)
		rows := s.table.coeff[p*taps : (p+2)*taps]
		filterFrame(dst, s.ring[start:start+taps*s.out], rows[:taps], rows[taps:], a)
		if s.bypassed {
			s.fade, s.bypassed = fadeFrames, false
		}
		if s.fade > 0 {
			// Both sides of the fade represent the very same source instant.
			fraction := float64(pos.Rem) / float64(phaseDen)
			blend := float64(fadeFrames+1-s.fade) / fadeFrames
			for ch, filtered := range dst {
				x, y := float64(s.ring[i+ch]), float64(s.ring[i+s.out+ch])
				direct := x + fraction*(y-x)
				dst[ch] = float32(direct + blend*(float64(filtered)-direct))
			}
			s.fade--
		}
	}
	for ch, x := range dst {
		dst[ch] = s.stats.clean(x)
		if dst[ch] > 1 || dst[ch] < -1 {
			s.stats.FilterPeaks++
		}
	}
}

// Adjacent rows share one traversal of the window. Keep the two stereo
// accumulators together so coefficients need only be loaded once per tap.
func filterFrame(dst, src, row, next []float32, a float64) {
	if len(dst) == 2 && a != 0 {
		var l, r, ln, rn float64
		for j, h := range row {
			x, y := float64(src[2*j]), float64(src[2*j+1])
			l += x * float64(h)
			r += y * float64(h)
			ln += x * float64(next[j])
			rn += y * float64(next[j])
		}
		dst[0], dst[1] = float32(l+a*(ln-l)), float32(r+a*(rn-r))
		return
	}
	for ch := range dst {
		var sum, sumNext float64
		if a == 0 {
			for j, h := range row {
				sum += float64(src[j*len(dst)+ch]) * float64(h)
			}
		} else {
			for j, h := range row {
				x := float64(src[j*len(dst)+ch])
				sum += x * float64(h)
				sumNext += x * float64(next[j])
			}
		}
		dst[ch] = float32(sum + a*(sumNext-sum))
	}
}
