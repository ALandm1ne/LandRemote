package windrop

import (
	"cmp"
	"context"
	"io"
	"slices"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	diag "landremote/internal/interactiondiag"
)

type ExtractionState struct {
	Generation                                           uint64
	AsyncStarted, AsyncEnded, DropReturned, DropAccepted bool
	DescriptorIssued                                     bool
	StreamsIssued, OpenStreams                           uint32
	BytesProvided                                        uint64
	FilesCovered                                         uint32
	LastProgress, HardDeadline                           time.Time
	EndHRESULT, EndEffect                                uint32
}

type extraction struct {
	ExtractionState
	files  []coverage
	failed bool
}

const maxIntervals = 1024

type interval struct{ start, end uint64 }
type coverage struct {
	size          uint64
	ranges        []interval
	full, unknown bool
}

// add merges overlapping or adjacent half-open intervals. Reads through
// clones share this coverage, independently of the cumulative byte count.
func (c *coverage) add(start uint64, n uint32) bool {
	if c.full || c.unknown || start > c.size || uint64(n) > c.size-start {
		return false
	}
	if c.size == 0 {
		c.full = true
		return true
	}
	if n == 0 {
		return false
	}
	end := start + uint64(n)
	i, _ := slices.BinarySearchFunc(c.ranges, start, func(a interval, b uint64) int {
		return cmp.Compare(a.end, b)
	})
	j := i
	for j < len(c.ranges) && c.ranges[j].start <= end {
		start = min(start, c.ranges[j].start)
		end = max(end, c.ranges[j].end)
		j++
	}
	if i == j && len(c.ranges) >= maxIntervals {
		// Continue serving bytes without making an unprovable completion claim.
		c.ranges = nil
		c.unknown = true
		return false
	}
	if start == 0 && end == c.size {
		c.ranges = nil
		c.full = true
		return true
	}
	c.ranges = slices.Replace(c.ranges, i, j, interval{start, end})
	return false
}

func (o *operation) canAccess(probe bool) bool {
	if !o.valid() {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.liveLocked(time.Now()) && !o.failed && !o.AsyncEnded &&
		(o.phase == contentAuthorized || probe && (o.phase == inOLE || o.phase == targetVerified))
}

// Pull updates the idle deadline for large IStream reads spanning multiple
// successful refills. Only the COM Read callback may count delivered bytes.
func (o *operation) Pull(ctx context.Context, req clipboardwire.FileContentPullReq) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.ValidateFor(o.req.Offer) != nil || !o.canAccess(false) {
		return nil, ErrDenied
	}
	b, err := o.req.Source.Pull(ctx, req)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if len(b) != int(req.Length) {
		return nil, io.ErrUnexpectedEOF
	}
	if !o.canAccess(false) {
		return nil, ErrDenied
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if !o.liveLocked(now) || o.failed || o.AsyncEnded {
		return nil, ErrDenied
	}
	o.LastProgress = now
	o.deadline = now.Add(time.Minute)
	return b, nil
}

func (o *operation) descriptor() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase == contentAuthorized {
		o.DescriptorIssued = true
		o.result.EvidenceFlags |= dropwire.EvidenceDescriptorExposed
	}
}

func (o *operation) open(index uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase != contentAuthorized || index >= uint32(len(o.files)) {
		return
	}
	o.StreamsIssued++
	o.OpenStreams++
	o.result.EvidenceFlags |= dropwire.EvidenceStreamIssued
	if o.StreamsIssued == 1 {
		o.record(diag.DropExtractBegin)
	}
	if o.files[index].add(0, 0) {
		o.coveredLocked(time.Now())
	}
	if o.result.State == dropwire.StateAccepted {
		o.result.State = dropwire.StateExtracting
		o.progress <- o.result
	}
}

func (o *operation) release(_ uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase == retired || o.OpenStreams == 0 {
		return
	}
	o.OpenStreams--
	o.completeLocked()
}

func (o *operation) read(index uint32, offset uint64, n uint32) {
	o.observeRead(index, offset, n, time.Now())
}

func (o *operation) observeRead(index uint32, offset uint64, n uint32, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.liveLocked(now) || o.phase != contentAuthorized || o.OpenStreams == 0 || index >= uint32(len(o.files)) || n == 0 {
		return
	}
	c := &o.files[index]
	if offset > c.size || uint64(n) > c.size-offset {
		return
	}
	o.BytesProvided += uint64(n)
	o.result.BytesProvided = o.BytesProvided
	o.result.EvidenceFlags |= dropwire.EvidenceBytesProvided
	o.LastProgress = now
	o.deadline = now.Add(time.Minute)
	if c.add(offset, n) {
		o.coveredLocked(now)
	}
}

func (o *operation) coveredLocked(now time.Time) {
	o.FilesCovered++
	o.result.DeliveredFiles = o.FilesCovered
	o.LastProgress = now
	o.deadline = now.Add(time.Minute)
	if o.FilesCovered == uint32(len(o.files)) {
		o.result.EvidenceFlags |= dropwire.EvidenceFullContentCoverage
	}
}

func (o *operation) asyncStart() bool {
	if !o.canAccess(false) {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.AsyncStarted || o.phase != contentAuthorized {
		return false
	}
	o.AsyncStarted = true
	o.result.EvidenceFlags |= dropwire.EvidenceAsyncStarted
	return true
}

func (o *operation) asyncEnd(hr, effect uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.AsyncStarted || o.AsyncEnded || o.phase == retired {
		return
	}
	o.AsyncEnded = true
	o.EndHRESULT, o.EndEffect = hr, effect
	e := o.event(diag.DropExtractEnd)
	e.HRESULT, e.Actual = hr, effect
	if int32(hr) < 0 || effect != dropwire.EffectCopy {
		o.failed = true
		e.Cause = dropwire.ReasonExtractionFailure
		diag.Fail(e)
	} else {
		diag.Record(e)
	}
	o.completeLocked()
}

func (o *operation) failedRead(hr uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase != contentAuthorized || o.failed {
		return
	}
	o.failed = true
	e := o.event(diag.StreamReadFailed)
	e.HRESULT, e.Cause = hr, dropwire.ReasonExtractionFailure
	diag.Fail(e)
	o.completeLocked()
}

func (o *operation) completeLocked() {
	if !o.DropAccepted || o.phase == retired {
		return
	}
	switch {
	case o.failed:
		o.finishLocked(dropwire.StateFailedAfterAccept, dropwire.ReasonExtractionFailure, nil)
	case o.AsyncStarted && !o.AsyncEnded:
		return
	case o.FilesCovered == uint32(len(o.files)) && (o.AsyncEnded || o.OpenStreams == 0):
		if !o.AsyncEnded {
			o.record(diag.DropExtractEnd)
		}
		o.finishLocked(dropwire.StateCompleted, dropwire.ReasonNone, nil)
	case o.AsyncEnded:
		o.finishLocked(dropwire.StateUnknown, dropwire.ReasonResultUnknown, nil)
	}
}
