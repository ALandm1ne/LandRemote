package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/manageipc"
	"landremote/internal/winaudio"
)

type hostAudioPolicyRecord struct {
	Version                   int    `json:"version"`
	Generation                string `json:"generation"`
	Mode                      string `json:"mode"`
	CrossDeviceConsentVersion int    `json:"crossDeviceConsentVersion"`
	AllowLANPCM               bool   `json:"allowLanPcm"`
}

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

// No Process deployment is approved. An unknown or unsupported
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

// An authorizer is bound to the owner present at construction. It cannot
// inherit a replacement worker or a later interactive login.
func newHostAudioPolicy() *hostAudioPolicy {
	owner := localHostAudio.Load()
	return &hostAudioPolicy{
		runtime: owner, readPolicy: owner.ceiling,
		probing: make(chan struct{}, 1),
		console: readHostConsole, watch: watchHostConsole, route: acquireHostAudioRoute, now: time.Now,
	}
}

type hostAudioPolicy struct {
	runtime    *hostAudioRuntime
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
	if err != nil || !id.valid() || c != rechecked || p.runtime != nil && !p.runtime.matches(id) {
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
		if p.runtime != nil {
			p.runtime.routeBlocked(c)
		}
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
	if err != nil || stop == nil || p.verify(grant) != nil || p.runtime != nil && !p.runtime.register(lease) {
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
		if p.runtime != nil {
			defer p.runtime.release(lease)
		}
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

func (p *hostAudioPolicy) AuthorizeStart(g *hostAudioGrant) error { return p.verify(g) }
func (p *hostAudioPolicy) ValidateAfterStart(g *hostAudioGrant) error {
	if err := p.verify(g); err != nil {
		return err
	}
	if p.runtime != nil {
		p.runtime.mu.Lock()
		defer p.runtime.mu.Unlock()
		if _, ok := p.runtime.leases[g.lease]; !ok || !g.lease.gate.active() {
			return errHostAudioDenied
		}
		p.runtime.leases[g.lease] = true
	}
	return nil
}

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

var localHostAudio atomic.Pointer[hostAudioRuntime]

// The worker keeps the gate set under the same mutex as the snapshot. A
// racing Acquire either joins this set before revoke or fails its last check.
// A lease leaves only after nativeClosed, in-flight commits and route release.
type hostAudioRuntime struct {
	mu      sync.Mutex
	login   hostConsoleIdentity
	live    func() bool
	leases  map[*hostAudioLease]bool // true only after verified native Start
	current hostAudioCeiling
	blocked bool
}

func newHostAudioRuntime(login hostConsoleIdentity, live func() bool) *hostAudioRuntime {
	return &hostAudioRuntime{login: login, live: live, leases: make(map[*hostAudioLease]bool)}
}

func (r *hostAudioRuntime) matches(id hostConsoleIdentity) bool {
	return r.login == id
}

func (r *hostAudioRuntime) ceiling() hostAudioCeiling {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.current.Enabled && r.live() {
			return r.current
		}
	}
	return hostAudioCeiling{Mode: hostAudioOff}
}

func (r *hostAudioRuntime) currentGrant(c hostAudioCeiling) bool {
	c.IdentityGeneration = 0 // unique to each authorizer's console observer
	return c.Enabled && c == r.current && r.live()
}

func (r *hostAudioRuntime) register(l *hostAudioLease) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentGrant(l.issued.Ceiling) || !l.gate.active() {
		return false
	}
	r.blocked = false
	r.leases[l] = false
	return true
}

func (r *hostAudioRuntime) routeBlocked(c hostAudioCeiling) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentGrant(c) {
		r.blocked = true
	}
}

func (r *hostAudioRuntime) release(l *hostAudioLease) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.leases, l)
}

func (r *hostAudioRuntime) revokeLocked() {
	r.current.Enabled = false
	r.current.Mode = hostAudioOff
	r.blocked = false
	for l := range r.leases {
		l.gate.beginRevoke("policy")
	}
}

func (r *hostAudioRuntime) close() {
	r.mu.Lock()
	r.revokeLocked()
	r.current.OwnerGeneration = ^uint64(0)
	r.mu.Unlock()
	localHostAudio.CompareAndSwap(r, nil)
}

func (r *hostAudioRuntime) drained() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.current.Enabled && len(r.leases) == 0
}

// Never wait on the heartbeat goroutine. A later snapshot reports "off"
// only after the native thread and all admitted commits have finished.
func (r *hostAudioRuntime) receive(s manageipc.AudioSnapshot) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.Revision == 0 || s.Generation == nil || s.Mode != "off" && (s.Mode != "endpoint" || *s.Generation == 0) {
		r.revokeLocked()
		return "", errHostAudioDenied
	}
	next := hostAudioCeiling{Enabled: s.Mode == "endpoint", Mode: hostAudioMode(s.Mode), PolicyGeneration: *s.Generation, OwnerGeneration: s.Revision}
	if s.Revision < r.current.OwnerGeneration || s.Revision == r.current.OwnerGeneration && next != r.current ||
		next.PolicyGeneration < r.current.PolicyGeneration ||
		next.Enabled && s.Revision > r.current.OwnerGeneration && next.PolicyGeneration == r.current.PolicyGeneration {
		r.revokeLocked()
		return "", errHostAudioDenied
	}
	if next != r.current {
		r.revokeLocked()
		r.current = next
	}
	if !next.Enabled {
		if len(r.leases) != 0 {
			return "closing", nil
		}
		return "off", nil
	}
	for l, started := range r.leases {
		if started && l.gate.active() {
			return "active", nil
		}
	}
	if r.blocked {
		return "blocked", nil
	}
	return "ready", nil
}
