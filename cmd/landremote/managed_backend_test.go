package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

func TestManagedCLIEntryBeforeDiscovery(t *testing.T) {
	old := probeInvocation
	defer func() { probeInvocation = old }()
	dir := filepath.Join(t.TempDir(), "must-not-exist")
	id := manageipc.NewID()
	for _, probe := range []ModeProbe{
		{},
		{Role: clientRole, Anchor: absent, Service: absent, ProbeError: os.ErrPermission},
		{Role: clientRole, Anchor: present, Service: absent},
		{Role: clientRole, Anchor: present, MinimumReader: managedstate.MinimumReader + 1},
		{Role: clientRole, Anchor: present, Service: present, ServiceRunning: true, InstallationID: id, ServiceInstallationID: id, MinimumReader: managedstate.MinimumReader, SupportedImage: true, ProtectedAnchor: true},
	} {
		want := DetectManagedMode(probe)
		for _, cmd := range []string{"app", "desktop-bridge", "pair", "host-daemon", "paired-view", "signal-config", "update-config-downgrade"} {
			calls := 0
			probeInvocation = func([]string) (ModeProbe, managedDispatch) {
				return probe, func(ctx context.Context, m ManagedMode, args []string, _ io.Writer) error {
					calls++
					if m != want || args[0] != cmd {
						t.Errorf("wrong dispatch %v %q", m, args)
					}
					return errManagedUnavailable
				}
			}
			if err := cliWithPolicy(t.Context(), []string{cmd, "--state-dir", dir}, ""); !errors.Is(err, errManagedUnavailable) || calls != 1 {
				t.Fatalf("%s ran legacy parser in %v", cmd, want)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("state directory touched: %v", err)
			}
		}
	}
}

func TestManagedBridgeNoBypass(t *testing.T) {
	oldProbe := probeInvocation
	defer func() { probeInvocation = oldProbe }()
	probeInvocation = func([]string) (ModeProbe, managedDispatch) { return ModeProbe{ProbeError: os.ErrPermission}, nil }
	dir := t.TempDir()
	// A working legacy identity must not substitute for the authenticated ID.
	other, err := rendezvous.LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	public, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	available := true
	m := &managedBackend{installationID: manageipc.NewID(), mode: ManagedClient}
	m.exchange = func(ctx context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		calls = append(calls, q.Operation)
		if !available {
			return manageipc.Reply{}, errManagedUnavailable
		}
		if ch != manageipc.Control {
			t.Fatal("unexpected channel", ch)
		}
		switch q.Operation {
		case "state.snapshot":
			return manageipc.Reply{Code: "ok", Phase: "management-ready", Body: manageipc.ReplyBody{Page: []manageipc.Projection{{ID: public.DeviceID, Status: "disabled"}}}}, nil
		case "peers.list", "pair.begin", "signal.get":
			return manageipc.Reply{Code: "access-denied"}, nil
		default:
			t.Fatalf("unexpected operation %s", q.Operation)
		}
		return manageipc.Reply{}, errManagedUnavailable
	}
	b := newManagedBridge(t.Context(), m, dir)
	defer b.Close()
	r := b.handle(t.Context(), desktopRequest{Version: 1, Op: "snapshot"})
	if !r.ManagedMode || r.Version != 1 || r.Mode != "service-controller" || !r.ControllerAvailable || b.model.id == nil || b.model.id.DeviceID != public.DeviceID || b.model.id.DeviceID == other.DeviceID || len(b.model.id.Private) != 0 || b.managed.peerStore() != nil {
		t.Fatalf("managed projection failed: %v, %v", r.Code, calls)
	}
	if b.offlinePairIdentity() != nil {
		t.Fatal("offline key exposed")
	}
	if r.PairState == nil || r.PairState.CanPairServer || r.PairState.CanPairDirect || r.RecoveryRequired != !b2TrustAvailable() {
		t.Fatal("operator or update trust inferred from public identity")
	}
	for _, line := range []string{
		`{"v":1,"op":"start-pair","role":"host","transport":"direct"}`,
		`{"v":1,"op":"start-pair","role":"host","transport":"signal_server"}`,
		`{"v":1,"op":"get-signal-config"}`,
		`{"v":1,"op":"set-control","mode":"allowed"}`,
	} {
		q, ok := parseDesktopRequest([]byte(line))
		if !ok || b.handle(t.Context(), q).OK {
			t.Fatalf("legacy fallback for %s", line)
		}
	}
	available = false
	if r = b.handle(t.Context(), desktopRequest{Op: "snapshot"}); r.ControllerAvailable || r.HostManageable || b.model.id != nil || !r.ManagedMode {
		t.Fatal("failed management probe retained authority")
	}
	legacy := newServiceBridge(t.Context(), residentOptions{dir: dir}, func(context.Context) (workbenchConn, error) { t.Fatal("legacy worker called"); return nil, nil })
	defer legacy.Close()
	if legacy.worker != nil || !legacy.handle(t.Context(), desktopRequest{Op: "snapshot"}).ManagedMode {
		t.Fatal("legacy bridge opened without positive standalone proof")
	}
	after, err := os.ReadDir(dir)
	if err != nil || len(after) != len(before) {
		t.Fatalf("legacy directory changed %v -> %v: %v", before, after, err)
	}
	for i := range before {
		if before[i].Name() != after[i].Name() {
			t.Fatal("unexpected store write")
		}
	}
}

func TestManagedBridgeAuthenticatedFault(t *testing.T) {
	for _, code := range []string{"recovery-required", "upgrade-required"} {
		t.Run(code, func(t *testing.T) {
			m := &managedBackend{mode: ManagedClient, installationID: manageipc.NewID()}
			var calls int
			m.exchange = func(_ context.Context, _ manageipc.Channel, _ manageipc.Request) (manageipc.Reply, error) {
				calls++
				return manageipc.Reply{Code: code}, nil
			}
			b := newManagedBridge(t.Context(), m, t.TempDir())
			defer b.Close()
			for _, op := range []string{"snapshot", "request-operator", "start-pair"} {
				r := b.handle(t.Context(), desktopRequest{Version: 1, Op: op})
				if r.OK || r.Code != code || r.ServiceStatus != code || r.ControllerAvailable || r.RecoveryRequired != (code == "recovery-required") || r.UpgradeRequired != (code == "upgrade-required") || calls != 1 {
					t.Fatal("fault failed to fence subsequent operations", op, r.ServiceStatus, calls)
				}
			}
		})
	}
}

func TestDesktopBridgeManagedFrameLimits(t *testing.T) {
	for _, s := range []string{
		`{"v":1,"op":"snapshot","op":"request-operator"}`,
		`{"v":1,"op":"set-control","mode":"read-only","mode":"allowed"}`,
		strings.Repeat(" ", 65535-len(`{"v":1,"op":"quit"}`)) + `{"v":1,"op":"quit"}`,
	} {
		if _, ok := parseDesktopRequest([]byte(s)); ok {
			t.Fatal("ambiguous or oversize frame accepted")
		}
	}
	var out bytes.Buffer
	input := io.NopCloser(strings.NewReader("{\"v\":1,\"op\":\"snapshot\"}\n"))
	err := serveDesktopRequests(t.Context(), input, &out, func(desktopRequest) desktopReply {
		r := idleDesktopReply("ok", strings.Repeat("x", 1<<20))
		r.ManagedMode, r.ServiceStatus, r.MaintenancePhase = true, "maintenance", "maintenance"
		return r
	})
	var r desktopReply
	if err != nil || out.Len() > 1<<20 || json.Unmarshal(out.Bytes(), &r) != nil || r.OK || r.Code != "reply-too-large" || !r.ManagedMode || r.ServiceStatus != "maintenance" {
		t.Fatal("oversize reply escaped the JSONL boundary", err, out.Len())
	}
}

func TestManagedClosedStatusJSONL(t *testing.T) {
	for _, mode := range []ManagedMode{Unknown, ManagedUnavailable, RecoveryRequired, UpgradeRequired, Maintenance} {
		b := blockedBridge(mode)
		var buf bytes.Buffer
		err := serveDesktopRequests(t.Context(), io.NopCloser(strings.NewReader("{\"v\":1,\"op\":\"snapshot\"}\n{\"v\":1,\"op\":\"quit\"}\n")), &buf, func(q desktopRequest) desktopReply { return b.handle(t.Context(), q) })
		var r, quit desktopReply
		dec := json.NewDecoder(&buf)
		if err != nil || dec.Decode(&r) != nil || dec.Decode(&quit) != nil || r.Version != 1 || !r.ManagedMode || r.RecoveryRequired != (mode == RecoveryRequired) || r.UpgradeRequired != (mode == UpgradeRequired) || r.ApprovalPending || r.ServiceStatus == "" || r.MaintenancePhase == "" || r.ControllerAvailable || r.OK || !quit.OK {
			t.Fatalf("status for %v: %+v %v", mode, r, err)
		}
	}
}

func TestManagedEmergencyUsesObservedSession(t *testing.T) {
	service, worker, session := manageipc.NewID(), manageipc.NewID(), manageipc.NewID()
	m := &managedBackend{mode: ManagedClient, installationID: manageipc.NewID()}
	var observed bool
	m.exchange = func(_ context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
		if observed && ch != manageipc.Emergency {
			t.Fatal("control poll blocked emergency operation")
		}
		switch q.Operation {
		case "state.snapshot":
			return manageipc.Reply{Code: "ok", Phase: "management-ready", Revision: 2, ServiceEpoch: service, Body: manageipc.ReplyBody{Page: []manageipc.Projection{
				{ID: strings.Repeat("a", 64), Status: "disabled", Revision: 1},
				{ID: worker, Status: "worker", Revision: 2},
				{ID: session, Status: "active", Revision: 3},
			}}}, nil
		case "peers.list":
			return manageipc.Reply{Code: "access-denied"}, nil
		case "inbound.list":
			return manageipc.Reply{Code: "ok", ServiceEpoch: service, Revision: 2, Body: manageipc.ReplyBody{Page: []manageipc.Projection{
				{ID: session, Status: "active", Revision: 3},
			}}}, nil
		case "inbound.disconnect":
			if !observed || q.TargetSession != session || !manageipc.ValidID(q.OperationID) || *m.emergency.Load() != (emergencyBinding{service, worker, session}) {
				t.Fatal("disconnect not bound to exact authenticated observation")
			}
			return manageipc.Reply{Code: "ok", Committed: true}, nil
		}
		t.Fatal("unexpected request", q.Operation)
		return manageipc.Reply{}, errManagedUnavailable
	}
	if code := m.command(t.Context(), workbenchRequest{Op: "disconnect"}); code != "not-controlled" {
		t.Fatal(code)
	}
	if _, err := m.observe(t.Context()); err != nil || !m.observation().Busy {
		t.Fatal(err)
	}
	observed = true
	if code := m.command(t.Context(), workbenchRequest{Op: "disconnect"}); code != "ok" {
		t.Fatal(code)
	}
}

func TestManagedControllerIdentityAndEmergencyRevoke(t *testing.T) {
	for _, role := range []string{rendezvous.RoleController, rendezvous.RoleBoth} {
		t.Run(role, func(t *testing.T) {
			host, worker, session, service := manageipc.NewNonce(), manageipc.NewID(), manageipc.NewID(), manageipc.NewID()
			key, err := rendezvous.NewEphemeralIdentity()
			if err != nil {
				t.Fatal(err)
			}
			p := rendezvous.PeerRecord{DeviceID: key.DeviceID, PubKey: base64.StdEncoding.EncodeToString(key.Public),
				Role: role, Label: "Studio", PairedAt: 123, Revoked: new(bool), RevokedEpoch: 5}
			record, _ := json.Marshal(p)
			active := desktopActiveInbound{DeviceID: p.DeviceID, Name: p.Label, Source: "pairwise", ControlPolicy: "read-only", ConnectedAt: 456}
			detail, _ := json.Marshal(active)
			m := &managedBackend{mode: ManagedClient, installationID: manageipc.NewID()}
			var observed, revoked bool
			m.exchange = func(_ context.Context, ch manageipc.Channel, q manageipc.Request) (manageipc.Reply, error) {
				if observed && ch != manageipc.Emergency {
					t.Fatal("normal query before emergency revoke", q.Operation)
				}
				r := manageipc.Reply{Code: "ok", Phase: "management-ready", Generation: 2, Revision: 8, ServiceEpoch: service}
				switch q.Operation {
				case "state.snapshot":
					r.Body.Page = []manageipc.Projection{{ID: host, Status: "allowed"}, {ID: worker, Status: "worker", Revision: 8}, {ID: session, Status: "active", Revision: 7}}
				case "inbound.list":
					r.Body.Page = []manageipc.Projection{{ID: session, Status: string(detail), Revision: 7}}
				case "peers.list", "controllers.list":
					if q.Operation == "controllers.list" || p.CanControlHost() {
						r.Body.Page = []manageipc.Projection{{ID: p.DeviceID, Status: string(record)}}
					}
				case "peers.revoke":
					var target manageipc.PeerTarget
					if !observed || !manageipc.ValidID(q.OperationID) || json.Unmarshal(q.Body, &target) != nil ||
						target.DeviceID != p.DeviceID || target.PublicKey != p.PubKey || target.Role != rendezvous.RoleController ||
						target.PairedAt != "123" || target.RevokedEpoch == nil || *target.RevokedEpoch != p.RevokedEpoch {
						t.Fatal("unbound managed revocation")
					}
					r.Committed, revoked = true, true
				default:
					t.Fatal("unexpected operation", q.Operation)
				}
				return r, nil
			}
			b := newManagedBridge(t.Context(), m, t.TempDir())
			defer b.Close()
			r := b.handle(t.Context(), desktopRequest{Version: 1, Op: "snapshot"})
			if !r.OK || len(r.Controllers) != 1 || r.ActiveInbound == nil || *r.ActiveInbound != active ||
				r.Controllers[0].DeviceID != p.DeviceID || r.Controllers[0].Role != role || !r.Controllers[0].Active ||
				r.Group == nil || !r.Group.ManagedBlocked {
				t.Fatalf("missing managed projection: %s %+v %+v", r.Code, r.Controllers, r.ActiveInbound)
			}
			observed = true
			m.approvalID = manageipc.NewID()
			req := desktopRequest{Version: 1, Op: "host-block-controller", DeviceID: p.DeviceID}
			if role == rendezvous.RoleBoth {
				req.Op, req.Direction = "unpair-device", "inbound"
			}
			if r := b.handle(t.Context(), req); !r.OK || !revoked {
				t.Fatal("emergency revoke failed", r.Code)
			}
		})
	}
}

func TestManagedInboundRejectsReplacement(t *testing.T) {
	s := &workbenchSnapshot{DeviceID: manageipc.NewNonce(), Busy: true}
	obs := manageipc.Reply{ServiceEpoch: manageipc.NewID(), Revision: 1, Generation: 1}
	obs.Body.Page = []manageipc.Projection{{}, {}, {ID: manageipc.NewID(), Status: "active", Revision: 2}}
	m := &managedBackend{mode: ManagedClient, installationID: manageipc.NewID()}
	m.exchange = func(_ context.Context, _ manageipc.Channel, _ manageipc.Request) (manageipc.Reply, error) {
		r := obs
		active, _ := json.Marshal(desktopActiveInbound{DeviceID: manageipc.NewNonce(), Name: "Other", Source: "pairwise", ControlPolicy: "allowed", ConnectedAt: 20})
		r.Code = "ok"
		r.Body.Page = []manageipc.Projection{{ID: manageipc.NewID(), Revision: 2, Status: string(active)}}
		return r, nil
	}
	m.inbound(t.Context(), obs, s)
	if s.ActivePeerID != "" || !s.Busy {
		t.Fatal("an unrelated controller was shown for the observed session")
	}
}

type interruptedApprovalStore struct {
	managedstate.Store
	interrupt bool
}

func (s *interruptedApprovalStore) PublishCurrent(prev, next []byte) error {
	if err := s.Store.PublishCurrent(prev, next); err != nil {
		return err
	}
	s.interrupt = true
	return nil
}
func (s *interruptedApprovalStore) RecordTransaction(id string, data []byte) error {
	if s.interrupt {
		return io.ErrUnexpectedEOF
	}
	return s.Store.RecordTransaction(id, data)
}

func TestManagedApprovalGenerationCommit(t *testing.T) {
	for _, op := range []string{"operators.set", "pair.confirm", "policy.allow"} {
		t.Run(op, func(t *testing.T) {
			store, prev, ticket, ledger := approvalGenerationFixture(t, op)
			next, state, err := stageApprovedGeneration(store, prev.Current, ticket, ledger)
			if err != nil {
				t.Fatal("stage", err)
			}
			if !currentMatches(store, prev.Current) || state.Identity != nil || state.Signal != nil {
				t.Fatal("staging exposed private state or granted authority")
			}
			if _, err = commitApprovedGeneration(store, prev, next, state, ticket, func() error { return manageipc.ErrExpired }); !errors.Is(err, manageipc.ErrExpired) || !currentMatches(store, prev.Current) {
				t.Fatal("expired operation published", err)
			}
			carried, err := commitApprovedGeneration(store, prev, next, state, ticket, func() error { return nil })
			if err != nil || carried.Floor != prev.Floor || carried.Current != next || !currentMatches(store, next) {
				t.Fatal("publish", err)
			}
			l, err := loadWorkbenchLedger(store, next)
			if err != nil || l.Revision != 2 || len(l.Records) != 1 || l.Records[0].Ticket.ID != ticket.ID {
				t.Fatal("reopen", err)
			}
			if _, err = commitApprovedGeneration(store, prev, next, state, ticket, func() error { return nil }); err == nil {
				t.Fatal("duplicate publication")
			}
			if op == "pair.confirm" {
				if paired, _, _ := controllerCeiling(state, ticket.Diff.PeerID); !paired {
					t.Fatal("pairing missing from selected state")
				}
			}
			if op == "policy.allow" && carried.Policy.Policies[managedstate.ControllerPolicy].Revoked {
				t.Fatal("approval did not reach policy projection")
			}
			store.objects[approvalHash(ledger)] = []byte("{}")
			if _, err = loadWorkbenchLedger(store, next); err == nil {
				t.Fatal("tampered receipt set accepted")
			}
		})
	}
	t.Run("interrupted", func(t *testing.T) {
		store, prev, ticket, ledger := approvalGenerationFixture(t, "operators.set")
		next, state, err := stageApprovedGeneration(store, prev.Current, ticket, ledger)
		if err != nil {
			t.Fatal(err)
		}
		fault := &interruptedApprovalStore{Store: store}
		if _, err = commitApprovedGeneration(fault, prev, next, state, ticket, func() error { return nil }); !errors.Is(err, managedstate.ErrRecovery) {
			t.Fatal("ambiguous write did not require recovery", err)
		}
		if _, err = loadWorkbenchLedger(store, next); err == nil {
			t.Fatal("interrupted grant became active")
		}
	})
}

func TestApprovalGuardAndCommitCAS(t *testing.T) {
	clock := time.Now()
	g := ApprovalGuard{now: func() time.Time { return clock }}
	user := approvalPrincipal{User: "user", Logon: "login", Auth: 1, Session: 1, PID: 7, Created: 8, Console: 9}
	admin := approvalPrincipal{User: "admin", Logon: "admin-login", Auth: 2, Session: 1, PID: 10, Created: 11, Console: 9, Admin: true}
	d := approvalDiff{Install: manageipc.NewID(), Service: manageipc.NewID(), Worker: manageipc.NewID(), Operation: "operators.set", Target: user.User, Before: "console", After: "operator", Revision: 4, Generation: 2, Floor: 3}
	var paused atomic.Bool
	pause := func() (func(), error) {
		if paused.Swap(true) {
			t.Error("guard double entry")
		}
		return func() {
			if !paused.Swap(false) {
				t.Error("unbalanced release")
			}
		}, nil
	}
	prepare := func() manageipc.Approval {
		t.Helper()
		ticket, err := g.prepare(user, d, pause)
		if err != nil || !paused.Load() || ticket.Expires.Sub(clock) != 120*time.Second {
			t.Fatal("expiry or neutralization", err)
		}
		if _, err = g.prepare(user, d, pause); !errors.Is(err, manageipc.ErrBusy) {
			t.Fatal("conflicting approval admitted")
		}
		if _, err = g.inspect(ticket.ID, user); err == nil {
			t.Fatal("requester approved itself")
		}
		inspected, err := g.inspect(ticket.ID, admin)
		if err != nil || inspected.Requester != user || inspected.Approver != admin || inspected.Diff != d || inspected.Digest != ticket.Digest {
			t.Fatal("wrong authoritative diff", err)
		}
		return manageipc.Approval{ApprovalID: ticket.ID, Digest: ticket.Digest}
	}
	var writes atomic.Int32
	write := func(tkt approvalTicket) error {
		if !paused.Load() || tkt.Requester != user || tkt.Approver != admin {
			t.Error("unfenced commit")
		}
		writes.Add(1)
		return nil
	}
	a := prepare()
	clock = clock.Add(120 * time.Second)
	if err := g.commit(a, admin, d.Revision, d, write); !errors.Is(err, manageipc.ErrExpired) || paused.Load() {
		t.Fatal("expired approval")
	}
	a = prepare()
	changed := d
	changed.Floor++
	if err := g.commit(a, admin, d.Revision, changed, write); !errors.Is(err, manageipc.ErrConflict) || paused.Load() {
		t.Fatal("floor not bound")
	}
	a = prepare()
	if err := g.commit(a, admin, d.Revision+1, d, write); !errors.Is(err, manageipc.ErrConflict) {
		t.Fatal("stale CAS")
	}
	a = prepare()
	bad := a
	bad.Digest = strings.Repeat("0", 64)
	if err := g.commit(bad, admin, d.Revision, d, write); !errors.Is(err, manageipc.ErrConflict) {
		t.Fatal("tampered digest")
	}
	a = prepare()
	other := admin
	other.Created++
	if err := g.commit(a, other, d.Revision, d, write); !errors.Is(err, manageipc.ErrAccessDenied) {
		t.Fatal("reused PID accepted")
	}
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 16 {
		wg.Go(func() {
			if g.commit(a, admin, d.Revision, d, write) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 || writes.Load() != 1 || paused.Load() {
		t.Fatal("single-use CAS failed", accepted.Load(), writes.Load())
	}
	a = prepare()
	g.cancel(a.ApprovalID)
	if g.commit(a, admin, d.Revision, d, write) == nil || paused.Load() {
		t.Fatal("cancelled approval survived")
	}
}
