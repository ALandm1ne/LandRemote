package dropwire

import (
	"errors"
	"math"
	"time"
)

var (
	ErrInvalidGeometry = errors.New("invalid drop geometry")
	ErrStaleGeometry   = errors.New("stale drop geometry")
	ErrUnknownFrame    = errors.New("unconfirmed or expired drop frame")
	ErrInvalidPoint    = errors.New("drop point outside video")
)

const (
	VerifiedPrimary = 1 << iota
	PixelsUpright
)

const MaxFrameAge = 5 * time.Second

// CaptureIdentity is scoped to the authenticated signaling epoch. Neither
// the viewer's layout revision nor a frame counter alone identifies a sample.
type CaptureIdentity struct {
	SessionEpoch     uint64
	SourceID         uint64
	GeometryRevision uint64
	CaptureSerial    uint64
}

func (id CaptureIdentity) Validate() error {
	if id.SessionEpoch == 0 || id.SourceID == 0 || id.GeometryRevision == 0 || id.CaptureSerial == 0 {
		return ErrUnknownFrame
	}
	return nil
}

type Rect struct {
	X, Y, Width, Height int32
}

func (r Rect) valid() bool {
	return r.Width > 0 && r.Height > 0 &&
		int64(r.X)+int64(r.Width)-1 <= math.MaxInt32 &&
		int64(r.Y)+int64(r.Height)-1 <= math.MaxInt32
}

// Geometry binds the video area (without black bars) to physical pixels.
type Geometry struct {
	GeometryRevision            uint64
	SourceID                    uint64
	FirstCaptureSerial          uint64
	EncodedWidth, EncodedHeight uint32
	Video, Monitor              Rect
	Rotation, Flags             uint16
}

func (g Geometry) Validate() error {
	v := g.Video
	if g.GeometryRevision == 0 || g.SourceID == 0 || g.FirstCaptureSerial == 0 ||
		g.Rotation != 0 || g.Flags != VerifiedPrimary|PixelsUpright ||
		!v.valid() || !g.Monitor.valid() || v.X < 0 || v.Y < 0 ||
		int64(v.X)+int64(v.Width) > int64(g.EncodedWidth) ||
		int64(v.Y)+int64(v.Height) > int64(g.EncodedHeight) {
		return ErrInvalidGeometry
	}
	return nil
}

func (g Geometry) validateFrame(id CaptureIdentity) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if id.SourceID != g.SourceID || id.GeometryRevision != g.GeometryRevision {
		return ErrStaleGeometry
	}
	if id.Validate() != nil || id.CaptureSerial < g.FirstCaptureSerial {
		return ErrUnknownFrame
	}
	return nil
}

func (g Geometry) ValidatePoint(id CaptureIdentity, x, y int32) error {
	if err := g.validateFrame(id); err != nil {
		return err
	}
	v := g.Video
	if x < v.X || y < v.Y || x-v.X >= v.Width || y-v.Y >= v.Height {
		return ErrInvalidPoint
	}
	return nil
}

// MapPoint maps endpoints exactly. The host must also validate the sample
// against its sent-frame records before performing any window hit test.
func (g Geometry) MapPoint(id CaptureIdentity, x, y int32) (int32, int32, error) {
	if err := g.ValidatePoint(id, x, y); err != nil {
		return 0, 0, err
	}
	scale := func(offset, src, dst int32) int32 {
		if src == 1 {
			return 0
		}
		return int32((int64(offset)*int64(dst-1) + int64(src-1)/2) / int64(src-1))
	}
	v, m := g.Video, g.Monitor
	return m.X + scale(x-v.X, v.Width, m.Width), m.Y + scale(y-v.Y, v.Height, m.Height), nil
}

type SentFrameRecord struct {
	Identity CaptureIdentity
	Geometry Geometry
	SentAt   time.Time
}

func (r SentFrameRecord) Validate(id CaptureIdentity, current Geometry, now time.Time) error {
	if r.Geometry != current {
		return ErrStaleGeometry
	}
	if r.Identity != id || r.SentAt.IsZero() || now.Before(r.SentAt) || now.Sub(r.SentAt) > MaxFrameAge {
		return ErrUnknownFrame
	}
	return current.validateFrame(id)
}

type GeometryInvalidate struct {
	GeometryRevision uint64
	SourceID         uint64
	Reason           uint16
}

func (v GeometryInvalidate) Validate() error {
	if v.GeometryRevision == 0 || v.SourceID == 0 || v.Reason > ReasonDesktopChanged {
		return ErrInvalidFrame
	}
	return nil
}
