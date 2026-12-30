package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/rendezvous"
)

func TestB2HostUpdateExcludesAdmissions(t *testing.T) {
	w := &workerControl{}
	u := &serviceUpdates{}
	a := &workbenchAuthority{serviceDispatch: serviceDispatch{w}, updates: u}
	for _, op := range []*serviceOperation{{owner: func() bool { return true }}, {}} {
		u.active.Store(op)
		if w.tryAdmission(u) {
			t.Fatal("new viewer could acquire admission during maintenance")
		}
		if err := w.admit(nil, u, ExecutionSnapshot{}, false, nil); !errors.Is(err, manageipc.ErrBusy) {
			t.Fatal("new host admitted during maintenance")
		}
		if err := a.startPairing(t.Context(), approvalPrincipal{}, nil); !errors.Is(err, manageipc.ErrBusy) {
			t.Fatal("pairing admitted during maintenance")
		}
		if _, err := a.pause(); !errors.Is(err, manageipc.ErrBusy) {
			t.Fatal("approval admitted during maintenance")
		}
		if !w.admission.TryLock() {
			t.Fatal("maintenance blocked cleanup")
		}
		w.admission.Unlock()
	}
	u.active.Store(nil)
	if !w.tryAdmission(u) {
		t.Fatal("completed operation retained admission")
	}
	w.admission.Unlock()
}

func TestB2HostAdmitsOnlyAuthenticatedFreshHello(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		testB2HostHello(t, readOnly, false)
	}
}

func TestB2HostReplacementHelloRetriesAfterHealthyReceipt(t *testing.T) {
	testB2HostHello(t, false, true)
}

func testB2HostHello(t *testing.T, readOnly, replacement bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	peer := managedstate.Peer{DeviceID: viewer.DeviceID, Role: rendezvous.RoleController,
		PubKey: base64.StdEncoding.EncodeToString(viewer.Public)}
	store := &localPeerStore{managed: &b2PeerView{
		controllers: map[string]managedstate.Peer{peer.DeviceID: peer}, live: func() bool { return true },
	}}
	signal := newTestSignal()
	d := newHostDaemon(host, store, signal)
	d.lanIP = testPrivateAddr(host, viewer).String()
	d.probeDesktop = func() string { return hostOrdinaryDesktop }
	s := testExecutionGrant()
	s.Peer, s.Session, s.Login, s.Sharing, s.Control = viewer.DeviceID, manageipc.NewID(), false, false, !readOnly
	d.execution = newRevocationBarrier(s.GrantDenyFloor, func() time.Duration { return time.Second }, nil, nil)
	op := operationID()
	var healthy atomic.Bool
	d.managedResume = func(peer, operation, sid string) bool {
		return replacement && healthy.Load() && peer == s.Peer && operation == op && sid == s.Session
	}
	var attempts atomic.Int32
	d.managedHello = func(_ context.Context, peer, sid string, ro bool) error {
		if attempts.Add(1) != 1 || peer != s.Peer || sid != s.Session || ro != readOnly || !d.execution.Publish(s) {
			return errManagedUnavailable
		}
		return nil
	}
	d.managedDrained = func(DisplayCleanupResult, error) {}
	d.managedAdmission = func(bool) (func(), error) { return nil, errManagedUnavailable }
	rejected := make(chan string, 4)
	display, _ := fakeMonitor(t.TempDir())
	service := &remoteUpdateHostService{
		Candidate: func(context.Context) (remoteUpdateCandidate, error) {
			return remoteUpdateCandidate{"99.0.0", operationID(), true}, nil
		},
		Request: func(context.Context, remoteUpdateCandidate, string, string, func() bool) (string, error) {
			return "", errRemoteUpdateUnavailable
		},
		Commit: func(context.Context, string) error { return errRemoteUpdateUnavailable },
		Abort:  func(string) {},
	}
	go d.Run(ctx, PairedVideoHostConfig{
		Source: "desktop", ControlMode: "desktop", DisableAudio: true, headlessDesktop: true,
		RemoteUpdate: service, Display: display, superScreen: &fakeSuperScreen{},
		OnRejected: func(reason string) { rejected <- reason },
	})
	sign := func(video bool) rendezvous.RelayMessage {
		hello := rendezvous.VideoHello{HostUpdate: 1, VideoHelloPayload: rendezvous.VideoHelloPayload{
			Video: video, ReadOnly: readOnly, Display: true, Audio: true, Clipboard: true, FileTransfer: true,
		}}
		if replacement {
			hello = rendezvous.VideoHello{ResumeUpdateID: op, VideoHelloPayload: rendezvous.VideoHelloPayload{Video: video}}
		}
		e, err := rendezvous.SignEnvelope(viewer, host.DeviceID, rendezvous.KindHello, s.Session, 1, 0, hello, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return rendezvous.RelayMessage{From: viewer.DeviceID, Envelope: e}
	}
	valid := sign(true)
	forged := valid
	forged.Envelope.Sig = ""
	signal.in <- forged
	signal.in <- sign(false)
	if !strings.HasPrefix(simAwait(t, ctx, rejected), "bad_envelope") || simAwait(t, ctx, rejected) != "bad_hello" || attempts.Load() != 0 {
		t.Fatal("unauthenticated or malformed HELLO reached service admission")
	}
	if replacement {
		signal.in <- valid
		if simAwait(t, ctx, rejected) != "update_resume_unavailable" || attempts.Load() != 0 {
			t.Fatal("replacement reached service admission before a healthy receipt")
		}
		healthy.Store(true)
		signal.in <- valid
		if simAwait(t, ctx, rejected) != "hello_replay" || attempts.Load() != 0 {
			t.Fatal("early HELLO was replayable after readiness")
		}
		// A terminal BYE for the early HELLO would precede READY on signal.out.
		// Retry only the nonce, keeping the same signed operation and session.
		valid = sign(true)
	}
	signal.in <- valid
	signal.in <- valid
	if simAwait(t, ctx, rejected) != "hello_replay" || attempts.Load() != 1 {
		t.Fatal("replay reached service admission")
	}
	reply := simAwait(t, ctx, signal.out).Envelope
	for reply.Kind == rendezvous.KindHostStatus {
		reply = simAwait(t, ctx, signal.out).Envelope
	}
	var ready rendezvous.VideoReady
	if reply.Kind != rendezvous.KindReady || reply.SessionID != s.Session ||
		rendezvous.VerifyEnvelope(reply, host.Public, host.DeviceID, viewer.DeviceID, time.Now()) != nil ||
		rendezvous.DecodeVideoLeg(reply.Payload, &ready) != nil || (ready.ControlMode == "desktop") != s.Control ||
		ready.RemoteUpdateEligible != (s.Control && !replacement) || ready.Audio || ready.Display || ready.Clipboard || ready.FileTransfer {
		t.Fatalf("unexpected signed READY for readOnly=%t: %+v", readOnly, ready)
	}
	cancel()
	simAwait(t, t.Context(), d.done)
}

func TestB2HostPeerProjectionReadOnly(t *testing.T) {
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	live := true
	p := managedstate.Peer{DeviceID: id.DeviceID, Role: rendezvous.RoleController, RevokedEpoch: 3,
		PairedAt: 12, PubKey: base64.StdEncoding.EncodeToString(id.Public)}
	s := &localPeerStore{managed: &b2PeerView{controllers: map[string]managedstate.Peer{p.DeviceID: p}, live: func() bool { return live }}}
	records, err := s.List()
	if err != nil || len(records) != 1 || records[0].LastLANIP != "" {
		t.Fatal("unexpected managed projection")
	}
	*records[0].Revoked = true
	rec, _, err := s.CheckAllowed(p.DeviceID)
	if err != nil || rec.IsRevoked() || !samePair(records[0], rec) {
		t.Fatal("projection exposed mutable authority")
	}
	if s.updateHint(rec, "") == nil || s.Upsert(rec) == nil {
		t.Fatal("worker attempted a standalone write")
	}
	live = false
	if _, _, err := s.CheckAllowed(p.DeviceID); err == nil {
		t.Fatal("lost service lease retained peer access")
	}
	live = true
	for _, bad := range []managedstate.Peer{
		{DeviceID: p.DeviceID, PubKey: p.PubKey, Role: rendezvous.RoleHost},
		{DeviceID: p.DeviceID, PubKey: p.PubKey, Role: p.Role, Revoked: true},
		{DeviceID: p.DeviceID, PubKey: "", Role: p.Role},
	} {
		s.managed.controllers[p.DeviceID] = bad
		if _, _, err := s.CheckAllowed(p.DeviceID); err == nil {
			t.Fatal("invalid managed controller admitted")
		}
	}
}

func TestManagedBidirectionalDenyFloorSurvivesRestart(t *testing.T) {
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	c := managedstate.CurrentGeneration{Schema: managedstate.Schema, InstallationID: manageipc.NewID(),
		Generation: 1, ManifestSHA256: manageipc.NewNonce(), TransactionID: manageipc.NewID()}
	current, _ := json.Marshal(c)
	store := &denyJournalFixture{current: current}
	p := managedstate.Peer{DeviceID: id.DeviceID, Role: rendezvous.RoleBoth, PubKey: base64.StdEncoding.EncodeToString(id.Public), Label: "Studio", PairedAt: 10}
	var state managedstate.Snapshot
	state.History.DenyRevision = 1
	state.History.History = map[string]managedstate.PeerHistory{id.DeviceID: {DeviceID: id.DeviceID}}
	state.Peers.Peers = map[string]managedstate.Peer{id.DeviceID: p}
	state.Policy = managedstate.PolicyDocument{Schema: managedstate.Schema, Revision: 1,
		Policies: map[string]managedstate.PolicyRow{managedstate.ControllerPolicy: {Revoked: true}}}
	if err := initializeDenials(store, c, state); err != nil {
		t.Fatal(err)
	}
	a := &workbenchAuthority{}
	a.public.Store(&state)
	w, err := openServiceWriter(store, c, state)
	if err != nil {
		t.Fatal(err)
	}
	target := manageipc.PeerTarget{DeviceID: p.DeviceID, PublicKey: p.PubKey, Role: p.Role, PairedAt: "10", RevokedEpoch: &p.RevokedEpoch}
	if !matchesController(state, target) || len(a.peers(w.latest.Load(), manageipc.Page{}, true).Body.Page) != 1 {
		t.Fatal("both peer omitted from the controller list")
	}
	if paired, _, _ := controllerCeiling(state, p.DeviceID); !paired {
		t.Fatal("both peer rejected by the worker")
	}
	target.Role = rendezvous.RoleController
	if !matchesRevocation(state, w.latest.Load(), target) || matchesPairing(state, target) {
		t.Fatal("inbound restriction changed the meaning of the exact pairing")
	}
	bad := target
	bad.PairedAt = "11"
	if matchesRevocation(state, w.latest.Load(), bad) {
		t.Fatal("restriction accepted a stale binding")
	}
	rule, _ := manageipc.Lookup(manageipc.Emergency, manageipc.ToServer, "peers.revoke")
	cmd := manageipc.Command{Rule: rule, Body: target, Request: manageipc.Request{Operation: "peers.revoke", OperationID: manageipc.NewID()}}
	d := w.latest.Load()
	attempt, _, err := w.replay.Begin(cmd, manageipc.Binding{Caller: "operator", Target: c.InstallationID}, d.Floor, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.restrict(attempt, cmd, ExecutionSnapshot{Scope: revokePair, GrantDenyFloor: d.Floor + 1}, &state); err != nil {
		t.Fatal(err)
	}
	reopened, err := openServiceWriter(store, c, state)
	if err != nil {
		t.Fatal(err)
	}
	d = reopened.latest.Load()
	if !d.controllerBlocked(p.DeviceID) || d.BlockedPeers[p.DeviceID] || len(a.peers(d, manageipc.Page{}, true).Body.Page) != 0 {
		t.Fatal("wrong controller authority after restart")
	}
	page := a.peers(d, manageipc.Page{}, false).Body.Page
	var host rendezvous.PeerRecord
	target.Role = rendezvous.RoleHost
	if len(page) != 1 || json.Unmarshal([]byte(page[0].Status), &host) != nil || host.Role != target.Role ||
		!matchesRevocation(state, d, target) || host.Label != p.Label {
		t.Fatal("outbound pairing was not preserved")
	}
}

type b2FailingInput struct {
	inputtest.Memory
	failUp, failRestore bool
}

func (d *b2FailingInput) Apply(e input.Event) error {
	if !e.Down && d.failUp {
		return input.ErrDevice
	}
	return d.Memory.Apply(e)
}

func (d *b2FailingInput) RestoreLockKeys() error {
	if d.failRestore {
		return input.ErrDevice
	}
	return d.Memory.RestoreLockKeys()
}

func TestB2HostRequiresInputReceipts(t *testing.T) {
	for _, tc := range []struct{ up, restore bool }{{}, {up: true}, {restore: true}} {
		dev := &b2FailingInput{failUp: tc.up, failRestore: tc.restore}
		d := b2InputDevice{Device: dev, locks: dev}
		if d.Apply(input.Event{Kind: input.Key, Down: true, Code: 4}) != nil || d.SyncLockKeys(input.CapsLock) != nil {
			t.Fatal("fixture refused input")
		}
		if before := d.receipts(); before.InputNeutral || before.LockKeysRestored {
			t.Fatal("receipt issued while keys held")
		}
		d.ReleaseAll()
		_ = d.RestoreLockKeys()
		got := d.receipts()
		if got.InputNeutral != (!tc.up && !tc.restore) || got.LockKeysRestored == tc.restore || !dev.State().Neutral() {
			t.Fatalf("incorrect input cleanup evidence %+v", got)
		}
	}
}

func TestB2HostIntentBoundToServiceGrant(t *testing.T) {
	s := testExecutionGrant()
	s.Peer, s.Session = manageipc.NewNonce(), manageipc.NewID()
	q := b2HostRequest{manageipc.NewID(), s.Peer, s.Session, hostRenew}
	reply := manageipc.Reply{Revision: s.GrantDenyFloor}
	q.appendTo(&reply)
	page := reply.Body.Page
	if got, ok := b2HostIntent(page, s); !ok || got != q {
		t.Fatal("valid renewal denied")
	}
	for _, change := range []func([]manageipc.Projection){
		func(v []manageipc.Projection) { v[0].ID = manageipc.NewID() },
		func(v []manageipc.Projection) { v[1].ID = manageipc.NewNonce() },
		func(v []manageipc.Projection) { v[2].Revision++ },
		func(v []manageipc.Projection) { v[0].Status = hostControl },
		func(v []manageipc.Projection) { v[0].Status = "unknown" },
	} {
		bad := append([]manageipc.Projection(nil), page...)
		change(bad)
		if _, ok := b2HostIntent(bad, s); ok {
			t.Fatal("accepted a mismatched binding, floor or operation")
		}
	}
	page[0].Status = hostRead
	standby := ExecutionSnapshot{GrantDenyFloor: s.GrantDenyFloor}
	if _, ok := b2HostIntent(page, standby); !ok {
		t.Fatal("valid standby intent rejected")
	}
}

func TestB2HostWorkerGrantAndRetirement(t *testing.T) {
	s := testExecutionGrant()
	s.Peer, s.Session, s.Login, s.Sharing = manageipc.NewNonce(), manageipc.NewID(), false, false
	cur := managedstate.CurrentGeneration{InstallationID: manageipc.NewID(), Generation: 3}
	b := &b2HostWorker{endpoint: &managedWorkerEndpoint{loc: installationLocator{ID: cur.InstallationID}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &b2HostRun{ctx: ctx, cancel: cancel, owner: b, current: cur, floor: s.GrantDenyFloor, peers: s.PeerRevision}
	b.run.Store(r)
	f := managedViewFrame{ExecutionSnapshot: s, Host: &b2HostFrame{Current: cur, Peers: s.PeerRevision}}
	for _, op := range []string{hostControl, hostRead} {
		id := manageipc.NewID()
		f.Host.Reply = id
		r.pending = b2HostRequest{id, s.Peer, s.Session, op}
		result := make(chan bool, 1)
		r.answered = result
		if !b.apply(f, &manageipc.Reply{}) || len(result) != 1 || <-result != (op == hostControl) {
			t.Fatal("grant expanded requested scope or denied a matching control grant")
		}
	}
	r.released = true
	for _, op := range []string{hostEnded, hostTerminal} {
		r.terminal = true
		if op == hostTerminal {
			r.receipts = ReleaseReceipts{true, true, true, true, true, true}
		}
		reply := manageipc.Reply{Revision: s.GrantDenyFloor}
		if !b.apply(f, &reply) {
			t.Fatal("missing terminal projection")
		}
		got, ok := b2HostIntent(reply.Body.Page, s)
		if !ok || got.op != op {
			t.Fatal("terminal receipt ignored cleanup status")
		}
	}
}

func TestB2HostGrantNeverFallsBackToStandalone(t *testing.T) {
	now := time.Second
	gate := newRevocationBarrier(7, func() time.Duration { return now }, nil, nil)
	s := testExecutionGrant()
	s.Login, s.Sharing = false, false
	if !gate.Publish(s) {
		t.Fatal("missing grant")
	}
	desktop := hostOrdinaryDesktop
	d := &HostDaemon{execution: gate, probeDesktop: func() string { return desktop },
		managedHello: func(context.Context, string, string, bool) error { return nil }}
	cfg := PairedVideoHostConfig{Resident: d, Source: "desktop", ControlMode: "desktop",
		LiveDevice:     func() input.Device { return &inputtest.Memory{} },
		ControlAllowed: func() bool { t.Fatal("standalone policy consulted"); return false }}
	if _, err := cfg.createHostInput("desktop", nil); err != nil {
		t.Fatal(err)
	}
	if RunPairedVideoHost(t.Context(), cfg) == nil {
		t.Fatal("incomplete worker adapter started")
	}
	desktop = hostLoginScreen
	if cfg.controlPolicy() == nil {
		t.Fatal("secure desktop retained ordinary authority")
	}
	desktop, now = hostOrdinaryDesktop, s.Lease.Deadline
	if cfg.controlPolicy() == nil {
		t.Fatal("expired grant retained ordinary authority")
	}
}
