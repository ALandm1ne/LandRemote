package main

import (
	"context"
	"encoding/json"
	"errors"
	"landremote/internal/rendezvous"
	"testing"
	"time"
)

func bindingFixture(t *testing.T) (*RouteCoordinator, *SessionBinding) {
	t.Helper()
	c := &RouteCoordinator{directSignalClient: &directSignalClient{ctx: t.Context()}, sessions: map[directKey]*SessionBinding{}, runtime: &signalRuntimeSnapshot{}}
	p := PairGen{DeviceID: "peer", RevokedEpoch: 1}
	s, err := c.binding(directKey{p.DeviceID, "fixture"}, p, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.terminate("done") })
	return c, s
}

func TestSessionBindingOwnershipAndControlReturn(t *testing.T) {
	c, s := bindingFixture(t)
	a := c.newAttempt(s, RoutePlan{}, 1)
	a.entry = &signalEntry{key: "first"}
	if err := s.install(a, nil); err != nil {
		t.Fatal(err)
	}
	b := c.newAttempt(s, RoutePlan{}, 2)
	b.entry = &signalEntry{key: "second"}
	if err := s.install(b, a); err != nil {
		t.Fatal(err)
	}
	if !a.AuthGate.Revoked() || a.ctx.Err() == nil || !s.matches(2, b.RouteGen, s.Pair) || s.matches(1, a.RouteGen, s.Pair) {
		t.Fatal("stale attempt activated")
	}
	if c.accepts(rendezvous.RelayMessage{From: s.PeerID, Inbound: a.entry.key, RouteGen: a.RouteGen, Envelope: rendezvous.Envelope{Kind: rendezvous.KindAnswer, SessionID: s.SessionID, Epoch: 1}}) {
		t.Fatal("late answer")
	}
	bye := rendezvous.Envelope{Kind: rendezvous.KindBye, Epoch: 3}
	if !s.acceptControl(a.entry, bye) || s.acceptControl(&signalEntry{key: "first"}, bye) {
		t.Fatal("control provenance")
	}
	s.ControlReturn.until = time.Now().Add(-time.Second)
	if s.acceptControl(a.entry, bye) {
		t.Fatal("expired control return")
	}
	s.advanceFloor(9)
	if s.current() != b || s.HighWaterEpoch != 9 {
		t.Fatal("STALE created an attempt")
	}
	if _, err := c.PrepareAttempt(t.Context(), s, 8); !errors.Is(err, rendezvous.ErrStaleEpoch) {
		t.Fatal(err)
	}
	s.terminate("bye")
	if s.current() != nil || !b.AuthGate.Revoked() || s.returnEntry(time.Now()) != nil {
		t.Fatal("terminal session retained authority")
	}
}

func TestSessionBindingPairReplacementAndContamination(t *testing.T) {
	c, s := bindingFixture(t)
	a := c.newAttempt(s, RoutePlan{}, 2)
	a.advance(rendezvous.CommitDirectReqWriteStarted)
	a.revoke("EOF")
	if _, err := c.PrepareAttempt(t.Context(), s, 2); !errors.Is(err, rendezvous.ErrStaleEpoch) {
		t.Fatal("reused contaminated epoch", err)
	}
	p := s.Pair
	p.RevokedEpoch++
	if _, err := c.binding(directKey{p.DeviceID, s.SessionID}, p, true); !errors.Is(err, rendezvous.ErrPeerRevoked) || !s.Terminated {
		t.Fatal("re-pair reused session", err)
	}
}

func TestSessionBindingNetworkWithdrawal(t *testing.T) {
	c, s := bindingFixture(t)
	a := c.newAttempt(s, RoutePlan{}, 1)
	a.entry = &signalEntry{}
	if err := s.install(a, nil); err != nil {
		t.Fatal(err)
	}
	ep := endpoint{candidates: &candidateSet{attempt: a}}
	ctx, stop := bindMediaContext(context.Background(), ep)
	defer stop()
	if !activateMedia(ep) || !mediaAuthorized(ep) {
		t.Fatal("no activation")
	}
	a.revoke("network_changed")
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("media not canceled")
	}
	if mediaAuthorized(ep) || activateMedia(ep) {
		t.Fatal("reactivated after change")
	}
}

func TestSessionBindingOnlyVerifiedBaselineOnce(t *testing.T) {
	for _, inbound := range []bool{false, true} {
		c, s := bindingFixture(t)
		raw, _ := json.Marshal(rendezvous.VideoHelloPayload{Video: true, ReadOnly: true})
		hello := rendezvous.Envelope{Epoch: 1, Kind: rendezvous.KindHello, Payload: raw}
		admit := func(e rendezvous.Envelope) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.admitHelloLocked(e, inbound)
		}
		if err := admit(hello); err != nil || !s.CapLimit.ReadOnly {
			t.Fatal("consent missing", err)
		}
		first := c.newAttempt(s, RoutePlan{}, 1)
		first.entry = &signalEntry{}
		if err := s.install(first, nil); err != nil {
			t.Fatal(err)
		}
		hello.Epoch, hello.Attempt = 2, videoBaselineAttempt
		if admit(hello) == nil {
			t.Fatal("unverified baseline")
		}
		first.advance(rendezvous.CommitMediaVerified)
		if inbound && admit(hello) == nil {
			t.Fatal("no H.264 selection available")
		}
		s.baselineReady = true
		wide := hello
		wide.Payload, _ = json.Marshal(rendezvous.VideoHelloPayload{Video: true})
		if admit(wide) == nil {
			t.Fatal("baseline changed permissions")
		}
		if err := admit(hello); err != nil {
			t.Fatal(err)
		}
		second := c.newAttempt(s, RoutePlan{}, 2)
		second.entry = first.entry
		if err := s.install(second, first); err != nil {
			t.Fatal(err)
		}
		if err := admit(hello); err != nil {
			t.Fatal("blocked idempotent retry", err)
		}
		second.advance(rendezvous.CommitMediaVerified)
		hello.Epoch++
		if admit(hello) == nil {
			t.Fatal("baseline reused")
		}
	}
}

func TestSessionBindingCanceledAttemptCannotPublish(t *testing.T) {
	c, s := bindingFixture(t)
	a := c.newAttempt(s, RoutePlan{}, 1)
	a.revoke("cancelled")
	if err := s.install(a, nil); err == nil || s.current() != nil {
		t.Fatal("published canceled lease")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.PrepareAttempt(ctx, s, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.terminalErr = rendezvous.ErrBadSignature
	if _, err := c.PrepareAttempt(ctx, s, 1); !errors.Is(err, rendezvous.ErrBadSignature) {
		t.Fatal("cancel masked security error", err)
	}
}
