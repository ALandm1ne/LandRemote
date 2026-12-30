package wintransfer

import (
	"errors"
	"sync"

	"landremote/internal/dropwire"
	"landremote/internal/interactiondiag"
)

// TargetDisposition describes preflight inspection only. OLE registration is
// a hint, never proof that a particular application accepts virtual files.
type TargetDisposition uint8

const (
	TargetDirectory TargetDisposition = iota + 1
	TargetOLECandidate
	TargetNoCompatibleApplication
	TargetAmbiguous
	TargetUnsafe
	TargetChanged
	TargetUnknown
)

// PlanFrameDrop never includes a secondary route. Downloads requires an
// explicit preflight choice for a verified application without a usable agent.
// In particular, invalid geometry and ambiguous Explorer views never get here.
func PlanFrameDrop(disposition TargetDisposition, agentReady, allowDownloads bool) (DropTargetClassification, error) {
	switch disposition {
	case TargetDirectory:
		return DropTargetDirectory, nil
	case TargetOLECandidate:
		if agentReady {
			return DropTargetOLEWindow, nil
		}
		fallthrough
	case TargetNoCompatibleApplication:
		if allowDownloads {
			return DropTargetFallbackDownloads, nil
		}
	}
	return "", ErrNoDropRoute
}

// FrameDropTarget is local-only. Close it on every exit. A successful ticket
// reservation takes ownership of the directory chain and retires the target.
type FrameDropTarget struct {
	ResolvedDropTarget
	X, Y      int32
	Hit, Root uintptr
	binding   *frameBinding
}

type frameBinding struct {
	mu       sync.Mutex
	history  *FrameHistory
	id       dropwire.CaptureIdentity
	encoded  dropPoint
	user     *UserContext
	observed FrameDropTarget
	recheck  func() error
	pin      *PinnedDirectory
	retired  bool
}

func (u *UserContext) ResolveFrameDrop(h *FrameHistory, id dropwire.CaptureIdentity, x, y int32, agentReady, allowDownloads bool) (*FrameDropTarget, error) {
	px, py, err := h.MapPoint(id, x, y)
	if err != nil {
		interactiondiag.Record(interactiondiag.Event{Stage: interactiondiag.GeometryFrameRejected, GeometryRev: id.GeometryRevision})
		return nil, err
	}
	b := &frameBinding{history: h, id: id, user: u, encoded: dropPoint{x, y}}
	target, err := u.inspectFrame(b, dropPoint{px, py}, agentReady, allowDownloads)
	if err != nil {
		return nil, errors.Join(err, b.release())
	}
	target.binding = b
	b.observed = target
	if err := target.Revalidate(); err != nil {
		return nil, errors.Join(err, target.Close())
	}
	interactiondiag.Record(interactiondiag.Event{Stage: interactiondiag.DropTargetVerified, GeometryRev: id.GeometryRevision})
	return &target, nil
}

func (t *FrameDropTarget) Revalidate() error {
	if t == nil || t.binding == nil {
		return ErrNoDropRoute
	}
	b := t.binding
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.validate(*t)
}

func (b *frameBinding) validate(t FrameDropTarget) error {
	if b.retired || t != b.observed || b.recheck == nil {
		return ErrNoDropRoute
	}
	if !b.history.Current(b.id) {
		return ErrStaleDropGeometry
	}
	if err := b.recheck(); err != nil {
		return err
	}
	if !b.history.Current(b.id) {
		return ErrStaleDropGeometry
	}
	return nil
}

func (b *frameBinding) release() error {
	b.retired = true
	if b.pin != nil {
		p := b.pin
		b.pin = nil
		return p.Close()
	}
	return nil
}

func (t *FrameDropTarget) Close() error {
	if t == nil || t.binding == nil {
		return nil
	}
	b := t.binding
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.release()
}
