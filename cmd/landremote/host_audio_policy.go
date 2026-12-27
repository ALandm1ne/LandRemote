package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/winaudio"
)

type hostAudioMode string

const (
	hostAudioOff      hostAudioMode = "off"
	hostAudioEndpoint hostAudioMode = "endpoint"
	hostAudioProcess  hostAudioMode = "process"
)

type hostAudioReason string

const audioEpochEnded hostAudioReason = "epoch_ended"

type hostAudioCeiling struct {
	Enabled                                               bool
	Mode                                                  hostAudioMode
	PolicyGeneration, IdentityGeneration, OwnerGeneration uint64
}

type hostAudioGrant struct {
	Ceiling                                 hostAudioCeiling
	Epoch, GrantGeneration, RouteGeneration uint64
	PCMAllowed                              bool
	Revoked                                 <-chan struct{}

	// Private synchronization shared by the authority and the sole sender.
	lease *hostAudioLease
}

type HostAudioAuthorizer interface {
	Snapshot() (hostAudioCeiling, error)
	Acquire(context.Context, hostAudioCeiling, uint64) (*hostAudioGrant, error)
	AuthorizeStart(*hostAudioGrant) error
	ValidateAfterStart(*hostAudioGrant) error
	CheckActive(*hostAudioGrant) error
	Revoke(*hostAudioGrant, hostAudioReason)
}

var errHostAudioDenied = errors.New("host audio unavailable")

// No Process deployment is approved in 10-D. An unknown or unsupported
// mode must never fall back to endpoint capture.
func (c hostAudioCeiling) supported() bool {
	return c.Enabled && c.Mode == hostAudioEndpoint && c.PolicyGeneration != 0 && c.IdentityGeneration != 0 && c.OwnerGeneration != 0
}

// This object follows one signed SID, including video-only renegotiation.
// The wire Ready can stay unchanged after a local security revocation.
type sessionAudio struct {
	ceiling hostAudioCeiling
	denied  atomic.Bool
}

func (a *sessionAudio) narrow(cfg *PairedVideoHostConfig, requested bool) bool {
	if a.denied.Load() {
		return false
	}
	if requested && !cfg.DisableAudio && (winaudio.Available || cfg.AudioCapture != nil) && cfg.AudioPolicy != nil {
		c, err := cfg.AudioPolicy.Snapshot()
		if err == nil && c.supported() {
			if !a.ceiling.Enabled {
				a.ceiling = c
			}
			if a.ceiling == c {
				return !a.denied.Load()
			}
		}
	}
	a.denied.Store(true)
	return false
}

type hostConsoleIdentity struct {
	SessionID         uint32
	UserSID, LogonSID string
	AuthenticationID  uint64
	WorkerID          uint32
	WorkerCreated     uint64
}

func (id hostConsoleIdentity) valid() bool {
	return id.SessionID != 0 && id.SessionID != ^uint32(0) && id.UserSID != "" && id.LogonSID != "" &&
		id.AuthenticationID != 0 && id.WorkerID != 0 && id.WorkerCreated != 0
}

// readPolicy is the trusted local owner's live policy and heartbeat.
// Neither the remote peer nor a CLI flag can opt into capture. Until
// protected policy and deployment evidence land, every role starts off.
func newHostAudioPolicy() *hostAudioPolicy {
	return &hostAudioPolicy{
		readPolicy: func() hostAudioCeiling { return hostAudioCeiling{Mode: hostAudioOff} },
		probing:    make(chan struct{}, 1),
		console:    readHostConsole, watch: watchHostConsole, route: acquireHostAudioRoute, now: time.Now,
	}
}

type hostAudioPolicy struct {
	readPolicy func() hostAudioCeiling
	console    func() (hostConsoleIdentity, error)
	probing    chan struct{}
	watch      func(func()) (func(), error)
	route      func() (*hostAudioRoute, error)
	now        func() time.Time

	mu                 sync.Mutex
	identity           hostConsoleIdentity
	identityGeneration uint64
	generation         atomic.Uint64
}

type hostAudioLease struct {
	owner  *hostAudioPolicy
	issued hostAudioGrant
	gate   *audioCommitGate
	done   chan struct{}
	route  *hostAudioRoute
}

func (g *hostAudioGrant) valid() bool {
	if g == nil || !g.Ceiling.supported() || g.Epoch == 0 || g.GrantGeneration == 0 ||
		g.RouteGeneration == 0 || g.PCMAllowed || g.Revoked == nil {
		return false
	}
	l := g.lease
	return l != nil && l.owner != nil && l.gate != nil && l.done != nil && l.route != nil &&
		*g == l.issued && g.Revoked == l.gate.revoked && g.GrantGeneration == l.gate.generation &&
		g.RouteGeneration == l.route.generation
}

// WTS calls may block in RPC. Bound the wait on both the signaling thread
// and the verifier. At most one unfinished native query can outlive them,
// and it can never publish a late result into a subsequent observation.
func (p *hostAudioPolicy) probeConsole() (hostConsoleIdentity, error) {
	timeout := time.NewTimer(hostAudioVerifyInterval)
	defer timeout.Stop()
	select {
	case p.probing <- struct{}{}:
	case <-timeout.C:
		return hostConsoleIdentity{}, errHostAudioDenied
	}
	result := make(chan hostConsoleIdentity, 1)
	go func() {
		id, err := p.console()
		if err != nil {
			id = hostConsoleIdentity{}
		}
		<-p.probing
		result <- id
	}()
	select {
	case id := <-result:
		return id, nil
	case <-timeout.C:
		return hostConsoleIdentity{}, errHostAudioDenied
	}
}

func (p *hostAudioPolicy) Snapshot() (hostAudioCeiling, error) {
	off := hostAudioCeiling{Mode: hostAudioOff}
	if !p.available() {
		return off, errHostAudioDenied
	}
	c := p.readPolicy()
	if !c.Enabled || c.Mode != hostAudioEndpoint || c.PolicyGeneration == 0 || c.OwnerGeneration == 0 {
		return off, nil
	}
	id, err := p.probeConsole()
	rechecked := p.readPolicy()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil || !id.valid() || c != rechecked {
		p.identity = hostConsoleIdentity{}
		return off, errHostAudioDenied
	}
	if id != p.identity {
		p.identity = id
		p.identityGeneration++
	}
	c.IdentityGeneration = p.identityGeneration
	return c, nil
}

func (p *hostAudioPolicy) available() bool {
	return p != nil && p.readPolicy != nil && p.probing != nil && p.console != nil && p.watch != nil && p.route != nil && p.now != nil
}

func (p *hostAudioPolicy) Acquire(ctx context.Context, c hostAudioCeiling, epoch uint64) (*hostAudioGrant, error) {
	if !p.available() || !c.supported() || epoch == 0 || ctx.Err() != nil {
		return nil, errHostAudioDenied
	}
	route, err := p.route()
	if err != nil || route == nil || route.generation == 0 {
		route.Close()
		return nil, errHostAudioDenied
	}
	generation := p.generation.Add(1)
	gate := newAudioCommitGate(ctx, generation, p.now, p.now())
	lease := &hostAudioLease{owner: p, gate: gate, done: make(chan struct{}), route: route}
	grant := &hostAudioGrant{
		Ceiling: c, Epoch: epoch, GrantGeneration: generation, RouteGeneration: route.generation,
		PCMAllowed: false, Revoked: gate.revoked, lease: lease,
	}
	lease.issued = *grant
	// Register first, then re-read. A transition during that read wins.
	stop, err := p.watch(func() {
		gate.beginRevoke("console")
		p.mu.Lock()
		p.identity = hostConsoleIdentity{}
		p.mu.Unlock()
	})
	if err != nil || stop == nil || p.verify(grant) != nil {
		gate.beginRevoke("unverified")
		if stop != nil {
			stop()
		}
		route.Close()
		return nil, errHostAudioDenied
	}
	go func() {
		ticker := time.NewTicker(hostAudioVerifyInterval)
		defer ticker.Stop()
		defer close(lease.done)
		defer route.Close()
		defer stop()
		for {
			select {
			case <-ctx.Done():
				gate.beginRevoke(audioEpochEnded)
			case <-gate.revoked:
			case <-ticker.C:
				if p.verify(grant) == nil {
					continue
				}
				gate.beginRevoke("unverified")
			}
			<-gate.drained
			return
		}
	}()
	return grant, nil
}

func (p *hostAudioPolicy) verify(g *hostAudioGrant) error {
	if err := p.CheckActive(g); err != nil {
		return err
	}
	observed := p.now()
	c, err := p.Snapshot()
	if err != nil || c != g.Ceiling || !g.lease.gate.renew(observed) {
		p.Revoke(g, "policy")
		return errHostAudioDenied
	}
	return nil
}

func (p *hostAudioPolicy) AuthorizeStart(g *hostAudioGrant) error     { return p.verify(g) }
func (p *hostAudioPolicy) ValidateAfterStart(g *hostAudioGrant) error { return p.verify(g) }

func (p *hostAudioPolicy) CheckActive(g *hostAudioGrant) error {
	if !g.valid() || g.lease.owner != p || !g.lease.gate.active() {
		return errHostAudioDenied
	}
	return nil
}

func (p *hostAudioPolicy) Revoke(g *hostAudioGrant, reason hostAudioReason) {
	if g != nil && g.lease != nil && g.lease.owner == p {
		g.lease.gate.beginRevoke(reason)
	}
}
