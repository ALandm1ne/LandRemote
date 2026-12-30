package dropwire

import (
	"errors"
	"slices"

	"landremote/internal/clipboardwire"
)

var ErrProtocol = errors.New("drop protocol violation")

type Endpoint uint8

const (
	Viewer Endpoint = 1
	Host   Endpoint = 2
)

// Event is a validated transition. Ignore suppresses idempotent duplicates
// and late replies. CancelOperation tells the coordinator to close an active
// grant immediately. Neither Cancel nor a lost channel proves rollback.
type Event struct {
	Header
	Body            Body
	Offer           *clipboardwire.FileOffer
	Ignore          bool
	CancelOperation uint64
}

// Session validates both directions of a single authenticated channel.
// Serialize Accept at the ordered writer and reader. A protocol error retires
// this channel. The caller must cancel associated work and leave media intact.
// Grants, sent-frame history and local target identity must also be checked by
// the endpoint immediately before each side effect.
type Session struct {
	epoch                       uint64
	sequence                    [3]uint64
	policies                    [3]Policy
	geometry                    Geometry
	lastRevision                uint64
	lastOperation, lastTransfer uint64
	active                      *operation
	results                     [64]terminal
}

type terminal struct {
	operation uint64
	opcode    uint8
	result    Result
}

type operation struct {
	prepare                   Prepare
	assembler                 clipboardwire.FileOfferAssembler
	offer                     *clipboardwire.FileOffer
	ready                     Ready
	committed, revoked        bool
	diskReserved, contentOpen bool
	progress                  Result
	lastRequest               uint64
	pending                   map[uint64]*request
}

type request struct {
	pull      clipboardwire.FileContentPullReq
	responded bool
	offset    uint32
}

func NewSession(epoch uint64) *Session {
	return &Session{epoch: epoch}
}

// Close retires this channel and returns the pending operation and its
// local outcome, or zero if idle. After Commit, disconnection cannot prove
// that no data escaped. Never retry that operation on another route.
func (s *Session) Close() (uint64, Result) {
	a := s.active
	s.active = nil
	s.epoch = 0
	if a == nil {
		return 0, Result{}
	}
	r := a.progress
	r.Route = a.ready.Route
	if a.committed {
		r.State, r.Reason = StateUnknown, ReasonResultUnknown
	} else {
		r.State, r.Reason = StateFailed, ReasonAgentExit
	}
	return s.lastOperation, r
}

// Accept borrows the input just like Decode. Only the final OfferFrame sets
// Event.Offer. The returned copy cannot mutate pending range authorization.
// A protocol error may return a final local cancellation and outcome.
func (s *Session) Accept(from Endpoint, packet []byte) (Event, error) {
	h, body, err := Decode(packet)
	e := Event{Header: h, Body: body}
	if err != nil || h.Epoch != s.epoch || (from != Host && from != Viewer) ||
		h.Sequence != s.sequence[from]+1 || !allowedSender(from, body) || !s.apply(from, &e) {
		if id, result := s.Close(); id != 0 {
			return Event{CancelOperation: id, Body: result}, ErrProtocol
		}
		return Event{}, ErrProtocol
	}
	s.sequence[from] = h.Sequence
	return e, nil
}

func allowedSender(from Endpoint, body Body) bool {
	switch body.(type) {
	case Prepare, OfferFrame, Commit, clipboardwire.FileContentPullResp, clipboardwire.FileContentPullChunk:
		return from == Viewer
	case Policy, Cancel, clipboardwire.FileContentPullCancel:
		return true
	default:
		return from == Host
	}
}

func (s *Session) apply(from Endpoint, e *Event) bool {
	if e.Operation == 0 {
		return s.control(from, e)
	}
	if p, ok := e.Body.(Prepare); ok {
		src, dst := s.policies[Viewer], s.policies[Host]
		next := uint64(1)
		if s.lastOperation != 0 {
			next = s.lastOperation + 2
		}
		if s.active != nil || e.Operation <= s.lastOperation || e.Operation != next ||
			p.TransferID <= s.lastTransfer || p.SourceGrant != src.GrantRevision || p.TargetGrant != dst.GrantRevision ||
			p.AllowedRoutes & ^(src.routes()&dst.routes()) != 0 ||
			s.geometry.ValidatePoint(p.Identity(s.epoch), p.X, p.Y) != nil {
			return false
		}
		s.lastOperation, s.lastTransfer = e.Operation, p.TransferID
		s.active = &operation{prepare: p}
		return true
	}

	// Even after an outcome is evicted, its ID cannot start another action.
	slot := &s.results[(e.Operation>>1)%uint64(len(s.results))]
	if e.Operation != s.lastOperation || s.active == nil {
		r, ok := outcome(e.Body)
		e.Ignore = ok && *slot == (terminal{e.Operation, e.Opcode, r})
		return e.Ignore
	}
	a := s.active
	if r, ok := outcome(e.Body); ok {
		if !a.acceptResult(r, e.Opcode) {
			return false
		}
		if r.Terminal() {
			*slot = terminal{e.Operation, e.Opcode, r}
			s.active = nil
		}
		return true
	}
	if e.Opcode == OpCancel {
		s.revoke(e)
		return true
	}
	if a.revoked {
		// Frames already queued in the opposite direction cannot restore a
		// revoked grant, even if the other endpoint has yet to observe Cancel.
		e.Ignore = true
		return true
	}
	return a.advance(e)
}

func (s *Session) revoke(e *Event) {
	if a := s.active; a != nil && !a.revoked {
		a.revoked = true
		a.assembler.Reset()
		a.pending = nil
		e.CancelOperation = s.lastOperation
	}
}

func (s *Session) control(from Endpoint, e *Event) bool {
	switch v := e.Body.(type) {
	case Policy:
		old := s.policies[from]
		if v == old {
			e.Ignore = true
			return true
		}
		if v.GrantRevision <= old.GrantRevision || v.PolicyRevision < old.PolicyRevision {
			return false
		}
		s.policies[from] = v
		s.revoke(e)
		return true
	case Geometry:
		if v.GeometryRevision <= s.lastRevision {
			return false
		}
		s.lastRevision, s.geometry = v.GeometryRevision, v
	case GeometryInvalidate:
		if v.GeometryRevision != s.geometry.GeometryRevision || v.SourceID != s.geometry.SourceID {
			e.Ignore = true
			return true
		}
		s.geometry = Geometry{}
	default:
		return false
	}
	if a := s.active; a != nil && !a.diskReserved && !a.contentOpen {
		s.revoke(e)
	}
	return true
}

func (a *operation) advance(e *Event) bool {
	p := a.prepare
	switch v := e.Body.(type) {
	case OfferFrame:
		if a.offer != nil || [32]byte(v[digestOffset:metadataOffset]) != p.MetadataSHA256 {
			return false
		}
		offer, err := a.assembler.Push(v)
		if err != nil {
			return false
		}
		if offer != nil {
			if p.ValidateOffer(*offer) != nil {
				return false
			}
			a.offer = offer
			snapshot := *offer
			snapshot.Entries = slices.Clone(offer.Entries)
			e.Offer = &snapshot
		}
	case Ready:
		if a.offer == nil || a.ready.Route != 0 || v.SourceGrant != p.SourceGrant ||
			v.TargetGrant != p.TargetGrant || v.TransferID != p.TransferID || v.Route&p.AllowedRoutes == 0 {
			return false
		}
		a.ready = v
	case Commit:
		if Ready(v) != a.ready {
			return false
		}
		e.Ignore = a.committed
		a.committed = true
	case DiskRoute:
		if !a.committed || a.ready.Route != RouteDirectory || a.diskReserved ||
			v.TransferID != p.TransferID || v.TargetGrant != p.TargetGrant {
			return false
		}
		a.diskReserved = true
	case ContentOpen:
		if !a.committed || a.ready.Route != RouteVirtualOLE || a.contentOpen || v.TargetGrant != p.TargetGrant {
			return false
		}
		a.contentOpen = true
		a.pending = make(map[uint64]*request)
	case clipboardwire.FileFrame:
		return a.contentOpen && a.acceptRange(e, v)
	default:
		return false
	}
	return true
}

// Clipboardwire.FileClient handles payload reassembly and digest checks.
// Track only the four outstanding credits here, with no second payload cache.
func (a *operation) acceptRange(e *Event, f clipboardwire.FileFrame) bool {
	r := f.Request()
	if r.ValidateFor(*a.offer) != nil {
		return false
	}
	if _, ok := f.(clipboardwire.FileContentPullReq); ok {
		if r.RequestID <= a.lastRequest || len(a.pending) >= clipboardwire.MaxFileRequests {
			return false
		}
		a.lastRequest = r.RequestID
		a.pending[r.RequestID] = &request{pull: r}
		return true
	}
	req := a.pending[r.RequestID]
	if req == nil {
		e.Ignore = r.RequestID <= a.lastRequest
		return e.Ignore
	}
	if req.pull != r {
		return false
	}
	switch m := f.(type) {
	case clipboardwire.FileContentPullResp:
		if req.responded {
			return false
		}
		req.responded = true
	case clipboardwire.FileContentPullChunk:
		if !req.responded || m.Position != req.offset {
			return false
		}
		req.offset += uint32(len(m.Data))
		if req.offset == r.Length {
			delete(a.pending, r.RequestID)
		}
	case clipboardwire.FileContentPullCancel:
		delete(a.pending, r.RequestID)
	default:
		return false
	}
	return true
}

func outcome(body Body) (Result, bool) {
	switch v := body.(type) {
	case Result:
		return v, true
	case ExtractDone:
		return Result(v), true
	}
	return Result{}, false
}

func (a *operation) acceptResult(r Result, opcode uint8) bool {
	prev := a.progress
	total := uint32(a.prepare.EntryCount)
	if r.Route != a.ready.Route || r.DeliveredFiles > total ||
		r.EvidenceFlags&prev.EvidenceFlags != prev.EvidenceFlags ||
		r.BytesProvided < prev.BytesProvided || r.DeliveredFiles < prev.DeliveredFiles ||
		(r.State == StateCompleted && r.DeliveredFiles != total) ||
		(r.State == StatePartial && r.DeliveredFiles >= total) {
		return false
	}
	if !a.committed {
		return r.EvidenceFlags == 0 && (r.State == StateRejected || r.State == StateCancelled || r.State == StateFailed)
	}
	if !a.diskReserved && r.EvidenceFlags&diskEvidence != 0 {
		return false
	}
	if !a.contentOpen && r.EvidenceFlags&(EvidenceStreamIssued|EvidenceBytesProvided|EvidenceAsyncStarted|EvidenceFullContentCoverage) != 0 {
		return false
	}
	if r.EvidenceFlags&EvidenceFullContentCoverage != 0 &&
		(r.DeliveredFiles != total || r.BytesProvided < a.prepare.TotalBytes) {
		return false
	}
	if opcode == OpExtractDone && prev.State == 0 {
		return false
	}
	if prev.State != 0 && r.Terminal() && opcode != OpExtractDone {
		return false
	}
	if prev.State == StateExtracting && r.State == StateAccepted {
		return false
	}
	a.progress = r
	return true
}
