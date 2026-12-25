package input_test

import (
	"math"
	"slices"
	"testing"

	"landremote/internal/input"
)

func TestCoalesceMotionDuringDrag(t *testing.T) {
	f := newFixture(t)
	r := input.Rect{X: -1920, Y: -100, Width: 1920, Height: 1080}
	f.h.CaptureChanged(r)
	f.h.Grant()
	f.present(t)
	move := func(i int32) input.Event {
		return input.Event{Kind: input.Absolute, X: r.X + i%r.Width, Y: r.Y + i%r.Height}
	}
	const n = 1 << 16
	queue := make([]input.Event, 0, 2*n+4)
	for i := range n {
		queue = append(queue, move(int32(i)))
	}
	down := input.Event{Kind: input.Button, Code: 5, Down: true, X: -1, Y: 979}
	up := input.Event{Kind: input.Button, Code: 5, X: math.MaxInt32, Y: math.MinInt32}
	scroll := input.Event{Kind: input.Wheel, X: -2, Y: 3}
	queue = append(queue, down)
	for i := range n {
		queue = append(queue, move(int32(i)))
	}
	queue = append(queue, scroll, move(0), up)
	got := r.CoalesceMotion(queue)
	want := []input.Event{move(n - 1), down, move(n - 1), scroll, move(0), up}
	if !slices.Equal(got, want) {
		t.Fatalf("coalesced %d events into %d, expected %v", len(queue), len(got), want)
	}
	for i, e := range got {
		f.apply(t, e)
		state := f.d.State()
		if i == 1 && (state.X != 65535 || state.Y != 65535 || !state.Buttons[5]) {
			t.Fatal("lost button position")
		}
		if i == 3 && (!state.Buttons[5] || state.WheelX != -2 || state.WheelY != 3) {
			t.Fatal("interrupted drag")
		}
	}
	if s := f.d.State(); !s.Neutral() || s.X != 0 || s.Y != 0 || s.Applied != len(want)+1 {
		t.Fatalf("off-screen release moved the cursor or left button down: %+v", s)
	}

	for _, barrier := range []input.Event{
		{Kind: input.Absolute, X: 0, Y: 10}, {Kind: input.Absolute, Code: 1, X: -1},
		{Kind: input.Absolute, Down: true, X: -1}, backspace, scroll, {Kind: input.Relative, X: math.MaxInt32},
	} {
		events := []input.Event{move(1), barrier, barrier, move(2)}
		if !slices.Equal(r.CoalesceMotion(slices.Clone(events)), events) {
			t.Fatalf("lost barrier: %+v", barrier)
		}
	}
}

func TestDisplayBounds(t *testing.T) {
	f := newFixture(t)
	f.h.Grant()
	for _, r := range []input.Rect{{}, {Width: 1}, {Height: 1}, {Width: -1, Height: 1}, {Width: 2, Height: -1}} {
		f.h.CaptureChanged(r)
		if _, ok := f.h.IssueFrame(); ok {
			t.Fatal("empty target issued frame")
		}
		if _, _, ok := r.Clamp(0, 0); ok {
			t.Fatal("clamped into an empty target")
		}
	}
	r := input.Rect{X: -2000, Y: -500, Width: 2000, Height: 1000}
	f.h.CaptureChanged(r)
	f.present(t)
	for _, tc := range []struct{ x, y, cx, cy int32 }{
		{-2001, -501, -2000, -500}, {0, 500, -1, 499}, {math.MinInt32, 0, -2000, 0}, {-5, math.MaxInt32, -5, 499},
	} {
		if x, y, ok := r.Clamp(tc.x, tc.y); !ok || x != tc.cx || y != tc.cy {
			t.Fatalf("clamp %+v -> %d %d %v", tc, x, y, ok)
		}
		for _, e := range []input.Event{
			{Kind: input.Absolute, X: tc.x, Y: tc.y},
			{Kind: input.Button, Code: 1, Down: true, X: tc.x, Y: tc.y},
		} {
			if err := f.h.Input(f.frame.Epoch, e); err != input.ErrOutside {
				t.Fatalf("off-screen event: %v", err)
			}
		}
	}
	if f.d.State().Applied != 0 {
		t.Fatal("outside hits were injected")
	}
}

func FuzzPointerBounds(f *testing.F) {
	for _, seed := range [][6]int32{
		{-1920, -1080, 1920, 1080, -1, -1}, {0, 0, 0, 0, 5, 6}, {-30, -50, 1, 1, 500, 500},
		{math.MinInt32, math.MaxInt32, math.MaxInt32, 2, math.MaxInt32, math.MinInt32},
		{0, 0, math.MaxInt32, math.MaxInt32, 123, 456},
	} {
		f.Add(seed[0], seed[1], seed[2], seed[3], seed[4], seed[5])
	}
	f.Fuzz(func(t *testing.T, left, top, w, h, x, y int32) {
		r := input.Rect{X: left, Y: top, Width: w, Height: h}
		cx, cy, ok := r.Clamp(x, y)
		if ok != (w > 0 && h > 0) {
			t.Fatal("extent validity")
		}
		if !ok {
			return
		}
		check := func(p, v, origin, size int32) int64 {
			d := int64(p) - int64(origin)
			want := max(int64(0), min(int64(size)-1, int64(v)-int64(origin)))
			if d != want {
				t.Fatalf("offset %d, expected %d", d, want)
			}
			return d * 65535 / max(1, int64(size)-1)
		}
		nx, ny := check(cx, x, left, w), check(cy, y, top, h)
		fx := newFixture(t)
		fx.h.CaptureChanged(r)
		fx.h.Grant()
		fx.present(t)
		before := input.Event{Kind: input.Absolute, X: left, Y: top}
		after := input.Event{Kind: input.Absolute, X: cx, Y: cy}
		if got := r.CoalesceMotion([]input.Event{before, after}); len(got) != 1 || got[0] != after {
			t.Fatal("lost final position")
		}
		fx.apply(t, after)
		if s := fx.d.State(); s.X != nx || s.Y != ny {
			t.Fatalf("mapped to (%d,%d), want (%d,%d)", s.X, s.Y, nx, ny)
		}
	})
}
