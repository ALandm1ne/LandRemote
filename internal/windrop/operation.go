package windrop

import (
	"context"
	"sync"
	"time"

	"landremote/internal/dropwire"
	diag "landremote/internal/interactiondiag"
)

const (
	dragDrop       = 0x00040100 // DRAGDROP_S_DROP
	dragCancel     = 0x00040101
	leftButton     = 1
	queryContinue  = 1
	giveFeedback   = 2
	enterTarget    = 3
	leaveTarget    = 4
	cancelObserved = 5
	keepDragging   = 0
	dropNow        = 1
	cancelDrag     = 2
)

type phase uint8

const (
	preparing phase = iota
	prepared
	armed
	inOLE
	targetVerified
	committing
	contentAuthorized
	cancelling
	retired
)

type operation struct {
	req                         PrepareRequest
	ctx                         context.Context
	revoke                      context.CancelFunc
	ready, start, done, stopped chan struct{}
	progress                    chan Result
	targetMu                    sync.RWMutex
	target                      target

	mu       sync.Mutex
	phase    phase
	deadline time.Time
	extraction
	result Result
	err    error
}

func newOperation(req PrepareRequest, now time.Time) *operation {
	ctx, cancel := context.WithCancel(context.Background())
	o := &operation{
		req: req, ctx: ctx, revoke: cancel, deadline: now.Add(3 * time.Second),
		ready: make(chan struct{}), start: make(chan struct{}), done: make(chan struct{}), stopped: make(chan struct{}),
		progress: make(chan Result, 2),
		result:   Result{Route: dropwire.RouteVirtualOLE},
	}
	o.Generation = req.Operation
	o.HardDeadline = req.LeaseDeadline
	o.files = make([]coverage, len(req.Offer.Entries))
	for i, entry := range req.Offer.Entries {
		o.files[i].size = uint64(entry.Size)
	}
	return o
}

func (o *operation) event(stage uint16) diag.Event {
	return diag.Event{Operation: o.req.Operation, Stage: stage, GrantRev: o.req.Prepare.TargetGrant, GeometryRev: o.req.Prepare.GeometryRevision}
}
func (o *operation) record(stage uint16) { diag.Record(o.event(stage)) }

// A watchdog is independent of the OLE message loop. Even with a stationary
// cursor or hung target it can revoke the local lease and release Begin.
func (o *operation) watch() {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-o.done:
			return
		case <-ticker.C:
			o.mu.Lock()
			live, begun := o.liveLocked(time.Now()), o.phase >= armed
			o.mu.Unlock()
			if !live {
				return
			}
			if begun {
				if !o.valid() {
					return
				}
			} else if !o.req.Current() {
				o.stop(dropwire.ReasonStaleGrant, ErrDenied)
				return
			}
		}
	}
}

func (o *operation) liveLocked(now time.Time) bool {
	if o.phase == retired {
		return false
	}
	if !now.Before(o.HardDeadline) {
		o.stopLocked(dropwire.ReasonLeaseExpired, context.DeadlineExceeded)
	} else if !now.Before(o.deadline) {
		o.stopLocked(dropwire.ReasonTimeout, context.DeadlineExceeded)
	}
	return o.phase != retired
}

func (o *operation) valid() bool {
	if o.ctx.Err() != nil {
		return false
	}
	if !o.req.Current() {
		o.stop(dropwire.ReasonStaleGrant, ErrDenied)
		return false
	}
	o.targetMu.RLock()
	valid := o.ctx.Err() == nil && o.target.valid()
	o.targetMu.RUnlock()
	if !valid {
		o.stop(dropwire.ReasonTargetChanged, ErrDenied)
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.liveLocked(time.Now())
}

func (o *operation) stop(reason uint16, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopLocked(reason, err)
}

func (o *operation) stopLocked(reason uint16, err error) {
	switch {
	case o.phase == retired:
		return
	case o.phase >= inOLE:
		// A cancellation request cannot prove that another process did
		// nothing, even if it has not yet reported a successful read.
		o.finishLocked(dropwire.StateUnknown, reason, err)
	case reason == dropwire.ReasonCancelledByUser:
		o.finishLocked(dropwire.StateCancelled, reason, err)
	default:
		o.finishLocked(dropwire.StateFailed, reason, err)
	}
}

func (o *operation) finishLocked(state uint8, reason uint16, err error) {
	o.phase = retired
	o.revoke()
	o.result.State, o.result.Reason, o.err = state, reason, err
	e := o.event(diag.DropResult)
	e.Cause, e.HRESULT, e.Actual, e.Expected = reason, o.result.HRESULT, o.result.EvidenceFlags, uint32(state)
	if reason != 0 && state != dropwire.StateCancelled {
		diag.Fail(e)
	}
	diag.Finish(e)
	close(o.done)
}

func (o *operation) enter() bool {
	if !o.valid() {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase != armed || !o.liveLocked(time.Now()) {
		return false
	}
	o.phase = inOLE
	o.deadline = time.Now().Add(15 * time.Second)
	o.result.EvidenceFlags |= dropwire.EvidenceEnteredOLE
	o.record(diag.DropOLEEntered)
	return true
}

// The native source passes the actual notified window at EnterTarget, and
// the physical cursor hit at release. Neither is inferred from the offered
// coordinates. Only a verified, copy-only release can authorize ContentOpen.
func (o *operation) callback(kind, keys uint32, hwnd uintptr) int {
	if !o.valid() {
		return cancelDrag
	}
	id := o.target.identity()
	o.mu.Lock()
	if kind == enterTarget && (hwnd != id.Window || hwnd == 0) {
		// DragEnterTarget can reenter while ContentOpen is in flight.
		// A failing callback alone cannot revoke an already issued reference.
		o.stopLocked(dropwire.ReasonTargetChanged, ErrDenied)
		o.mu.Unlock()
		return cancelDrag
	}
	if (o.phase != inOLE && o.phase != targetVerified) || !o.liveLocked(time.Now()) {
		o.mu.Unlock()
		return cancelDrag
	}
	switch kind {
	case giveFeedback:
		o.mu.Unlock()
		return keepDragging
	case enterTarget:
		o.phase = targetVerified
		o.record(diag.DropTargetVerified)
		o.mu.Unlock()
		return keepDragging
	case leaveTarget:
		o.phase = inOLE
		o.mu.Unlock()
		return keepDragging
	case cancelObserved:
		// Ask OLE to acknowledge Escape or conflicting buttons below.
	case queryContinue:
		if keys == leftButton {
			o.mu.Unlock()
			return keepDragging
		}
		if keys == 0 && o.phase == targetVerified && hwnd == id.Hit && hwnd != 0 {
			o.phase = committing
			o.mu.Unlock()
			ok := o.req.ContentOpen(dropwire.ContentOpen{TargetGrant: o.req.Prepare.TargetGrant, ExtractionGeneration: o.Generation})
			if !ok || !o.valid() {
				o.stop(dropwire.ReasonStaleGrant, ErrDenied)
				return cancelDrag
			}
			o.mu.Lock()
			defer o.mu.Unlock()
			if o.phase != committing || !o.liveLocked(time.Now()) {
				return cancelDrag
			}
			o.record(diag.DropContentOpen)
			o.phase = contentAuthorized
			o.deadline = time.Now().Add(time.Minute)
			return dropNow
		}
	}
	// Let DoDragDrop confirm a clean CANCEL. No subsequent callback may
	// approve a release if the target ignored cancellation.
	o.phase = cancelling
	o.mu.Unlock()
	return cancelDrag
}

func (o *operation) returned(hr, effect uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.DropReturned || !o.liveLocked(time.Now()) {
		return
	}
	o.DropReturned = true
	o.result.HRESULT = hr
	if effect == dropwire.EffectCopy {
		o.result.Effect = effect
	}
	switch {
	case hr == dragDrop && effect == dropwire.EffectCopy && o.phase == contentAuthorized:
		o.DropAccepted = true
		o.result.EvidenceFlags |= dropwire.EvidenceDropAccepted
		o.result.State = dropwire.StateAccepted
		if o.StreamsIssued != 0 || o.AsyncStarted {
			o.result.State = dropwire.StateExtracting
		}
		if o.StreamsIssued == 0 {
			o.deadline = time.Now().Add(time.Minute)
		}
		o.completeLocked()
		if o.phase != retired {
			o.progress <- o.result
		}
	case o.StreamsIssued != 0 || o.AsyncStarted:
		o.finishLocked(dropwire.StateUnknown, dropwire.ReasonResultUnknown, nil)
	case hr == dragCancel && effect == 0:
		o.finishLocked(dropwire.StateCancelled, dropwire.ReasonCancelledByUser, nil)
	case hr == dragDrop && effect == 0:
		o.finishLocked(dropwire.StateRejected, dropwire.ReasonUnsupported, nil)
	default:
		o.finishLocked(dropwire.StateUnknown, dropwire.ReasonResultUnknown, nil)
	}
}
