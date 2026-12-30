package winmedia

import (
	"errors"
	"slices"

	"landremote/internal/av1"
	"landremote/internal/media"
)

type FrameTag = media.FrameTag

var errFrameTag = media.ErrFrameTag

func AttachFrameTag(annexB []byte, tag FrameTag) ([]byte, error) {
	return media.AttachFrameTag(annexB, tag)
}

func ExtractFrameTag(annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	return media.ExtractFrameTag(annexB)
}

// The shared AV1 tagger only recognizes SDR sequence headers. For a verified
// HDR key, apply its usual metadata rules to the OBUs after the header and
// restore the original prefix byte-for-byte without modifying the caller's AU.
func AttachFrameTagForCodec(codec string, au []byte, tag FrameTag) ([]byte, error) {
	tagged, err := media.AttachFrameTagForCodec(codec, au, tag)
	if codec != "av1" || !errors.Is(err, av1.ErrUnsupported) {
		return tagged, err
	}
	key, prefix, check := hdrAV1Frame(au, 0, 0, true)
	if check != nil || !key {
		return nil, err
	}
	tagged, err = media.AttachFrameTagForCodec(codec, au[prefix:], tag)
	if err != nil {
		return nil, err
	}
	if len(tagged) > av1.MaxAU-prefix {
		return nil, av1.ErrResourceLimit
	}
	return slices.Concat(au[:prefix], tagged), nil
}

func ExtractFrameTagForCodec(codec string, au []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	clean, tag, ok, err = media.ExtractFrameTagForCodec(codec, au)
	if codec != "av1" || !errors.Is(err, av1.ErrUnsupported) {
		return
	}
	key, prefix, check := hdrAV1Frame(au, 0, 0, false)
	if check != nil || !key {
		return
	}
	clean, tag, ok, err = media.ExtractFrameTagForCodec(codec, au[prefix:])
	if err == nil {
		if ok {
			clean = slices.Concat(au[:prefix], clean)
		} else {
			clean = au
		}
	}
	return
}

func addNAL(out, n []byte) []byte            { return media.AppendNAL(out, n) }
func unescapeRBSP(src []byte) ([]byte, bool) { return media.UnescapeRBSP(src) }
func framePayload(tag FrameTag) []byte       { return media.FramePayload(tag) }

// A decoder may buffer / reorder its output. Never credit the last pushed AU for
// pixels from another timestamp. Pending receipts cannot grow without bound.
type frameReceipts struct {
	entries [64]struct {
		ts    int64
		tag   FrameTag
		valid bool
	}
	next int
}

func (r *frameReceipts) put(ts int64, t FrameTag) {
	e := &r.entries[r.next]
	e.ts, e.tag, e.valid = ts, t, true
	r.next = (r.next + 1) % len(r.entries)
}
func (r *frameReceipts) take(ts int64) (FrameTag, bool) {
	for i := range r.entries {
		e := &r.entries[i]
		if e.valid && e.ts == ts {
			e.valid = false
			return e.tag, true
		}
	}
	return FrameTag{}, false
}
