package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

type approvedMemoryStore struct {
	current                     []byte
	objects, manifests, records map[string][]byte
	publications                int
	corrupt                     string
}

func approvedRead(raw []byte) ([]byte, error) {
	if raw == nil {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(raw), nil
}
func (s *approvedMemoryStore) ReadCurrent() ([]byte, error) { return approvedRead(s.current) }
func (s *approvedMemoryStore) ReadObject(id string) ([]byte, error) {
	return approvedRead(s.objects[id])
}
func (s *approvedMemoryStore) ReadTransaction(id string) ([]byte, error) {
	return approvedRead(s.records[id])
}
func (s *approvedMemoryStore) ReadManifest(id string) ([]byte, error) {
	return approvedRead(s.manifests[id])
}
func (s *approvedMemoryStore) write(dest map[string][]byte, id string, data []byte, kind string) error {
	if kind != "transaction" && (approvalHash(data) != id || dest[id] != nil && !bytes.Equal(dest[id], data)) {
		return managedstate.ErrConflict
	}
	dest[id] = bytes.Clone(data)
	if s.corrupt == kind {
		dest[id][0] ^= 1
	}
	return nil
}
func (s *approvedMemoryStore) StageObject(id string, data []byte) error {
	return s.write(s.objects, id, data, "object")
}
func (s *approvedMemoryStore) StageManifest(id string, data []byte) error {
	return s.write(s.manifests, id, data, "manifest")
}
func (s *approvedMemoryStore) RecordTransaction(id string, data []byte) error {
	return s.write(s.records, id, data, "transaction")
}
func (s *approvedMemoryStore) PublishCurrent(old, next []byte) error {
	if !bytes.Equal(s.current, old) {
		return managedstate.ErrConflict
	}
	s.current = bytes.Clone(next)
	s.publications++
	return nil
}

type approvalMigrationEvidence struct{ src managedstate.LegacySource }

func (approvalMigrationEvidence) Verify(managedstate.MigrationRecord, managedstate.Phase) error {
	return nil
}
func (e approvalMigrationEvidence) Source() (managedstate.LegacySource, error) { return e.src, nil }

func approvalGenerationFixture(t *testing.T, op string) (*approvedMemoryStore, *denyJournal, approvalTicket, []byte) {
	t.Helper()
	db := &approvedMemoryStore{objects: make(map[string][]byte), manifests: make(map[string][]byte), records: make(map[string][]byte)}
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	src := managedstate.LegacySource{Release: "v0.2.1", TrustedGrants: true, Files: make(map[string]managedstate.SourceFile)}
	for name, raw := range map[string]string{
		"device-key.json":      fmt.Sprintf(`{"version":1,"device_id":"%s","seed":"%s"}`, id.DeviceID, base64.StdEncoding.EncodeToString(id.Private.Seed())),
		"pairing-policy.json":  `{"version":1,"policies":{"paired-controller":{"revoked":true,"unattended_login":false}}}`,
		"signal-profiles.json": `{"version":1,"default_profile_id":"srv","profiles":[{"name":"Server","id":"srv","mode":"signal_server","url":"wss://example.invalid/v1/ws","tls_policy":"system_ca"}]}`,
	} {
		src.Files[name] = managedstate.SourceFile{Identity: managedstate.FileIdentity{VolumeSerial: 5, FileID: manageipc.NewID()}, Data: []byte(raw)}
	}
	sum, err := src.Digest()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := managedstate.MigrationRecord{Schema: managedstate.Schema, InstallationID: manageipc.NewID(), TransactionID: manageipc.NewID(), Phase: managedstate.Approved,
		Candidate: 1, SourceFormat: src.Release, SourceDigest: sum, DenyRevision: 1, ApprovalID: manageipc.NewID(), ApproverBinding: "fixture", ApprovedScope: "migration",
		TargetVersion: managedstate.MinimumVersion, ApprovalExpiry: now.Add(time.Minute).Unix()}
	migration, err := managedstate.Begin(db, r, src, now)
	if err != nil {
		t.Fatal(err)
	}
	for migration.Record().Phase != managedstate.Completed {
		if err = migration.Advance(approvalMigrationEvidence{src}, now); err != nil {
			t.Fatal(err)
		}
	}
	c, state, err := managedstate.ReadCommitted(db, r.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	defer clearApprovalSecrets(&state)
	if err = initializeDenials(db, c, state); err != nil {
		t.Fatal(err)
	}
	writer, err := openServiceWriter(db, c, state)
	if err != nil {
		t.Fatal(err)
	}
	d := writer.latest.Load()
	owner := approvalPrincipal{User: "requester", Logon: "logon", Session: 1, PID: 2, Created: 3, Auth: 4, Console: 5}
	admin := approvalPrincipal{User: "approver", Logon: "admin", Session: 1, PID: 6, Created: 7, Auth: 8, Console: 5, Admin: true}
	x := approvalDiff{Operation: op, Install: c.InstallationID, Service: manageipc.NewID(), Worker: manageipc.NewID(), Generation: c.Generation, Floor: d.Floor, Revision: 1}
	switch op {
	case "operators.set":
		x.Target, x.Before, x.After = owner.User, "console", "operator"
	case "policy.allow":
		x.Target, x.Before, x.After = managedstate.ControllerPolicy, "read-only", "allow-control"
	case "pair.confirm":
		peer, e := rendezvous.NewEphemeralIdentity()
		if e != nil {
			t.Fatal(e)
		}
		x.Target, x.Before, x.After = manageipc.NewID(), "unpaired", "controller "+peer.DeviceID+", SAS 123456"
		x.PeerID, x.PublicKey, x.PairedAt = peer.DeviceID, base64.StdEncoding.EncodeToString(peer.Public), now.Unix()
	default:
		t.Fatal("unsupported approval fixture")
	}
	guard := ApprovalGuard{now: time.Now}
	ticket, err := guard.prepare(owner, x, func() (func(), error) { return func() {}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer guard.cancel(ticket.ID)
	ticket, err = guard.inspect(ticket.ID, admin)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := jsonv2.Marshal(workbenchLedger{Revision: 2, Records: []approvalRecord{{Ticket: ticket, OperationID: ticket.ID}}}, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	db.publications = 0
	return db, d, ticket, ledger
}

func TestStageApprovedGeneration(t *testing.T) {
	for _, op := range []string{"pair.confirm", "operators.set", "policy.allow"} {
		t.Run(op, func(t *testing.T) {
			db, d, ticket, ledger := approvalGenerationFixture(t, op)
			raw := bytes.Clone(db.current)
			next, candidate, err := stageApprovedGeneration(db, d.Current, ticket, ledger)
			if err != nil {
				t.Fatal(err)
			}
			hash := approvalHash(ledger)
			if !bytes.Equal(raw, db.current) || db.publications != 0 || next.Generation != 2 || next.TransactionID != hash[:32] ||
				!bytes.Equal(db.objects[hash], ledger) || candidate.Identity != nil || candidate.Signal != nil || candidate.Receipt.TransactionID != next.TransactionID {
				t.Fatal("staged grant leaked private bytes or changed CURRENT")
			}
			r, err := managedstate.ReadRecord(db, next.TransactionID, next.InstallationID)
			if err != nil || r.Phase != managedstate.CommitIntent || r.ApprovalID != ticket.ID || r.ApprovedScope != "workbench:"+hash ||
				r.PreviousCurrentSHA256 != approvalHash(raw) || r.ManifestSHA256 != next.ManifestSHA256 {
				t.Fatal("intent mismatch", err)
			}
			if op == "pair.confirm" {
				peer := candidate.Peers.Peers[ticket.Diff.PeerID]
				history := candidate.History.History[peer.DeviceID]
				if peer.Role != rendezvous.RoleController || peer.PubKey != ticket.Diff.PublicKey || peer.Revoked || candidate.Peers.Revision != 2 ||
					history.PairRevision != 2 || history.Deleted || history.ReviewRequired {
					t.Fatal("unexpected controller grant")
				}
			} else if len(candidate.Peers.Peers) != 0 || candidate.Peers.Revision != 1 {
				t.Fatal("unrelated pairing change")
			}
			row := candidate.Policy.Policies[managedstate.ControllerPolicy]
			if row.UnattendedLogin || row.Revoked == (op == "policy.allow") || (candidate.Policy.Revision == 2) != (op == "policy.allow") {
				t.Fatal("unexpected policy change")
			}
			if _, _, err = stageApprovedGeneration(db, d.Current, ticket, ledger); err == nil {
				t.Fatal("intent reused")
			}
		})
	}
	for _, kind := range []string{"object", "transaction", "manifest", "ledger", "generation", "approver"} {
		t.Run(kind, func(t *testing.T) {
			db, d, ticket, ledger := approvalGenerationFixture(t, "pair.confirm")
			switch kind {
			case "ledger":
				ledger[0] ^= 1
			case "generation":
				d.Current.Generation = math.MaxUint64
			case "approver":
				ticket.Approver.PID = ticket.Requester.PID
			default:
				db.corrupt = kind
			}
			next, s, err := stageApprovedGeneration(db, d.Current, ticket, ledger)
			if err == nil || next.Generation != 0 || s.Identity != nil || s.Signal != nil || db.publications != 0 {
				t.Fatal("invalid or ambiguous staging was accepted")
			}
		})
	}
	db, d, ticket, _ := approvalGenerationFixture(t, "pair.confirm")
	_, s, err := managedstate.ReadCommitted(db, d.Current.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	defer clearApprovalSecrets(&s)
	s.History.History[ticket.Diff.PeerID] = managedstate.PeerHistory{DeviceID: ticket.Diff.PeerID, PairRevision: 1, Deleted: true}
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrFloor {
		t.Fatal("resurrected deleted peer")
	}
	delete(s.History.History, ticket.Diff.PeerID)
	s.Peers.Revision = math.MaxUint64
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrExhausted {
		t.Fatal("peer overflow")
	}
}

func TestStageApprovedGenerationPolicyFloor(t *testing.T) {
	db, d, ticket, _ := approvalGenerationFixture(t, "policy.allow")
	_, s, err := managedstate.ReadCommitted(db, d.Current.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	defer clearApprovalSecrets(&s)
	s.Receipt.Policy.NeedsReview = true
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrFloor {
		t.Fatal("approved an unreviewed policy")
	}
	s.Receipt.Policy.NeedsReview = false
	d.Receipts = []manageipc.Receipt{{Operation: "policy.revoke"}}
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrFloor {
		t.Fatal("overrode an existing revocation")
	}
	d.Receipts = nil
	d.Policy.Revision++
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrFloor {
		t.Fatal("overrode a newer deny policy")
	}
	d.Policy.Revision, s.Policy.Revision = math.MaxUint64, math.MaxUint64
	if applyApprovedChange(&s, d, ticket) != managedstate.ErrExhausted {
		t.Fatal("policy revision wrapped")
	}
}

func TestStageApprovedGenerationPreservesLedger(t *testing.T) {
	db, d, operator, ledger := approvalGenerationFixture(t, "operators.set")
	next, state, err := stageApprovedGeneration(db, d.Current, operator, ledger)
	if err != nil {
		t.Fatal(err)
	}
	d, err = commitApprovedGeneration(db, d, next, state, operator, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	// Append an approved control policy without replacing the operator.
	ticket := operator
	ticket.ID = manageipc.NewID()
	ticket.Diff.Revision, ticket.Diff.Generation = 2, next.Generation
	ticket.Diff.Operation, ticket.Diff.Target = "policy.allow", managedstate.ControllerPolicy
	ticket.Diff.Before, ticket.Diff.After = "read-only", "allow-control"
	ticket.Digest, err = ticket.digest()
	if err != nil {
		t.Fatal(err)
	}
	l := workbenchLedger{Revision: 3, Records: []approvalRecord{{Ticket: operator, OperationID: operator.ID}, {Ticket: ticket, OperationID: ticket.ID}}}
	raw, err := jsonv2.Marshal(l, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	l.Records[0].Ticket.Diff.Target = "different-user"
	tampered, err := jsonv2.Marshal(l, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = stageApprovedGeneration(db, next, ticket, tampered); err == nil {
		t.Fatal("overwrote an old approval")
	}
	proposed, candidate, err := stageApprovedGeneration(db, next, ticket, raw)
	if err != nil || proposed.Generation != 3 || !currentMatches(db, d.Current) || candidate.Policy.Revision != 2 || db.publications != 1 {
		t.Fatal("unexpected second staged approval", err)
	}
}

func TestManagedPairOwnerAndConfirmation(t *testing.T) {
	if _, ok := parseDesktopRequest([]byte(`{"v":1,"op":"confirm-pair"}`)); !ok {
		t.Fatal("missing confirm-pair")
	}
	if _, ok := parseDesktopRequest([]byte(`{"v":1,"op":"confirm-pair","code":""}`)); ok {
		t.Fatal("client-supplied pairing field")
	}
	url, pin, _, stop := startLocalRendezvous(t, "")
	defer stop()
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := json.Marshal(map[string]any{"version": 1, "device_id": id.DeviceID, "seed": id.Private.Seed()})
	profile := rendezvous.SignalProfile{ID: "srv", Name: "Fixture", Mode: rendezvous.ModeSignalServer, URL: url, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin}
	encode := func(p rendezvous.SignalProfile) []byte {
		data, e := json.Marshal(rendezvous.ProfileConfig{Version: 1, DefaultProfileID: p.ID, Profiles: []rendezvous.SignalProfile{p}})
		if e != nil {
			t.Fatal(e)
		}
		return data
	}
	snapshot := managedstate.Snapshot{DeviceID: id.DeviceID, Identity: identity, Signal: encode(profile)}
	saved, err := managedPairConfig(snapshot)
	if err != nil || saved.DialPolicy == nil {
		t.Fatal("missing managed pairing policy", err)
	}
	clear(saved.Identity.Private)
	profile.TokenRequired = true
	missing := snapshot
	missing.Signal = encode(profile)
	if _, err := managedPairConfig(missing); err != managedstate.ErrCredential {
		t.Fatal("accepted missing protected token")
	}
	t.Run("built-in only when no saved profile", func(t *testing.T) {
		setBuiltinSignalForTest(t, url, pin, operationID())
		fresh := snapshot
		fresh.Signal = nil
		cfg, err := managedPairConfig(fresh)
		if err != nil || cfg.DialPolicy == nil || cfg.URL != url || cfg.CertPin != pin || cfg.Token != defaultSignalToken {
			t.Fatal("missing managed built-in profile", err)
		}
		clear(cfg.Identity.Private)
		fresh.Signal = []byte("{}")
		if _, err := managedPairConfig(fresh); err != managedstate.ErrCredential {
			t.Fatal("fell back after invalid protected configuration")
		}
	})
	owner := approvalPrincipal{User: "user", Logon: "logon", Session: 1, PID: 2, Created: 3, Console: 4, Auth: 5}
	other := owner
	other.Created++
	var leased atomic.Bool
	s := managedPairService{start: func(ctx context.Context, p approvalPrincipal, run func(context.Context, managedstate.Snapshot) error) error {
		if p != owner || leased.Swap(true) {
			return manageipc.ErrBusy
		}
		defer leased.Store(false)
		return run(ctx, snapshot)
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	opID := manageipc.NewID()
	request := func(p approvalPrincipal, op string) manageipc.Reply {
		rule, _ := manageipc.Lookup(manageipc.Control, manageipc.ToServer, op)
		cmd := manageipc.Command{Rule: rule, Request: manageipc.Request{Operation: op, OperationID: manageipc.NewID()}, Body: manageipc.Reference{ID: opID}}
		if op == "pair.begin" {
			cmd.Request.OperationID = opID
			cmd.Body = manageipc.Empty{}
		}
		return s.execute(ctx, p, cmd)
	}
	if r := request(owner, "pair.begin"); r.Code != "ok" {
		t.Fatal(r.Code)
	}
	defer request(owner, "pair.cancel")
	reach := func(phase string) manageipc.Reply {
		t.Helper()
		for {
			r := request(owner, "pair.status")
			if r.Phase == phase {
				return r
			}
			if ctx.Err() != nil || r.Code != "ok" || r.Phase == "failed" {
				t.Fatalf("waiting for %s, got %s/%s", phase, r.Code, r.Phase)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waiting := reach("waiting")
	if len(waiting.Body.Page) != 1 || !leased.Load() {
		t.Fatal("missing leased code")
	}
	for _, op := range []string{"pair.begin", "pair.cancel", "pair.reset", "pair.status"} {
		if r := request(other, op); r.Code != "access-denied" || len(r.Body.Page) != 0 {
			t.Fatalf("non-owner %s", op)
		}
	}
	if _, _, ok := s.candidate(owner, opID); ok {
		t.Fatal("unverified candidate")
	}
	controller, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var result rendezvous.PairResult
	for {
		result, err = rendezvous.RunPairController(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Identity: controller}, waiting.Body.Page[0].Status, "Laptop")
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	pending := reach("approval-pending")
	peer, sas, ok := s.candidate(owner, opID)
	if !ok || leased.Load() || peer.DeviceID != controller.DeviceID || sas != result.SAS || len(pending.Body.Page) != 1 || pending.Body.Page[0].Status != sas {
		t.Fatal("candidate exposed before lease release or wrong SAS")
	}
	if _, _, ok := s.candidate(other, opID); ok {
		t.Fatal("non-owner candidate")
	}
	var writes int
	publish := func(p rendezvous.PeerRecord) error {
		if r := request(owner, "pair.cancel"); r.Code != "busy" || p.DeviceID != controller.DeviceID {
			t.Error("cancel overtook commit or wrong target")
		}
		writes++
		return nil
	}
	if s.commit(other, opID, publish) == nil || s.commit(owner, opID, publish) != nil || s.commit(owner, opID, publish) == nil || writes != 1 {
		t.Fatal("pair commit not single use")
	}
	reach("committed")
	if r := request(owner, "pair.reset"); r.Phase != "idle" {
		t.Fatal("terminal reset")
	}
}

func TestManagedPairCLIWaitForApproval(t *testing.T) {
	id := manageipc.NewID()
	requested := false
	polls := 0
	m := managedBackend{mode: ManagedClient, installationID: manageipc.NewID()}
	m.elevate = func(approval string) error {
		if approval != id {
			t.Fatal("wrong approval ID")
		}
		requested = true
		return nil
	}
	m.exchange = func(_ context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		if ch != manageipc.Control {
			t.Fatal("unexpected CLI channel")
		}
		switch q.Operation {
		case "approval.prepare":
			var req manageipc.ApprovalRequest
			if json.Unmarshal(q.Body, &req) != nil || req.Operation != "operators.set" || req.Target != "current-user" {
				t.Fatal("unexpected approval intent")
			}
			return manageipc.Reply{Code: "ok", Phase: "approval-pending", Body: manageipc.ReplyBody{ApprovalID: id}}, nil
		case "operation.status":
			var ref manageipc.Reference
			if !requested || json.Unmarshal(q.Body, &ref) != nil || ref.ID != id {
				t.Fatal("missing elevation binding")
			}
			polls++
			if polls == 1 {
				return manageipc.Reply{Code: "ok", Phase: "approval-pending"}, nil
			}
			return manageipc.Reply{Code: "ok", Phase: "committed", Committed: true}, nil
		default:
			t.Fatalf("unexpected operation %s", q.Operation)
		}
		return manageipc.Reply{}, manageipc.ErrAccessDenied
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := m.cliPair(ctx, []string{"--request-operator"}, &out); err != nil || polls != 2 || m.approvalID != "" || out.String() != "committed\n" {
		t.Fatalf("CLI returned before receipt: %v", err)
	}
}

func pairBridgeFixture(t *testing.T, o residentOptions) *desktopBridge {
	t.Helper()
	o.dir = t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(o.dir)
	if err != nil {
		t.Fatal(err)
	}
	m := initTrayModel(t.Context(), o, id, nil)
	m.qtViewers = true
	b := &desktopBridge{model: m, dir: o.dir}
	t.Cleanup(func() { b.Close(); m.close() })
	return b
}

func pairRPC(t *testing.T, b *desktopBridge, op string, params map[string]any) desktopReply {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["v"], params["op"] = 1, op
	data, _ := json.Marshal(params)
	q, ok := parseDesktopRequest(data)
	if !ok {
		t.Fatalf("rejected %s", op)
	}
	return b.handle(t.Context(), q)
}

func pairPhase(t *testing.T, b *desktopBridge, phase string) desktopReply {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		r := pairRPC(t, b, "snapshot", nil)
		if r.PairState.Phase == phase {
			return r
		}
		if r.PairState.Phase == "failed" {
			t.Fatal(r.PairState.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("never reached %s", phase)
	return desktopReply{}
}

func TestDesktopPairBothTransports(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	for _, transport := range []string{"direct", "signal_server"} {
		t.Run(transport, func(t *testing.T) {
			var o residentOptions
			hostParams := map[string]any{"transport": transport, "role": "host", "label": "Studio"}
			ctrlParams := map[string]any{"transport": transport, "role": "controller", "label": "Laptop"}
			if transport == "signal_server" {
				url, pin, _, closeServer := startLocalRendezvous(t, "pair-fixture")
				t.Cleanup(closeServer)
				t.Setenv("LANDREMOTE_SIGNAL_TOKEN", "pair-fixture")
				o.signal, o.pin = url, pin
			} else {
				ln, err := net.Listen("tcp", "localhost:0")
				if err != nil {
					t.Fatal(err)
				}
				port := ln.Addr().(*net.TCPAddr).Port
				ln.Close()
				hostParams["listenPort"] = port
				ctrlParams["directAddr"] = fmt.Sprintf("localhost:%d", port)
			}
			host, ctrl := pairBridgeFixture(t, o), pairBridgeFixture(t, o)
			if r := pairRPC(t, host, "start-pair", hostParams); !r.OK {
				t.Fatal(r.Message)
			}
			h := pairPhase(t, host, "waiting")
			if h.PairState.Code == "" || strings.Contains(h.Message, h.PairState.Code) || h.PairState.ExpiresInSec <= 0 ||
				h.PairState.CanPairServer != (transport == "signal_server") {
				t.Fatal("invalid waiting state")
			}
			if _, err := acquireSessionLease(host.dir); err == nil {
				t.Fatal("viewer admitted during pairing")
			}
			ctrlParams["code"] = h.PairState.Code
			if r := pairRPC(t, ctrl, "start-pair", ctrlParams); !r.OK {
				t.Fatal(r.Message)
			}
			c := pairPhase(t, ctrl, "paired")
			h = pairPhase(t, host, "paired")
			if c.PairState.SAS != h.PairState.SAS || len(c.PairState.SAS) != 6 || h.PairState.Code != "" || h.PairState.Active || h.PairState.PeerName != "Laptop" ||
				len(c.Devices) != 1 || c.Devices[0].Name != "Studio" || c.Devices[0].DeviceID != host.model.id.DeviceID {
				t.Fatal("wrong pair result or device list")
			}
			if _, _, err := openPeerStore(host.dir).CheckAllowed(ctrl.model.id.DeviceID); err != nil {
				t.Fatal(err)
			}
			if s := pairRPC(t, ctrl, "reset-pair", nil).PairState; s.Phase != "idle" || s.SAS != "" {
				t.Fatal("stale SAS")
			}
		})
	}
}

func TestDesktopPairAdmissionCancel(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	b := pairBridgeFixture(t, residentOptions{})
	start := func() desktopReply {
		return pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"})
	}
	release, err := acquireSessionLease(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	if r := start(); r.OK || r.PairState.Phase != "failed" {
		t.Fatal("accepted active session")
	}
	release()
	b.model.viewer = &localViewer{}
	if r := start(); r.OK || r.PairState.Phase != "failed" {
		t.Fatal("accepted viewer")
	}
	b.model.viewer = nil
	if r := start(); !r.OK {
		t.Fatal(r.Message)
	}
	pairPhase(t, b, "waiting")
	if start().OK {
		t.Fatal("accepted second pair")
	}
	if r := pairRPC(t, b, "cancel-pair", nil); !r.OK || r.PairState.Code != "" {
		t.Fatal("cancel")
	}
	pairPhase(t, b, "cancelled")
	if r := pairRPC(t, b, "reset-pair", nil); r.PairState.Phase != "idle" {
		t.Fatal("reset")
	}
	if records, err := openPeerStore(b.dir).List(); err != nil || len(records) != 0 {
		t.Fatal("unexpected persistence")
	}
}

func TestDesktopPairLiveWorker(t *testing.T) {
	dir := t.TempDir()
	id, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	var busy, refreshed atomic.Bool
	busy.Store(true)
	dial := func(context.Context) (workbenchConn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			var req workbenchRequest
			if readWorkbench(remote, &req, 1024) != nil {
				return
			}
			if req.Op == "refresh" {
				refreshed.Store(true)
			} else if req.Op != "snapshot" {
				t.Errorf("unexpected worker operation %s", req.Op)
				return
			}
			s := workbenchSnapshot{Host: "在线", DeviceID: id.DeviceID, Peers: []PeerStatus{}, Busy: busy.Load()}
			_ = writeWorkbench(remote, workbenchReply{Version: 1, Code: "ok", workbenchSnapshot: s})
		}()
		return local, nil
	}
	b := newServiceBridge(t.Context(), residentOptions{dir: dir}, dial)
	defer b.Close()
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"}); r.OK || !r.CanDisconnect {
		t.Fatal("busy worker must retain control")
	}
	busy.Store(false)
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	params := make(chan map[string]any, 1)
	done := make(chan error, 1)
	go func() {
		_, err := rendezvous.RunDirectPairHost(t.Context(), rendezvous.DirectPairHostConfig{Identity: host, ListenAddr: "localhost:0",
			OnListening: func(addr net.Addr, code string) {
				params <- map[string]any{"role": "controller", "transport": "direct", "directAddr": addr.String(), "code": code}
			}})
		done <- err
	}()
	select {
	case q := <-params:
		if r := pairRPC(t, b, "start-pair", q); !r.OK {
			t.Fatal(r.Message)
		}
	case err := <-done:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("listener unavailable")
	}
	got := pairPhase(t, b, "paired")
	if !got.PairState.ServiceManaged || got.PairState.PeerID != rendezvous.ShortID(host.DeviceID) {
		t.Fatal("wrong managed identity")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b.model.workers.Wait()
	if !refreshed.Load() {
		t.Fatal("missing worker refresh")
	}
	if _, _, err := openPeerStore(dir).CheckAllowed(host.DeviceID); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopPairServiceNoSignal(t *testing.T) {
	t.Setenv("LANDREMOTE_SIGNAL_URL", "")
	dir := t.TempDir()
	if _, err := rendezvous.LoadOrCreateIdentity(dir); err != nil {
		t.Fatal(err)
	}
	b := newServiceBridge(t.Context(), residentOptions{dir: dir}, func(context.Context) (workbenchConn, error) { return nil, errWorkbench })
	defer b.Close()
	s := pairRPC(t, b, "snapshot", nil).PairState
	if !s.ServiceManaged || s.CanPairServer || !s.CanPairDirect || s.Notice == "" {
		t.Fatal("capabilities")
	}
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "signal_server"}); r.OK || r.PairState.Error != servicePairNotice {
		t.Fatal("attempted service WSS takeover")
	}
	if r := pairRPC(t, b, "start-pair", map[string]any{"role": "host", "transport": "direct"}); !r.OK {
		t.Fatal(r.Message)
	}
	pairPhase(t, b, "waiting")
	pairRPC(t, b, "cancel-pair", nil)
	pairPhase(t, b, "cancelled")
	if !pairRPC(t, b, "reset-pair", nil).OK {
		t.Fatal("offline reset failed")
	}
}

func TestDesktopPairValidation(t *testing.T) {
	for _, addr := range []string{"", `,"directAddr":""`, `,"directAddr":"studio.local:19443"`, `,"directAddr":"[fd00::1]:19443"`} {
		line := `{"v":1,"op":"start-pair","role":"controller","transport":"direct","code":"ABCDEFGHJKLMNPQR"` + addr + "}"
		if _, ok := parseDesktopRequest([]byte(line)); !ok {
			t.Errorf("rejected direct pairing address %q", addr)
		}
	}
	for _, s := range []string{
		`{"v":2,"op":"reset-pair"}`, `{"v":1,"op":"cancel-pair","label":""}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","listenPort":65536}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","listenPort":null}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","role":"host"}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"signal_server","listenPort":1}`,
		`{"v":1,"op":"start-pair","role":"controller","transport":"signal_server","code":"bad"}`,
		`{"v":1,"op":"start-pair","role":"controller","transport":"direct","code":"ABCDEFGHJKLMNPQR","directAddr":"tcp://example.invalid:443"}`,
		`{"v":1,"op":"start-pair","role":"other","transport":"direct"}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"direct","secret":""}`,
	} {
		if _, ok := parseDesktopRequest([]byte(s)); ok {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestPairCLIDirect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, ctrl := t.TempDir(), t.TempDir()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		err := pairCommand(ctx, []string{"--role", "host", "--state-dir", host, "--direct-listen", "localhost:0"}, writer)
		writer.Close()
		done <- err
	}()
	lines := bufio.NewScanner(reader)
	if !lines.Scan() {
		t.Fatal("missing generated code")
	}
	_, code, ok := strings.Cut(lines.Text(), "): ")
	if !ok || !lines.Scan() {
		t.Fatal("missing listener")
	}
	fields := strings.Fields(lines.Text())
	if len(fields) < 3 {
		t.Fatal("missing address")
	}
	var out bytes.Buffer
	err := pairCommand(ctx, []string{"--role", "controller", "--state-dir", ctrl, "--direct-addr", strings.TrimSuffix(fields[2], "."), "--code", code}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !lines.Scan() {
		t.Fatal("no host result")
	}
	_, sas, ok := strings.Cut(lines.Text(), "sas=")
	if !ok || len(sas) != 6 || !strings.Contains(out.String(), "sas="+sas) {
		t.Fatal("CLI SAS mismatch")
	}
	for lines.Scan() {
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDesktopPairErrorMessages(t *testing.T) {
	for cause, want := range map[error]string{
		ErrEgressDenied:     "当前网络策略不允许此直连地址，请检查网卡和允许的网段。",
		ErrEgressUnverified: "无法确认安全网络路由，请检查网卡和路由设置后重试。",
		io.EOF:              "fallback",
	} {
		if got := directPairError(fmt.Errorf("dial: %w", cause), "fallback"); got.Error() != want {
			t.Fatal(got)
		}
	}
	if got := serverPairFailure(fmt.Errorf("wrapped: %w", rendezvous.ErrPairRateLimited)); got != "配对请求过于频繁，请稍后再试。" {
		t.Fatal(got)
	}
}

func TestDesktopPairWorkerCapability(t *testing.T) {
	for _, tc := range []struct {
		configured, ready bool
		notice            string
	}{
		{false, false, servicePairNotice}, {true, false, servicePairConnecting}, {true, true, ""},
	} {
		dir := t.TempDir()
		id, err := rendezvous.LoadOrCreateIdentity(dir)
		if err != nil {
			t.Fatal(err)
		}
		b := newServiceBridge(t.Context(), residentOptions{dir: dir}, testWorkerDial(func(op string) workbenchReply {
			return workbenchReply{Code: "ok", workbenchSnapshot: workbenchSnapshot{DeviceID: id.DeviceID, Peers: []PeerStatus{}, Host: "online", CanPairServer: tc.ready, ServerConfigured: tc.configured}}
		}))
		s := pairRPC(t, b, "snapshot", nil).PairState
		b.Close()
		if s.CanPairServer != tc.ready || s.Notice != tc.notice || !s.CanPairDirect {
			t.Fatalf("capability %+v", s)
		}
	}
}

func TestDefaultPairClientUsesOnlySelectedWSS(t *testing.T) {
	selected, other := &rendezvous.Client{}, &rendezvous.Client{}
	v1 := &multiSignalClient{directSignalClient: &directSignalClient{cfg: rendezvous.ProfileConfig{DefaultProfileID: "primary"}}, servers: map[string]*rendezvous.Client{"primary": selected, "other": other}, fallback: "other"}
	v2 := &RouteCoordinator{config: rendezvous.ProfileConfigV2{DefaultProfileID: "primary"}, pool: signalPool{byProfile: map[string]*poolEntry{"primary": {entry: &signalEntry{server: selected}}, "other": {entry: &signalEntry{server: other}}}}}
	if defaultPairClient(v1) != selected || defaultPairClient(v2) != selected {
		t.Fatal("wrong default")
	}
	v2.pendingChanges.Store(1)
	if defaultPairClient(v2) != nil {
		t.Fatal("network invalidation ignored")
	}
	v2.pendingChanges.Store(0)
	v1.cfg.DefaultProfileID = "direct"
	v2.config.DefaultProfileID = "direct"
	if defaultPairClient(v1) != nil || defaultPairClient(v2) != nil {
		t.Fatal("borrowed fallback")
	}
}
