// Package av1 inspects size-delimited, low-overhead AV1 temporal units.
// It parses sequence headers and the frame prefix needed for random access.
// Tile data and the rest of the frame syntax belong to the decoder.
package av1

import (
	"bytes"
	"errors"
	"math/bits"
)

const (
	MaxAU   = 4 << 20
	maxOBUs = 256

	obuSequenceHeader    = 1
	obuTemporalDelimiter = 2
	obuFrameHeader       = 3
	obuTileGroup         = 4
	obuMetadata          = 5
	obuFrame             = 6
	obuPadding           = 15
)

var (
	ErrMalformed     = errors.New("av1: malformed temporal unit")
	ErrUnsupported   = errors.New("av1: unsupported syntax")
	ErrResourceLimit = errors.New("av1: temporal unit exceeds limits")
)

// AV1 permits padded LEB128 encodings up to eight bytes, with a 32-bit value.
func leb128(b []byte) (uint32, int) {
	var value uint64
	for i, v := range b[:min(len(b), 8)] {
		value |= uint64(v&0x7f) << (7 * i)
		if v&0x80 == 0 && value <= 1<<32-1 {
			return uint32(value), i + 1
		}
	}
	return 0, 0
}

func readOBU(b []byte) (kind byte, payload []byte, size int, err error) {
	// forbidden_bit and reserved_1bit must be clear, has_size_field set.
	if len(b) == 0 || b[0]&0x83 != 2 {
		return 0, nil, 0, ErrMalformed
	}
	header := 1
	if b[0]&4 != 0 {
		if len(b) < 2 || b[1]&7 != 0 {
			return 0, nil, 0, ErrMalformed
		}
		header++
	}
	n, width := leb128(b[header:])
	header += width
	if n > MaxAU {
		return 0, nil, 0, ErrResourceLimit
	}
	if width == 0 || int(n) > len(b)-header {
		return 0, nil, 0, ErrMalformed
	}
	size = header + int(n)
	return b[0] >> 3 & 15, b[header:size], size, nil
}

type bitReader struct {
	data     []byte
	pos, end int
	bad      bool
}

func (r *bitReader) read(n int) int {
	if r.bad || n > r.end-r.pos {
		r.bad = true
		return 0
	}
	var v int
	for range n {
		v = v<<1 | int(r.data[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *bitReader) flag() bool { return r.read(1) != 0 }

// SequenceHeader describes an 8-bit Main 4:2:0 SDR sequence. The remaining
// fields determine which optional bits occur in the frame prefix.
type SequenceHeader struct {
	MaxWidth, MaxHeight                                  int
	reducedStill                                         bool
	frameIDBits, presentationBits                        int
	chooseScreenTools, forceScreenTools, chooseIntegerMV bool
}

// ParseSequenceHeader expects the payload of an OBU_SEQUENCE_HEADER.
func ParseSequenceHeader(payload []byte) (SequenceHeader, error) {
	if len(payload) > MaxAU {
		return SequenceHeader{}, ErrResourceLimit
	}
	// Exclude trailing_one_bit and alignment zeros from the syntax.
	data := bytes.TrimRight(payload, "\x00")
	if len(data) == 0 {
		return SequenceHeader{}, ErrMalformed
	}
	r := bitReader{data: data, end: len(data)*8 - bits.TrailingZeros8(data[len(data)-1]) - 1}
	if r.read(3) != 0 { // seq_profile
		return SequenceHeader{}, ErrUnsupported
	}
	still := r.flag()
	s := SequenceHeader{reducedStill: r.flag()}
	if s.reducedStill {
		if !still {
			return SequenceHeader{}, ErrMalformed
		}
		r.read(5) // seq_level_idx[0]
	} else {
		s.readOperatingPoints(&r)
	}
	widthBits, heightBits := r.read(4)+1, r.read(4)+1
	s.MaxWidth, s.MaxHeight = r.read(widthBits)+1, r.read(heightBits)+1
	if !s.reducedStill && r.flag() { // frame_id_numbers_present_flag
		s.frameIDBits = r.read(4) + 2 + r.read(3) + 1
		if s.frameIDBits > 16 {
			return SequenceHeader{}, ErrMalformed
		}
	}
	r.read(3) // superblock size, filter intra, intra edge filter
	if !s.reducedStill {
		r.read(4) // interintra, masked compound, warped motion, dual filter
		orderHint := r.flag()
		if orderHint {
			r.read(2) // joint compound, ref frame MVs
		}
		s.chooseScreenTools = r.flag()
		s.forceScreenTools = !s.chooseScreenTools && r.flag()
		if s.chooseScreenTools || s.forceScreenTools {
			s.chooseIntegerMV = r.flag()
			if !s.chooseIntegerMV {
				r.read(1) // seq_force_integer_mv
			}
		}
		if orderHint {
			r.read(3) // order_hint_bits_minus_1
		}
	}
	r.read(3)                 // superres, CDEF, restoration
	if r.flag() || r.flag() { // high_bitdepth, mono_chrome
		return SequenceHeader{}, ErrUnsupported
	}
	if r.flag() && r.read(24) != 0x010101 { // explicit primaries, transfer, matrix must be BT.709
		return SequenceHeader{}, ErrUnsupported
	}
	// Profile 0 with these color constraints implies subsampling_x = subsampling_y = 1.
	if r.flag() || r.read(2) == 3 { // full range or reserved chroma sample position
		return SequenceHeader{}, ErrUnsupported
	}
	r.read(2) // separate_uv_delta_q, film_grain_params_present
	if r.bad || r.pos != r.end {
		return SequenceHeader{}, ErrMalformed
	}
	return s, nil
}

func (s *SequenceHeader) readOperatingPoints(r *bitReader) {
	delayBits := 0
	if r.flag() { // timing_info_present_flag
		if r.read(32) == 0 || r.read(32) == 0 {
			r.bad = true
			return
		}
		equal := r.flag()
		if equal { // num_ticks_per_picture_minus_1, coded as uvlc()
			zeros := 0
			for !r.flag() {
				if r.bad || zeros == 31 {
					r.bad = true
					return
				}
				zeros++
			}
			r.read(zeros)
		}
		if r.flag() { // decoder_model_info_present_flag
			delayBits = r.read(5) + 1
			r.read(32) // num_units_in_decoding_tick
			r.read(5)  // buffer_removal_time_length_minus_1
			presentationBits := r.read(5) + 1
			if !equal {
				s.presentationBits = presentationBits
			}
		}
	}
	initialDelay := r.flag()
	for range r.read(5) + 1 {
		r.read(12) // operating_point_idc
		if r.read(5) > 7 {
			r.read(1) // seq_tier
		}
		if delayBits != 0 && r.flag() {
			r.read(delayBits) // decoder_buffer_delay
			r.read(delayBits) // encoder_buffer_delay
			r.read(1)         // low_delay_mode_flag
		}
		if initialDelay && r.flag() {
			r.read(4)
		}
	}
}

func (s SequenceHeader) framePrefix(payload []byte) (key, shown bool, err error) {
	if len(payload) == 0 {
		return false, false, ErrMalformed
	}
	if s.reducedStill {
		return true, true, nil // show_existing_frame, frame_type and show_frame are inferred
	}
	r := bitReader{data: payload, end: len(payload) * 8}
	if r.flag() { // show_existing_frame refers to an earlier decode
		r.read(3) // frame_to_show_map_idx
		r.read(s.presentationBits)
		r.read(s.frameIDBits) // display_frame_id
	} else {
		frameType := r.read(2)
		key, shown = frameType == 0, r.flag()
		if shown {
			r.read(s.presentationBits)
		} else {
			r.read(1) // showable_frame
		}
		if frameType != 3 && !(key && shown) {
			r.read(1) // error_resilient_mode
		}
		r.read(1) // disable_cdf_update
		screenTools := s.forceScreenTools || (s.chooseScreenTools && r.flag())
		if screenTools && s.chooseIntegerMV {
			r.read(1)
		}
		r.read(s.frameIDBits) // current_frame_id
	}
	if r.bad {
		return false, false, ErrMalformed
	}
	return key, shown, nil
}

type temporalUnit struct {
	count, frameAt int
	key, usable    bool
}

// scan validates the entire TU, including OBUs after the frame. A metadata
// visitor receives the original byte range so extraction need never re-encode.
func scan(tu []byte, visitT35 func(start, end int, data []byte) error) (temporalUnit, error) {
	if len(tu) > MaxAU {
		return temporalUnit{}, ErrResourceLimit
	}
	var seq SequenceHeader
	u := temporalUnit{frameAt: -1}
	for at := 0; at < len(tu); {
		u.count++
		if u.count > maxOBUs {
			return temporalUnit{}, ErrResourceLimit
		}
		kind, payload, size, err := readOBU(tu[at:])
		if err != nil {
			return temporalUnit{}, err
		}
		switch kind {
		case obuTemporalDelimiter:
			if at != 0 || len(payload) != 0 {
				return temporalUnit{}, ErrMalformed
			}
		case obuSequenceHeader:
			if u.frameAt >= 0 {
				return temporalUnit{}, ErrMalformed
			}
			seq, err = ParseSequenceHeader(payload)
		case obuFrame, obuFrameHeader:
			if u.frameAt >= 0 {
				return temporalUnit{}, ErrUnsupported
			}
			u.frameAt = at
			var shown bool
			u.key, shown, err = seq.framePrefix(payload)
			u.usable = u.key && shown && seq.MaxWidth != 0
		case obuTileGroup:
			if u.frameAt < 0 || len(payload) == 0 {
				return temporalUnit{}, ErrMalformed
			}
		case obuMetadata:
			typ, n := leb128(payload)
			if n == 0 {
				return temporalUnit{}, ErrMalformed
			}
			if typ == metadataT35 && visitT35 != nil {
				err = visitT35(at, at+size, payload[n:])
			}
		case obuPadding:
		default:
			return temporalUnit{}, ErrUnsupported
		}
		if err != nil {
			return temporalUnit{}, err
		}
		at += size
	}
	if u.frameAt < 0 {
		return temporalUnit{}, ErrMalformed
	}
	return u, nil
}

// InspectTemporalUnit validates and classifies one encoded sample in a single pass.
func InspectTemporalUnit(tu []byte) (isKey, usable bool, err error) {
	u, err := scan(tu, nil)
	return u.key, u.usable, err
}

// InspectKeyFrame reports a key frame and whether it can start a fresh decoder.
// Only a displayed key with its sequence header in the same TU is usable.
func InspectKeyFrame(tu []byte) (isKey, usable bool) {
	isKey, usable, _ = InspectTemporalUnit(tu)
	return isKey, usable
}

// ValidateTemporalUnit checks framing and the supported sequence and frame prefixes.
func ValidateTemporalUnit(tu []byte) error {
	_, err := scan(tu, nil)
	return err
}
