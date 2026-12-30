package winmedia

import (
	"bytes"
	"errors"
	"math/bits"
)

// HEVCStreamLimits must be supplied from the negotiated format.
// ChromaFormatIDC is 3 for 4:4:4 and 1 for 4:2:0.
type HEVCStreamLimits struct {
	MaxWidth, MaxHeight, MaxAU uint32
	ChromaFormatIDC            uint8
}

type HEVCStreamInfo struct {
	CodedWidth, CodedHeight      uint32
	VisibleWidth, VisibleHeight  uint32
	ChromaFormatIDC              uint8
	BitDepthLuma, BitDepthChroma uint8
	StrictIDR                    bool
}

// HEVCRestartInspector tracks just one verified parameter-set chain in a
// video generation. It retains no AU data. Reset at every recovery boundary,
// including a restart with the same negotiated limits.
type HEVCRestartInspector struct {
	limits     HEVCStreamLimits
	info       HEVCStreamInfo
	pps        uint32
	extra      uint32
	outputFlag bool
}

func (i *HEVCRestartInspector) Reset() { *i = HEVCRestartInspector{} }

var (
	errHEVCAU   = errors.New("invalid or unsupported HEVC access unit")
	errHEVCSets = errors.New("invalid HEVC parameter sets or stream limits")
)

// Validate emulation prevention across the NAL but store only a bounded
// syntax prefix. A large slice need not be copied just to read its PPS ID.
type hevcBits struct {
	data     [64]byte
	pos, end int
	bad      bool
}

func hevcHeader(payload []byte) (r hevcBits) {
	payload = bytes.TrimRight(payload, "\x00")
	n, zeros := 0, 0
	for j, b := range payload {
		if zeros == 2 && b <= 3 {
			if b != 3 || j+1 >= len(payload) || payload[j+1] > 3 {
				r.bad = true
				return
			}
			zeros = 0
			continue
		}
		if n < len(r.data) {
			r.data[n] = b
		}
		n++
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	if n == 0 {
		r.bad = true
	} else if n <= len(r.data) {
		// Exclude the stop bit so a truncated field can't consume it.
		r.end = n*8 - bits.TrailingZeros8(r.data[n-1]) - 1
	} else {
		r.end = len(r.data) * 8
	}
	return
}

func (r *hevcBits) read(n int) uint32 {
	if r.bad || n < 0 || n > 32 || n > r.end-r.pos {
		r.bad = true
		return 0
	}
	var v uint32
	for range n {
		v = v<<1 | uint32(r.data[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *hevcBits) ue(limit uint32) uint32 {
	zeros := 0
	for r.read(1) == 0 {
		if r.bad || zeros == 31 {
			r.bad = true
			return 0
		}
		zeros++
	}
	value := (uint32(1) << zeros) - 1 + r.read(zeros)
	if r.bad || value > limit {
		r.bad = true
		return 0
	}
	return value
}

// Only the sender's single temporal layer is supported. In this subset
// profile_tier_level(1, 0) occupies exactly 96 bits.
func (r *hevcBits) profileTierLevel(hdr bool) {
	profile := r.read(8)
	r.read(32) // compatibility flags
	source := r.read(2)
	r.read(32)
	r.read(14)
	level := r.read(8)
	if hdr && (profile != 2 || source != 2 || level != 153) {
		r.bad = true // Progressive Main 10, Main Tier, level 5.1
	}
}

func (r *hevcBits) ordering(hdr bool) {
	r.read(1) // *_sub_layer_ordering_info_present_flag
	if n := r.ue(15); hdr && n > 5 {
		r.bad = true
	} // max_dec_pic_buffering_minus1
	r.ue(0)         // *_max_num_reorder_pics
	r.ue(1<<32 - 2) // *_max_latency_increase_plus1
}

func (r *hevcBits) sps(vps uint32, limits HEVCStreamLimits, hdr bool) (HEVCStreamInfo, uint32, bool) {
	if r.read(4) != vps || r.read(4) != 1 { // zero sublayers_minus1, temporal nesting
		return HEVCStreamInfo{}, 0, false
	}
	r.profileTierLevel(hdr)
	id := r.ue(15)
	chroma := r.ue(3)
	if chroma != uint32(limits.ChromaFormatIDC) || (chroma != 1 && chroma != 3) ||
		chroma == 3 && r.read(1) != 0 { // separate_colour_plane_flag
		return HEVCStreamInfo{}, 0, false
	}
	maxW, maxH := min(limits.MaxWidth, 3840), min(limits.MaxHeight, 2160)
	width, height := r.ue(min(4096, maxW+256)), r.ue(min(2304, maxH+256))
	unit := uint32(1)
	if chroma == 1 {
		unit = 2
	}
	var cropW, cropH uint32
	if r.read(1) != 0 {
		// Bound each offset before summing or multiplying by the crop unit.
		cropW = unit * (r.ue(width) + r.ue(width))
		cropH = unit * (r.ue(height) + r.ue(height))
	}
	depth := uint32(0)
	if hdr {
		depth = 2
	}
	if r.ue(depth) != depth || r.ue(depth) != depth {
		return HEVCStreamInfo{}, 0, false
	}
	pocBits := r.ue(12) + 4
	r.ordering(hdr)
	// At least six block/transform values, one short-term RPS count
	// and nine mandatory presence/enable flags remain in the SPS.
	if r.bad || r.end-r.pos < 16 || width%unit != 0 || height%unit != 0 || cropW >= width || cropH >= height ||
		width-cropW > maxW || height-cropH > maxH {
		return HEVCStreamInfo{}, 0, false
	}
	if hdr && (chroma != 1 || width*height > 8912896 || !r.hdrVUI(pocBits)) {
		return HEVCStreamInfo{}, 0, false
	}
	return HEVCStreamInfo{
		CodedWidth: width, CodedHeight: height,
		VisibleWidth: width - cropW, VisibleHeight: height - cropH,
		ChromaFormatIDC: uint8(chroma), BitDepthLuma: uint8(8 + depth), BitDepthChroma: uint8(8 + depth),
	}, id, true
}

// Inspect checks the Annex B AU after frame-tag extraction. The sender uses
// a single slice per picture and repeats VPS/SPS/PPS on every IDR. This is
// a preflight for the fields used by the guard, not a complete HEVC decoder.
// Any error breaks the chain, requiring a fresh in-band restart.
func (i *HEVCRestartInspector) Inspect(au []byte, limits HEVCStreamLimits) (HEVCStreamInfo, error) {
	return i.inspect(au, limits, false)
}

// InspectHDR10 enforces the negotiated single-layer, limited-range PQ
// Main 10 subset. Inspect retains its original 8-bit contract.
func (i *HEVCRestartInspector) InspectHDR10(au []byte, limits HEVCStreamLimits) (HEVCStreamInfo, error) {
	return i.inspect(au, limits, true)
}

func (i *HEVCRestartInspector) inspect(au []byte, limits HEVCStreamLimits, hdr bool) (HEVCStreamInfo, error) {
	next := *i
	i.Reset()
	if uint64(len(au)) > uint64(min(MaxAU, limits.MaxAU)) {
		return HEVCStreamInfo{}, errHEVCAU
	}
	var vps, sps uint32
	var picture, idr bool
	sets := 0
	for count := 0; len(au) > 0; count++ {
		p := prefix(au)
		if count >= 64 || p == 0 {
			return HEVCStreamInfo{}, errHEVCAU
		}
		au = au[p:]
		end := bytes.Index(au, startCode[1:])
		if end < 0 {
			end = len(au)
		} else if end > 0 && au[end-1] == 0 {
			end--
		}
		nal := au[:end]
		au = au[end:]
		if !validHEVCNAL(nal) || nal[1] != 1 {
			return HEVCStreamInfo{}, errHEVCAU
		}
		kind := hevcType(nal)
		if kind >= 32 && kind <= 34 && (picture || int(kind)-32 != sets || len(nal) > 65536) {
			return HEVCStreamInfo{}, errHEVCSets
		}
		r := hevcHeader(nal[2:])
		if r.bad {
			return HEVCStreamInfo{}, errHEVCAU
		}
		switch kind {
		case 32:
			vps = r.read(4)
			r.read(2) // base layer flags
			if r.read(6) != 0 || r.read(4) != 1 || r.read(16) != 0xffff {
				return HEVCStreamInfo{}, errHEVCSets
			}
			r.profileTierLevel(hdr)
			r.ordering(hdr)
			maxLayer := r.read(6)
			r.ue(0)                               // vps_num_layer_sets_minus1
			if maxLayer != 0 || r.end-r.pos < 2 { // timing/extension flags
				return HEVCStreamInfo{}, errHEVCSets
			}
			sets++
		case 33:
			var ok bool
			next.info, sps, ok = r.sps(vps, limits, hdr)
			if !ok {
				return HEVCStreamInfo{}, errHEVCSets
			}
			sets++
		case 34:
			next.pps = r.ue(63)
			if r.ue(15) != sps {
				return HEVCStreamInfo{}, errHEVCSets
			}
			r.read(1) // dependent_slice_segments_enabled_flag
			next.outputFlag = r.read(1) != 0
			next.extra = r.read(3)
			// The base PPS still requires reference counts, QP offsets,
			// filtering, coding tool and extension flags.
			if r.end-r.pos < 23 {
				return HEVCStreamInfo{}, errHEVCSets
			}
			sets++
		case 0, 1, 19, 20:
			idr = kind == 19 || kind == 20
			if picture || r.read(1) != 1 { // first_slice_segment_in_pic_flag
				return HEVCStreamInfo{}, errHEVCAU
			}
			if idr {
				if sets != 3 {
					return HEVCStreamInfo{}, errHEVCSets
				}
				r.read(1) // no_output_of_prior_pics_flag
			} else if sets != 0 || next.info.CodedWidth == 0 || next.limits != limits || (next.info.BitDepthLuma == 10) != hdr {
				return HEVCStreamInfo{}, errHEVCSets
			}
			if r.ue(63) != next.pps {
				return HEVCStreamInfo{}, errHEVCSets
			}
			r.read(int(next.extra))
			if sliceType := r.ue(2); sliceType == 0 || idr && sliceType != 2 ||
				next.outputFlag && r.read(1) == 0 || r.end-r.pos < 8 { // require slice data after the header
				return HEVCStreamInfo{}, errHEVCAU
			}
			picture = true
		case 35, 39, 40: // AUD, prefix SEI, suffix SEI
			if kind == 35 && count != 0 || (kind == 40) != picture {
				return HEVCStreamInfo{}, errHEVCAU
			}
		case 38: // filler
		default: // Includes BLA, CRA and unsupported multilayer/extension NALs.
			return HEVCStreamInfo{}, errHEVCAU
		}
		if r.bad {
			return HEVCStreamInfo{}, errHEVCAU
		}
	}
	if !picture {
		return HEVCStreamInfo{}, errHEVCAU
	}
	next.limits = limits
	next.info.StrictIDR = idr
	*i = next
	return next.info, nil
}
