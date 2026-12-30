// Package interactiondiag keeps a bounded, in-memory causal trace. There are
// deliberately no string, byte slice, handle, path or error fields.
package interactiondiag

import (
	"crypto/rand"
	"encoding/binary"
	"sync"
	"time"
)

const (
	Capacity        = 2048
	SummaryCapacity = 64
)

const (
	SourceEnumerationBegin uint16 = iota + 1
	SourceIdentityBound
	SourceSequenceChanged
	SourceRecheckBegin
	SourceRecheckValid
	SourceRecheckTimeout
	SourceRevoked
	OfferFirstFragment
	OfferAssembled
	OfferStaged
	OfferRevokeReceived
	PublicationQueued
	PublicationNativeStarted
	PublicationNativeReturned
	PublicationCommitted
	PublicationRetired
	PublicationReconciled
	StreamOpen
	StreamReadBegin
	StreamRangeBegin
	StreamRangeComplete
	StreamRangeCancel
	StreamReadFailed
	StreamWriteFailed
	StreamRelease
	MarshalCreated
	MarshalClaimed
	MarshalConsumed
	MarshalReleased
	PipeEnqueue
	PipeExpired
	PipeWriteFailed
	PipeDisconnected
	GeometryInvalidated
	GeometryFrameIssued
	GeometryFrameSent
	GeometryFramePresented
	GeometryFrameRejected
	DropPrepare
	DropReady
	DropCommit
	DropTargetVerified
	DropOLEEntered
	DropContentOpen
	DropExtractBegin
	DropExtractEnd
	DropResult
	TicketReserved
	TicketClaimed
	TicketPublishBegin
	TicketPublished
	TicketAborted
	AgentStarted
	AgentAuthFailed
	AgentExitConfirmed
	AgentExitUnknown
	MaintenanceDrainFailed
	LeaseGranted
	LeaseRetired
)

type Event struct {
	Trace                                                   uint64
	Role                                                    uint8
	Instance, EventSequence, ParentSequence, TimeMonoUS     uint64
	Operation, PublishRev, GrantRev, GeometryRev, RequestID uint64
	Stage, Cause                                            uint16
	HRESULT, Win32, FileIndex                               uint32
	Offset                                                  uint64
	Expected, Actual, QueueMS, ElapsedMS                    uint32
}
type InteractionEvent = Event

type Summary struct{ FirstFailure, Terminal Event }
type Snapshot struct {
	Events          []Event
	FirstFailures   []Event
	Summaries       []Summary
	DroppedFailures uint64
}

type key struct{ trace, operation uint64 }
type Recorder struct {
	mu                    sync.Mutex
	start                 time.Time
	trace, instance, next uint64
	role                  uint8
	events                [Capacity]Event
	first                 map[key]Event
	summaries             [SummaryCapacity]Summary
	finished, dropped     uint64
}

func NewTrace() uint64 {
	var b [8]byte
	rand.Read(b[:])
	return max(1, binary.LittleEndian.Uint64(b[:]))
}

// New starts a process-local clock domain. Pass the same ephemeral Trace on
// events from one grant, and a unique Operation per overlapping operation.
func New(role uint8) *Recorder {
	return &Recorder{start: time.Now(), trace: NewTrace(), instance: NewTrace(), role: role, first: make(map[key]Event)}
}

var Default = New(0)

func Record(e Event) uint64 { return Default.Record(e) }
func Fail(e Event) uint64   { return Default.Fail(e) }
func Finish(e Event) uint64 { return Default.Finish(e) }

func (r *Recorder) Record(e Event) uint64 { return r.append(e, false, false) }

// Fail pins only the first irreversible failure until Finish.
func (r *Recorder) Fail(e Event) uint64   { return r.append(e, true, false) }
func (r *Recorder) Finish(e Event) uint64 { return r.append(e, false, true) }

func (r *Recorder) append(e Event, failure, terminal bool) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.Trace == 0 {
		e.Trace = r.trace
	}
	if e.Role == 0 {
		e.Role = r.role
	}
	r.next++
	e.Instance, e.EventSequence = r.instance, r.next
	e.TimeMonoUS = uint64(max(0, time.Since(r.start).Microseconds()))
	r.events[(r.next-1)%Capacity] = e
	k := key{e.Trace, e.Operation}
	if failure && r.first[k].EventSequence == 0 {
		if len(r.first) < Capacity {
			r.first[k] = e
		} else {
			r.dropped++
		}
	}
	if terminal {
		r.summaries[r.finished%SummaryCapacity] = Summary{r.first[k], e}
		r.finished++
		delete(r.first, k)
	}
	return e.EventSequence
}

func recent[T any](a []T, n uint64) []T {
	l := uint64(len(a))
	if n < l {
		return append([]T(nil), a[:n]...)
	}
	return append(append(make([]T, 0, l), a[n%l:]...), a[:n%l]...)
}

func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Snapshot{Events: recent(r.events[:], r.next), Summaries: recent(r.summaries[:], r.finished), DroppedFailures: r.dropped}
	for _, e := range r.first {
		s.FirstFailures = append(s.FirstFailures, e)
	}
	return s
}
