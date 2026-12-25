package wintransfer

import (
	"errors"
	"math"
	"testing"

	"landremote/internal/input"
)

func TestValidateDropRevision(t *testing.T) {
	const high = 1<<60 + 17
	for _, rev := range []uint64{1, high, math.MaxUint64} {
		if err := ValidateDropRevision(rev, rev); err != nil {
			t.Fatalf("matching revision %d: %v", rev, err)
		}
	}
	for _, revisions := range [][2]uint64{
		{0, 0}, {0, 1}, {1, 0}, {high, high - 1}, {high, high + 1}, {high, 17}, {1, math.MaxUint64},
	} {
		active, incoming := revisions[0], revisions[1]
		err := ValidateDropRevision(active, incoming)
		var stale *StaleDropGeometryError
		if !errors.Is(err, ErrStaleDropGeometry) || !errors.As(err, &stale) ||
			stale.Active != active || stale.Incoming != incoming || err.Error() == "" {
			t.Errorf("revisions %v: %v", revisions, err)
		}
	}
}

func TestStaleDropNeverReachesWindowOrDownloads(t *testing.T) {
	g := DropGeometryState{
		GeometryRevision: 7,
		Video:            input.Rect{Width: 1920, Height: 1080},
		Monitor:          input.Rect{Width: 1920, Height: 1080},
	}
	old := DropCoordinateRequest{GeometryRevision: 7, X: 100, Y: 200}
	for _, change := range []string{"resolution", "scale mode", "new monitor", "invalidated"} {
		g.GeometryRevision++
		switch change {
		case "resolution":
			g.Monitor.Width = 2560
		case "new monitor":
			g.Monitor.X = -2560
		case "invalidated":
			g.Video = input.Rect{}
		}
		// A nil context would fail if either path attempted to impersonate.
		got, err := (*UserContext)(nil).ResolveDropRequest(g, old, true, true)
		if !errors.Is(err, ErrStaleDropGeometry) || got != (ResolvedDropTarget{}) {
			t.Errorf("%s: %+v, %v", change, got, err)
		}
		if _, _, err := g.ClampPoint(old); !errors.Is(err, ErrStaleDropGeometry) {
			t.Errorf("%s clamped a stale point: %v", change, err)
		}
		old.GeometryRevision = g.GeometryRevision
	}
}

func TestMapDropPoint(t *testing.T) {
	g := DropGeometryState{
		GeometryRevision: 2,
		Video:            input.Rect{X: 2, Y: 4, Width: 3840, Height: 2160},
		Monitor:          input.Rect{X: -7680, Y: -400, Width: 7680, Height: 4320},
	}
	for _, tc := range []struct{ x, y, wantX, wantY int32 }{
		{2, 4, -7680, -400}, {3841, 2163, -1, 3919}, {3, 5, -7678, -398},
		{1922, 1084, -3839, 1761},
	} {
		x, y, err := g.MapPoint(DropCoordinateRequest{2, tc.x, tc.y})
		if err != nil || x != tc.wantX || y != tc.wantY {
			t.Errorf("%+v: (%d,%d), %v", tc, x, y, err)
		}
	}
	for _, p := range [][2]int32{{1, 4}, {3842, 4}, {2, 3}, {2, 2164}, {math.MinInt32, math.MaxInt32}} {
		if _, _, err := g.MapPoint(DropCoordinateRequest{2, p[0], p[1]}); !errors.Is(err, input.ErrOutside) {
			t.Errorf("accepted letterbox point %v: %v", p, err)
		}
	}
	g.Video = input.Rect{Width: 1, Height: 3}
	g.Monitor = input.Rect{X: 498, Y: -2, Width: 9, Height: 2}
	if x, y, err := g.MapPoint(DropCoordinateRequest{2, 0, 1}); err != nil || x != 498 || y != -1 {
		t.Fatal("singleton axis and half-pixel rounding", x, y, err)
	}
}

func TestClampDropToSelectedMonitor(t *testing.T) {
	left := input.Rect{X: -1080, Y: -240, Width: 1080, Height: 1920}
	right := input.Rect{X: 1920, Y: 350, Width: 1200, Height: 800}
	edge := input.Rect{X: math.MaxInt32 - 1, Y: math.MinInt32, Width: 2, Height: 1}
	for _, tc := range []struct {
		monitor            input.Rect
		x, y, wantX, wantY int32
	}{
		{left, -300, 20, -300, 20},
		{left, math.MinInt32, math.MinInt32, -1080, -240},
		{left, 0, 1680, -1, 1679},
		{right, -1, 0, 1920, 350},
		{right, math.MaxInt32, math.MaxInt32, 3119, 1149},
		{edge, math.MaxInt32, 0, math.MaxInt32, math.MinInt32},
	} {
		g := DropGeometryState{GeometryRevision: 1, Monitor: tc.monitor}
		x, y, err := g.ClampPoint(DropCoordinateRequest{1, tc.x, tc.y})
		if err != nil || x != tc.wantX || y != tc.wantY {
			t.Errorf("%+v: (%d,%d), %v", tc, x, y, err)
		}
	}
}

func TestInvalidDropBounds(t *testing.T) {
	valid := input.Rect{Width: math.MaxInt32, Height: math.MaxInt32}
	req := DropCoordinateRequest{1, math.MaxInt32 - 1, math.MaxInt32 - 1}
	g := DropGeometryState{1, valid, valid}
	if x, y, err := g.MapPoint(req); err != nil || x != req.X || y != req.Y {
		t.Fatal("large coordinate arithmetic", x, y, err)
	}
	for _, bad := range []input.Rect{
		{}, {Width: -1, Height: 1}, {Width: 1, Height: 0},
		{X: math.MaxInt32, Width: 2, Height: 1}, {Y: math.MaxInt32, Width: 1, Height: 2},
	} {
		for _, state := range []DropGeometryState{{1, valid, bad}, {1, bad, valid}} {
			if _, _, err := state.MapPoint(req); !errors.Is(err, ErrInvalidDropGeometry) {
				t.Errorf("invalid geometry %+v: %v", state, err)
			}
		}
		g.Monitor = bad
		if _, _, err := g.ClampPoint(req); !errors.Is(err, ErrInvalidDropGeometry) {
			t.Errorf("clamp accepted %+v: %v", bad, err)
		}
	}
}
