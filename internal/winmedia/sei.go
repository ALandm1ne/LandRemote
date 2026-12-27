package winmedia

import "landremote/internal/media"

type FrameTag = media.FrameTag

var errFrameTag = media.ErrFrameTag

func AttachFrameTag(annexB []byte, tag FrameTag) ([]byte, error) {
	return media.AttachFrameTag(annexB, tag)
}

func ExtractFrameTag(annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	return media.ExtractFrameTag(annexB)
}

func AttachFrameTagForCodec(codec string, annexB []byte, tag FrameTag) ([]byte, error) {
	return media.AttachFrameTagForCodec(codec, annexB, tag)
}

func ExtractFrameTagForCodec(codec string, annexB []byte) (clean []byte, tag FrameTag, ok bool, err error) {
	return media.ExtractFrameTagForCodec(codec, annexB)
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
