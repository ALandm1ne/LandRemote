package inputwire

import (
	"bytes"
	"compress/zlib"
	"io"
	"landremote/internal/input"
)

const (
	MsgCursorPolicy byte = 7 + iota
	MsgCursorState
	MsgCursorClear
)
const MaxCursorPayload = 32 << 10

// Records use the channel message boundary and network byte order. State starts
// with epoch, sequence, visibility and kind; only custom shapes carry a bitmap.
func CursorPolicy(epoch uint64, o input.CursorOwner) []byte {
	return append(be.AppendUint64([]byte{MsgCursorPolicy}, epoch), byte(o))
}
func CursorClear(epoch uint64) []byte { return be.AppendUint64([]byte{MsgCursorClear}, epoch) }
func CursorState(epoch, seq uint64, s input.CursorShape) ([]byte, error) {
	if epoch == 0 || seq == 0 || !s.Valid() {
		return nil, ErrWire
	}
	b := be.AppendUint64([]byte{MsgCursorState}, epoch)
	b = be.AppendUint64(b, seq)
	b = append(b, bit(s.Kind != input.CursorHidden), byte(s.Kind))
	switch s.Kind {
	case input.CursorSystem:
		b = append(b, s.System)
	case input.CursorRGBA:
		for _, v := range []uint16{s.Width, s.Height, s.HotX, s.HotY} {
			b = be.AppendUint16(b, v)
		}
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		_, _ = w.Write(s.RGBA)
		_ = w.Close()
		if z.Len() > MaxCursorPayload {
			return nil, ErrWire
		}
		b = append(b, z.Bytes()...)
	}
	return b, nil
}
func DispatchCursor(t *input.CursorTimeline, verified, isString bool, b []byte) error {
	if !verified || t == nil {
		return ErrRoute
	}
	if isString || len(b) < 9 {
		return ErrWire
	}
	e := be.Uint64(b[1:])
	if e == 0 {
		return ErrWire
	}
	switch b[0] {
	case MsgCursorClear:
		if len(b) != 9 {
			return ErrWire
		}
		t.ClearThrough(e)
	case MsgCursorPolicy:
		if len(b) != 10 {
			return ErrWire
		}
		o := input.CursorOwner(b[9])
		if o != input.CursorInVideo && o != input.CursorSeparate {
			return ErrWire
		}
		t.Policy(e, o)
	case MsgCursorState:
		if len(b) < 19 || len(b) > 27+MaxCursorPayload {
			return ErrWire
		}
		seq := be.Uint64(b[9:])
		s := input.CursorShape{Kind: input.CursorKind(b[18])}
		if seq == 0 || b[17] != bit(s.Kind != input.CursorHidden) {
			return ErrWire
		}
		switch s.Kind {
		case input.CursorHidden:
			if len(b) != 19 {
				return ErrWire
			}
		case input.CursorSystem:
			if len(b) != 20 {
				return ErrWire
			}
			s.System = b[19]
		case input.CursorRGBA:
			if len(b) <= 27 {
				return ErrWire
			}
			s.Width, s.Height, s.HotX, s.HotY = be.Uint16(b[19:]), be.Uint16(b[21:]), be.Uint16(b[23:]), be.Uint16(b[25:])
			if s.Width == 0 || s.Width > input.CursorLimit || s.Height == 0 || s.Height > input.CursorLimit || s.HotX >= s.Width || s.HotY >= s.Height {
				return ErrWire
			}
			raw := bytes.NewReader(b[27:])
			r, err := zlib.NewReader(raw)
			if err != nil {
				return ErrWire
			}
			n := int64(s.Width) * int64(s.Height) * 4
			s.RGBA, err = io.ReadAll(io.LimitReader(r, n+1))
			r.Close()
			if err != nil || int64(len(s.RGBA)) != n || raw.Len() != 0 {
				return ErrWire
			}
		default:
			return ErrWire
		}
		if !s.Valid() {
			return ErrWire
		}
		t.State(e, seq, &s)
	default:
		return ErrWire
	}
	return nil
}
