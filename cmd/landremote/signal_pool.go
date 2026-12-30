package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"landremote/internal/rendezvous"
)

type ServerPoolKey struct {
	CanonicalURL, IdentityID, TLSPolicy                 string
	CanonicalPinDigest, AuthBindingDigest, EgressDigest [32]byte
}

func serverPoolKey(p rendezvous.SignalProfileV2, identity, token string) (ServerPoolKey, error) {
	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "wss" {
		return ServerPoolKey{}, errSignalConfig
	}
	addr, _, _, err := rendezvous.CanonicalDialTarget(u)
	if err != nil {
		return ServerPoolKey{}, err
	}
	u.Host = strings.ToLower(addr)
	if u.Path == "" {
		u.Path = "/"
	}
	policy, err := json.Marshal(p.SignalEgress)
	if err != nil {
		return ServerPoolKey{}, err
	}
	k := ServerPoolKey{CanonicalURL: u.String(), IdentityID: identity, TLSPolicy: p.TLSPolicy,
		AuthBindingDigest: sha256.Sum256([]byte(token)), EgressDigest: sha256.Sum256(policy)}
	if p.CertPinSHA256 != "" {
		pin, err := rendezvous.NormalizePin(p.CertPinSHA256)
		if err != nil {
			return ServerPoolKey{}, err
		}
		copy(k.CanonicalPinDigest[:], pin[:])
	}
	return k, nil
}

type poolEntry struct {
	key   ServerPoolKey
	cfg   rendezvous.ClientConfig
	entry *signalEntry
}

type signalPool struct {
	owner     *RouteCoordinator
	byProfile map[string]*poolEntry
	unique    map[ServerPoolKey]*poolEntry
}

// Each reconnect acquires a new interface proof, including for DNS.
type signalDialPolicy struct {
	policy rendezvous.EgressPolicyV2
	owner  *RouteCoordinator
}

func (d signalDialPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	gen := networkGeneration()
	if d.owner == nil || d.owner.pendingChanges.Load() != 0 {
		return nil, ErrEgressUnverified
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrEgressDenied
	}
	b, err := resolveTargetEgress(d.policy, host)
	if err != nil {
		return nil, err
	}
	if b.NetworkGen != gen || d.owner.pendingChanges.Load() != 0 {
		return nil, ErrEgressUnverified
	}
	return b.ExcludeLocalIPs(d.owner.publicIPs...).DialContext(ctx, network, address)
}

func (p *signalPool) add(profile rendezvous.SignalProfileV2, id *rendezvous.Identity, token string, policyGen uint64) error {
	key, err := serverPoolKey(profile, id.DeviceID, token)
	if err != nil {
		return err
	}
	if p.byProfile == nil {
		p.byProfile = make(map[string]*poolEntry)
		p.unique = make(map[ServerPoolKey]*poolEntry)
	}
	for existing := range p.unique {
		if existing.CanonicalURL == key.CanonicalURL && existing.IdentityID == key.IdentityID && existing != key {
			return errors.New("server_identity_conflict")
		}
	}
	e := p.unique[key]
	if e == nil {
		e = &poolEntry{key: key, cfg: rendezvous.ClientConfig{Identity: id, Token: token, URL: profile.URL, CertPin: profile.CertPinSHA256,
			PolicyGen: policyGen, DialPolicy: signalDialPolicy{profile.SignalEgress, p.owner}},
			entry: &signalEntry{key: "wss:" + profile.ID, source: rendezvous.NextSourceInstanceID()}}
		p.unique[key] = e
	}
	p.byProfile[profile.ID] = e
	return nil
}

func (p *signalPool) start(ctx context.Context) error {
	for _, s := range p.unique {
		c, err := rendezvous.StartClient(ctx, s.cfg)
		if err != nil {
			return err
		}
		s.entry.server = c
		s.cfg.Token = ""
	}
	return nil
}
func (p *signalPool) close() {
	for _, s := range p.unique {
		if s.entry.server != nil {
			s.entry.server.Close()
		}
	}
}

func (c *RouteCoordinator) forwardServer(e *signalEntry) {
	s := e.server
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-s.PresenceChanged():
			pulse(c.changed)
		case event, ok := <-s.Events():
			if !ok {
				return
			}
			select {
			case c.events <- event:
			default:
			}
		case msg, ok := <-s.Incoming():
			if !ok {
				return
			}
			if s.CurrentRelay(msg) {
				c.receive(e, msg)
			}
		}
	}
}

// Only the WSS client owns reconnects. Observe the selected pool member
// within this route's remaining budget and preserve quarantine errors.
func (c *RouteCoordinator) selectServer(ctx context.Context, a *AttemptLease) error {
	slot := c.pool.byProfile[a.ProfileID]
	if slot == nil {
		return errSignalConfig
	}
	s := slot.entry.server
	if err := s.WaitConnected(ctx); err != nil {
		if s.AuthQuarantined() || fatalSignalError(err) {
			return err
		}
		return &rendezvous.TransportError{Class: rendezvous.FailureAvailability, Err: err}
	}
	if p := s.PeerPresence(a.Session.PeerID); p.Known && !p.Online {
		return &rendezvous.TransportError{Class: rendezvous.FailureAvailability, Err: errDirectDial}
	}
	a.entry = slot.entry
	return nil
}

func (c *RouteCoordinator) startPool(ctx context.Context, config rendezvous.ProfileConfigV2, tokenFile string) error {
	required := map[string]bool{config.DefaultProfileID: true}
	for peer := range config.PeerPolicies {
		policy, err := c.planner.Resolve(peer)
		if err != nil {
			return err
		}
		for _, r := range policy.Routes {
			required[r.ProfileID] = true
		}
		for _, entry := range policy.AcceptEntries {
			required[entry.ProfileID] = true
		}
	}
	for _, p := range config.Profiles {
		if p.Mode != rendezvous.ModeSignalServer || !required[p.ID] {
			continue
		}
		var token string
		var err error
		if tokenFile != "" && p.ID == config.DefaultProfileID {
			token, err = readEnrollmentFile(tokenFile)
		} else {
			token, err = c.runtime.token(ctx, p)
		}
		if err != nil || p.TokenRequired && token == "" {
			return &rendezvous.TransportError{Class: rendezvous.FailureCredential, Err: errSignalSecret}
		}
		if err = c.pool.add(p, c.id, token, c.policyGen); err != nil {
			return err
		}
	}
	return nil
}

// Use only the WSS profile selected by this peer's route policy. Group
// sync is independent of media and remains possible for a removed member.
func (c *RouteCoordinator) groupRelay(peer string) *signalEntry {
	if c.pendingChanges.Load() != 0 || c.planner == nil {
		return nil
	}
	policy, err := c.planner.Resolve(peer)
	if err != nil {
		return nil
	}
	for _, r := range policy.Routes {
		if slot := c.pool.byProfile[r.ProfileID]; slot != nil {
			return slot.entry
		}
	}
	for _, r := range policy.AcceptEntries {
		if slot := c.pool.byProfile[r.ProfileID]; slot != nil {
			return slot.entry
		}
	}
	return nil
}

func (c *RouteCoordinator) Watch(peer string) {
	plan, err := c.peerPlan(peer)
	if err != nil {
		return
	}
	for _, r := range plan.Routes {
		if p := c.pool.byProfile[r.ProfileID]; p != nil {
			p.entry.server.Watch(peer)
		}
	}
	for _, entry := range plan.InboundPolicies {
		if p := c.pool.byProfile[entry.Route.ProfileID]; p != nil {
			p.entry.server.Watch(peer)
		}
	}
	rec, _, err := c.store.outbound(peer)
	if err != nil || !rec.CanControlHost() || len(plan.Routes) == 0 {
		return
	}
	if plan.Routes[0].Kind == rendezvous.PathSignalServer {
		return
	}
	c.mu.Lock()
	if c.probing[peer] || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.probing[peer] = true
	c.mu.Unlock()
	c.workers.Go(func() {
		defer func() { c.mu.Lock(); delete(c.probing, peer); c.mu.Unlock() }()
		if a := c.active(directKey{peer, statusSession}); a != nil && a.entry.live() {
			return
		}
		env, err := rendezvous.SignEnvelope(c.id, peer, rendezvous.KindStatusReq, statusSession, c.nextStatus(peer), 0, rendezvous.StatusReqPayload{}, time.Now())
		if err == nil {
			_ = c.SendRelay(peer, env)
		}
	})
}

func (c *RouteCoordinator) PeerPresence(peer string) rendezvous.PeerPresence {
	if a := c.active(directKey{peer, statusSession}); a != nil {
		if a.entry.server != nil {
			return a.entry.server.PeerPresence(peer)
		}
		return c.directSignalClient.PeerPresence(peer)
	}
	plan, err := c.peerPlan(peer)
	if err != nil {
		return rendezvous.PeerPresence{}
	}
	for _, r := range plan.Routes {
		if s := c.pool.byProfile[r.ProfileID]; s != nil {
			return s.entry.server.PeerPresence(peer)
		}
	}
	if server := c.groupRelay(peer); server != nil && server.server != nil {
		return server.server.PeerPresence(peer)
	}
	return c.directSignalClient.PeerPresence(peer)
}
func (c *RouteCoordinator) PeerOnline(peer string) bool { return c.PeerPresence(peer).Online }
