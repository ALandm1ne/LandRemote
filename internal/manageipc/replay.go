package manageipc

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"math"
	"slices"
	"sync"
	"time"
)

const (
	RecentReceipts = 1024
	RetryWindow    = 24 * time.Hour
	MaxUpload      = 1 << 20

	// The ordinary budget cannot consume the final page or restriction slots.
	maxReceipts      = 4 * RecentReceipts
	ordinaryReceipts = maxReceipts - RecentReceipts
	maxPending       = 256
	ordinaryPending  = maxPending - 64
	maxIssued        = 1024
)

// Binding is derived from supervisor evidence, never from caller-supplied
// identity fields. Caller includes the login and process instance. Target
// includes the installation and any exact peer, worker, session or route.
type Binding struct {
	Caller   string `json:"caller"`
	Target   string `json:"target"`
	Approver string `json:"approver,omitempty"`
}

// Receipt intentionally contains no transport data, secrets, response bodies
// or runtime readiness. The latter must be re-evaluated after a worker restart.
type Receipt struct {
	Binding
	OperationID string  `json:"operation_id"`
	Digest      string  `json:"digest"`
	Channel     Channel `json:"channel"`
	Operation   string  `json:"op"`
	Generation  uint64  `json:"generation,string"`
	Revision    uint64  `json:"revision,string"`
	Code        string  `json:"code"`
	CommittedAt int64   `json:"committed_at"`
}

// Replay is owned by one installation. The protected key must be stable
// across restarts. A keyed digest avoids exposing low-entropy pairing secrets.
type Replay struct {
	mu       sync.Mutex
	writer   sync.Mutex
	key      [32]byte
	receipts []Receipt // commit order, never timestamp order
	pending  map[string]*Attempt
	issued   map[string]ticket
}

type ticket struct {
	caller  string
	expires time.Time
}

// NewReplay restores only receipts committed with the selected CURRENT.
// Uncommitted approvals do not survive loss of the issuing service instance.
func NewReplay(key [32]byte, receipts []Receipt) (*Replay, error) {
	if key == [32]byte{} || len(receipts) > maxReceipts {
		return nil, ErrInvalidBinding
	}
	seen := make(map[string]bool)
	for _, r := range receipts {
		rule, ok := Lookup(r.Channel, ToServer, r.Operation)
		if !ok || !rule.Idempotent || !ValidID(r.OperationID) || seen[r.OperationID] || !validHex(r.Digest, 32) ||
			!validCode(r.Code) || r.Caller == "" || r.Target == "" || rule.Approval && r.Approver == "" || r.CommittedAt <= 0 {
			return nil, ErrInvalidFrame
		}
		seen[r.OperationID] = true
	}
	return &Replay{key: key, receipts: slices.Clone(receipts), pending: make(map[string]*Attempt), issued: make(map[string]ticket)}, nil
}

// Issue reserves a fresh ID for a protected mutation. Only server-issued
// IDs can start a grant. An evicted ID can never become a fresh grant.
func (l *Replay) Issue(actor string, now time.Time) (string, error) {
	if actor == "" || now.IsZero() {
		return "", ErrAccessDenied
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, t := range l.issued {
		if !now.Before(t.expires) {
			delete(l.issued, id)
		}
	}
	if len(l.issued) >= maxIssued || !l.hasRoom(now, false) {
		return "", ErrBusy
	}
	id := NewID()
	l.issued[id] = ticket{actor, now.Add(120 * time.Second)}
	return id, nil
}

func (l *Replay) digest(c Command, b Binding) (string, error) {
	// The body is the decoded concrete type. Field order, whitespace,
	// connection, service epoch, seq and transport timeouts cannot affect it.
	data, err := json.Marshal(struct {
		Channel                    Channel
		Operation, Worker, Session string
		Revision                   *uint64
		Binding                    Binding
		Body                       any
	}{c.Rule.Channel, c.Request.Operation, c.Request.WorkerEpoch, c.Request.TargetSession, c.Request.IfRevision, b, c.Body},
		json.Deterministic(true))
	if err != nil {
		return "", ErrInvalidFrame
	}
	h := hmac.New(sha256.New, l.key[:])
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil)), nil
}

type Attempt struct {
	ledger     *Replay
	receipt    Receipt
	publishing bool
	uncertain  bool
}

// Retain the union of the most recent receipts (by commit order) and
// everything still in the retry window, including timestamps in the future.
func keepReceipt(r Receipt, newer int, now time.Time) bool {
	return newer < RecentReceipts || now.Sub(time.UnixMilli(r.CommittedAt)) <= RetryWindow
}

// Include outstanding reservations. A full store requires fail-closed
// recovery if even a restriction cannot be persisted. The supervisor's
// immediate in-memory denial must never depend on the ledger succeeding.
func (l *Replay) hasRoom(now time.Time, restrict bool) bool {
	capacity, slots := ordinaryReceipts, ordinaryPending
	if restrict {
		capacity, slots = maxReceipts, maxPending
	}
	if len(l.pending) >= slots {
		return false
	}
	adding := len(l.pending) + 1
	if len(l.receipts)+adding <= capacity {
		return true
	}
	used := adding
	for i, r := range l.receipts {
		if keepReceipt(r, len(l.receipts)-i-1+adding, now) {
			used++
		}
	}
	return used <= capacity
}

func match(r Receipt, actor, digest string) error {
	if r.Caller != actor {
		return ErrAccessDenied
	}
	if r.Digest != digest {
		return ErrOperationMismatch
	}
	return nil
}

// Begin is called after authorization. Look up an existing result before CAS:
// a successful retry normally observes a newer revision than it sent.
// Protected mutations require a new service-issued ID. Emergency restrictions
// do not depend on a prior control connection or on an old revision.
func (l *Replay) Begin(c Command, b Binding, current uint64, now time.Time) (*Attempt, *Receipt, error) {
	id := c.Request.OperationID
	r, ok := Lookup(c.Rule.Channel, ToServer, c.Request.Operation)
	if !ok || c.Rule.Direction != ToServer || !r.Idempotent || b.Caller == "" || b.Target == "" ||
		r.Approval && b.Approver == "" || now.IsZero() {
		return nil, nil, ErrAccessDenied
	}
	if err := r.validateMutation(c.Request); err != nil {
		return nil, nil, err
	}
	digest, err := l.digest(c, b)
	if err != nil {
		return nil, nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.receipts) - 1; i >= 0; i-- {
		x := l.receipts[i]
		if x.OperationID != id {
			continue
		}
		if err = match(x, b.Caller, digest); err != nil {
			return nil, nil, err
		}
		if now.Sub(time.UnixMilli(x.CommittedAt)) > RetryWindow {
			return nil, nil, ErrExpired
		}
		return nil, &x, nil
	}
	if a, ok := l.pending[id]; ok {
		if err = match(a.receipt, b.Caller, digest); err != nil {
			return nil, nil, err
		}
		return nil, nil, ErrPending
	}
	if t, ok := l.issued[id]; ok && (!r.Expands || t.caller != b.Caller) {
		return nil, nil, ErrAccessDenied
	}
	if r.Revision {
		if c.Request.IfRevision == nil || *c.Request.IfRevision != current {
			return nil, nil, ErrConflict
		}
		if current == math.MaxUint64 {
			return nil, nil, ErrRevisionExhausted
		}
	}
	if r.Expands {
		t, ok := l.issued[id]
		if !ok {
			return nil, nil, ErrUnknown
		}
		if !now.Before(t.expires) {
			return nil, nil, ErrExpired
		}
	}
	if !l.hasRoom(now, r.Mutation == Restrict) {
		return nil, nil, ErrBusy
	}
	delete(l.issued, id)
	a := &Attempt{ledger: l, receipt: Receipt{Binding: b, OperationID: id, Digest: digest, Channel: r.Channel, Operation: r.Operation}}
	l.pending[id] = a
	return a, nil, nil
}

// Abort is valid only for a known uncommitted operation. If publication is
// ambiguous, keep it pending and reconcile against the recovered generation.
func (a *Attempt) Abort() {
	l := a.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending[a.receipt.OperationID] == a && !a.publishing && !a.uncertain {
		delete(l.pending, a.receipt.OperationID)
	}
}

// Commit runs under the installation writer. publish must repeat the CAS
// against current protected state and atomically publish the new receipt page
// together with that state. Failure leaves an ambiguous attempt pending.
func (a *Attempt) Commit(generation, revision uint64, code string, now time.Time, publish func([]Receipt) error) (Receipt, error) {
	l := a.ledger
	l.writer.Lock()
	defer l.writer.Unlock()
	l.mu.Lock()
	x := a.receipt
	if a.uncertain {
		l.mu.Unlock()
		return Receipt{}, ErrPending
	}
	if l.pending[x.OperationID] != a || publish == nil || !validCode(code) || now.UnixMilli() <= 0 {
		l.mu.Unlock()
		return Receipt{}, ErrInvalidFrame
	}
	x.Code, x.Generation, x.Revision, x.CommittedAt = code, generation, revision, now.UnixMilli()
	page := make([]Receipt, 0, len(l.receipts)+1)
	for i, old := range l.receipts {
		if keepReceipt(old, len(l.receipts)-i, now) {
			page = append(page, old)
		}
	}
	if len(page) >= maxReceipts {
		l.mu.Unlock()
		return Receipt{}, ErrBusy
	}
	page = append(page, x)
	// Keep admission and cached results independent of blocking disk I/O.
	a.publishing = true
	l.mu.Unlock()
	err := publish(slices.Clone(page))
	l.mu.Lock()
	defer l.mu.Unlock()
	a.publishing = false
	if err != nil {
		a.uncertain = true
		return Receipt{}, err
	}
	l.receipts = page
	delete(l.pending, x.OperationID)
	return x, nil
}

// UploadBuffer is per dedicated admin connection. A failed check, cancellation
// or disconnect invalidates the candidate. Only a complete verified payload
// may be passed to the profile parser and subsequent approval transaction.
type UploadBuffer struct {
	actor   string
	expires time.Time
	meta    Upload
	next    uint32
	data    []byte
	closed  bool
}

func NewUploadBuffer(actor string, expires time.Time) *UploadBuffer {
	return &UploadBuffer{actor: actor, expires: expires}
}

func (u *UploadBuffer) Close() {
	clear(u.data)
	u.data = nil
	u.closed = true
}

// Add consumes one already-authorized signal.set or signal.credential.set
// frame. The connection has one reader and cannot switch upload identities.
func (u *UploadBuffer) Add(actor string, now time.Time, x Upload) ([]byte, error) {
	if u.closed || actor == "" || actor != u.actor || !now.Before(u.expires) || !validBody(x) || *x.Index != u.next {
		u.Close()
		return nil, ErrAccessDenied
	}
	if u.next == 0 {
		u.meta = x
		u.meta.Data = nil
		u.meta.Index = nil
	}
	if u.meta.Approval != x.Approval || u.meta.UploadID != x.UploadID || u.meta.Total != x.Total || u.meta.SHA256 != x.SHA256 ||
		len(u.data)+len(x.Data) > int(x.Total) {
		u.Close()
		return nil, ErrOperationMismatch
	}
	u.data = append(u.data, x.Data...)
	u.next++
	if len(u.data) < int(x.Total) {
		return nil, nil
	}
	digest := sha256.Sum256(u.data)
	if hex.EncodeToString(digest[:]) != x.SHA256 {
		u.Close()
		return nil, ErrOperationMismatch
	}
	data := u.data
	u.data = nil
	u.Close()
	return data, nil
}
