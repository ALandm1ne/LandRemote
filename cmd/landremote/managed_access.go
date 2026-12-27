package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
)

const approvalLifetime = 120 * time.Second

// Evidence is constructed from the OS token and pinned process, never JSON.
type approvalPrincipal struct {
	User, Logon            string
	Auth, Created, Console uint64 `json:",string"`
	Session, PID           uint32
	Admin                  bool
}

func (p approvalPrincipal) valid() bool {
	return p.User != "" && p.Logon != "" && p.Auth != 0 && p.Created != 0 && p.Console != 0 && p.Session != 0 && p.PID != 0
}

type approvalDiff struct {
	Install, Service, Worker, Operation, Target, Before, After string
	PeerID, PublicKey                                          string
	PairedAt                                                   int64
	PeerEpoch                                                  uint64 `json:",string"`
	Generation, Revision, Floor                                uint64 `json:",string"`
}

type approvalTicket struct {
	ID, Digest          string
	Requester, Approver approvalPrincipal
	Diff                approvalDiff
	Expires             time.Time
}

type approvalRecord struct {
	Ticket      approvalTicket
	OperationID string
}

type workbenchLedger struct {
	Revision uint64 `json:",string"`
	Records  []approvalRecord
}

func (t approvalTicket) digest() (string, error) {
	t.Digest, t.Approver = "", approvalPrincipal{}
	raw, err := json.Marshal(t, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// The ledger object is immutable. Its full digest is recorded in the
// transaction, and its first 128 bits identify the generation transaction.
// A staged but unselected grant can never be discovered by the workbench.
func loadWorkbenchLedger(store managedstate.Store, current managedstate.CurrentGeneration) (*workbenchLedger, error) {
	r, err := managedstate.ReadRecord(store, current.TransactionID, current.InstallationID)
	if err != nil || r.Phase != managedstate.Completed || r.FailureCode != "" || r.Candidate != current.Generation || r.ManifestSHA256 != current.ManifestSHA256 {
		return nil, managedstate.ErrRecovery
	}
	key, ok := strings.CutPrefix(r.ApprovedScope, "workbench:")
	if !ok {
		return &workbenchLedger{Revision: 1}, nil
	}
	if !cacheHex(key, 64) || key[:32] != current.TransactionID {
		return nil, managedstate.ErrRecovery
	}
	raw, err := store.ReadObject(key)
	if err != nil || len(raw) > 4<<20 {
		return nil, managedstate.ErrRecovery
	}
	sum := sha256.Sum256(raw)
	var l workbenchLedger
	if hex.EncodeToString(sum[:]) != key || json.Unmarshal(raw, &l, json.RejectUnknownMembers(true)) != nil ||
		len(l.Records) == 0 || len(l.Records) > 1024 || l.Revision != uint64(len(l.Records))+1 || uint64(len(l.Records)) >= current.Generation {
		return nil, managedstate.ErrRecovery
	}
	seen := make(map[string]bool, len(l.Records))
	var floor uint64
	for i, record := range l.Records {
		t := record.Ticket
		d := t.Diff
		digest, err := t.digest()
		if err != nil || t.Digest != digest || !manageipc.ValidID(t.ID) || seen[t.ID] || record.OperationID != t.ID ||
			!t.Requester.valid() || t.Requester.Admin || !t.Approver.valid() || !t.Approver.Admin ||
			t.Approver.Session != t.Requester.Session || t.Approver.Console != t.Requester.Console || t.Approver.PID == t.Requester.PID ||
			d.Install != current.InstallationID || d.Floor == 0 || d.Floor < floor || d.Revision != uint64(i+1) ||
			d.Generation != current.Generation-uint64(len(l.Records)-i) || !manageipc.ValidID(d.Worker) || !manageipc.ValidID(d.Service) {
			return nil, managedstate.ErrRecovery
		}
		switch d.Operation {
		case "operators.set":
			if d.Target != t.Requester.User || d.After != "operator" || d.Before != "console" {
				return nil, managedstate.ErrRecovery
			}
		case "policy.allow":
			if d.Target != managedstate.ControllerPolicy {
				return nil, managedstate.ErrRecovery
			}
		case "pair.confirm":
			if !manageipc.ValidID(d.Target) || !cacheHex(d.PeerID, 64) || d.PairedAt <= 0 {
				return nil, managedstate.ErrRecovery
			}
		default:
			return nil, managedstate.ErrRecovery
		}
		seen[t.ID], floor = true, d.Floor
	}
	if l.Records[len(l.Records)-1].Ticket.ID != r.ApprovalID || !currentMatches(store, current) {
		return nil, managedstate.ErrRecovery
	}
	return &l, nil
}

// CURRENT is the sole CAS. Until the deny journal is carried forward and
// the intent is completed, every opener rejects the new generation. An
// uncertain publication must go to recovery, never a compensating grant.
func commitApprovedGeneration(store managedstate.Store, previous *denyJournal, next managedstate.CurrentGeneration, candidate managedstate.Snapshot, ticket approvalTicket, check func() error) (*denyJournal, error) {
	if previous == nil || check == nil || next.Generation == 0 || next.Generation != previous.Current.Generation+1 ||
		next.InstallationID != previous.Current.InstallationID || ticket.Diff.Install != next.InstallationID ||
		previous.Floor != ticket.Diff.Floor || previous.Current.Generation != ticket.Diff.Generation ||
		previous.Pending != "" || previous.PendingScope != 0 || candidate.Receipt.TransactionID != next.TransactionID ||
		candidate.Identity != nil || candidate.Signal != nil {
		return nil, managedstate.ErrConflict
	}
	raw, err := store.ReadCurrent()
	if err != nil {
		return nil, err
	}
	before, err := managedstate.DecodeCurrent(raw, next.InstallationID)
	if err != nil || before != previous.Current {
		return nil, managedstate.ErrConflict
	}
	receipt, err := managedstate.ReadRecord(store, next.TransactionID, next.InstallationID)
	previousHash := sha256.Sum256(raw)
	if err != nil || receipt.ApprovalID != ticket.ID || receipt.Phase != managedstate.CommitIntent || receipt.FailureCode != "" ||
		receipt.PreviousCurrentSHA256 != hex.EncodeToString(previousHash[:]) || receipt.Candidate != next.Generation ||
		receipt.ManifestSHA256 != next.ManifestSHA256 || receipt.SourceDigest != candidate.Receipt.SourceDigest ||
		receipt.DenyRevision != candidate.History.DenyRevision || !strings.HasPrefix(receipt.ApprovedScope, "workbench:"+next.TransactionID) {
		return nil, managedstate.ErrConflict
	}
	d := *previous
	d.Current = next
	if ticket.Diff.Operation == "policy.allow" {
		for _, r := range d.Receipts {
			if r.Operation == "policy.revoke" {
				return nil, managedstate.ErrFloor
			}
		}
		old, row := d.Policy.Policies[managedstate.ControllerPolicy], candidate.Policy.Policies[managedstate.ControllerPolicy]
		if !old.Revoked || row.Revoked || row.UnattendedLogin || candidate.Receipt.Policy.NeedsReview ||
			row.LastRevocation != old.LastRevocation || candidate.Policy.Revision != d.Policy.Revision+1 {
			return nil, managedstate.ErrFloor
		}
		d.Policy = candidate.Policy
	}
	value, err := json.Marshal(next, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	if err = check(); err != nil {
		return nil, err
	}
	if err = store.PublishCurrent(raw, value); err != nil {
		return nil, errors.Join(managedstate.ErrRecovery, err)
	}
	selected, state, err := managedstate.ReadCommitted(store, next.InstallationID)
	defer clear(state.Signal)
	defer clear(state.Identity)
	if err != nil || selected != next || state.DeviceID != candidate.DeviceID || d.persist(store) != nil {
		return nil, managedstate.ErrRecovery
	}
	if _, err = openServiceWriter(store, next, state); err != nil {
		return nil, managedstate.ErrRecovery
	}
	receipt.Phase = managedstate.Completed
	value, err = json.Marshal(receipt, json.Deterministic(true))
	if err != nil || store.RecordTransaction(next.TransactionID, value) != nil {
		return nil, managedstate.ErrRecovery
	}
	back, err := store.ReadTransaction(next.TransactionID)
	if err != nil || !bytes.Equal(value, back) || !currentMatches(store, next) {
		return nil, managedstate.ErrRecovery
	}
	return &d, nil
}

type ApprovalGuard struct {
	mu      sync.Mutex
	now     func() time.Time
	pending *approvalTicket
	resume  func()
	timer   *time.Timer
}

// pause must fence fresh input, SAS, display and sharing, and prove that
// existing execution has drained before the approval can be inspected.
func (g *ApprovalGuard) prepare(p approvalPrincipal, d approvalDiff, pause func() (func(), error)) (approvalTicket, error) {
	var zero approvalTicket
	if !p.valid() || p.Admin || !manageipc.ValidID(d.Install) || !manageipc.ValidID(d.Service) || !manageipc.ValidID(d.Worker) ||
		d.Generation == 0 || d.Revision == 0 || d.Floor == 0 || d.Before == d.After || d.Target == "" || pause == nil {
		return zero, manageipc.ErrAccessDenied
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending != nil && !g.now().Before(g.pending.Expires) {
		g.clearLocked()
	}
	if g.pending != nil {
		return zero, manageipc.ErrBusy
	}
	resume, err := pause()
	if err != nil || resume == nil {
		return zero, manageipc.ErrBusy
	}
	t := approvalTicket{ID: manageipc.NewID(), Requester: p, Diff: d, Expires: g.now().Add(approvalLifetime)}
	t.Digest, err = t.digest()
	if err != nil {
		resume()
		return zero, err
	}
	g.pending, g.resume = &t, resume
	id := t.ID
	g.timer = time.AfterFunc(approvalLifetime, func() { g.cancel(id) })
	return t, nil
}

func (g *ApprovalGuard) clearLocked() {
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.pending = nil
	if g.resume != nil {
		g.resume()
		g.resume = nil
	}
}
func (g *ApprovalGuard) cancel(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending != nil && g.pending.ID == id {
		g.clearLocked()
	}
}
func (g *ApprovalGuard) current() (approvalTicket, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending != nil && !g.now().Before(g.pending.Expires) {
		g.clearLocked()
	}
	if g.pending == nil {
		return approvalTicket{}, false
	}
	return *g.pending, true
}
func (g *ApprovalGuard) inspect(id string, p approvalPrincipal) (approvalTicket, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var zero approvalTicket
	t := g.pending
	if t == nil || t.ID != id || !p.valid() || !p.Admin || p.Session != t.Requester.Session || p.Console != t.Requester.Console ||
		p.PID == t.Requester.PID || t.Approver.valid() && t.Approver != p {
		return zero, manageipc.ErrAccessDenied
	}
	if !g.now().Before(t.Expires) {
		g.clearLocked()
		return zero, manageipc.ErrExpired
	}
	t.Approver = p
	return *t, nil
}

// Consume before calling the single writer, even on an uncertain commit.
// The writer compares CURRENT, the live request principal and the deny floor
// again at publication. An expired or failed operation cannot be replayed.
func (g *ApprovalGuard) commit(a manageipc.Approval, p approvalPrincipal, revision uint64, current approvalDiff, write func(approvalTicket) error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	t := g.pending
	if t == nil || t.ID != a.ApprovalID || !p.valid() || !p.Admin || p != t.Approver {
		return manageipc.ErrAccessDenied
	}
	defer g.clearLocked()
	if !g.now().Before(t.Expires) {
		return manageipc.ErrExpired
	}
	if t.Digest != a.Digest || current != t.Diff || revision != t.Diff.Revision || write == nil {
		return manageipc.ErrConflict
	}
	g.pending = nil
	return write(*t)
}

func (m *managedBackend) prepareApproval(ctx context.Context, op, target string) string {
	if m.elevate == nil || m.approvalID != "" {
		return "access-denied"
	}
	r, err := m.invoke(ctx, manageipc.Control, "approval.prepare", manageipc.ApprovalRequest{Operation: op, Target: target})
	if err != nil || !manageipc.ValidID(r.Body.ApprovalID) {
		return "access-denied"
	}
	m.approvalID, m.approvalExpiry = r.Body.ApprovalID, time.Now().Add(approvalLifetime)
	m.approvalStatus = "pending"
	if err := m.elevate(m.approvalID); err != nil {
		m.approvalID = ""
		m.approvalStatus = "cancelled"
		return "approval-cancelled"
	}
	return "approval-pending"
}

func (m *managedBackend) pollApproval(ctx context.Context) {
	if !time.Now().Before(m.approvalExpiry) {
		m.approvalID = ""
		m.approvalStatus = "expired"
		return
	}
	r, err := m.invoke(ctx, manageipc.Control, "operation.status", manageipc.Reference{ID: m.approvalID})
	if errors.Is(err, manageipc.ErrAccessDenied) {
		m.approvalID, m.approvalStatus = "", "cancelled"
	} else if err == nil && r.Phase != "approval-pending" {
		m.approvalID = ""
		switch {
		case r.RuntimeReady && r.Applied && r.Committed:
			m.approvalStatus = "runtime-ready"
		case r.Applied && r.Committed:
			m.approvalStatus = "applied"
		case r.Committed:
			m.approvalStatus = "committed"
		default:
			m.approvalStatus = "unknown"
		}
	}
}

func (m *managedBackend) restrict(ctx context.Context, q desktopRequest) string {
	if q.Op == "set-host-clipboard-allowed" {
		r, err := m.invoke(ctx, manageipc.Emergency, "sharing.restrict", manageipc.Restriction{Clipboard: true})
		if err != nil || !r.Committed {
			return "setting-failed"
		}
		return "ok"
	}
	off := false
	return m.command(ctx, workbenchRequest{Op: q.Op, Allowed: &off})
}
