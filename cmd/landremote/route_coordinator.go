package main

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/rendezvous"
)

type PeerPlan struct {
	PeerID, Revision string
	AllowFallback    bool
	TotalBudget      time.Duration
	Routes           []RoutePlan
	InboundPolicies  []InboundEntryPlan
}

type RoutePlan struct {
	Kind                      rendezvous.PathPriority
	ProfileID                 string
	Endpoints                 []rendezvous.EndpointV2
	SignalPolicy, MediaPolicy rendezvous.EgressPolicyV2
	ICETransportPolicy        string
	ICEServers                []rendezvous.ICEServerSpec
	DialBudget                time.Duration
	MediaPublish              []rendezvous.UDPMappingV2
	Profile                   rendezvous.SignalProfileV2
	OwnerSubject              string
	Runtime                   *signalRuntimeSnapshot
}

type RouteCoordinator struct {
	*directSignalClient
	opts           runtimeSignal
	config         rendezvous.ProfileConfigV2
	runtime        *signalRuntimeSnapshot
	profiles       map[string]rendezvous.SignalProfileV2
	planner        *rendezvous.RoutePlanner
	inbound        InboundDispatchTable
	pool           signalPool
	history        *rendezvous.DirectHistory
	guard          *rendezvous.ReplayGuard
	listeners      map[string]*rendezvous.DirectListener
	allowInbound   bool
	policyGen      uint64
	serial         atomic.Uint64
	mu             sync.Mutex
	sessions       map[directKey]*SessionBinding
	pendingChanges atomic.Uint64
	resolveMedia   func(rendezvous.EgressPolicyV2) (EgressBinding, error)
	publicIPs      []netip.Addr
	closeOnce      sync.Once
	unsubscribe    func()
}

func (c *RouteCoordinator) route(p rendezvous.SignalProfileV2) RoutePlan {
	return RoutePlan{ProfileID: p.ID, Profile: p, SignalPolicy: p.SignalEgress, MediaPolicy: p.MediaEgress, MediaPublish: p.MediaPublish,
		ICETransportPolicy: p.ICETransportPolicy, ICEServers: p.ICEServers, Runtime: c.runtime, OwnerSubject: c.runtime.owner}
}

// The Wave 1 planner is the only source of defaults, enabled entries,
// endpoint order, timeout bounds and effective fallback permission.
func (c *RouteCoordinator) peerPlan(peer string) (PeerPlan, error) {
	policy, err := c.planner.Resolve(peer)
	if err != nil {
		return PeerPlan{}, err
	}
	return c.compile(peer, policy), nil
}

func (c *RouteCoordinator) compile(peer string, policy rendezvous.PeerPolicyV2) PeerPlan {
	plan := PeerPlan{PeerID: peer, Revision: c.runtime.revision, AllowFallback: policy.AllowFallback, TotalBudget: time.Duration(policy.TotalTimeoutMS) * time.Millisecond}
	for _, spec := range policy.Routes {
		p := c.profiles[spec.ProfileID]
		r := c.route(p)
		r.Kind, r.DialBudget = spec.Kind, time.Duration(spec.DialTimeoutMS)*time.Millisecond
		for _, id := range spec.EndpointIDs {
			for _, ep := range p.Endpoints {
				if ep.ID == id {
					r.Endpoints = append(r.Endpoints, ep)
					break
				}
			}
		}
		plan.Routes = append(plan.Routes, r)
	}
	for _, entry := range policy.AcceptEntries {
		p := c.profiles[entry.ProfileID]
		r := c.route(p)
		if p.Mode == rendezvous.ModeSignalServer {
			r.Kind = rendezvous.PathSignalServer
			plan.InboundPolicies = append(plan.InboundPolicies, InboundEntryPlan{c.pool.byProfile[p.ID].entry.key, r})
			continue
		}
		r.Kind = rendezvous.PathDirectLAN
		if p.Mode == rendezvous.ModeVirtualMesh {
			r.Kind = rendezvous.PathVirtualMesh
		}
		if p.SignalEgress.Class == rendezvous.EgressCustomVirtual {
			r.Kind = rendezvous.PathTunnelEndpoint
		}
		for _, id := range entry.ListenerIDs {
			plan.InboundPolicies = append(plan.InboundPolicies, InboundEntryPlan{"direct:" + id, r})
		}
	}
	return plan
}

func (c *RouteCoordinator) compileDispatch() error {
	c.inbound = make(InboundDispatchTable)
	for peer := range c.config.PeerPolicies {
		plan, err := c.peerPlan(peer)
		if err != nil {
			return err
		}
		for _, p := range plan.InboundPolicies {
			if err := c.inbound.add(inboundKey{p.Entry, peer, rendezvous.RoleController}, p.Route); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r runtimeSignal) startV2(ctx context.Context, store *localPeerStore, inbound bool) (signalClient, error) {
	active, err := standaloneSignalStore(r.dir).startRuntime(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			active.release()
		}
	}()
	if active.State != rendezvous.ConfigStateConfigured || active.V2.Version != 2 {
		return nil, errSignalConfig
	}
	config, err := overrideSignalV2(effectiveSignalV2(active.V2.ProfileConfigV2), r.overrideURL, r.overridePin, r.tokenFile != "")
	if err != nil {
		return nil, err
	}
	planner, err := rendezvous.NewRoutePlanner(config)
	if err != nil {
		return nil, err
	}
	d, err := newDirectSignalClient(ctx, r.Identity, store, rendezvous.ProfileConfig{}, nil)
	if err != nil {
		return nil, err
	}
	c := &RouteCoordinator{directSignalClient: d, opts: r, runtime: &active, config: config, planner: planner,
		profiles: make(map[string]rendezvous.SignalProfileV2), sessions: make(map[directKey]*SessionBinding), resolveMedia: resolveEgress,
		policyGen: rendezvous.NextSourceInstanceID(), history: rendezvous.NewDirectHistory(), guard: rendezvous.NewReplayGuard(), allowInbound: inbound}
	defer func() {
		if !ok {
			c.shutdown()
		}
	}()
	ids := make(map[string]bool)
	for _, p := range config.Profiles {
		c.profiles[p.ID] = p
		for _, m := range p.MediaPublish {
			if ip, err := netip.ParseAddr(m.ExternalHost); err == nil {
				c.publicIPs = append(c.publicIPs, ip.Unmap())
			}
		}
		for _, l := range p.Listeners {
			if !l.Enabled {
				continue
			}
			if ids[l.ID] {
				return nil, errors.New("inbound_policy_ambiguous")
			}
			ids[l.ID] = true
		}
	}
	c.pool.owner = c
	if err = c.startPool(ctx, config, r.tokenFile); err != nil {
		return nil, err
	}
	if err = c.compileDispatch(); err != nil {
		return nil, err
	}
	// Subscribe before creating the first socket. No address proof can
	// become stale in the interval between startup and watcher registration.
	watch := c.subscribeNetwork(watchOSIPChanges, networkFingerprint)
	defer func() {
		if !ok {
			watch.stop()
		}
	}()
	if err = c.pool.start(c.ctx); err != nil {
		return nil, err
	}
	if c.pendingChanges.Load() == 0 {
		err = c.openListeners()
	}
	if err != nil {
		return nil, err
	}
	for _, slot := range c.pool.unique {
		c.workers.Go(func() { c.forwardServer(slot.entry) })
	}
	c.unsubscribe = subscribePairChanges(store.path, c.withdrawPeer)
	c.workers.Go(func() { c.watchNetwork(watch) })
	c.workers.Go(c.watchPairChanges)
	ok = true
	return c, nil
}

func (c *RouteCoordinator) shutdown() {
	c.cancel()
	if c.unsubscribe != nil {
		c.unsubscribe()
	}
	for _, s := range c.bindings() {
		s.terminate("shutdown")
	}
	c.pool.close()
	c.workers.Wait()
}
func (c *RouteCoordinator) Close() { c.closeOnce.Do(func() { c.shutdown(); c.runtime.release() }) }
func (c *RouteCoordinator) EndpointAvailable(_, _ netip.Addr) {
	for _, p := range c.pool.unique {
		p.entry.server.ReconnectNow()
	}
}

func (c *RouteCoordinator) bindings() []*SessionBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := make([]*SessionBinding, 0, len(c.sessions))
	for _, s := range c.sessions {
		list = append(list, s)
	}
	return list
}

func (c *RouteCoordinator) withdrawBinding(s *SessionBinding) {
	c.mu.Lock()
	for k, current := range c.sessions {
		if current == s {
			delete(c.sessions, k)
		}
	}
	c.mu.Unlock()
	s.terminate("permission_changed")
	pulse(c.changed)
}

func (c *RouteCoordinator) withdrawPeer(peer string) {
	c.mu.Lock()
	var retired []*SessionBinding
	for k, s := range c.sessions {
		if k.peer == peer {
			retired = append(retired, s)
			delete(c.sessions, k)
		}
	}
	c.mu.Unlock()
	for _, s := range retired {
		s.terminate("pair_changed")
	}
	c.directSignalClient.mu.Lock()
	delete(c.presence, peer)
	delete(c.clocks, peer)
	c.directSignalClient.mu.Unlock()
	pulse(c.changed)
}

func (c *RouteCoordinator) active(k directKey) *AttemptLease {
	c.mu.Lock()
	s := c.sessions[k]
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.current()
}

func (c *RouteCoordinator) binding(k directKey, pair PairGen, create bool) (*SessionBinding, error) {
	if k.peer != pair.DeviceID || k.session == "" || c.ctx.Err() != nil {
		return nil, rendezvous.ErrPeerUnknown
	}
	c.mu.Lock()
	s := c.sessions[k]
	if s == nil && create {
		if len(c.sessions) >= 4096 {
			c.mu.Unlock()
			return nil, &rendezvous.TransportError{Class: rendezvous.FailureResource, Err: rendezvous.ErrReplayFull}
		}
		s = &SessionBinding{ID: c.serial.Add(1), PeerID: k.peer, SessionID: k.session, Pair: pair}
		c.sessions[k] = s
	}
	c.mu.Unlock()
	if s == nil {
		return nil, rendezvous.ErrSessionClosed
	}
	if s.Pair != pair {
		s.terminate("pair_changed")
		return nil, rendezvous.ErrPeerRevoked
	}
	return s, nil
}

func (c *RouteCoordinator) newAttempt(s *SessionBinding, r RoutePlan, epoch uint64) *AttemptLease {
	ctx, cancel := context.WithCancel(c.ctx)
	gen := c.serial.Add(1)
	return &AttemptLease{Session: s, store: c.store, MediaEpoch: epoch, RouteGen: gen, NetworkGen: networkGeneration(), AppliedRevision: c.runtime.revision,
		ProfileID: r.ProfileID, Kind: r.Kind, Plan: r, ctx: ctx, cancel: cancel, AuthGate: &EpochAuthGate{epoch: epoch, routeGen: gen, pair: s.Pair}}
}

func (c *RouteCoordinator) bindMedia(a *AttemptLease) error {
	if c.pendingChanges.Load() != 0 || c.resolveMedia == nil {
		return ErrEgressUnverified
	}
	b, err := c.resolveMedia(a.Plan.MediaPolicy)
	if err != nil {
		return &rendezvous.TransportError{Class: rendezvous.FailureNetwork, Err: err}
	}
	if b.NetworkGen != a.NetworkGen || !b.Current() || c.pendingChanges.Load() != 0 {
		return ErrEgressUnverified
	}
	a.ApprovedEgress = b
	return nil
}

func (s *SessionBinding) install(a, old *AttemptLease) error {
	return s.installPrepared(a.ctx, a, old)
}

func (s *SessionBinding) installPrepared(ctx context.Context, a, old *AttemptLease) error {
	s.mu.Lock()
	if s.terminalErr != nil {
		err := s.terminalErr
		s.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if a.NetworkGen != networkGeneration() {
		s.mu.Unlock()
		return ErrEgressUnverified
	}
	if s.Terminated || s.ActiveAttempt != old || a.ctx.Err() != nil || a.AuthGate.Revoked() || a.MediaEpoch <= s.HighWaterEpoch {
		s.mu.Unlock()
		return rendezvous.ErrStaleEpoch
	}
	prior := s.ControlReturn
	if old != nil && old.entry != a.entry {
		s.ControlReturn = &controlReturnRef{old.entry, time.Now().Add(5 * time.Second)}
	} else {
		prior = nil
	}
	s.ActiveAttempt = a
	s.HighWaterEpoch = a.MediaEpoch
	s.mu.Unlock()
	old.revoke("superseded")
	if prior != nil && prior.entry != a.entry {
		prior.entry.closeDirect()
	}
	if old != nil && old.entry != a.entry && old.entry.direct != nil {
		time.AfterFunc(5*time.Second, old.entry.closeDirect)
	}
	return nil
}

func fatalSignalError(err error) bool {
	switch rendezvous.ClassifyTransportError(err) {
	case rendezvous.FailureCancelled:
		return false
	case rendezvous.FailureAuthorization, rendezvous.FailureCredential, rendezvous.FailureSecurity, rendezvous.FailureHandshakeAmbiguous, rendezvous.FailureCommitUnknown:
		return true
	}
	var te *rendezvous.TransportError
	return errors.As(err, &te) && !rendezvous.CanFallback(err, true)
}

// prepareSerial is deliberately synchronous. A dial cannot overlap a
// previous path. The preparation deadline is never a parent of a media lease.
func prepareSerial(ctx context.Context, p PeerPlan, try func(context.Context, RoutePlan, rendezvous.EndpointV2) error) error {
	if p.TotalBudget < time.Second || p.TotalBudget > 30*time.Second || len(p.Routes) == 0 {
		return errSignalConfig
	}
	ctx, cancel := context.WithTimeout(ctx, p.TotalBudget)
	defer cancel()
	var last error
	var tlsRequired, pinRequired bool
	for i, r := range p.Routes {
		if i > 0 && (!p.AllowFallback || r.SignalPolicy.AllowProxyTUN || r.MediaPolicy.AllowProxyTUN) {
			break
		}
		if r.DialBudget == 0 && r.Kind != rendezvous.PathSignalServer || r.DialBudget != 0 && (r.DialBudget < 250*time.Millisecond || r.DialBudget > 10*time.Second) {
			return errSignalConfig
		}
		endpoints := r.Endpoints
		if r.Kind == rendezvous.PathSignalServer {
			endpoints = []rendezvous.EndpointV2{{Transport: rendezvous.TransportTCPTLS, TLSPolicy: r.Profile.TLSPolicy}}
		}
		if len(endpoints) == 0 {
			return errSignalConfig
		}
		for _, ep := range endpoints {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			tls, pin := ep.Transport == rendezvous.TransportTCPTLS, ep.TLSPolicy == rendezvous.TLSPinnedCert
			if tlsRequired && !tls || pinRequired && !pin {
				continue
			}
			tlsRequired, pinRequired = tls, pin
			budget := r.DialBudget
			if budget == 0 {
				deadline, _ := ctx.Deadline()
				budget = time.Until(deadline)
			}
			dial, stop := context.WithTimeout(ctx, budget)
			last = try(dial, r, ep)
			stop()
			if last == nil || !rendezvous.CanFallback(last, p.AllowFallback) {
				return last
			}
		}
	}
	if last == nil {
		return errSignalConfig
	}
	return last
}

func (c *RouteCoordinator) PrepareAttempt(ctx context.Context, s *SessionBinding, epoch uint64) (*AttemptLease, error) {
	if epoch == 0 {
		return nil, rendezvous.ErrStaleEpoch
	}
	for {
		s.mu.Lock()
		if s.terminalErr != nil {
			err := s.terminalErr
			s.mu.Unlock()
			return nil, err
		}
		if s.Terminated {
			s.mu.Unlock()
			return nil, rendezvous.ErrSessionClosed
		}
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if wait := s.preparing; wait != nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				s.mu.Lock()
				err := s.terminalErr
				s.mu.Unlock()
				if err != nil {
					return nil, err
				}
				return nil, ctx.Err()
			case <-wait:
				continue
			}
		}
		old := s.ActiveAttempt
		if old != nil && old.MediaEpoch == epoch && old.entry.live() {
			s.mu.Unlock()
			if old.valid() {
				return old, nil
			}
			return nil, rendezvous.ErrStaleEpoch
		}
		if epoch <= s.HighWaterEpoch || epoch <= s.contaminated {
			s.mu.Unlock()
			return nil, rendezvous.ErrStaleEpoch
		}
		prep, cancel := context.WithCancel(ctx)
		s.preparing, s.cancelPrepare = make(chan struct{}), cancel
		s.mu.Unlock()
		a, err := c.prepare(prep, s, epoch, old)
		cancel()
		s.mu.Lock()
		fatal := err != nil && fatalSignalError(err)
		if fatal && s.terminalErr == nil {
			s.terminalErr = err
		}
		close(s.preparing)
		s.preparing, s.cancelPrepare = nil, nil
		s.mu.Unlock()
		if fatal {
			s.terminate("prepare_failed")
		}
		return a, err
	}
}

func (c *RouteCoordinator) prepare(ctx context.Context, s *SessionBinding, epoch uint64, old *AttemptLease) (*AttemptLease, error) {
	if c.pendingChanges.Load() != 0 {
		return nil, ErrEgressUnverified
	}
	plan, err := c.peerPlan(s.PeerID)
	if err != nil {
		return nil, err
	}
	var a *AttemptLease
	reuse := old != nil && old.NetworkGen == networkGeneration() && old.entry.live()
	if reuse {
		a = c.newAttempt(s, old.Plan, epoch)
		a.entry, a.EndpointID = old.entry, old.EndpointID
		err = c.bindMedia(a)
	} else {
		err = prepareSerial(ctx, plan, func(dial context.Context, r RoutePlan, ep rendezvous.EndpointV2) error {
			a = c.newAttempt(s, r, epoch)
			a.EndpointID = ep.ID
			e := c.bindMedia(a)
			if e == nil {
				if r.Kind == rendezvous.PathSignalServer {
					e = c.selectServer(dial, a)
				} else {
					e = c.dialDirect(dial, a, ep)
				}
			}
			if e != nil {
				a.revoke("dial_failed")
			}
			return e
		})
	}
	if err != nil {
		if a != nil {
			a.revoke("prepare_failed")
		}
		return nil, err
	}
	rec, _, check := c.store.resolve(s.PeerID, s.Pair.Role)
	switch {
	case check != nil || generationOf(rec) != s.Pair:
		err = rendezvous.ErrPeerRevoked
	case ctx.Err() != nil:
		err = ctx.Err()
	case c.pendingChanges.Load() != 0:
		err = ErrEgressUnverified
	default:
		err = s.installPrepared(ctx, a, old)
	}
	if err != nil {
		a.revoke("prepare_stale")
		if !reuse {
			a.entry.closeDirect()
		}
		return nil, err
	}
	if a.entry.direct != nil && !reuse {
		c.workers.Go(func() { c.readDirect(a.entry) })
	}
	return a, nil
}

func (c *RouteCoordinator) SendRelay(peer string, env rendezvous.Envelope) error {
	return c.sendRelay(c.ctx, peer, env)
}

// The two independent status conversations share a wire session ID.
// Keep their route leases separate, just as for opposite media sessions.
const inboundStatusKey = "\x00inbound-status"

func (c *RouteCoordinator) sessionRole(k directKey) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.sessions[k]; s != nil {
		return s.Pair.Role
	}
	return ""
}

func (c *RouteCoordinator) sendRelay(ctx context.Context, peer string, env rendezvous.Envelope) error {
	if env.Kind == rendezvous.KindGroupSync {
		if entry := c.groupRelay(peer); entry != nil {
			return entry.send(peer, env)
		}
		return errDirectDial
	}
	if env.SessionID == inboundStatusKey {
		return rendezvous.ErrWrongRecipient
	}
	if (env.SessionID == statusSession) != (env.Kind == rendezvous.KindHostStatus || env.Kind == rendezvous.KindStatusReq) {
		return rendezvous.ErrWrongRecipient
	}
	initiate := env.Kind == rendezvous.KindHello || env.Kind == rendezvous.KindStatusReq
	k := directKey{peer, env.SessionID}
	if env.Kind == rendezvous.KindHostStatus {
		k.session = inboundStatusKey
	}
	role := rendezvous.RoleHost
	if !initiate {
		role = c.sessionRole(k)
		if role == "" {
			return rendezvous.ErrSessionClosed
		}
	}
	rec, _, err := c.store.resolve(peer, role)
	if err != nil {
		return err
	}
	s, err := c.binding(k, generationOf(rec), initiate)
	if err != nil {
		return err
	}
	if env.Kind == rendezvous.KindBye || env.Kind == rendezvous.KindStale {
		entry := s.returnEntry(time.Now())
		if env.Kind == rendezvous.KindBye {
			defer s.terminate("local_bye")
		}
		return entry.send(peer, env)
	}
	a := s.current()
	if initiate {
		if !rec.CanControlHost() {
			return rendezvous.ErrPeerUnknown
		}
		if env.Kind == rendezvous.KindHello {
			s.mu.Lock()
			err = s.admitHelloLocked(env, false)
			s.mu.Unlock()
			if err != nil {
				return err
			}
		}
		a, err = c.PrepareAttempt(ctx, s, env.Epoch)
		if err != nil {
			return err
		}
	}
	if !a.valid() || env.SessionID != statusSession && env.Epoch != a.MediaEpoch {
		return rendezvous.ErrStaleEpoch
	}
	a.advance(rendezvous.CommitEnvelopeSent)
	if err := a.entry.send(peer, env); err != nil {
		if fatalSignalError(err) {
			s.fail(a, err)
			return err
		}
		failure := &rendezvous.TransportError{Class: rendezvous.FailureCommitUnknown, Stage: rendezvous.CommitEnvelopeSent, Err: err}
		s.fail(a, failure)
		return failure
	}
	return nil
}

// Pair only on the selected default server. A peer-specific route or
// fallback cannot authorize a new pairing on a different server.
func defaultPairClient(client signalClient) *rendezvous.Client {
	switch c := client.(type) {
	case *rendezvous.Client:
		return c
	case *multiSignalClient:
		return c.servers[c.cfg.DefaultProfileID]
	case *RouteCoordinator:
		if p := c.pool.byProfile[c.config.DefaultProfileID]; p != nil && p.entry != nil && c.pendingChanges.Load() == 0 {
			return p.entry.server
		}
	}
	return nil
}
