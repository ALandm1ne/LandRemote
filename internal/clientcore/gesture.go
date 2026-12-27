package clientcore

import (
	"math"
	"time"

	"landremote/internal/input"
)

// Viewport is the committed Fit transform in physical pixels. Dest excludes
// system UI and letterboxing. Source is the sampled subset of Visible.
type Viewport struct {
	Source, Visible, Dest input.Rect
	Revision              uint64
	Holes                 []input.Rect
}

func validRect(r input.Rect) bool {
	return r.X >= 0 && r.Y >= 0 && r.Width > 0 && r.Height > 0 &&
		int64(r.X)+int64(r.Width) <= math.MaxInt32+1 && int64(r.Y)+int64(r.Height) <= math.MaxInt32+1
}

func (v Viewport) Map(x, y float64, revision uint64) (int32, int32, error) {
	s, d, vis := v.Source, v.Dest, v.Visible
	if revision == 0 || revision != v.Revision || !validRect(d) || !validRect(s) || !validRect(vis) ||
		s.X < vis.X || s.Y < vis.Y || int64(s.X)+int64(s.Width) > int64(vis.X)+int64(vis.Width) ||
		int64(s.Y)+int64(s.Height) > int64(vis.Y)+int64(vis.Height) {
		return 0, 0, input.ErrOutside
	}
	for _, h := range v.Holes {
		if !validRect(h) || x >= float64(h.X) && y >= float64(h.Y) &&
			x-float64(h.X) < float64(h.Width) && y-float64(h.Y) < float64(h.Height) {
			return 0, 0, input.ErrOutside
		}
	}
	axis := func(p float64, d0, d, s0, s int32) (int32, bool) {
		u := p - float64(d0)
		// Check membership before rounding, including NaN and infinity.
		if !(u >= 0 && u < float64(d)) {
			return 0, false
		}
		if d == 1 || s == 1 {
			return s0, true
		}
		return s0 + int32(math.Round(min(u, float64(d-1))*float64(s-1)/float64(d-1))), true
	}
	ex, xok := axis(x, d.X, d.Width, s.X, s.Width)
	ey, yok := axis(y, d.Y, d.Height, s.Y, s.Height)
	if !xok || !yok {
		return 0, 0, input.ErrOutside
	}
	return ex, ey, nil
}

func TrackpadGain(speed float64) float64 {
	t := min(1.0, max(0.0, (speed-70)/1030))
	return 0.4 + 2.8*t*t*(3-2*t)
}

// Trackpad is owned by one UI gesture stream. Cancel it on focus changes,
// extra fingers and system takeover. Down never emits a button edge.
type Trackpad struct {
	down, last                     time.Time
	startX, startY, x, y, velocity float64
	moving, active                 bool
}

func finite(x, y float64) bool {
	return !math.IsNaN(x) && !math.IsNaN(y) && !math.IsInf(x, 0) && !math.IsInf(y, 0)
}
func (g *Trackpad) Cancel() { *g = Trackpad{} }
func (g *Trackpad) Down(x, y float64, at time.Time) {
	if g.active || !finite(x, y) {
		g.Cancel()
		return
	}
	*g = Trackpad{active: true, down: at, last: at, startX: x, startY: y, x: x, y: y}
}

// Move returns unrounded deltas. Integrate in float until transmission.
func (g *Trackpad) Move(x, y float64, at time.Time) (float64, float64) {
	dt := at.Sub(g.last)
	if !g.active || dt < 0 || !finite(x, y) {
		g.Cancel()
		return 0, 0
	}
	if math.Hypot(x-g.startX, y-g.startY) > 7 {
		g.moving = true
	}
	if dt == 0 {
		return 0, 0
	}
	dx, dy := x-g.x, y-g.y
	g.x, g.y, g.last = x, y, at
	if dt > 40*time.Millisecond {
		g.velocity = 0
		return 0, 0
	}
	v := math.Hypot(dx, dy) / dt.Seconds()
	if !finite(v, 0) {
		g.Cancel()
		return 0, 0
	}
	g.velocity += (v - g.velocity) * (-math.Expm1(-float64(dt) / float64(18*time.Millisecond)))
	if !g.moving {
		return 0, 0
	}
	gain := TrackpadGain(g.velocity)
	return dx * gain, dy * gain
}

func (g *Trackpad) Up(x, y float64, at time.Time) bool {
	defer g.Cancel()
	g.Move(x, y, at)
	return g.active && !g.moving && at.Sub(g.down) <= 220*time.Millisecond
}
