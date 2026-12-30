package wintransfer

import (
	"errors"
	"slices"
	"sync"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/interactiondiag"
	"landremote/internal/transfer"
)

var ErrDropTicket = errors.New("invalid or unavailable directory ticket")

// DirectoryGrant binds the operation, both grants, the frame and the exact
// metadata. The connection owner checks it against current policy and grants.
type DirectoryGrant struct {
	Epoch, Operation, PolicyRevision uint64
	Prepare                          dropwire.Prepare
}

// TicketOffer is the transfer-v1 message corresponding to a validated group.
// Neither the sender nor the wire protocol learns the pinned path.
func TicketOffer(p dropwire.Prepare, metadata clipboardwire.FileOffer) (transfer.Offer, error) {
	if p.AllowedRoutes&dropwire.RouteDirectory == 0 || p.ValidateOffer(metadata) != nil {
		return transfer.Offer{}, ErrDropTicket
	}
	o := transfer.Offer{TargetKind: transfer.DropTicket, TransferID: p.TransferID, Files: make([]transfer.OfferFile, len(metadata.Entries))}
	for i, e := range metadata.Entries {
		o.Files[i] = transfer.OfferFile{FileID: uint32(i + 1), Name: e.Name, Size: e.Size}
	}
	if err := o.Validate(); err != nil {
		return transfer.Offer{}, err
	}
	return o, nil
}

// TicketStore wraps the ordinary store only for an authenticated connection
// with negotiated directory tickets. There is one active drop per direction.
type TicketStore struct {
	Store
	mu                           sync.Mutex
	epoch, lastOperation, lastID uint64
	pending                      DirectoryGrant
	active                       *DiskRouteTicket
	authorize                    func(DirectoryGrant) bool
	closed                       bool
}

// authorize must be a fast, non-reentrant check of connection, desktop,
// operation, source/target grants and policy. A missing check denies all tickets.
func NewTicketStore(user *UserContext, epoch uint64, authorize func(DirectoryGrant) bool) *TicketStore {
	return &TicketStore{Store: Store{User: user}, epoch: epoch, authorize: authorize}
}

// ObservePrepare protects the sender's ID while the host resolves a target.
// Ordinary transfers can proceed with later IDs during this interval. If the
// operation selects OLE or is cancelled its ID remains unusable.
func (s *TicketStore) ObservePrepare(g DirectoryGrant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || g.Epoch == 0 || g.Epoch != s.epoch || g.Operation&1 == 0 || g.PolicyRevision == 0 ||
		g.Operation <= s.lastOperation || g.Prepare.TransferID <= max(s.lastID, s.pending.Prepare.TransferID) ||
		g.Prepare.Validate() != nil || s.authorize == nil || !s.authorize(g) {
		return ErrDropTicket
	}
	if s.active != nil {
		switch s.active.Status().State {
		case TicketReserved, TicketClaimed:
			return ErrDropTicket
		}
	}
	s.lastID = max(s.lastID, s.pending.Prepare.TransferID)
	s.pending, s.lastOperation = g, g.Operation
	return nil
}

// Resolve prevents an ordinary Offer from reinterpreting a reserved ID. IDs
// are monotonic in the viewer namespace. Clipboard staging has its own high bit.
func (s *TicketStore) Resolve(o transfer.Offer) (string, error) {
	s.mu.Lock()
	if s.closed || o.TargetKind == transfer.DropTicket || o.TransferID == s.pending.Prepare.TransferID ||
		o.TransferID&1 != 0 && o.TransferID <= s.lastID {
		s.mu.Unlock()
		return "", ErrDropTicket
	}
	if o.TransferID&1 != 0 && o.TransferID>>63 == 0 {
		s.lastID = o.TransferID
	}
	s.mu.Unlock()
	return s.Store.Resolve(o)
}

type TicketState uint8

const (
	TicketReserved TicketState = iota + 1
	TicketClaimed
	TicketCompleted
	TicketAborted
)

type TicketStatus struct {
	State          TicketState
	Reason         uint16
	ClaimDeadline  time.Time
	PublishStarted bool
	PublishedFiles uint32
}

// DiskRouteTicket owns the directory chain from Commit until final cleanup.
// Receiver I/O is serialized. Revocation competes with the final rename under
// mu, so a successful rename is always counted even if the following Ack fails.
type DiskRouteTicket struct {
	mu        sync.Mutex
	grant     DirectoryGrant
	files     []transfer.OfferFile
	history   *FrameHistory
	pin       *PinnedDirectory
	authorize func(DirectoryGrant) bool
	status    TicketStatus
	timer     *time.Timer
	creating  bool
}

func (t *DiskRouteTicket) Status() TicketStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

func (t *DiskRouteTicket) DiskRoute() dropwire.DiskRoute {
	p := t.grant.Prepare
	return dropwire.DiskRoute{TransferID: p.TransferID, TargetGrant: p.TargetGrant, ClaimTimeoutMS: dropwire.ClaimTimeoutMS}
}

// Result is available after Finish or Abort. Rename is the publication
// boundary. Even lost acknowledgements cannot undo delivered files.
func (t *DiskRouteTicket) Result() (dropwire.Result, bool) {
	s := t.Status()
	if s.State != TicketCompleted && s.State != TicketAborted {
		return dropwire.Result{}, false
	}
	r := dropwire.Result{Route: dropwire.RouteDirectory, DeliveredFiles: s.PublishedFiles, Reason: s.Reason}
	if s.PublishStarted {
		r.EvidenceFlags |= dropwire.EvidenceDiskPublishStarted
	}
	if s.PublishedFiles > 0 {
		r.EvidenceFlags |= dropwire.EvidenceDiskPublished
	}
	switch {
	case int(s.PublishedFiles) == len(t.files):
		r.State, r.Effect = dropwire.StateCompleted, dropwire.EffectCopy
	case s.PublishedFiles > 0:
		r.State = dropwire.StatePartial
	default:
		r.State = dropwire.StateFailed
	}
	return r, true
}

func (t *DiskRouteTicket) event(stage uint16) interactiondiag.Event {
	return interactiondiag.Event{
		Operation: t.grant.Operation, GeometryRev: t.grant.Prepare.GeometryRevision,
		GrantRev: t.grant.Prepare.TargetGrant, Stage: stage, Cause: t.status.Reason,
		Expected: uint32(len(t.files)), Actual: t.status.PublishedFiles,
	}
}

// Reserve runs after an exact Ready/Commit match, before sending DiskRoute.
// Call ObservePrepare before resolving the target. The caller owns target
// until Reserve succeeds, including any failure to revalidate the window.
func (s *TicketStore) Reserve(target *FrameDropTarget, g DirectoryGrant, metadata clipboardwire.FileOffer, commit dropwire.Commit) (*DiskRouteTicket, error) {
	p := g.Prepare
	if g.Epoch == 0 || g.Epoch != s.epoch || g.Operation&1 == 0 || g.PolicyRevision == 0 ||
		target == nil || target.binding == nil || s.authorize == nil || s.User == nil ||
		commit != (dropwire.Commit{SourceGrant: p.SourceGrant, TargetGrant: p.TargetGrant, TransferID: p.TransferID, Route: dropwire.RouteDirectory, Effect: dropwire.EffectCopy}) {
		return nil, ErrDropTicket
	}
	o, err := TicketOffer(p, metadata)
	if err != nil {
		return nil, err
	}
	b := target.binding
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pin == nil || b.user != s.User || b.id != p.Identity(g.Epoch) || b.encoded != (dropPoint{p.X, p.Y}) ||
		(target.Route != DropTargetDirectory && target.Route != DropTargetFallbackDownloads) || !s.authorize(g) {
		return nil, ErrDropTicket
	}
	if err := b.validate(*target); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.pending != g || !s.authorize(g) || !b.history.Current(b.id) {
		return nil, ErrDropTicket
	}
	const ttl = time.Millisecond * dropwire.ClaimTimeoutMS
	t := &DiskRouteTicket{
		grant: g, files: o.Files, history: b.history, pin: b.pin, authorize: s.authorize,
		status: TicketStatus{State: TicketReserved, ClaimDeadline: time.Now().Add(ttl)},
	}
	b.pin = nil
	b.retired = true
	s.active, s.lastID, s.pending = t, max(s.lastID, p.TransferID), DirectoryGrant{}
	interactiondiag.Record(t.event(interactiondiag.TicketReserved))
	t.mu.Lock()
	t.timer = time.AfterFunc(ttl, t.expire)
	t.mu.Unlock()
	return t, nil
}

func (s *TicketStore) Close() error {
	s.mu.Lock()
	s.closed = true
	t := s.active
	s.mu.Unlock()
	if t != nil {
		return t.Abort()
	}
	return nil
}

func (s *TicketStore) BeginReceive(o transfer.Offer) (transfer.ReceiveTransaction, error) {
	if o.TargetKind != transfer.DropTicket || o.Validate() != nil {
		return nil, ErrDropTicket
	}
	s.mu.Lock()
	t, closed := s.active, s.closed
	s.mu.Unlock()
	if t == nil || closed || o.TransferID != t.grant.Prepare.TransferID || !slices.Equal(t.files, o.Files) {
		return nil, ErrDropTicket
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != TicketReserved {
		return nil, ErrDropTicket
	}
	if err := t.claimable(); err != nil {
		return nil, err
	}
	if err := t.pin.checkClaim(); err != nil {
		reason := uint16(dropwire.ReasonUnsafeTarget)
		if errors.Is(err, ErrDropSessionMismatch) {
			reason = dropwire.ReasonDesktopChanged
		}
		return nil, errors.Join(ErrDropTicket, err, t.abort(reason))
	}
	if err := t.claimable(); err != nil {
		return nil, err
	}
	t.timer.Stop()
	t.status.State = TicketClaimed
	interactiondiag.Record(t.event(interactiondiag.TicketClaimed))
	return t, nil
}

func (t *DiskRouteTicket) claimable() error {
	if !time.Now().Before(t.status.ClaimDeadline) {
		return errors.Join(ErrDropTicket, t.abort(dropwire.ReasonLeaseExpired))
	}
	return t.checkGrant()
}

func (t *DiskRouteTicket) checkGrant() error {
	if !t.history.Current(t.grant.Prepare.Identity(t.grant.Epoch)) {
		return errors.Join(ErrStaleDropGeometry, t.abort(dropwire.ReasonStaleGeometry))
	}
	if !t.authorize(t.grant) {
		return errors.Join(ErrDropTicket, t.abort(dropwire.ReasonStaleGrant))
	}
	return nil
}

func (t *DiskRouteTicket) Validate() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != TicketClaimed {
		return ErrDropTicket
	}
	return t.checkGrant()
}

func (t *DiskRouteTicket) Create(f transfer.OfferFile) (*transfer.Incoming, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	i := t.status.PublishedFiles
	if t.status.State != TicketClaimed || t.creating || int(i) >= len(t.files) || f != t.files[i] {
		return nil, ErrDropTicket
	}
	if err := t.checkGrant(); err != nil {
		return nil, err
	}
	incoming, err := t.pin.create(t, f)
	if err == nil {
		t.creating = true
	}
	return incoming, err
}

func (t *DiskRouteTicket) Finish() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != TicketClaimed || int(t.status.PublishedFiles) != len(t.files) {
		return ErrDropTicket
	}
	t.status.State = TicketCompleted
	err := t.pin.Close()
	if err != nil {
		t.status.Reason = dropwire.ReasonDiskFailure
		interactiondiag.Fail(t.event(interactiondiag.DropResult))
	}
	interactiondiag.Finish(t.event(interactiondiag.DropResult))
	return err
}

func (t *DiskRouteTicket) expire() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State == TicketReserved {
		_ = t.abort(dropwire.ReasonLeaseExpired)
	}
}

func (t *DiskRouteTicket) Abort() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.abort(dropwire.ReasonDiskFailure)
}

func (t *DiskRouteTicket) abort(reason uint16) error {
	if t.status.State == TicketAborted || t.status.State == TicketCompleted {
		return nil
	}
	t.timer.Stop()
	t.status.State = TicketAborted
	t.status.Reason = reason
	err := t.pin.Close()
	interactiondiag.Fail(t.event(interactiondiag.TicketAborted))
	interactiondiag.Finish(t.event(interactiondiag.DropResult))
	return err
}
