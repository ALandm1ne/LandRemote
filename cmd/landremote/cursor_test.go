package main

import (
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
	"math/rand"
	"sync/atomic"
	"testing"
)

type fakeCursor struct {
	value atomic.Pointer[input.CursorShape]
}

func (f *fakeCursor) Sample() *input.CursorShape { return f.value.Load() }
func TestViewerCursorReset(t *testing.T) {
	for _, which := range []string{"visibility", "presentation", "focus", "disconnect", "revoke"} {
		t.Run(which, func(t *testing.T) {
			connected := true
			v := viewerInput{send: func([]byte) error { return nil }, focused: true, connected: func() bool { return connected }}
			v.cursor.Policy(1, input.CursorInVideo)
			if v.cursorView().Owner != 0 {
				t.Fatal("early policy")
			}
			v.presented(true, winmedia.FrameTag{Epoch: 1, Serial: 1}, true)
			if v.cursorView().Owner != input.CursorInVideo {
				t.Fatal("missing override")
			}
			switch which {
			case "visibility":
				v.visibility(false)
			case "presentation":
				v.presented(false, winmedia.FrameTag{}, false)
			case "focus":
				v.event(winmedia.ViewerEvent{})
			case "disconnect":
				connected = false
			case "revoke":
				inputwire.DispatchCursor(&v.cursor, true, false, inputwire.CursorClear(1))
			}
			if v.cursorView().Owner != 0 {
				t.Fatal("override survived loss")
			}
		})
	}
}

func TestCursorWireBudgetReduction(t *testing.T) {
	s := input.CursorShape{Kind: input.CursorRGBA, Width: 128, Height: 128, HotX: 127, HotY: 126, RGBA: make([]byte, 128*128*4)}
	r := rand.New(rand.NewSource(1))
	r.Read(s.RGBA)
	if _, err := inputwire.CursorState(1, 1, s); err == nil {
		t.Fatal("expected incompressible payload above budget")
	}
	half := halfCursor(&s)
	if !half.Valid() || half.Width != 64 || half.Height != 64 || half.HotX != 63 || half.HotY != 63 {
		t.Fatal("invalid scaled shape")
	}
	if _, err := inputwire.CursorState(1, 1, half); err != nil {
		t.Fatal(err)
	}
}
