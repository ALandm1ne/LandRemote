package manageipc

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestOperationMatrix(t *testing.T) {
	// Independent allowlist. A new wire verb or caller requires a corresponding
	// explicit decision here as well as in the production registry.
	groups := []struct {
		channel   Channel
		direction Direction
		actor     CallerClass
		names     string
	}{
		{Control, ToServer, CallerC0, "audio.status"},
		{Admin, ToServer, CallerAdmin, "audio.apply"},
		{Emergency, ToServer, CallerC0, "audio.stop"},
		{Worker, ToClient, CallerWorker, "audio.snapshot"},
		{Control, ToServer, CallerC0, "service.status state.snapshot state.refresh identity.public policy.get inbound.list sharing.get maintenance.status pair.status pair.cancel pair.reset viewer.close operation.status approval.prepare"},
		{Control, ToServer, CallerO, "peers.list controllers.list pair.begin firewall.repair viewer.open signal.get signal.export signal.probe"},
		{Emergency, ToServer, CallerC0, "policy.revoke policy.login.revoke inbound.disconnect sharing.restrict"},
		{Emergency, ToServer, CallerO, "peers.revoke peers.revoke-all"},
		{Admin, ToServer, CallerAdmin, "approval.inspect approval.commit policy.allow policy.login.allow policy.change peers.allow peers.revoke peers.remove operators.set sharing.expand pair.confirm signal.set signal.credential.set pair.cancel operation.status"},
		{Worker, ToServer, CallerWorker, "worker.heartbeat worker.ack worker.sas worker.hint worker.restrict"},
		{Worker, ToClient, CallerWorker, "state.snapshot worker.restrict"},
		{View, ToServer, CallerViewer, "hello offer video-path input-path bye"},
		{View, ToClient, CallerViewer, "ready answer stale bye"},
		{Maint, ToServer, CallerMaint, "maintenance.begin maintenance.abort"},
	}
	var count int
	for _, g := range groups {
		for _, op := range strings.Fields(g.names) {
			count++
			r, ok := Lookup(g.channel, g.direction, op)
			if !ok || r.Caller != g.actor || r.Scope == "" || r.Deadline <= 0 || r.Evidence == "" || r.decode == nil || r.States == 0 {
				t.Fatalf("incomplete rule for %s on %s", op, g.channel)
			}
			if r.Expands && !(r.Approval && r.Revision && r.Idempotent && r.Channel == Admin) {
				t.Fatalf("unapproved expansion for %s", op)
			}
			if r.Channel == Emergency && (r.Mutation != Restrict || r.RequestLimit != 4096 || r.Approval || r.Revision) {
				t.Fatalf("invalid emergency rule for %s", op)
			}
			c := Command{Request: Request{Operation: op}, Rule: r}
			for _, state := range []State{Ready, Draining, Recovering, 0, Ready | Draining} {
				for _, actor := range []CallerClass{CallerC0, CallerO, CallerAdmin, CallerViewer, CallerWorker, CallerMaint, ""} {
					a := Authorization{Caller: actor, State: state, TargetVerified: true, Owner: true, Approved: true, CanAbort: true}
					allowed := (actor == g.actor || actor == CallerO && g.actor == CallerC0) &&
						(state == Ready || state == Draining || state == Recovering) && r.States&state != 0
					if (c.Authorize(a) == nil) != allowed {
						t.Fatalf("wrong access for %s %s %d", op, actor, state)
					}
				}
			}
			state := Ready
			if op == "maintenance.abort" {
				state = Draining
			}
			good := Authorization{Caller: r.Caller, State: state, Owner: true, TargetVerified: true, Approved: true, CanAbort: true}
			check(t, c.Authorize(good), nil)
			if r.Scope != Machine {
				a := good
				a.TargetVerified = false
				check(t, c.Authorize(a), ErrAccessDenied)
			}
			if r.Approval {
				a := good
				a.Approved = false
				check(t, c.Authorize(a), ErrAccessDenied)
			}
			if r.OwnerOnly {
				a := good
				a.Owner = false
				check(t, c.Authorize(a), ErrAccessDenied)
			}
			if op == "maintenance.abort" {
				a := good
				a.CanAbort = false
				check(t, c.Authorize(a), ErrAccessDenied)
			}
		}
	}
	if count != len(rules) {
		t.Fatal("unexpected registrations")
	}
	for _, op := range []string{"", "SignBytes", "ReadCredential", "GetPrivateKey", "ExecuteInstaller", "RunCommand", "service.Status", "update.policy.set", "policy.allow "} {
		for _, ch := range []Channel{Control, Emergency, Admin, Worker, Maint, View} {
			if _, ok := Lookup(ch, ToServer, op); ok {
				t.Fatalf("registered forbidden %s on %s", op, ch)
			}
		}
	}
	for _, tc := range []struct {
		ch Channel
		d  Direction
		op string
	}{
		{Control, ToServer, "peers.revoke"}, {Admin, ToServer, "policy.revoke"}, {Emergency, ToServer, "policy.allow"},
		{Worker, ToClient, "worker.sas"}, {View, ToServer, "answer"}, {Maint, ToServer, "approval.commit"},
	} {
		if _, ok := Lookup(tc.ch, tc.d, tc.op); ok {
			t.Fatalf("wrong direction/channel accepted for %s", tc.op)
		}
	}
	t.Run("typed-requests", testTypedRequests)
	t.Run("uploads", testUploads)
}

func testTypedRequests(t *testing.T) {
	var buf bytes.Buffer
	for _, tc := range []struct {
		ch  Channel
		dir Direction
		q   Request
	}{
		{Control, ToServer, Request{Operation: "controllers.list", Body: encoded(t, Page{Cursor: NewID()})}},
		{Control, ToServer, Request{Operation: "pair.begin", OperationID: NewID()}},
		{Control, ToServer, Request{Operation: "audio.status"}},
		{Emergency, ToServer, Request{Operation: "audio.stop", OperationID: NewID()}},
		{Admin, ToServer, Request{Operation: "audio.apply", OperationID: NewID(), IfRevision: new(uint64(0)), Body: encoded(t, AudioChoice{NewID(), "endpoint", new(uint32(0))})}},
		{Worker, ToClient, Request{Operation: "audio.snapshot", Body: encoded(t, AudioSnapshot{1, new(uint64(0)), "off"})}},
		{Emergency, ToServer, Request{Operation: "sharing.restrict", OperationID: NewID(), Body: []byte(`{"audio":true}`)}},
		{Admin, ToServer, Request{Operation: "policy.allow", OperationID: NewID(), IfRevision: new(uint64(0)), Body: encoded(t, Approval{NewID(), NewNonce()})}},
		{Worker, ToServer, Request{Operation: "worker.heartbeat", Body: encoded(t, Lease{new(uint64(1)), new(uint64(2))})}},
		{Worker, ToClient, Request{Operation: "state.snapshot", Body: encoded(t, Snapshot{Lease{new(uint64(1)), new(uint64(2))}, NewID(), new(uint32(0)), 1, make([]byte, 20<<10)})}},
		{View, ToServer, Request{Operation: "offer", Body: encoded(t, SDPIntent{RouteID: NewID(), SDP: strings.Repeat("v", 48<<10)})}},
		{View, ToClient, Request{Operation: "bye", Body: encoded(t, ByeIntent{NewID(), "revoked"})}},
		{Maint, ToServer, Request{Operation: "maintenance.begin", OperationID: NewID(), Body: encoded(t, Reference{NewID()})}},
	} {
		a, b := sessions(t, tc.ch, true)
		check(t, a.WriteRequest(&buf, tc.dir, tc.q), nil)
		cmd, err := b.ReadRequest(&buf, tc.dir)
		check(t, err, nil)
		if cmd.Body == nil || cmd.Request.Body != nil || cmd.Rule.Operation != tc.q.Operation {
			t.Fatal("untyped request")
		}
	}
	for _, tc := range []struct {
		ch Channel
		q  Request
	}{
		{Control, Request{Operation: "controllers.list", Body: []byte(`{"cursor":"bad"}`)}},
		{Control, Request{Operation: "state.refresh", Body: []byte(`{"url":"https://example.invalid"}`)}},
		{Control, Request{Operation: "service.status", OperationID: NewID()}},
		{Control, Request{Operation: "service.status", IfRevision: new(uint64(0))}},
		{Control, Request{Operation: "pair.begin", OperationID: NewID(), IfRevision: new(uint64(8))}},
		{Control, Request{Operation: "approval.prepare", OperationID: NewID(), Body: encoded(t, ApprovalRequest{"RunCommand", "x"})}},
		{Emergency, Request{Operation: "sharing.restrict", OperationID: NewID(), Body: []byte(`{"audio":false}`)}},
		{Emergency, Request{Operation: "inbound.disconnect", OperationID: NewID(), Body: encoded(t, Reference{NewID()})}},
		{Emergency, Request{Operation: "audio.stop", OperationID: NewID(), Body: []byte(`{"sid":"other"}`)}},
		{Admin, Request{Operation: "audio.apply", OperationID: NewID(), IfRevision: new(uint64(1)), Body: encoded(t, AudioChoice{NewID(), "process", new(uint32(0))})}},
		{Admin, Request{Operation: "audio.apply", OperationID: NewID(), Body: encoded(t, AudioChoice{NewID(), "endpoint", new(uint32(0))})}},
		{Admin, Request{Operation: "policy.allow", OperationID: NewID(), Body: encoded(t, Approval{NewID(), NewNonce()})}},
		{Admin, Request{Operation: "policy.allow", IfRevision: new(uint64(3)), Body: encoded(t, Approval{NewID(), NewNonce()})}},
		{Worker, Request{Operation: "worker.heartbeat", WorkerEpoch: NewID(), Body: encoded(t, Lease{new(uint64(0)), new(uint64(1))})}},
		{View, Request{Operation: "offer", Body: encoded(t, SDPIntent{RouteID: NewID(), SDP: strings.Repeat("v", 48<<10+1)})}},
		{View, Request{Operation: "offer", Body: []byte(`{"route_id":"` + NewID() + `","sdp":"v","from":"x"}`)}},
		{Maint, Request{Operation: "maintenance.abort", OperationID: NewID(), Body: encoded(t, Reference{"bad"})}},
	} {
		a, _ := sessions(t, tc.ch, false)
		if err := a.WriteRequest(&buf, ToServer, tc.q); err == nil {
			t.Fatalf("invalid %s request accepted", tc.q.Operation)
		}
	}
}

func TestControllerQueryAndRevocation(t *testing.T) {
	rule, ok := Lookup(Control, ToServer, "controllers.list")
	if !ok || rule.States != Ready || rule.Scope != Machine || rule.Mutation != Query || rule.Caller != CallerO {
		t.Fatal("wrong controller query rule")
	}
	peer, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	target := PeerTarget{DeviceID: peer.DeviceID, PublicKey: base64.StdEncoding.EncodeToString(peer.Public),
		Role: rendezvous.RoleBoth, PairedAt: "1", RevokedEpoch: new(uint64(9))}
	if !validBody(target) {
		t.Fatal("cannot revoke a bidirectional peer")
	}
	target.RevokedEpoch = nil
	if validBody(target) {
		t.Fatal("accepted target without generation")
	}
}

func testUploads(t *testing.T) {
	now := time.Now()
	data := bytes.Repeat([]byte("a"), 40<<10)
	digest := sha256.Sum256(data)
	x := Upload{Approval: Approval{NewID(), NewNonce()}, UploadID: NewID(), Total: uint32(len(data)), Index: new(uint32(0)), SHA256: hex.EncodeToString(digest[:]), Data: data[:20<<10]}
	y := x
	y.Index = new(uint32(1))
	y.Data = data[20<<10:]
	a, b := sessions(t, Admin, true)
	var buf bytes.Buffer
	check(t, a.WriteRequest(&buf, ToServer, Request{Operation: "signal.set", OperationID: NewID(), IfRevision: new(uint64(1)), Body: encoded(t, x)}), nil)
	cmd, err := b.ReadRequest(&buf, ToServer)
	check(t, err, nil)
	u := NewUploadBuffer("actor", now.Add(time.Second))
	partial, err := u.Add("actor", now, cmd.Body.(Upload))
	check(t, err, nil)
	if partial != nil {
		t.Fatal("published partial upload")
	}
	full, err := u.Add("actor", now, y)
	check(t, err, nil)
	if !bytes.Equal(full, data) {
		t.Fatal("wrong payload")
	}
	for _, change := range []func(*Upload){
		func(z *Upload) { z.Index = new(uint32(0)) },
		func(z *Upload) { z.UploadID = NewID() },
		func(z *Upload) { z.Data = []byte(strings.Repeat("b", 20<<10)) },
		func(z *Upload) { z.SHA256 = NewNonce() },
		func(z *Upload) { z.Total = MaxUpload + 1 },
		func(z *Upload) { z.ApprovalID = NewID() },
	} {
		u = NewUploadBuffer("actor", now.Add(time.Second))
		_, err = u.Add("actor", now, x)
		check(t, err, nil)
		bad := y
		change(&bad)
		if _, err = u.Add("actor", now, bad); err == nil || !u.closed || u.data != nil {
			t.Fatal("invalid upload retained")
		}
	}
	u = NewUploadBuffer("actor", now.Add(time.Second))
	_, err = u.Add("other", now, x)
	check(t, err, ErrAccessDenied)
	u = NewUploadBuffer("actor", now)
	_, err = u.Add("actor", now, x)
	check(t, err, ErrAccessDenied)
}
