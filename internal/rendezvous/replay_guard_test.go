package rendezvous

import (
	"fmt"
	"testing"
	"time"
)

func TestReplayGuardPrunesAcrossSessions(t *testing.T) {
	g := NewReplayGuard()
	start := time.Unix(1700000000, 0)
	const batch = 64
	for i := range batch {
		now := start.Add(time.Duration(i) * time.Second)
		if err := g.CheckNonce("peer", fmt.Sprint("hello", i), "hello", now); err != nil {
			t.Fatal(err)
		}
		for _, prefix := range []string{"active", "closed"} {
			sid := fmt.Sprint(prefix, i)
			if _, err := g.AcceptOffer("peer", sid, 7, "offer", now); err != nil {
				t.Fatal(err)
			}
			if prefix == "closed" {
				g.MarkTerminal("peer", sid, 8)
			}
		}
	}
	edge := start.Add(2 * MaxClockSkew)
	if err := g.CheckNonce("peer", "closed0", "offer", edge); err != ErrReplayedNonce {
		t.Fatalf("terminal nonce at inclusive boundary: %v", err)
	}
	if err := g.CheckNonce("peer", "recent", "nonce", edge); err != nil {
		t.Fatal(err)
	}
	// Only a new SID drives cleanup. Historical HELLOs do not need
	// durable state, unlike accepted offers and explicitly closed SIDs.
	now := edge.Add(batch * time.Second)
	if _, err := g.AcceptOffer("peer", "new", 1, "offer", now); err != nil {
		t.Fatal(err)
	}
	if got := len(g.sessions); got != 2*batch+1 {
		t.Errorf("retained %d sessions, want %d", got, 2*batch+1)
	}
	if len(g.nonces) != 2 || len(g.expiry) != 2 {
		t.Fatalf("retained %d nonces and %d expiry records, want 2 each", len(g.nonces), len(g.expiry))
	}
	if err := g.CheckNonce("peer", "recent", "nonce", now); err != ErrReplayedNonce {
		t.Fatalf("live duplicate accepted: %v", err)
	}
	if epoch, err := g.AcceptOffer("peer", "active0", 7, "offer", now); err != ErrStaleEpoch || epoch != 7 {
		t.Fatalf("expired nonce lost epoch floor: %d, %v", epoch, err)
	}
	if epoch, err := g.AcceptOffer("peer", "closed0", 9, "offer", now); err != ErrSessionClosed || epoch != 8 || !g.IsTerminal("peer", "closed0") {
		t.Fatalf("expired nonce lost terminal state: %d, %v", epoch, err)
	}
	if err := g.CheckNonce("peer", "closed0", "retry", now); err != nil {
		t.Fatalf("cannot authenticate a retry to send the final BYE: %v", err)
	}
	if err := g.CheckNonce("peer", "closed0", "retry", now); err != ErrReplayedNonce {
		t.Fatalf("terminal retry replay: %v", err)
	}
}

func TestReplayGuardBoundedHistory(t *testing.T) {
	g := NewReplayGuard()
	now := time.Unix(1700000000, 0)
	if _, err := g.AcceptOffer("peer", "active", 1, "first", now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < maxReplayNonces; i++ {
		if err := g.CheckNonce("peer", "hello", fmt.Sprint(i), now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.AcceptOffer("peer", "active", 2, "next", now); err != ErrReplayFull || g.CurrentEpoch("peer", "active") != 1 {
		t.Fatalf("offer changed epoch without storing nonce: %v", err)
	}
	if err := g.CheckNonce("peer", "active", "first", now); err != ErrReplayedNonce {
		t.Fatalf("capacity evicted a live nonce: %v", err)
	}
	now = now.Add(2*MaxClockSkew + time.Nanosecond)
	if err := g.CheckNonce("peer", "new", "fresh", now); err != nil || len(g.nonces) != 1 || len(g.expiry) != 1 {
		t.Fatalf("nonce capacity did not recover: %v", err)
	}
	for i := 1; i < maxReplaySessions; i++ {
		g.MarkTerminal("peer", fmt.Sprint(i), 3)
	}
	g.MarkTerminal("peer", "overflow", 4)
	if len(g.sessions) != maxReplaySessions || !g.IsTerminal("peer", "overflow") {
		t.Fatal("terminal history failed to close at capacity")
	}
	if _, err := g.AcceptOffer("peer", "overflow", 5, "new", now); err != ErrReplayFull {
		t.Fatalf("untracked SID reopened: %v", err)
	}
	if _, err := g.AcceptOffer("peer", "1", 4, "new", now); err != ErrSessionClosed {
		t.Fatalf("capacity evicted a terminal record: %v", err)
	}
	if _, err := g.AcceptOffer("peer", "active", 2, "next", now); err != nil {
		t.Fatalf("existing session cannot reconnect: %v", err)
	}
}
