package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/rendezvous"
)

func TestNetWatchRebuildAfterLastChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := bindingFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.ctx = ctx
		var notify func()
		var samples atomic.Int32
		w := c.subscribeNetwork(func(_ context.Context, f func()) (func(), error) {
			notify = f
			return func() {}, nil
		}, func() ([32]byte, error) { samples.Add(1); return [32]byte{}, nil })
		go c.watchNetwork(w)
		a := c.newAttempt(s, RoutePlan{}, 1)
		a.entry = &signalEntry{}
		if err := s.install(a, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		notify()
		if a.valid() {
			t.Fatal("callback did not invalidate old generation")
		}
		synctest.Wait()
		if !a.AuthGate.Revoked() || a.ctx.Err() == nil {
			t.Fatal("active media survived a change")
		}
		time.Sleep(500 * time.Millisecond)
		notify()
		synctest.Wait()
		time.Sleep(599 * time.Millisecond)
		synctest.Wait()
		if c.pendingChanges.Load() == 0 || samples.Load() != 0 {
			t.Fatal("early rebuild")
		}
		if _, err := (signalDialPolicy{owner: c}).DialContext(ctx, "tcp", ""); !errors.Is(err, ErrEgressUnverified) {
			t.Fatal("WSS reconnect admitted during withdrawal", err)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if c.pendingChanges.Load() != 0 || samples.Load() != 1 || a.valid() {
			t.Fatal("coalesced rebuild failed")
		}
	})
}

func TestNetWatchPollingWithdrawsFailedSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := bindingFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.ctx = ctx
		c.events = make(chan rendezvous.ClientEvent, 1)
		var failed atomic.Bool
		w := c.subscribeNetwork(func(context.Context, func()) (func(), error) {
			return func() {}, errors.New("unavailable")
		}, func() ([32]byte, error) {
			if failed.Load() {
				return [32]byte{}, ErrEgressUnverified
			}
			return [32]byte{1}, nil
		})
		if !w.poll || (<-c.events).Type != "watch_degraded_polling" {
			t.Fatal("missing degradation event")
		}
		snap, p := egressFixture()
		b := fixtureBinding(t, snap, p)
		go c.watchNetwork(w)
		synctest.Wait()
		failed.Store(true)
		time.Sleep(1999 * time.Millisecond)
		if !b.Current() {
			t.Fatal("polled before 2 seconds")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if b.Current() || c.pendingChanges.Load() == 0 {
			t.Fatal("sample failure retained proof")
		}
		time.Sleep(600 * time.Millisecond)
		synctest.Wait()
		if c.pendingChanges.Load() == 0 {
			t.Fatal("reopened without a sample")
		}
		failed.Store(false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if c.pendingChanges.Load() != 0 || b.Current() {
			t.Fatal("recovery reused a withdrawn proof")
		}
	})
}

func TestNetWatchLegacyImmediateWithdrawal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		snap, _ := egressFixture()
		ep := endpoint{IP: snap.Sources[0].IP}
		var err error
		w := newEndpointWatcher(func(context.Context) (endpoint, error) { return ep, err }, 0, 0)
		w.onWithdraw = w.withdraw
		changed := make(chan struct{}, 1)
		go w.Run(ctx, ep, changed)
		synctest.Wait()
		err = ErrEgressUnverified
		pulse(changed)
		synctest.Wait()
		if len(w.Changes()) != 1 || (<-w.Changes()).IP.IsValid() {
			t.Fatal("stale address retained")
		}
		err = nil
		pulse(changed)
		synctest.Wait()
		time.Sleep(599 * time.Millisecond)
		if len(w.Changes()) != 0 {
			t.Fatal("published before debounce")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if len(w.Changes()) != 1 || (<-w.Changes()).IP != ep.IP {
			t.Fatal("same-address recovery lost")
		}
	})
}
