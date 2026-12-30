package wintransfer

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"landremote/internal/dropwire"
	"landremote/internal/input"
	"landremote/internal/interactiondiag"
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

// FrameHistory belongs to one authenticated connection. A revision alone
// cannot prove that the sender saw a frame from the current capture source.
type FrameHistory struct {
	mu             sync.RWMutex
	epoch          uint64
	revision       uint64
	active         dropwire.Geometry
	records        map[uint64]dropwire.SentFrameRecord
	serials        [2048]uint64
	evictedThrough uint64
	next           int
}

func NewFrameHistory(epoch uint64) *FrameHistory {
	return &FrameHistory{epoch: epoch, records: make(map[uint64]dropwire.SentFrameRecord)}
}

// Activate invalidates all prior samples, including same-size recovery and
// A -> B -> A monitor transitions. A fresh revision is required on recovery.
func (h *FrameHistory) Activate(g dropwire.Geometry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.epoch == 0 || g.GeometryRevision <= h.revision {
		return ErrStaleDropGeometry
	}
	h.invalidate()
	h.revision = g.GeometryRevision
	if err := g.Validate(); err != nil {
		return err
	}
	h.active = g
	return nil
}

func (h *FrameHistory) invalidate() {
	if h.active.GeometryRevision != 0 {
		interactiondiag.Record(interactiondiag.Event{Stage: interactiondiag.GeometryInvalidated, GeometryRev: h.active.GeometryRevision})
	}
	h.active = dropwire.Geometry{}
	clear(h.records)
	clear(h.serials[:])
	h.next = 0
	h.evictedThrough = 0
}

// Invalidate is idempotent. Delayed notifications cannot retire a newer source.
func (h *FrameHistory) Invalidate(source, revision uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active.SourceID == source && h.active.GeometryRevision == revision {
		h.invalidate()
	}
}

func (h *FrameHistory) matches(id dropwire.CaptureIdentity) bool {
	return id.Validate() == nil && id.SessionEpoch == h.epoch && id.SourceID == h.active.SourceID &&
		id.GeometryRevision == h.active.GeometryRevision && id.CaptureSerial >= h.active.FirstCaptureSerial
}

// RecordSent runs after the last RTP write and active-track check. A partial
// write, stale sample or duplicate must not grant or refresh eligibility.
func (h *FrameHistory) RecordSent(id dropwire.CaptureIdentity, complete bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.matches(id) {
		return ErrStaleDropGeometry
	}
	if _, duplicate := h.records[id.CaptureSerial]; !complete || duplicate || id.CaptureSerial <= h.evictedThrough {
		return dropwire.ErrUnknownFrame
	}
	if len(h.records) == 0 {
		interactiondiag.Record(interactiondiag.Event{Stage: interactiondiag.GeometryFrameSent, GeometryRev: id.GeometryRevision, RequestID: id.CaptureSerial})
	}
	h.evictedThrough = max(h.evictedThrough, h.serials[h.next])
	delete(h.records, h.serials[h.next])
	h.serials[h.next] = id.CaptureSerial
	h.next = (h.next + 1) % len(h.serials)
	h.records[id.CaptureSerial] = dropwire.SentFrameRecord{Identity: id, Geometry: h.active, SentAt: time.Now()}
	return nil
}

// MapPoint checks the five-second Prepare budget. After Prepare, recheck the
// live source and revision without timing out an ongoing file transfer.
func (h *FrameHistory) MapPoint(id dropwire.CaptureIdentity, x, y int32) (int32, int32, error) {
	if h == nil {
		return 0, 0, ErrStaleDropGeometry
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.matches(id) {
		return 0, 0, ErrStaleDropGeometry
	}
	record, ok := h.records[id.CaptureSerial]
	if !ok {
		return 0, 0, dropwire.ErrUnknownFrame
	}
	if err := record.Validate(id, h.active, time.Now()); err != nil {
		return 0, 0, err
	}
	return record.Geometry.MapPoint(id, x, y)
}

func (h *FrameHistory) Current(id dropwire.CaptureIdentity) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.matches(id)
}
