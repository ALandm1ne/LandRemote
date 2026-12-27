package main

import (
	"sync"
	"testing"
	"time"
)

func TestEpochAuthGateIrreversible(t *testing.T) {
	p := PairGen{RevokedEpoch: 9}
	g := &EpochAuthGate{epoch: 3, routeGen: 5, pair: p}
	if g.TryActivate(2, 5, p, nil) || g.TryActivate(3, 6, p, nil) || g.TryActivate(3, 5, PairGen{}, nil) {
		t.Fatal("foreign activation")
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { defer close(done); g.TryActivate(3, 5, p, func() { close(entered); <-release }) }()
	<-entered
	revoked := make(chan bool, 1)
	go func() { revoked <- g.Revoke("withdrawn") }()
	select {
	case ok := <-revoked:
		if !ok || !g.Revoked() || g.Active() {
			t.Error("activation retained")
		}
	case <-time.After(time.Second):
		t.Error("notification blocked revocation")
	}
	close(release)
	<-done
	if g.Revoke("again") || g.TryActivate(3, 5, p, nil) {
		t.Fatal("reopened gate")
	}
}

func TestEpochAuthGateRace(t *testing.T) {
	for range 256 {
		var wg sync.WaitGroup
		g := &EpochAuthGate{epoch: 1, routeGen: 1}
		wg.Go(func() { g.Revoke("changed") })
		wg.Go(func() { g.TryActivate(1, 1, PairGen{}, nil) })
		wg.Wait()
		if g.Active() || g.TryActivate(1, 1, PairGen{}, nil) {
			t.Fatal("revocation lost")
		}
	}
}
