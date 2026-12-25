package inputwire

import (
	"bytes"
	"compress/zlib"
	"landremote/internal/input"
	"reflect"
	"testing"
)

func TestCursorRecords(t *testing.T) {
	var timeline input.CursorTimeline
	timeline.Present(1)
	dispatch := func(b []byte) error { return DispatchCursor(&timeline, true, false, b) }
	if err := dispatch(CursorPolicy(1, input.CursorSeparate)); err != nil {
		t.Fatal(err)
	}
	for i, s := range []input.CursorShape{{}, {Kind: input.CursorSystem, System: input.IBeam}, {Kind: input.CursorRGBA, Width: 2, Height: 3, HotX: 1, HotY: 2, RGBA: bytes.Repeat([]byte{160, 42, 95, 1}, 6)}} {
		seq := uint64(i + 1)
		b, err := CursorState(1, seq, s)
		if err != nil {
			t.Fatal(err)
		}
		if err = dispatch(b); err != nil {
			t.Fatal(err)
		}
		got := timeline.View()
		if got.Owner != input.CursorSeparate || got.Seq != seq || !reflect.DeepEqual(s, *got.Shape) {
			t.Fatal(got)
		}
	}
	if err := dispatch(CursorClear(1)); err != nil || timeline.View().Owner != 0 {
		t.Fatal("clear", err)
	}
}
func TestCursorRecordRejections(t *testing.T) {
	var c input.CursorTimeline
	base, _ := CursorState(3, 1, input.CursorShape{Kind: input.CursorRGBA, Width: 1, Height: 1, RGBA: make([]byte, 4)})
	mutate := func(i int, v byte) []byte { b := bytes.Clone(base); b[i] = v; return b }
	zip := func(size int) []byte {
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		w.Write(make([]byte, size))
		w.Close()
		return append(bytes.Clone(base[:27]), z.Bytes()...)
	}
	for _, b := range [][]byte{nil, {MsgCursorState}, CursorPolicy(0, input.CursorSeparate), CursorPolicy(3, 9), append(CursorClear(1), 0), append(CursorPolicy(3, 1), 0), base[:26], base[:len(base)-1], mutate(8, 0), mutate(16, 0), mutate(17, 2), mutate(17, 0), mutate(18, 3), mutate(20, 129), mutate(22, 0), mutate(24, 1), mutate(26, 1), append(bytes.Clone(base), 1), append(bytes.Clone(base), make([]byte, MaxCursorPayload)...), zip(3), zip(5), zip(200000), append(mutate(18, 1)[:19], 255)} {
		if DispatchCursor(&c, true, false, b) != ErrWire {
			t.Fatalf("accepted malformed %x", b[:min(30, len(b))])
		}
	}
	if DispatchCursor(&c, false, false, base) != ErrRoute || DispatchCursor(&c, true, true, base) != ErrWire || DispatchCursor(nil, true, false, base) != ErrRoute {
		t.Fatal("channel binding/type not enforced")
	}
	if _, err := CursorState(1, 1, input.CursorShape{Kind: input.CursorRGBA, Width: 129, Height: 1}); err == nil {
		t.Fatal("invalid shape encoded")
	}
}
