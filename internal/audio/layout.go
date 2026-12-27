package audio

import (
	"errors"
	"math"
	"math/bits"
)

// ChannelLayout fixes both speaker identity and interleaving order. Windows
// stores channels in ascending speaker bit order.
type ChannelLayout uint8

const (
	Unknown ChannelLayout = iota
	Mono
	StereoFLFR
	Surround51Back
	Surround51Side
	Surround71
)

func (l ChannelLayout) Channels() int {
	switch l {
	case Mono:
		return 1
	case StereoFLFR:
		return 2
	case Surround51Back, Surround51Side:
		return 6
	case Surround71:
		return 8
	}
	return 0
}

var errLayout = errors.New("audio: unsupported or inconsistent speaker layout")

func NormalizeLayout(channels int, mask uint32, extensible bool) (ChannelLayout, error) {
	if !extensible {
		switch channels {
		case 1:
			return Mono, nil
		case 2:
			return StereoFLFR, nil
		}
		return Unknown, errLayout
	}
	if bits.OnesCount32(mask) != channels {
		return Unknown, errLayout
	}
	switch mask {
	case 0x4: // FC
		return Mono, nil
	case 0x3: // FL FR
		return StereoFLFR, nil
	case 0x3f: // FL FR FC LFE BL BR
		return Surround51Back, nil
	case 0x60f: // FL FR FC LFE SL SR
		return Surround51Side, nil
	case 0x63f: // FL FR FC LFE BL BR SL SR
		return Surround71, nil
	}
	return Unknown, errLayout
}

// ResamplerStats counts samples, before any device or codec clipping.
type ResamplerStats struct {
	NonFinite, InputOverload, FilterPeaks uint64
}

func (s *ResamplerStats) clean(x float32) float32 {
	if math.Float32bits(x)&0x7fffffff >= 0x7f800000 {
		s.NonFinite++
		return 0
	}
	return x
}

func (s *ResamplerStats) input(src, dst []float32) {
	for i, x := range src {
		x = s.clean(x)
		if x > 1 || x < -1 {
			s.InputOverload++
		}
		dst[i] = x
	}
}

// convertFrame receives one sanitized frame in a known layout. Both supported
// 5.1 masks put the single surround pair at 4,5. 7.1 adds the side pair at 6,7.
func convertFrame(src, dst []float32, layout ChannelLayout) {
	l, r := float64(src[0]), float64(src[0])
	if layout != Mono {
		r = float64(src[1])
	}
	if layout == Surround51Back || layout == Surround51Side || layout == Surround71 {
		const w = .70710678
		ls, rs := float64(src[2])+float64(src[4]), float64(src[2])+float64(src[5])
		divisor := 1 + 2*w
		if layout == Surround71 {
			ls += float64(src[6])
			rs += float64(src[7])
			divisor += w
		}
		l, r = (l+w*ls)/divisor, (r+w*rs)/divisor
	}
	if len(dst) == 1 {
		dst[0] = float32(.5 * (l + r))
		return
	}
	dst[0], dst[1] = float32(l), float32(r)
	clear(dst[2:])
}
