package media

import (
	"bytes"
	"errors"
	"math/bits"
)

// DecodeBudget describes a progressive H.264 SDR BT.709, 8-bit 4:2:0
// stream. Width and height are visible pixels, DPB and refs count pictures.
type DecodeBudget struct {
	MaxWidth       uint32 `json:"max_width"`
	MaxHeight      uint32 `json:"max_height"`
	MaxFPS         uint32 `json:"max_fps"`
	MaxAU          uint32 `json:"max_au"`
	MaxProfile     uint32 `json:"max_profile"`
	MaxLevel       uint32 `json:"max_level"`
	MaxDPB         uint32 `json:"max_dpb"`
	MaxRefs        uint32 `json:"max_refs"`
	MaxMemoryBytes uint64 `json:"max_memory_bytes"`
}

func ProductBudget() DecodeBudget {
	return DecodeBudget{
		MaxWidth: 3840, MaxHeight: 2160, MaxFPS: 60, MaxAU: MaxAU,
		MaxProfile: 100, MaxLevel: 52, MaxDPB: 16, MaxRefs: 16,
		// Level 5.2 DPB, one output surface and one compressed AU.
		MaxMemoryBytes: 184320*384 + 3840*2160*3/2 + MaxAU,
	}
}

// FitsVideoDimensions treats the full product budget as long/short edges,
// keeping the wire representation and all narrower per-axis limits intact.
// The two edge checks also bound the pixel count without multiplication.
func FitsVideoDimensions(width, height, maxWidth, maxHeight uint32) bool {
	top := ProductBudget()
	if min(width, height) == 0 || max(width, height) > top.MaxWidth || min(width, height) > top.MaxHeight {
		return false
	}
	return width <= maxWidth && height <= maxHeight || maxWidth == top.MaxWidth && maxHeight == top.MaxHeight
}

type H264SPS struct {
	// ValidateH264AU retains only the two bounded parameter sets. Exact
	// comparisons notice decoder changes even at the same visible size.
	parameterSets           [2]string
	ID, Profile, Level      uint32
	CodedWidth, CodedHeight uint32
	Width, Height           uint32
	CropLeft, CropTop       uint32
	MaxRefs, DPB            uint32
	FullRange               bool
	// A zero pair means the parameter set declares no fixed frame rate.
	TimeScale, NumUnitsInTick uint32
}

var (
	errSPS    = errors.New("invalid or unsupported H.264 SPS")
	errPPS    = errors.New("invalid or unsupported H.264 PPS")
	errBudget = errors.New("H.264 stream exceeds decode budget")
	errAU     = errors.New("invalid H.264 access unit")
)

// Annex A, Table A-1. Limits are in macroblocks.
type levelLimit struct{ perSecond, perFrame, dpb uint32 }

var h264Levels = map[uint32]levelLimit{
	10: {1485, 99, 396}, 11: {3000, 396, 900}, 12: {6000, 396, 2376},
	13: {11880, 396, 2376}, 20: {11880, 396, 2376}, 21: {19800, 792, 4752},
	22: {20250, 1620, 8100}, 30: {40500, 1620, 8100}, 31: {108000, 3600, 18000},
	32: {216000, 5120, 20480}, 40: {245760, 8192, 32768}, 41: {245760, 8192, 32768},
	42: {522240, 8704, 34816}, 50: {589824, 22080, 110400},
	51: {983040, 36864, 184320}, 52: {2073600, 36864, 184320},
}

// bitReader excludes the rbsp_stop_one_bit and padding so a truncated field
// cannot consume them as syntax. Once bad, all reads and loop bounds give zero.
type bitReader struct {
	data     []byte
	pos, end int
	bad      bool
}

func parameterSet(nal []byte, kind byte) bitReader {
	nal = nal[prefix(nal):]
	if len(nal) < 2 || len(nal) > 65536 || nal[0]&0x9f != kind || nal[0]&0x60 == 0 {
		return bitReader{bad: true}
	}
	rbsp, ok := UnescapeRBSP(bytes.TrimRight(nal[1:], "\x00"))
	if !ok || len(rbsp) == 0 {
		return bitReader{bad: true}
	}
	end := len(rbsp)*8 - bits.TrailingZeros8(rbsp[len(rbsp)-1]) - 1
	return bitReader{data: rbsp, end: end}
}

func (r *bitReader) read(n int) uint32 {
	if r.bad || r.pos+n > r.end {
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

func (r *bitReader) flag() bool { return r.read(1) != 0 }

func (r *bitReader) ue(maximum uint32) uint32 {
	zeros := 0
	for !r.flag() {
		if r.bad || zeros == 31 {
			r.bad = true
			return 0
		}
		zeros++
	}
	n := (uint32(1) << zeros) - 1 + r.read(zeros)
	if r.bad || n > maximum {
		r.bad = true
		return 0
	}
	return n
}

func (r *bitReader) se(low, high int32) int32 {
	v := r.ue(1<<31 - 1)
	n := -int32(v / 2)
	if v&1 != 0 {
		n = 1 - n
	}
	if n < low || n > high {
		r.bad = true
	}
	return n
}

func (r *bitReader) scalingLists(count int) {
	for i := range count {
		if !r.flag() {
			continue
		}
		size := 16
		if i >= 6 {
			size = 64
		}
		scale := int32(8)
		for range size {
			scale = (scale + r.se(-128, 127) + 256) % 256
			if r.bad || scale == 0 {
				break
			}
		}
	}
}

func (r *bitReader) hrd() {
	count := r.ue(31) + 1
	r.read(8)
	for range count {
		r.ue(1<<32 - 2)
		r.ue(1<<32 - 2)
		r.flag()
	}
	r.read(20)
}

// vui reads the optional Video Usability Information up to and including
// bitstream restrictions, where an encoder can narrow the level's DPB.
func (r *bitReader) vui(s *H264SPS) {
	if r.flag() && r.read(8) == 255 { // extended SAR
		if r.read(16) == 0 || r.read(16) == 0 {
			r.bad = true
		}
	}
	if r.flag() { // overscan_info_present_flag
		r.flag()
	}
	if r.flag() {
		r.read(3)
		s.FullRange = r.flag()
		if r.flag() && r.read(24) != 0x010101 { // BT.709
			r.bad = true
		}
	}
	if r.flag() {
		r.ue(5)
		r.ue(5)
	}
	if r.flag() {
		units, scale := r.read(32), r.read(32)
		if units == 0 || scale == 0 {
			r.bad = true
		}
		if r.flag() {
			s.NumUnitsInTick, s.TimeScale = units, scale
		}
	}
	nalHRD := r.flag()
	if nalHRD {
		r.hrd()
	}
	vclHRD := r.flag()
	if vclHRD {
		r.hrd()
	}
	if nalHRD || vclHRD {
		r.flag()
	}
	r.flag() // pic_struct_present_flag
	if r.flag() {
		r.flag()
		for range 4 {
			r.ue(16)
		}
		reorder := r.ue(s.DPB)
		buffer := r.ue(s.DPB)
		if reorder > buffer || buffer < s.MaxRefs {
			r.bad = true
		}
		s.DPB = max(1, buffer)
	}
}

// ParseH264SPS accepts a single SPS NAL, with or without an Annex B start code.
// This profile subset is progressive, hence 4:2:0 crop units are 2x2 pixels.
func ParseH264SPS(sps []byte) (H264SPS, error) {
	r := parameterSet(sps, 7)
	profile, flags, level := r.read(8), r.read(8), r.read(8)
	lim, ok := h264Levels[level]
	if !ok || flags&3 != 0 || !(profile == 100 || profile == 77 || profile == 66 && flags&0x40 != 0) {
		return H264SPS{}, errSPS
	}
	if level == 11 && profile != 100 && flags&0x10 != 0 { // level 1b
		lim = h264Levels[10]
	}
	s := H264SPS{ID: r.ue(31), Profile: profile, Level: level}
	if profile == 100 {
		if r.ue(3) != 1 || r.ue(6) != 0 || r.ue(6) != 0 {
			return H264SPS{}, errSPS
		}
		r.flag() // qpprime_y_zero_transform_bypass_flag
		if r.flag() {
			r.scalingLists(8)
		}
	}
	r.ue(12) // log2_max_frame_num_minus4
	switch r.ue(2) {
	case 0:
		r.ue(12)
	case 1:
		r.flag()
		r.se(-1<<31, 1<<31-1)
		r.se(-1<<31, 1<<31-1)
		for range r.ue(255) {
			r.se(-1<<31, 1<<31-1)
		}
	}
	s.MaxRefs = r.ue(16)
	r.flag()
	top := ProductBudget()
	w, h := r.ue(top.MaxWidth/16-1)+1, r.ue(top.MaxWidth/16-1)+1
	// Bound each factor before multiplying. Also apply the level's frame
	// shape limit, including macroblocks that will be cropped away.
	if r.bad || !FitsVideoDimensions(w*16, h*16, top.MaxWidth, top.MaxHeight) ||
		w > lim.perFrame/h || w*w > 8*lim.perFrame || h*h > 8*lim.perFrame || !r.flag() {
		return H264SPS{}, errSPS
	}
	s.CodedWidth, s.CodedHeight = w*16, h*16
	r.flag() // direct_8x8_inference_flag
	var left, right, upper, lower uint32
	if r.flag() {
		left, right, upper, lower = r.ue(7), r.ue(7), r.ue(7), r.ue(7)
		// Padding may fill the last macroblock, never hide whole blocks.
		if left+right >= 8 || upper+lower >= 8 {
			return H264SPS{}, errSPS
		}
	}
	s.CropLeft, s.CropTop = left*2, upper*2
	s.Width, s.Height = s.CodedWidth-2*(left+right), s.CodedHeight-2*(upper+lower)
	s.DPB = min(16, lim.dpb/(w*h))
	if r.flag() {
		r.vui(&s)
	}
	if r.bad || r.pos != r.end || s.MaxRefs > s.DPB ||
		uint64(s.TimeScale)*uint64(w*h) > 2*uint64(s.NumUnitsInTick)*uint64(lim.perSecond) {
		return H264SPS{}, errSPS
	}
	return s, nil
}

func (s H264SPS) check(b DecodeBudget) error {
	// All dimensions already passed the product and level checks. Budget
	// values come from outside the parser, so never multiply by them.
	if !FitsVideoDimensions(s.Width, s.Height, b.MaxWidth, b.MaxHeight) || s.Level > b.MaxLevel || s.Profile > b.MaxProfile ||
		s.DPB > b.MaxDPB || s.MaxRefs > b.MaxRefs || b.MaxRefs == 0 || b.MaxAU == 0 || b.MaxFPS == 0 ||
		uint64(s.TimeScale) > 2*uint64(s.NumUnitsInTick)*uint64(min(b.MaxFPS, ProductBudget().MaxFPS)) {
		return errBudget
	}
	frameBytes := uint64(s.CodedWidth) * uint64(s.CodedHeight) * 3 / 2
	if frameBytes*uint64(s.DPB+1)+uint64(min(b.MaxAU, MaxAU)) > b.MaxMemoryBytes {
		return errBudget
	}
	return nil
}

func validatePPS(pps []byte, s H264SPS, b DecodeBudget) error {
	r := parameterSet(pps, 8)
	r.ue(255)
	if r.ue(31) != s.ID {
		return errPPS
	}
	r.flag()
	r.flag()
	r.ue(0) // no flexible macroblock ordering
	for range 2 {
		if r.ue(31)+1 > min(b.MaxRefs, s.DPB) {
			return errPPS
		}
	}
	r.flag()
	if r.read(2) > 2 {
		return errPPS
	}
	r.se(-26, 25)
	r.se(-26, 25)
	r.se(-12, 12)
	r.read(3)
	if r.pos < r.end {
		transform8x8 := r.flag()
		if r.flag() {
			if transform8x8 {
				r.scalingLists(8)
			} else {
				r.scalingLists(6)
			}
		}
		r.se(-12, 12)
	}
	if r.bad || r.pos != r.end {
		return errPPS
	}
	return nil
}

func ValidateH264ParamSets(sps, pps []byte, budget DecodeBudget) error {
	s, err := ParseH264SPS(sps)
	if err != nil {
		return err
	}
	if err = s.check(budget); err != nil {
		return err
	}
	return validatePPS(pps, s, budget)
}

// ValidateH264AU validates one complete access unit before decoder submission.
// The sender repeats both parameter sets on every IDR. Reject mixed slice
// types and any parameter-set replacement outside that sequence.
func ValidateH264AU(annexB []byte, budget DecodeBudget) (H264SPS, bool, error) {
	if uint64(len(annexB)) > uint64(min(MaxAU, budget.MaxAU)) {
		return H264SPS{}, false, errBudget
	}
	var s H264SPS
	var pps, idr, delta bool
	for n, err := range annexBUnits(annexB) {
		if err != nil || len(n) < 2 || n[0]&0x80 != 0 {
			return H264SPS{}, false, errAU
		}
		switch n[0] & 31 {
		case 7:
			if s.Profile != 0 || delta || idr {
				return H264SPS{}, false, errAU
			}
			s, err = ParseH264SPS(n)
			if err != nil {
				return H264SPS{}, false, err
			}
			if err = s.check(budget); err != nil {
				return H264SPS{}, false, err
			}
			s.parameterSets[0] = string(n)
		case 8:
			if s.Profile == 0 || pps {
				return H264SPS{}, false, errAU
			}
			if err = validatePPS(n, s, budget); err != nil {
				return H264SPS{}, false, err
			}
			s.parameterSets[1] = string(n)
			pps = true
		case 5:
			if !pps || n[0]&0x60 == 0 {
				return H264SPS{}, false, errAU
			}
			idr = true
		case 1:
			if s.Profile != 0 {
				return H264SPS{}, false, errAU
			}
			delta = true
		case 6, 9, 10, 11, 12: // SEI, AUD, end markers and filler
		default:
			return H264SPS{}, false, errAU
		}
	}
	if !delta && !idr {
		return H264SPS{}, false, errAU
	}
	return s, idr, nil
}
