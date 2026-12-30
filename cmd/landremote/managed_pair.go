package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"sync"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

// The reader follows only a proposed pointer. It has no path to publication
// or mutation, including through the normal migration writer.
type stagedApprovalReader struct {
	managedstate.Store
	current []byte
}

func (s stagedApprovalReader) ReadCurrent() ([]byte, error)         { return bytes.Clone(s.current), nil }
func (stagedApprovalReader) PublishCurrent([]byte, []byte) error    { return fs.ErrPermission }
func (stagedApprovalReader) StageObject(string, []byte) error       { return fs.ErrPermission }
func (stagedApprovalReader) StageManifest(string, []byte) error     { return fs.ErrPermission }
func (stagedApprovalReader) RecordTransaction(string, []byte) error { return fs.ErrPermission }

func approvalHash(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func validateApprovalLedger(store managedstate.Store, raw []byte, t approvalTicket, c managedstate.CurrentGeneration) error {
	d := t.Diff
	hash, err := t.digest()
	if err != nil || hash != t.Digest || !manageipc.ValidID(t.ID) || !manageipc.ValidID(d.Service) || !manageipc.ValidID(d.Worker) ||
		d.Install != c.InstallationID || d.Generation != c.Generation || d.Floor == 0 || d.Revision == 0 || d.Revision > 1024 ||
		!t.Requester.valid() || !t.Approver.valid() || t.Requester.Admin || !t.Approver.Admin || t.Approver.PID == t.Requester.PID ||
		t.Approver.Session != t.Requester.Session || t.Approver.Console != t.Requester.Console {
		return manageipc.ErrAccessDenied
	}
	now := time.Now()
	if !now.Before(t.Expires) || t.Expires.After(now.Add(approvalLifetime)) {
		return manageipc.ErrExpired
	}
	l, err := loadWorkbenchLedger(store, c)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 || l.Revision != d.Revision {
		return managedstate.ErrConflict
	}
	for _, record := range l.Records {
		if record.Ticket.ID == t.ID || record.Ticket.Diff.Floor > d.Floor {
			return managedstate.ErrConflict
		}
	}
	// Recreate the exact append against the selected ledger. No historical
	// approval can be rewritten or discarded in the proposed generation.
	l.Records = append(l.Records, approvalRecord{Ticket: t, OperationID: t.ID})
	l.Revision++
	expected, err := json.Marshal(l, json.Deterministic(true))
	if err != nil || !bytes.Equal(expected, raw) {
		return managedstate.ErrConflict
	}
	return nil
}

// Only these additive changes are expressible. An existing history entry
// (including a tombstone) is never converted back into a pairing.
func applyApprovedChange(s *managedstate.Snapshot, d *denyJournal, t approvalTicket) error {
	x := t.Diff
	if d.Floor != x.Floor {
		return managedstate.ErrFloor
	}
	if x.Operation != "pair.confirm" && (x.PeerID != "" || x.PublicKey != "" || x.PairedAt != 0 || x.PeerEpoch != 0) {
		return manageipc.ErrAccessDenied
	}
	switch x.Operation {
	case "operators.set":
		if x.Target != t.Requester.User || x.Before != "console" || x.After != "operator" {
			return manageipc.ErrAccessDenied
		}
	case "policy.allow":
		if x.Target != managedstate.ControllerPolicy || x.Before != "read-only" || x.After != "allow-control" {
			return manageipc.ErrAccessDenied
		}
		row := s.Policy.Policies[x.Target]
		if s.Receipt.Policy.NeedsReview || !row.Revoked || row.UnattendedLogin ||
			d.Policy.Revision != s.Policy.Revision || d.Policy.Policies[x.Target] != row {
			return managedstate.ErrFloor
		}
		for _, r := range d.Receipts {
			if r.Operation == "policy.revoke" {
				return managedstate.ErrFloor
			}
		}
		on, off := true, false
		policy, err := s.Policy.Change(s.Policy.Revision, &on, &off, "")
		if err != nil {
			return err
		}
		s.Policy = policy
	case "pair.confirm":
		role, sas, ok := strings.Cut(x.After, " "+x.PeerID+", SAS ")
		if !ok || !rendezvous.CanBeControlledBy(role) || len(sas) != 6 || strings.Trim(sas, "0123456789") != "" || !manageipc.ValidID(x.Target) || x.Before != "unpaired" ||
			x.PeerID == s.DeviceID || x.PairedAt <= 0 || x.PeerEpoch != 0 || d.controllerBlocked(x.PeerID) {
			return manageipc.ErrAccessDenied
		}
		if _, err := (rendezvous.PeerRecord{DeviceID: x.PeerID, PubKey: x.PublicKey}).PublicKey(); err != nil {
			return manageipc.ErrAccessDenied
		}
		if _, exists := s.History.History[x.PeerID]; exists {
			return managedstate.ErrFloor
		}
		if _, exists := s.Peers.Peers[x.PeerID]; exists {
			return managedstate.ErrConflict
		}
		if s.Peers.Revision == math.MaxUint64 {
			return managedstate.ErrExhausted
		}
		s.Peers.Revision++
		s.Peers.Peers[x.PeerID] = managedstate.Peer{DeviceID: x.PeerID, PubKey: x.PublicKey, PairedAt: x.PairedAt, Role: role}
		s.History.History[x.PeerID] = managedstate.PeerHistory{DeviceID: x.PeerID, PairRevision: s.Peers.Revision}
	default:
		return manageipc.ErrAccessDenied
	}
	return nil
}

func clearApprovalSecrets(s *managedstate.Snapshot) {
	clear(s.Identity)
	clear(s.Signal)
	s.Identity, s.Signal = nil, nil
}

// Stage under the service writer's admission fence. No operation here
// changes CURRENT or makes a new grant effective. The caller must still
// verify live principals and the denial journal before its publication CAS.
func stageApprovedGeneration(store managedstate.Store, current managedstate.CurrentGeneration, t approvalTicket, ledger []byte) (next managedstate.CurrentGeneration, candidate managedstate.Snapshot, err error) {
	if current.Generation == math.MaxUint64 {
		return next, candidate, managedstate.ErrExhausted
	}
	if err = validateApprovalLedger(store, ledger, t, current); err != nil {
		return next, candidate, err
	}
	sum := approvalHash(ledger)
	tx := sum[:32]
	if !manageipc.ValidID(tx) || tx == current.TransactionID {
		return next, candidate, managedstate.ErrConflict
	}
	if _, err = store.ReadTransaction(tx); !errors.Is(err, fs.ErrNotExist) {
		return next, candidate, managedstate.ErrConflict
	}
	previous, err := store.ReadCurrent()
	if err != nil {
		return next, candidate, err
	}
	if c, e := managedstate.DecodeCurrent(previous, current.InstallationID); e != nil || c != current {
		return next, candidate, managedstate.ErrConflict
	}
	c, state, err := managedstate.ReadCommitted(store, current.InstallationID)
	clearApprovalSecrets(&state)
	if err != nil {
		return next, candidate, err
	}
	if c != current {
		return next, candidate, managedstate.ErrConflict
	}
	r, err := managedstate.ReadRecord(store, c.TransactionID, c.InstallationID)
	if err != nil || r.Phase != managedstate.Completed || r.FailureCode != "" || r.ManifestSHA256 != c.ManifestSHA256 ||
		r.Candidate != c.Generation || r.DenyRevision != state.History.DenyRevision || r.SourceDigest != state.Receipt.SourceDigest {
		return next, candidate, managedstate.ErrRecovery
	}
	raw, err := store.ReadManifest(c.ManifestSHA256)
	var m managedstate.GenerationManifest
	if err != nil || approvalHash(raw) != c.ManifestSHA256 || json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)) != nil ||
		m.AcceptedVersion != r.TargetVersion {
		return next, candidate, managedstate.ErrRecovery
	}
	w, err := openServiceWriter(store, c, state)
	if err != nil {
		return next, candidate, err
	}
	if err = applyApprovedChange(&state, w.latest.Load(), t); err != nil {
		return next, candidate, err
	}
	state.Receipt.TransactionID = tx
	m.Generation, m.Parent, m.TransactionID = c.Generation+1, c.Generation, tx
	m.PolicyRevision, m.PeerRevision = state.Policy.Revision, state.Peers.Revision
	if err = store.StageObject(sum, ledger); err != nil {
		return next, candidate, err
	}
	if back, e := store.ReadObject(sum); e != nil || !bytes.Equal(ledger, back) {
		return next, candidate, managedstate.ErrRecovery
	}
	for name, value := range map[string]any{"pairing-policy.json": state.Policy, "paired-peers.json": state.Peers, "peer-history.json": state.History, "migration-receipt.json": state.Receipt} {
		data, e := json.Marshal(value, json.Deterministic(true))
		if e != nil {
			return next, candidate, e
		}
		file := managedstate.FileDigest{Size: uint64(len(data)), SHA256: approvalHash(data)}
		if m.Files[name] != file {
			if err = store.StageObject(file.SHA256, data); err != nil {
				return next, candidate, err
			}
			m.Files[name] = file
		}
	}
	manifest, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return next, candidate, err
	}
	proposed := managedstate.CurrentGeneration{Schema: c.Schema, InstallationID: c.InstallationID, TransactionID: tx, Generation: m.Generation, ManifestSHA256: approvalHash(manifest)}
	if err = store.StageManifest(proposed.ManifestSHA256, manifest); err != nil {
		return next, candidate, err
	}
	pointer, err := json.Marshal(proposed, json.Deterministic(true))
	if err != nil {
		return next, candidate, err
	}
	got, verified, err := managedstate.ReadCommitted(stagedApprovalReader{store, pointer}, c.InstallationID)
	clearApprovalSecrets(&verified)
	if err != nil || got != proposed {
		return next, candidate, managedstate.ErrRecovery
	}
	approver, err := json.Marshal(t.Approver, json.Deterministic(true))
	if err != nil {
		return next, candidate, err
	}
	r.TransactionID, r.SourceFormat, r.Phase = tx, "managed-v2", managedstate.CommitIntent
	r.Candidate, r.ManifestSHA256, r.PreviousCurrentSHA256 = proposed.Generation, proposed.ManifestSHA256, approvalHash(previous)
	r.ApprovalID, r.ApproverBinding, r.ApprovedScope, r.ApprovalExpiry = t.ID, approvalHash(approver), "workbench:"+sum, t.Expires.Unix()
	intent, err := json.Marshal(r, json.Deterministic(true))
	if err != nil {
		return next, candidate, err
	}
	if raw, e := store.ReadCurrent(); e != nil || !bytes.Equal(raw, previous) {
		return next, candidate, managedstate.ErrConflict
	}
	if !time.Now().Before(t.Expires) {
		return next, candidate, manageipc.ErrExpired
	}
	if err = store.RecordTransaction(tx, intent); err != nil {
		return next, candidate, err
	}
	if back, e := managedstate.ReadRecord(store, tx, c.InstallationID); e != nil || back != r {
		return next, candidate, managedstate.ErrRecovery
	}
	return proposed, verified, nil
}

func saveStandalonePair(dir string, peer rendezvous.PeerRecord) error {
	if !standaloneDomain() {
		return errManagedUnavailable
	}
	return openPeerStore(dir).UpsertMerged(peer)
}

func (m *managedBackend) pairProjection() *desktopPairState {
	current := m.observation()
	allowed := m.serviceMode() == ManagedClient && current != nil && current.managedOperator && !m.recovery.Load()
	s := &desktopPairState{Phase: "idle", ServiceManaged: true, CanPairServer: allowed, DirectEndpoints: []string{}, Notice: "配对由系统服务管理，保存设备需要管理员批准。"}
	if current != nil && !current.managedOperator {
		s.Notice = "请先申请操作员权限。"
	}
	if m.pairID != "" {
		s.Role, s.Transport = rendezvous.RoleHost, rendezvous.ModeSignalServer
		s.Phase = "connecting"
		s.Active = true
	}
	return s
}

// Wire v2 pair.begin accepts no addresses, codes or credentials. The
// authenticated service owns the transport and the pairing transaction.
func (m *managedBackend) pairIntent(ctx context.Context, q desktopRequest) desktopReply {
	reply := idleDesktopReply("pair-unavailable", "系统服务未接受配对请求")
	reply.PairState = m.pairProjection()
	var op string
	var body any
	switch q.Op {
	case "start-pair":
		if m.pairID != "" || q.Pair == nil || *q.Pair != (desktopPairRequest{Role: rendezvous.RoleHost, Transport: rendezvous.ModeSignalServer}) {
			return reply
		}
		op, body = "pair.begin", manageipc.Empty{}
	case "confirm-pair":
		if !manageipc.ValidID(m.pairID) {
			return reply
		}
		state := m.pollPair(ctx)
		if state.Phase != "approval-pending" || state.PeerID == "" {
			return reply
		}
		reply.Code = m.prepareApproval(ctx, "pair.confirm", m.pairID)
		reply.OK = reply.Code == "approval-pending"
		reply.PairState = state
		if reply.OK {
			reply.Message = ""
		}
		return reply
	case "cancel-pair", "reset-pair":
		if !manageipc.ValidID(m.pairID) {
			return reply
		}
		op, body = "pair.cancel", manageipc.Reference{ID: m.pairID}
		if q.Op == "reset-pair" {
			op = "pair.reset"
		}
	default:
		return reply
	}
	r, err := m.invoke(ctx, manageipc.Control, op, body)
	if err != nil {
		return reply
	}
	if op == "pair.begin" {
		if !manageipc.ValidID(r.OperationID) {
			return reply
		}
		m.pairID = r.OperationID
	} else if r.Phase == "cancelled" || r.Phase == "idle" {
		m.pairID = ""
	}
	reply.OK, reply.Code, reply.Message, reply.PairState = true, "ok", "", m.pairProjection()
	return reply
}

func (m *managedBackend) pollPair(ctx context.Context) *desktopPairState {
	s := m.pairProjection()
	if s.Active {
		r, err := m.invoke(ctx, manageipc.Control, "pair.status", manageipc.Reference{ID: m.pairID})
		if err != nil {
			s.Error = "未能确认配对状态"
			return s
		}
		switch r.Phase {
		case "connecting", "cancelling", "committing":
			s.Phase = r.Phase
		case "waiting":
			if len(r.Body.Page) != 1 {
				s.Error = "未能确认配对状态"
				return s
			}
			row := r.Body.Page[0]
			if _, e := rendezvous.NormalizePairCode(row.Status); e != nil || len(row.Status) != 19 || row.ID != m.pairID || row.Revision == 0 || row.Revision > uint64(pairLifetime/time.Second) {
				s.Error = "未能确认配对状态"
				return s
			}
			s.Phase, s.Code, s.ExpiresInSec = r.Phase, row.Status, int(row.Revision)
		case "approval-pending":
			if len(r.Body.Page) != 1 || !cacheHex(r.Body.Page[0].ID, 64) || len(r.Body.Page[0].Status) != 6 || strings.Trim(r.Body.Page[0].Status, "0123456789") != "" {
				s.Error = "未能确认配对设备"
				return s
			}
			s.Phase, s.PeerID, s.SAS = r.Phase, r.Body.Page[0].ID, r.Body.Page[0].Status
			s.Notice = "请核对两端的安全码，然后请求管理员确认。"
		case "committed", "cancelled", "failed":
			s.Active, s.Phase = false, r.Phase
			if s.Phase == "failed" {
				s.Error = "配对失败，请检查系统服务的信令设置或重新配对。"
			} else if s.Phase == "committed" {
				s.Notice = "配对已保存。建立会话时，服务将重新核验设备授权。"
			}
		default:
			s.Error = "未能确认配对状态"
		}
	}
	return s
}

// Keep the requesting process alive across the UAC exchange. A durable
// receipt is separate from the worker applying a grant.
func (m *managedBackend) awaitApproval(ctx context.Context, out io.Writer) error {
	if !manageipc.ValidID(m.approvalID) || !time.Now().Before(m.approvalExpiry) {
		return manageipc.ErrExpired
	}
	ctx, cancel := context.WithDeadline(ctx, m.approvalExpiry)
	defer cancel()
	defer func() { m.approvalID = "" }()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		reply, err := m.invoke(ctx, manageipc.Control, "operation.status", manageipc.Reference{ID: m.approvalID})
		if err != nil {
			return err
		}
		if reply.Phase == "committed" && reply.Committed {
			_, err = fmt.Fprintln(out, reply.Phase)
			return err
		}
		if reply.Phase != "approval-pending" {
			return manageipc.ErrAccessDenied
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (m *managedBackend) cliPair(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "--request-operator" {
		if m.prepareApproval(ctx, "operators.set", "current-user") != "approval-pending" {
			return manageipc.ErrAccessDenied
		}
		return m.awaitApproval(ctx, out)
	}
	if len(args) != 0 {
		return manageipc.ErrAccessDenied
	}
	q := desktopRequest{Op: "start-pair", Pair: &desktopPairRequest{Role: rendezvous.RoleHost, Transport: rendezvous.ModeSignalServer}}
	if !m.pairIntent(ctx, q).OK {
		return errManagedUnavailable
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		m.pairIntent(stop, desktopRequest{Op: "cancel-pair"})
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	ctx, cancel := context.WithTimeout(ctx, pairLifetime+approvalLifetime)
	defer cancel()
	var last string
	for {
		s := m.pollPair(ctx)
		if s.Error != "" {
			return errManagedUnavailable
		}
		if last != s.Phase {
			last = s.Phase
			switch last {
			case "waiting":
				if _, err := fmt.Fprintln(out, s.Code); err != nil {
					return err
				}
			case "approval-pending":
				if _, err := fmt.Fprintln(out, s.PeerID, s.SAS); err != nil {
					return err
				}
				if !m.pairIntent(ctx, desktopRequest{Op: "confirm-pair"}).OK {
					return manageipc.ErrAccessDenied
				}
				return m.awaitApproval(ctx, out)
			case "committed":
				return manageipc.ErrConflict
			case "failed", "cancelled":
				return errManagedUnavailable
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// One pending ceremony per service epoch. The RPC connection may close
// after pair.begin. The owner is the verified process and console logon,
// and the service lease remains live until the WSS exchange has unwound.
type managedPairService struct {
	mu      sync.Mutex
	current *managedPairAttempt
	start   func(context.Context, approvalPrincipal, func(context.Context, managedstate.Snapshot) error) error
}

type managedPairAttempt struct {
	id          string
	owner       approvalPrincipal
	phase, code string
	expires     time.Time
	cancel      context.CancelFunc
	result      rendezvous.PairResult
}

func (s *managedPairService) authorize(p approvalPrincipal, cmd manageipc.Command) bool {
	if !p.valid() || p.Admin || cmd.Rule.Channel != manageipc.Control {
		return false
	}
	switch cmd.Request.Operation {
	case "pair.begin":
		_, empty := cmd.Body.(manageipc.Empty)
		return empty && manageipc.ValidID(cmd.Request.OperationID) && s.start != nil
	case "pair.status", "pair.cancel", "pair.reset":
		ref, ok := cmd.Body.(manageipc.Reference)
		s.mu.Lock()
		defer s.mu.Unlock()
		return ok && s.current != nil && ref.ID == s.current.id && s.current.owner == p
	}
	return false
}

func (s *managedPairService) execute(ctx context.Context, p approvalPrincipal, cmd manageipc.Command) manageipc.Reply {
	deny := manageipc.Reply{Code: "access-denied"}
	if ctx.Err() != nil || !s.authorize(p, cmd) {
		return deny
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.current
	if a != nil {
		a.expire()
	}
	busy := manageipc.Reply{Code: "busy"}
	if cmd.Request.Operation == "pair.begin" {
		if a != nil {
			if a.id == cmd.Request.OperationID {
				if a.owner != p {
					return deny
				}
				return manageipc.Reply{Code: "ok", Phase: a.phase}
			}
			if !a.terminal() {
				return busy
			}
		}
		run, cancel := context.WithTimeout(context.WithoutCancel(ctx), pairLifetime)
		a = &managedPairAttempt{id: cmd.Request.OperationID, owner: p, phase: "connecting", expires: time.Now().Add(pairLifetime), cancel: cancel}
		s.current = a
		go s.run(run, a)
		return manageipc.Reply{Code: "ok", Phase: a.phase}
	}
	if a == nil || a.owner != p || a.id != cmd.Body.(manageipc.Reference).ID {
		return deny
	}
	reply := manageipc.Reply{Code: "ok"}
	switch cmd.Request.Operation {
	case "pair.cancel":
		if a.phase == "committing" {
			return busy
		}
		if !a.terminal() {
			a.cancel()
			a.code, a.result = "", rendezvous.PairResult{}
			if a.phase == "approval-pending" {
				a.phase = "cancelled"
			} else {
				a.phase = "cancelling"
			}
		}
	case "pair.reset":
		if !a.terminal() {
			return busy
		}
		s.current = nil
		return manageipc.Reply{Code: "ok", Phase: "idle"}
	case "pair.status":
		switch a.phase {
		case "waiting":
			ttl := max(1, (time.Until(a.expires)+time.Second-1)/time.Second)
			reply.Body.Page = []manageipc.Projection{{ID: a.id, Status: a.code, Revision: uint64(ttl)}}
		case "approval-pending":
			reply.Body.Page = []manageipc.Projection{{ID: a.result.Peer.DeviceID, Status: a.result.SAS}}
		}
	}
	reply.Phase = a.phase
	return reply
}

func (a *managedPairAttempt) terminal() bool {
	return a.phase == "failed" || a.phase == "committed" || a.phase == "cancelled"
}

func (a *managedPairAttempt) expire() {
	if a.terminal() || a.phase == "committing" || time.Now().Before(a.expires) {
		return
	}
	a.cancel()
	a.code, a.result = "", rendezvous.PairResult{}
	if a.phase == "approval-pending" {
		a.phase = "failed"
	} else {
		a.phase = "cancelling"
	}
}

func (s *managedPairService) run(ctx context.Context, a *managedPairAttempt) {
	defer a.cancel()
	var result rendezvous.PairResult
	err := s.start(ctx, a.owner, func(live context.Context, snapshot managedstate.Snapshot) error {
		cfg, err := managedPairConfig(snapshot)
		if err != nil {
			return err
		}
		defer clear(cfg.Identity.Private)
		code, err := rendezvous.GeneratePairCode()
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.current != a || a.phase != "connecting" || live.Err() != nil || ctx.Err() != nil {
			s.mu.Unlock()
			return context.Canceled
		}
		a.phase, a.code = "waiting", code
		s.mu.Unlock()
		result, err = rendezvous.RunPairHost(live, cfg, code, "", pairLifetime)
		if err != nil {
			return err
		}
		peer := result.Peer
		if _, seen := snapshot.History.History[peer.DeviceID]; seen || peer.DeviceID == snapshot.DeviceID || !peer.CanBeControlledBy() ||
			peer.IsRevoked() || peer.PairedAt <= 0 || result.SAS == "" {
			return manageipc.ErrAccessDenied
		}
		_, err = peer.PublicKey()
		return err
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != a {
		return
	}
	a.code = ""
	switch {
	case a.phase == "cancelling":
		a.phase = "cancelled"
	case err != nil || ctx.Err() != nil || result.SAS == "":
		a.phase = "failed"
	default:
		// The network and S0 are now closed. Only an explicit confirmation
		// can move this public candidate into the protected writer.
		a.phase, a.result, a.expires = "approval-pending", result, time.Now().Add(approvalLifetime)
	}
}

func (s *managedPairService) candidate(p approvalPrincipal, id string) (rendezvous.PeerRecord, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.current
	if a == nil || p != a.owner || id != a.id {
		return rendezvous.PeerRecord{}, "", false
	}
	a.expire()
	if a.phase != "approval-pending" {
		return rendezvous.PeerRecord{}, "", false
	}
	return a.result.Peer, a.result.SAS, true
}

// Called only from the ApprovalGuard CAS after recomputing the exact SAS,
// candidate and deny floor. Cancellation cannot overtake a committed writer.
func (s *managedPairService) commit(p approvalPrincipal, id string, publish func(rendezvous.PeerRecord) error) error {
	s.mu.Lock()
	a := s.current
	if a == nil || p != a.owner || id != a.id || a.phase != "approval-pending" || !time.Now().Before(a.expires) || publish == nil {
		s.mu.Unlock()
		return manageipc.ErrConflict
	}
	a.phase = "committing"
	peer := a.result.Peer
	s.mu.Unlock()
	err := publish(peer)
	s.mu.Lock()
	a.result = rendezvous.PairResult{}
	a.phase = "failed"
	if err == nil {
		a.phase = "committed"
	}
	s.mu.Unlock()
	return err
}

func (m *managedBackend) signalIntent(ctx context.Context, a signalRequest) desktopReply {
	reply := idleDesktopReply("access-denied", "信令由系统服务管理")
	op := map[string]string{"get-signal-config": "signal.get", "export-signal-config": "signal.export", "probe-signal": "signal.probe"}[a.Op]
	if op == "" || a.Token != "" || a.Clear || a.Draft != nil || a.Bundle != nil {
		return reply
	}
	r, err := m.invoke(ctx, manageipc.Control, op, manageipc.Empty{})
	if err != nil {
		return reply
	}
	s := signalSummary{Scope: "service", Source: "managed", Editable: false}
	reply.Signal = &s
	reply.SignalConfig = &signalPublicConfig{signalSummary: s, Profiles: []desktopSignalProfile{}, Missing: []string{}, Notice: reply.Message}
	reply.OK, reply.Code = true, "ok"
	if op == "signal.probe" && r.Phase != "ready" {
		reply.OK, reply.Code = false, "probe-failed"
	}
	return reply
}
