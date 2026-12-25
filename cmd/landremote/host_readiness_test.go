//go:build windows

package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

func TestConsoleDesktopObservation(t *testing.T) {
	const detached = ^uint32(0)
	for _, tc := range []struct {
		name                   string
		session, before, after uint32
		ordinary               bool
		want                   string
		shouldInspect          bool
	}{
		{"ordinary", 7, 7, 7, true, hostOrdinaryDesktop, true},
		{"inaccessible or non-default", 7, 7, 7, false, hostDesktopUnknown, true},
		{"detach", 7, detached, detached, true, hostDesktopSwitching, false},
		{"switch during sample", 7, 7, 8, true, hostDesktopSwitching, true},
		{"disconnected worker", 7, 8, 8, true, hostDesktopUnknown, false},
		{"session zero", 0, 0, 0, true, hostDesktopUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := true
			inspected := false
			state := consoleDesktopState(tc.session, func() uint32 {
				if before {
					before = false
					return tc.before
				}
				return tc.after
			}, func() bool { inspected = true; return tc.ordinary })
			if state != tc.want || inspected != tc.shouldInspect {
				t.Fatalf("state=%s inspected=%v", state, inspected)
			}
		})
	}
}

// Exercise the resident admission loop, not just a display string. The test
// transport is always online; nothing samples the real desktop or sends input.
func TestResidentReadinessAdmissionAndRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	hs, _ := pairStores(t, host, ctrl)
	c := newTestSignal()
	d := newHostDaemon(host, hs, c)
	if p := d.Snapshot(); p.SessionState != hostDesktopUnknown || p.Ready || d.configuredControlAllowed() || d.desktopState() != hostDesktopUnknown {
		t.Fatal("unprobed host claimed a desktop", p)
	}
	var state atomic.Value
	state.Store("incompatible")
	d.probeDesktop = func() string { return state.Load().(string) }
	d.lanIP = testPrivateAddr(host, ctrl).String()
	updates := make(chan endpoint)
	d.changes = updates
	policy := tempPolicy(t)
	rejected := make(chan string, 4)
	go d.Run(ctx, PairedVideoHostConfig{Policy: policy, ControlMode: "desktop", PolicyPoll: time.Hour, OnRejected: func(reason string) { rejected <- reason }})
	defer func() { cancel(); <-d.done }()
	session, _ := rendezvous.RandomHex(16)
	var epoch uint64
	send := func(kind, session string, payload any) {
		t.Helper()
		epoch++
		e, err := rendezvous.SignEnvelope(ctrl, host.DeviceID, kind, session, epoch, 0, payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		c.in <- rendezvous.RelayMessage{From: ctrl.DeviceID, Envelope: e}
	}
	next := func() rendezvous.Envelope { t.Helper(); return simAwait(t, ctx, c.out).Envelope }
	readReport := func() rendezvous.HostStatusPayload {
		t.Helper()
		e := next()
		p, err := rendezvous.OpenHostStatus(ctrl, host.Public, e, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	check := func(p rendezvous.HostStatusPayload, wantState, mode string, ready bool) {
		t.Helper()
		if p.SessionState != wantState || p.ControlMode != mode || p.Ready != ready || p.Busy || p.ServiceBacked {
			t.Fatalf("unexpected host status: %+v", p)
		}
	}
	// A valid signed hello/offer for an unavailable host must never reach
	// media setup. A ready received earlier does not make an offer admissible.
	reply := func(want string) rendezvous.Envelope {
		t.Helper()
		for {
			e := next()
			if e.Kind == rendezvous.KindHostStatus {
				continue
			}
			if e.Kind != want || e.SessionID != session || rendezvous.VerifyEnvelope(e, host.Public, host.DeviceID, ctrl.DeviceID, time.Now()) != nil {
				t.Fatalf("wrong reply %s", e.Kind)
			}
			return e
		}
	}
	checkBye := func(want string) {
		t.Helper()
		if got := parseHostVideoEnd(reply(rendezvous.KindBye).Payload); string(got) != want {
			t.Fatalf("signed host refusal = %q, want %q", got, want)
		}
	}
	hello := rendezvous.VideoHelloPayload{Video: true}
	check(readReport(), hostDesktopUnknown, "", false)
	send(rendezvous.KindHello, session, hello)
	checkBye(byeDesktopUnavailable)
	state.Store(hostOrdinaryDesktop)
	send(rendezvous.KindHello, session, hello)
	var ready rendezvous.VideoReadyPayload
	if json.Unmarshal(reply(rendezvous.KindReady).Payload, &ready) != nil || ready.ControlMode != "desktop" {
		t.Fatal("missing ordinary desktop agreement")
	}
	d.mu.Lock()
	d.observedAt = time.Now().Add(-localObservationLease)
	d.mu.Unlock()
	check(d.Snapshot(), hostDesktopUnknown, "", false)
	state.Store(hostDesktopSwitching)
	send(rendezvous.KindOffer, session, rendezvous.SDPPayload{SDP: "not parsed while unavailable", ControlMode: "desktop"})
	checkBye(byeDesktopUnavailable)
	check(d.Snapshot(), hostDesktopSwitching, "", false)
	if d.input.Load() != nil || !d.configuredControlAllowed() {
		t.Fatal("desktop switch created input or rewrote configured control")
	}
	// Report recovery with the independent authorization explicitly denied.
	if err := d.SetControlAllowed(ctx, false); err != nil {
		t.Fatal(err)
	}
	state.Store(hostOrdinaryDesktop)
	send(rendezvous.KindStatusReq, statusSession, rendezvous.StatusReqPayload{})
	check(readReport(), hostOrdinaryDesktop, "", true) // transition push
	check(readReport(), hostOrdinaryDesktop, "", true) // direct reply
	if policy.check() == nil || d.configuredControlAllowed() || d.input.Load() != nil {
		t.Fatal("report granted input")
	}
	updates <- endpoint{}
	check(readReport(), hostOrdinaryDesktop, "", false)
	send(rendezvous.KindHello, session, hello)
	checkBye(byeHostUnavailable)

	// Changing the role or revoking a known key must silence even status queries.
	rec, _ := hs.Get(ctrl.DeviceID)
	rec.Role = rendezvous.RoleHost
	if err := hs.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	send(rendezvous.KindStatusReq, statusSession, rendezvous.StatusReqPayload{})
	if simAwait(t, ctx, rejected) != "wrong_role" {
		t.Fatal("accepted wrong role")
	}
	if _, err := hs.SetRevoked(ctrl.DeviceID, true, epoch+1); err != nil {
		t.Fatal(err)
	}
	send(rendezvous.KindHello, session, hello)
	if simAwait(t, ctx, rejected) != "peer_not_allowed" {
		t.Fatal("accepted revoked key")
	}
	select {
	case <-c.out:
		t.Fatal("unexpected disclosure")
	default:
	}
	cancel()
	<-d.done
	check(d.Snapshot(), hostDesktopUnknown, "", false)
}

func TestPeerReadinessCompatibilityExpiryAndRecovery(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	ctrl, _ := rendezvous.NewEphemeralIdentity()
	_, cs := pairStores(t, host, ctrl)
	sig := newTestSignal()
	tracker := newPeerStatusTracker(ctrl, cs, sig)
	if err := tracker.reload(); err != nil {
		t.Fatal(err)
	}
	good := rendezvous.HostStatusPayload{Ready: true, LANIP: testPrivateAddr(host, ctrl).String(), SessionState: hostOrdinaryDesktop, ControlMode: "desktop"}
	var epoch uint64
	report := func(p rendezvous.HostStatusPayload, at time.Time) rendezvous.RelayMessage {
		t.Helper()
		epoch++
		p.UpdatedAt = at.Unix()
		e, err := rendezvous.SignHostStatus(host, ctrl.Public, statusSession, epoch, p, at)
		if err != nil {
			t.Fatal(err)
		}
		m := rendezvous.RelayMessage{From: host.DeviceID, Envelope: e}
		tracker.accept(m)
		return m
	}
	rows := func() PeerStatus {
		t.Helper()
		r, _ := tracker.Snapshot()
		if len(r) != 1 {
			t.Fatal("missing host")
		}
		return r[0]
	}
	for _, change := range []func(*rendezvous.HostStatusPayload){
		func(p *rendezvous.HostStatusPayload) { p.SessionState = "desktop" }, // older unprobed host
		func(p *rendezvous.HostStatusPayload) { p.SessionState = "" },
		func(p *rendezvous.HostStatusPayload) { p.SessionState = hostDesktopSwitching },
		func(p *rendezvous.HostStatusPayload) { p.ServiceBacked = true },
		func(p *rendezvous.HostStatusPayload) { p.LANIP = "" },
		func(p *rendezvous.HostStatusPayload) { p.Busy = true },
		func(p *rendezvous.HostStatusPayload) { p.ControlMode = "future" },
	} {
		old := report(good, time.Now())
		if !rows().Ready {
			t.Fatal("fresh report not accepted")
		}
		p := good
		change(&p)
		report(p, time.Now())
		tracker.accept(old)
		r := rows()
		if !r.Online || r.Ready || r.ControlMode != "" || strings.Contains(peerSummary(r, true), "  控制") {
			t.Fatalf("unsafe report remained usable: %+v", r)
		}
	}
	login := good
	login.SessionState = hostLoginScreen
	report(login, time.Now())
	if r := rows(); !r.Ready || r.SessionState != hostLoginScreen || !strings.Contains(peerSummary(r, true), "  控制") {
		t.Fatal("authenticated login readiness was lost", r)
	}
	login.Ready = false
	report(login, time.Now())
	if r := rows(); r.Ready || r.ControlMode != "" || r.SessionState != hostLoginScreen {
		t.Fatal("login screen without a ready attestation became usable", r)
	}
	login.Busy = true
	report(login, time.Now())
	if r := rows(); !r.Busy || r.Ready || r.ControlMode != "desktop" || !strings.Contains(peerSummary(r, true), "  控制") {
		t.Fatal("active login control was lost", r)
	}
	stale := report(good, time.Now().Add(-peerStatusLease-time.Second)) // signed and within envelope clock skew
	if r := rows(); !r.Online || r.Ready || r.UpdatedAt != 0 {
		t.Fatal("expired status presented as current", r)
	}
	fresh := report(good, time.Now())
	if !rows().Ready {
		t.Fatal("fresh report did not restore readiness")
	}
	deadline := rows().expires
	expired, complete := tracker.snapshotAt(deadline)
	if complete || !expired[0].Online || expired[0].Ready || expired[0].ControlMode != "" {
		t.Fatal("online outlived its readiness lease", expired)
	}
	if err := tracker.reloadPeers(true); err != nil {
		t.Fatal(err)
	}
	if !rows().Ready || rows().expires != deadline {
		t.Fatal("polling without a reply changed the lease")
	}
	if err := tracker.reload(); err != nil {
		t.Fatal(err)
	}
	tracker.accept(stale)
	tracker.accept(fresh)
	if rows().Ready {
		t.Fatal("refresh resurrected replayed status")
	}
	report(good, time.Now())
	if r := rows(); !r.Ready || r.ControlMode != "desktop" {
		t.Fatal("refresh did not accept new evidence", r)
	}
}
