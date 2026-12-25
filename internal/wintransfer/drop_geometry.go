package wintransfer

import (
	"errors"
	"fmt"
	"math"

	"landremote/internal/input"
)

var (
	ErrStaleDropGeometry   = errors.New("drop geometry is stale or unavailable")
	ErrInvalidDropGeometry = errors.New("invalid drop geometry")
)

// DropGeometryState is the host's current mapping for one captured monitor.
// Video excludes letterboxing, Monitor is in physical virtual-desktop pixels.
// Advance the revision on every source, viewport, scale-mode or topology change,
// even when the new dimensions happen to match the old ones.
type DropGeometryState struct {
	GeometryRevision uint64
	Video, Monitor   input.Rect
}

// DropCoordinateRequest carries the revision of the frame the sender saw.
type DropCoordinateRequest struct {
	GeometryRevision uint64
	X, Y             int32
}

type StaleDropGeometryError struct {
	Active, Incoming uint64
}

func (e *StaleDropGeometryError) Error() string {
	return fmt.Sprintf("%v (active %d, incoming %d)", ErrStaleDropGeometry, e.Active, e.Incoming)
}

func (*StaleDropGeometryError) Unwrap() error { return ErrStaleDropGeometry }

// ValidateDropRevision reserves zero for missing geometry. An unversioned
// request cannot opt out of checking by supplying the current dimensions.
func ValidateDropRevision(active, incoming uint64) error {
	if active == 0 || active != incoming {
		return &StaleDropGeometryError{active, incoming}
	}
	return nil
}

func validDropRect(r input.Rect) bool {
	return r.Width > 0 && r.Height > 0 &&
		int64(r.X)+int64(r.Width)-1 <= math.MaxInt32 &&
		int64(r.Y)+int64(r.Height)-1 <= math.MaxInt32
}

// ClampPoint constrains an already physical point to the selected monitor,
// never the bounding box of the desktop (which can contain gaps).
func (g DropGeometryState) ClampPoint(req DropCoordinateRequest) (int32, int32, error) {
	if err := ValidateDropRevision(g.GeometryRevision, req.GeometryRevision); err != nil {
		return 0, 0, err
	}
	r := g.Monitor
	if !validDropRect(r) {
		return 0, 0, ErrInvalidDropGeometry
	}
	return max(r.X, min(req.X, r.X+(r.Width-1))), max(r.Y, min(req.Y, r.Y+(r.Height-1))), nil
}

// MapPoint maps encoded pixels like the viewer's dropGeometry.mapPoint, with
// first and last pixels aligned. Reject black bars before any hit testing.
func (g DropGeometryState) MapPoint(req DropCoordinateRequest) (int32, int32, error) {
	if err := ValidateDropRevision(g.GeometryRevision, req.GeometryRevision); err != nil {
		return 0, 0, err
	}
	v, m := g.Video, g.Monitor
	if !validDropRect(v) || !validDropRect(m) {
		return 0, 0, ErrInvalidDropGeometry
	}
	dx, dy := int64(req.X)-int64(v.X), int64(req.Y)-int64(v.Y)
	if dx < 0 || dy < 0 || dx >= int64(v.Width) || dy >= int64(v.Height) {
		return 0, 0, input.ErrOutside
	}
	scale := func(offset int64, src, dst int32) int32 {
		if src == 1 {
			return 0
		}
		return int32((offset*int64(dst-1) + int64(src-1)/2) / int64(src-1))
	}
	return m.X + scale(dx, v.Width, m.Width), m.Y + scale(dy, v.Height, m.Height), nil
}
