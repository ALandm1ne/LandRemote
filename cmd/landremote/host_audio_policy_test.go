package main

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func init() {
	// The legacy Qt loopback harness owns its own daemon construction.
	// Give just its local fixture the same explicit synthetic host as the
	// paired tests. Production never infers consent from an injected capture.
	production := daemonAudioPolicy
	daemonAudioPolicy = func(d *HostDaemon) HostAudioAuthorizer {
		if _, fixture := d.client.(*qtSignalTrace); fixture {
			return newTestHostAudioPolicy()
		}
		return production(d)
	}
}

func newTestHostAudioPolicy() *hostAudioPolicy {
	p := newHostAudioPolicy()
	p.readPolicy = func() hostAudioCeiling {
		return hostAudioCeiling{Enabled: true, Mode: hostAudioEndpoint, PolicyGeneration: 1, OwnerGeneration: 1}
	}
	p.console = func() (hostConsoleIdentity, error) {
		return hostConsoleIdentity{SessionID: 1, UserSID: "user", LogonSID: "login", AuthenticationID: 1, WorkerID: 1, WorkerCreated: 1}, nil
	}
	p.watch = func(func()) (func(), error) { return func() {}, nil }
	// Host and viewer represent different computers in a loopback fixture.
	p.route = func() (*hostAudioRoute, error) { return &hostAudioRoute{generation: audioRouteGeneration.Add(1)}, nil }
	return p
}

// Low-level packetizer, queue and recovery tests own a synthetic epoch.
// Keep the shortcut entirely outside the production binary.
func newEpochAudioSender(ctx context.Context, generation uint64) *epochAudioSender {
	s := newPendingAudioSender(ctx)
	s.generation = generation
	now := time.Now()
	p := newTestHostAudioPolicy()
	p.now = func() time.Time { return now }
	c, _ := p.Snapshot()
	s.gate = newAudioCommitGate(s.ctx, generation, p.now, now)
	s.policy = p
	route, _ := p.route()
	lease := &hostAudioLease{owner: p, gate: s.gate, route: route, done: make(chan struct{})}
	s.grant = &hostAudioGrant{Ceiling: c, Epoch: generation, GrantGeneration: generation, RouteGeneration: route.generation, Revoked: s.gate.revoked, lease: lease}
	lease.issued = *s.grant
	return s
}

func TestHostAudioIdentityLease(t *testing.T) {
	for _, change := range []string{"session", "user", "logon", "authentication", "worker", "restart", "owner", "policy", "watch", "unavailable", "timeout"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTestHostAudioPolicy()
				id, _ := p.console()
				c := p.readPolicy()
				block := make(chan struct{})
				defer close(block)
				var stall, fail bool
				var mu sync.Mutex
				p.console = func() (hostConsoleIdentity, error) {
					mu.Lock()
					identity, blocked, unavailable := id, stall, fail
					mu.Unlock()
					if blocked {
						<-block
					}
					if unavailable {
						return identity, errHostAudioDenied
					}
					return identity, nil
				}
				p.readPolicy = func() hostAudioCeiling { mu.Lock(); defer mu.Unlock(); return c }
				var event func()
				var stopped bool
				p.watch = func(wake func()) (func(), error) { event = wake; return func() { stopped = true }, nil }
				snap, err := p.Snapshot()
				if err != nil || !snap.supported() {
					t.Fatal("bad fixture")
				}
				g, err := p.Acquire(t.Context(), snap, 11)
				if err != nil || g.PCMAllowed || p.AuthorizeStart(g) != nil || p.ValidateAfterStart(g) != nil {
					t.Fatal("authorization failed", err)
				}
				synctest.Wait()
				time.Sleep(350 * time.Millisecond)
				if p.CheckActive(g) != nil {
					t.Fatal("healthy lease was not renewed")
				}
				fake := *g
				fake.PCMAllowed = true
				if p.CheckActive(&fake) == nil {
					t.Fatal("PCM grant accepted")
				}
				fake = *g
				fake.RouteGeneration++
				if p.CheckActive(&fake) == nil {
					t.Fatal("changed route accepted")
				}
				mu.Lock()
				switch change {
				case "session":
					id.SessionID++
				case "user":
					id.UserSID += "2"
				case "logon":
					id.LogonSID += "2"
				case "authentication":
					id.AuthenticationID++
				case "worker":
					id.WorkerID++
				case "restart":
					id.WorkerCreated++
				case "owner":
					c.OwnerGeneration++
				case "policy":
					c.PolicyGeneration++
				case "unavailable":
					fail = true
				case "timeout":
					stall = true
				}
				mu.Unlock()
				if change == "watch" {
					event()
					select {
					case <-g.Revoked:
					default:
						t.Fatal("late console event")
					}
				}
				select {
				case <-g.lease.done:
				case <-time.After(hostAudioLeaseDuration):
					t.Fatal("lease survived change")
				}
				if !stopped || p.CheckActive(g) == nil || p.ValidateAfterStart(g) == nil {
					t.Fatal("retired grant still active")
				}
				p.Revoke(g, "again")
			})
		})
	}
}

func TestHostAudioDefaultsOff(t *testing.T) {
	for _, policy := range []HostAudioAuthorizer{nil, (*hostAudioPolicy)(nil), newHostAudioPolicy(), &hostAudioPolicy{}} {
		cfg := PairedVideoHostConfig{AudioPolicy: policy}
		if new(sessionAudio).narrow(&cfg, true) {
			t.Fatal("missing authority enabled capture")
		}
	}
	p := newTestHostAudioPolicy()
	for _, mode := range []hostAudioMode{hostAudioOff, hostAudioProcess, "unrecognized"} {
		p.readPolicy = func() hostAudioCeiling {
			return hostAudioCeiling{Enabled: true, Mode: mode, PolicyGeneration: 1, OwnerGeneration: 1}
		}
		if c, _ := p.Snapshot(); c.Enabled || c.Mode != hostAudioOff {
			t.Fatal("unsupported mode allowed", mode)
		}
	}
}
