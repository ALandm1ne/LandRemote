package dropwire

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

var testGeometry = Geometry{
	GeometryRevision: 2, SourceID: 3, FirstCaptureSerial: 4,
	EncodedWidth: 12, EncodedHeight: 10,
	Video: Rect{1, 2, 10, 6}, Monitor: Rect{-10, -6, 10, 6}, Flags: VerifiedPrimary | PixelsUpright,
}

func TestGeometryIdentityAndAge(t *testing.T) {
	g := testGeometry
	id := CaptureIdentity{1, 3, 2, 4}
	now := time.Now()
	r := SentFrameRecord{id, g, now}
	if err := r.Validate(id, g, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, elapsed := range []time.Duration{-1, 5*time.Second + 1} {
		if err := r.Validate(id, g, now.Add(elapsed)); !errors.Is(err, ErrUnknownFrame) {
			t.Errorf("age %v: %v", elapsed, err)
		}
	}
	for _, bad := range []CaptureIdentity{{0, 3, 2, 4}, {2, 3, 2, 4}, {1, 4, 2, 4}, {1, 3, 3, 4}, {1, 3, 2, 3}, {1, 3, 2, 5}} {
		if r.Validate(bad, g, now) == nil {
			t.Errorf("accepted unconfirmed frame %+v", bad)
		}
	}
	for _, change := range []func(*Geometry){
		func(g *Geometry) { g.SourceID++ },
		func(g *Geometry) { g.GeometryRevision++ },
		func(g *Geometry) { g.FirstCaptureSerial++ },
		func(g *Geometry) { g.Video.X++ },
		func(g *Geometry) { g.Monitor.Y++ },
	} {
		current := g
		change(&current)
		if !errors.Is(r.Validate(id, current, now), ErrStaleGeometry) {
			t.Errorf("accepted changed geometry %+v", current)
		}
	}
	for _, point := range [][2]int32{{0, 2}, {1, 1}, {11, 7}, {10, 8}, {math.MinInt32, math.MaxInt32}} {
		if _, _, err := g.MapPoint(id, point[0], point[1]); !errors.Is(err, ErrInvalidPoint) {
			t.Errorf("black bar %v: %v", point, err)
		}
	}
}

func TestGeometryBounds(t *testing.T) {
	for _, change := range []func(*Geometry){
		func(g *Geometry) { g.EncodedWidth = 10 },
		func(g *Geometry) { g.EncodedHeight = 0 },
		func(g *Geometry) { g.Video.X = -1 },
		func(g *Geometry) { g.Video.Height = 0 },
		func(g *Geometry) { g.Monitor.X = math.MaxInt32 },
		func(g *Geometry) { g.Monitor.Width = -1 },
		func(g *Geometry) { g.Flags = 1 },
		func(g *Geometry) { g.Flags = 7 },
		func(g *Geometry) { g.Rotation = 90 },
		func(g *Geometry) { g.FirstCaptureSerial = 0 },
		func(g *Geometry) { g.SourceID = 0 },
		func(g *Geometry) { g.GeometryRevision = 0 },
	} {
		g := testGeometry
		change(&g)
		if g.Validate() == nil {
			t.Errorf("accepted %+v", g)
		}
	}
	g := testGeometry
	g.EncodedWidth = math.MaxInt32 + 1
	g.Video = Rect{1, 0, math.MaxInt32, 1}
	g.Monitor = Rect{1, math.MinInt32, math.MaxInt32, 65536}
	x, y, err := g.MapPoint(CaptureIdentity{1, 3, 2, 4}, math.MaxInt32, 0)
	if err != nil || x != math.MaxInt32 || y != math.MinInt32 {
		t.Fatalf("extreme endpoints %d,%d: %v", x, y, err)
	}
}

func TestGeometryMappingProperties(t *testing.T) {
	rng := rand.New(rand.NewPCG(4, 3))
	// Independently round the continuous physical coordinate. Include
	// downscaling, upscaling, both endpoints and single-pixel input axes.
	want := func(pos, src, dst int32) int32 {
		if src == 1 {
			return 0
		}
		return int32(math.Round(float64(pos) * float64(dst-1) / float64(src-1)))
	}
	for i := range 1_000_000 {
		g := testGeometry
		g.EncodedWidth, g.EncodedHeight = 16384, 16384
		g.Video.Width, g.Video.Height = 1+rng.Int32N(16382), 1+rng.Int32N(16382)
		g.Monitor = Rect{rng.Int32N(32768) - 16384, rng.Int32N(32768) - 16384, 1 + rng.Int32N(32768), 1 + rng.Int32N(32768)}
		v, m := g.Video, g.Monitor
		dx, dy := rng.Int32N(v.Width), rng.Int32N(v.Height)
		switch i % 4 {
		case 0:
			dx, dy = 0, v.Height-1
		case 1:
			dx, dy = v.Width-1, 0
		}
		x, y, err := g.MapPoint(CaptureIdentity{1, 3, 2, 4}, v.X+dx, v.Y+dy)
		if err != nil || x != m.X+want(dx, v.Width, m.Width) || y != m.Y+want(dy, v.Height, m.Height) {
			t.Fatalf("offset %d,%d in %+v mapped to %d,%d: %v", dx, dy, g, x, y, err)
		}
	}
}
