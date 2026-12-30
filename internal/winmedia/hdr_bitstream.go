package winmedia

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/bits"

	"landremote/internal/av1"
)

// Accept the low-latency encoder subset only. Do not infer PQ from Main 10
// or repair an HDR restart using cached out-of-band headers.
func (r *hevcBits) hdrVUI(pocBits uint32) bool {
	for range 6 {
		r.ue(6)
	} // block sizes, transforms and hierarchy depths
	if r.read(1) != 0 && r.read(1) != 0 {
		return false
	} // custom scaling lists
	r.read(2) // AMP, SAO
	if r.read(1) != 0 {
		return false
	} // PCM
	for i, n := uint32(0), r.ue(16); i < n; i++ {
		if i != 0 && r.read(1) != 0 {
			return false
		} // predicted RPS
		for range r.ue(6) + r.ue(6) {
			r.ue(32767)
			r.read(1)
		}
	}
	if r.read(1) != 0 {
		for range r.ue(6) {
			r.read(int(pocBits) + 1)
		}
	}
	r.read(2) // temporal MVP, strong intra smoothing
	if r.read(1) == 0 {
		return false
	} // no VUI
	if r.read(1) != 0 && r.read(8) == 255 {
		r.read(32)
	} // extended SAR
	if r.read(1) != 0 {
		r.read(1)
	} // overscan
	if r.read(1) == 0 {
		return false
	}
	r.read(3) // video_format
	if r.read(1) != 0 || r.read(1) == 0 || r.read(24) != 0x091009 {
		return false
	}
	if r.read(1) != 0 {
		r.ue(0)
		r.ue(0)
	} // left-sited, vertically centered
	r.read(1)                                           // neutral_chroma_indication_flag
	return r.read(1) == 0 && !r.bad && r.end-r.pos >= 4 // progressive field_seq_flag
}

var errHDRStream = errors.New("encoded picture violates negotiated 10-bit PQ format")

// Main profile, single operating point, no decoder model or still pictures.
// The high_bitdepth and color_config flags have fixed positions only after
// parsing the optional tool flags. Limit the header independently of AU size.
func hdrAV1Sequence(data []byte, w, h int) bool {
	var r hevcBits
	if len(data) == 0 || len(data) > len(r.data) || data[len(data)-1] == 0 {
		return false
	}
	copy(r.data[:], data)
	r.end = len(data)*8 - bits.TrailingZeros8(data[len(data)-1]) - 1
	if r.read(5) != 0 {
		return false
	} // seq_profile, still_picture, reduced header
	if r.read(1) != 0 { // timing_info_present
		if r.read(32) == 0 || r.read(32) == 0 {
			return false
		}
		if r.read(1) != 0 {
			r.ue(1<<31 - 1)
		}
		if r.read(1) != 0 {
			return false
		}
	}
	if r.read(1) != 0 || r.read(5) != 0 || r.read(12) != 0 || r.read(5) != 13 || r.read(1) != 0 {
		return false
	}
	wb, hb := r.read(4)+1, r.read(4)+1
	width, height := int(r.read(int(wb)))+1, int(r.read(int(hb)))+1
	// Public frame inspection has no negotiated size. A running encoder
	// must additionally match its configured surface exactly.
	if width > 3840 || height > 2160 || P010FrameBytes(width, height) == 0 ||
		((w != 0 || h != 0) && (width != w || height != h)) || r.read(1) != 0 {
		return false
	}
	r.read(7) // coding tools through enable_dual_filter
	order := r.read(1) != 0
	if order {
		r.read(2)
	}
	if r.read(1) != 0 || r.read(1) != 0 { // choose or force screen content tools
		if r.read(1) == 0 {
			r.read(1)
		}
	}
	if order {
		r.read(3)
	}
	r.read(3) // superres, CDEF, restoration
	if r.read(3) != 5 || r.read(24) != 0x091009 || r.read(3) != 1 {
		return false
	}
	r.read(2) // separate_uv_delta_q, film_grain_params_present
	return !r.bad && r.pos == r.end
}

// Only accept single-layer, displayed keys and inter pictures. The shared
// inspector validates the entire suffix but, without its sequence header,
// cannot distinguish a hidden key from a usable one. Also bound OBU count
// across the whole sample, including a receipt when inserting one.
func hdrAV1Frame(au []byte, w, h int, insert bool) (key bool, prefix int, err error) {
	if len(au) > av1.MaxAU {
		return false, 0, av1.ErrResourceLimit
	}
	count := 0
	if insert {
		count++
	}
	frame, tiles, split := false, false, false
	for at := 0; at < len(au); {
		count++
		if count > 256 || au[at]&0x87 != 2 {
			return false, 0, errHDRStream
		}
		kind := au[at] >> 3
		n, k := binary.Uvarint(au[at+1:])
		if k < 1 || k > 8 || n > uint64(len(au)-at-1-k) {
			return false, 0, errHDRStream
		}
		start := at + 1 + k
		end := start + int(n)
		switch kind {
		case 2: // temporal delimiter
			if at != 0 || n != 0 {
				return false, 0, errHDRStream
			}
		case 1: // sequence header immediately after the optional delimiter
			if at != 0 && !(at == 2 && bytes.HasPrefix(au, []byte{0x12, 0})) {
				return false, 0, errHDRStream
			}
			if !hdrAV1Sequence(au[start:end], w, h) {
				return false, 0, errHDRStream
			}
			prefix = end
		case 3, 6: // frame header or complete frame
			if frame || n == 0 || (au[start]&0xf0 != 0x10 && au[start]&0xf0 != 0x30) {
				return false, 0, errHDRStream
			}
			frame, split, key = true, kind == 3, au[start]&0xf0 == 0x10
		case 4: // tile group
			if !split {
				return false, 0, errHDRStream
			}
			tiles = true
		}
		at = end
	}
	if !frame || split != tiles || key != (prefix != 0) || av1.ValidateTemporalUnit(au[prefix:]) != nil {
		return false, 0, errHDRStream
	}
	return key, prefix, nil
}

type hdrStream struct {
	hevc    HEVCRestartInspector
	started bool
	key     bool
}

func (s *hdrStream) inspect(codec string, b []byte, w, h int, limit uint32) error {
	if len(b) == 0 || len(b) > int(min(limit, MaxAU)) {
		return errHDRStream
	}
	var err error
	switch codec {
	case "hevc":
		l := HEVCStreamLimits{MaxWidth: uint32(w), MaxHeight: uint32(h), MaxAU: limit, ChromaFormatIDC: 1}
		info, e := s.hevc.InspectHDR10(b, l)
		if e != nil || info.VisibleWidth != uint32(w) || info.VisibleHeight != uint32(h) {
			return errHDRStream
		}
		s.key = info.StrictIDR
	case "av1":
		s.key, _, err = hdrAV1Frame(b, w, h, false)
		if err != nil {
			return err
		}
	default:
		return errHDRStream
	}
	if !s.started && !s.key {
		return errHDRStream
	}
	s.started = true
	return nil
}

func (s *hdrStream) sample(codec string, b []byte, w, h int, limit uint32) ([]byte, error) {
	if err := s.inspect(codec, b, w, h, limit); err != nil {
		*s = hdrStream{}
		return nil, err
	}
	return bytes.Clone(b), nil
}
