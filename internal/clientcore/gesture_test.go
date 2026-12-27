package clientcore

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"landremote/internal/input"
)

func TestC3AnchorAndHoles(t *testing.T) {
	data, err := os.ReadFile("../../testdata/viewport-geometry-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	// Rectangles are [x,y,width,height]. A null result denotes rejection.
	var fixtures []struct {
		Name                  string
		Source, Visible, Dest [4]int32
		Holes                 [][4]int32
		Revision              uint64 `json:"revision,string"`
		Samples               []struct {
			Point    [2]float64
			Revision uint64 `json:"revision,string"`
			Expected *[2]int32
		}
	}
	if err := json.Unmarshal(data, &fixtures); err != nil || len(fixtures) == 0 {
		t.Fatalf("viewport golden: %v", err)
	}
	rect := func(v [4]int32) input.Rect { return input.Rect{X: v[0], Y: v[1], Width: v[2], Height: v[3]} }
	for _, f := range fixtures {
		t.Run(f.Name, func(t *testing.T) {
			viewport := Viewport{Source: rect(f.Source), Visible: rect(f.Visible), Dest: rect(f.Dest), Revision: f.Revision}
			for _, h := range f.Holes {
				viewport.Holes = append(viewport.Holes, rect(h))
			}
			if len(f.Samples) == 0 {
				t.Fatal("no samples")
			}
			for _, p := range f.Samples {
				x, y, err := viewport.Map(p.Point[0], p.Point[1], p.Revision)
				if p.Expected == nil {
					if err != input.ErrOutside {
						t.Errorf("mapped excluded point %v at rev %d to (%d,%d)", p.Point, p.Revision, x, y)
					}
				} else if err != nil || [2]int32{x, y} != *p.Expected {
					t.Errorf("map %v rev %d = (%d,%d) %v, want %v", p.Point, p.Revision, x, y, err, *p.Expected)
				}
			}
		})
	}
}

func TestViewportBounds(t *testing.T) {
	const top = math.MaxInt32
	corner := input.Rect{X: top - 1, Y: top - 1, Width: 2, Height: 2}
	v := Viewport{Source: corner, Visible: corner, Dest: corner, Revision: 1}
	x, y, err := v.Map(top+0.5, top+0.5, 1)
	if err != nil || x != top || y != top {
		t.Fatalf("last legal pixel %d %d %v", x, y, err)
	}
	for _, mutate := range []func(*Viewport){
		func(v *Viewport) { v.Dest.Width++ }, func(v *Viewport) { v.Source.Height++ },
		func(v *Viewport) { v.Source.X-- }, func(v *Viewport) { v.Visible.Height-- },
		func(v *Viewport) { v.Source.Width = 0 }, func(v *Viewport) { v.Visible.Y = -1 },
		func(v *Viewport) { v.Holes = []input.Rect{{Width: 1, Height: -1}} },
	} {
		bad := v
		mutate(&bad)
		if _, _, err := bad.Map(top, top, 1); err != input.ErrOutside {
			t.Fatalf("accepted invalid viewport %+v", bad)
		}
	}
	for _, bad := range []float64{math.NaN(), math.Inf(-1), math.Inf(1), top + 1} {
		if _, _, err := v.Map(bad, top, 1); err != input.ErrOutside {
			t.Fatalf("x %v", bad)
		}
		if _, _, err := v.Map(top, bad, 1); err != input.ErrOutside {
			t.Fatalf("y %v", bad)
		}
	}
}

func TestTrackpadVelocity(t *testing.T) {
	for _, p := range []struct{ speed, want float64 }{{0, .4}, {70, .4}, {327.5, .8375}, {585, 1.8}, {1100, 3.2}, {4000, 3.2}} {
		if got := TrackpadGain(p.speed); math.Abs(got-p.want) > 1e-12 {
			t.Errorf("gain(%v)=%v want %v", p.speed, got, p.want)
		}
	}
	var g Trackpad
	now := time.Unix(100, 0)
	g.Down(0, 0, now)
	// Samples at 18ms with speed 500 pt/s. After n time constants the
	// smoothed speed is 500*(1-exp(-n)), independent of direction.
	for n := 1; n <= 2; n++ {
		x, y := g.Move(5.4*float64(n), -7.2*float64(n), now.Add(time.Duration(n)*18*time.Millisecond))
		gain := TrackpadGain(500 * (1 - math.Exp(-float64(n))))
		if math.Abs(x-5.4*gain) > 1e-10 || math.Abs(y+7.2*gain) > 1e-10 {
			t.Fatalf("sample %d: %.10f %.10f", n, x, y)
		}
	}
	if dx, _ := g.Move(30, 0, now.Add(76*time.Millisecond)); dx <= 0 {
		t.Fatal("dropped 40 ms sample")
	}
	if dx, dy := g.Move(100, 0, now.Add(117*time.Millisecond)); dx != 0 || dy != 0 {
		t.Fatal("integrated across stale sample")
	}
	if dx, dy := g.Move(101, 0, now.Add(135*time.Millisecond)); dx != .4 || dy != 0 {
		t.Fatal("retained velocity after gap", dx, dy)
	}
}

func TestTrackpadTapAndCancel(t *testing.T) {
	now := time.Unix(100, 0)
	var g Trackpad
	g.Down(0, 0, now)
	if dx, dy := g.Move(0, 7, now.Add(time.Millisecond)); dx != 0 || dy != 0 {
		t.Fatal("sent subthreshold motion")
	}
	if !g.Up(0, 7, now.Add(220*time.Millisecond)) || g.Up(0, 7, now.Add(220*time.Millisecond)) {
		t.Fatal("tap boundary or duplicate click")
	}
	for name, change := range map[string]func(){
		"move lock":        func() { g.Move(5, 5, now.Add(time.Millisecond)) },
		"extra contact":    func() { g.Down(0, 0, now.Add(time.Millisecond)) },
		"cancel":           func() { g.Cancel() },
		"clock regression": func() { g.Move(0, 0, now.Add(-1)) },
		"nonfinite":        func() { g.Move(math.NaN(), 0, now) },
	} {
		g.Down(0, 0, now)
		change()
		if g.Up(0, 0, now.Add(10*time.Millisecond)) {
			t.Error("tap after", name)
		}
	}
	g.Down(0, 0, now)
	if g.Up(0, 0, now.Add(220*time.Millisecond+1)) {
		t.Fatal("long press became a tap")
	}
}
