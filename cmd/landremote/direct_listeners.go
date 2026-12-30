package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"landremote/internal/rendezvous"
)

type inboundKey struct{ Entry, Peer, Role string }
type InboundEntryPlan struct {
	Entry string
	Route RoutePlan
}
type InboundDispatchTable map[inboundKey]RoutePlan

func (t InboundDispatchTable) add(k inboundKey, r RoutePlan) error {
	if old, ok := t[k]; ok {
		if !reflect.DeepEqual(old.MediaPolicy, r.MediaPolicy) || old.ICETransportPolicy != r.ICETransportPolicy ||
			!reflect.DeepEqual(old.ICEServers, r.ICEServers) || !reflect.DeepEqual(old.MediaPublish, r.MediaPublish) {
			return errors.New("inbound_policy_ambiguous")
		}
		return nil
	}
	t[k] = r
	return nil
}

// Authorize the physical listener before any protocol bytes are accepted.
// All listeners for this identity share one handshake replay window.
func (c *RouteCoordinator) directConfig(role, entry string) rendezvous.DirectConfig {
	return rendezvous.DirectConfig{Identity: c.id, History: c.history, HandshakeTimeout: 4 * time.Second,
		IOTimeout: 2 * time.Second, ReadTimeout: 24 * time.Hour,
		AuthorizePeer: func(peer string) bool {
			_, _, err := c.store.resolve(peer, role)
			if err != nil {
				return false
			}
			if entry == "" {
				return true
			}
			_, ok := c.inbound[inboundKey{entry, peer, role}]
			return ok
		}}
}

func (c *RouteCoordinator) listenDirect(p rendezvous.SignalProfileV2, l rendezvous.ListenerV2) (*rendezvous.DirectListener, error) {
	b, err := resolveListenerEgress(p.SignalEgress, l)
	if err != nil {
		return nil, err
	}
	var tc *tls.Config
	if l.Transport == rendezvous.TransportTCPTLS {
		cert, key := c.opts.direct.cert, c.opts.direct.key
		if l.TLSIdentity != "" || cert == "" && key == "" {
			name := l.TLSIdentity
			if name == "" {
				name = "direct"
			}
			cert, key = filepath.Join(c.opts.dir, name+".crt"), filepath.Join(c.opts.dir, name+".key")
		}
		tc, err = rendezvous.ServerTLSConfig(cert, key)
		if err != nil {
			return nil, errDirectTLS
		}
	}
	ln, err := b.ListenTCP(c.ctx, l.Port)
	if err != nil {
		return nil, err
	}
	if tc != nil {
		ln = tls.NewListener(ln, tc)
	}
	listener, err := rendezvous.NewDirectListener(ln, c.directConfig(rendezvous.RoleController, "direct:"+l.ID))
	if err != nil {
		ln.Close()
		return nil, err
	}
	slots := make(chan struct{}, 32)
	c.workers.Go(func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				c.workers.Go(func() {
					defer func() { <-slots }()
					dc, err := listener.Handshake(c.ctx, raw)
					if err != nil {
						return
					}
					if !b.Current() {
						dc.Close()
						return
					}
					c.readDirect(&signalEntry{key: "direct:" + l.ID, direct: dc, source: rendezvous.NextSourceInstanceID()})
				})
			default:
				raw.Close()
			}
		}
	})
	return listener, nil
}

func (c *RouteCoordinator) openListeners() error {
	if !c.allowInbound {
		return nil
	}
	opened := make(map[string]*rendezvous.DirectListener)
	for _, p := range c.config.Profiles {
		for _, l := range p.Listeners {
			if !l.Enabled {
				continue
			}
			listener, err := c.listenDirect(p, l)
			if err != nil {
				for _, old := range opened {
					old.Close()
				}
				return err
			}
			opened[l.ID] = listener
		}
	}
	c.listeners = opened
	return nil
}
func (c *RouteCoordinator) closeListeners() {
	for _, l := range c.listeners {
		l.Close()
	}
	c.listeners = nil
}

func (c *RouteCoordinator) readDirect(e *signalEntry) {
	dc := e.direct
	k := directKey{dc.PeerDeviceID(), dc.SessionID()}
	status := k.session == statusSession
	if status && strings.HasPrefix(e.key, "direct:") {
		k.session = inboundStatusKey
	}
	stop := context.AfterFunc(c.ctx, e.closeDirect)
	defer func() {
		stop()
		e.closeDirect()
		if status {
			// A revoked lease may already be gone. Only the entry that
			// published the current observation may withdraw it.
			c.directSignalClient.mu.Lock()
			if p := c.presence[k.peer]; p.Online && p.PresenceToken.SourceInstanceID == e.source {
				c.markLocked(k.peer, false)
			}
			c.directSignalClient.mu.Unlock()
		}
	}()
	for {
		env, err := dc.ReadEnvelope()
		if err != nil {
			if a := c.active(k); a != nil && a.entry == e && fatalSignalError(err) {
				a.Session.fail(a, err)
			}
			return
		}
		if status != (env.Kind == rendezvous.KindHostStatus || env.Kind == rendezvous.KindStatusReq) {
			return
		}
		c.receive(e, rendezvous.RelayMessage{From: k.peer, Envelope: env})
		if env.Kind == rendezvous.KindBye {
			return
		}
	}
}

func (c *RouteCoordinator) dialDirect(ctx context.Context, a *AttemptLease, ep rendezvous.EndpointV2) error {
	cfg := c.directConfig(rendezvous.RoleHost, "")
	cfg.HandshakeTimeout = a.Plan.DialBudget
	cfg.DialPolicy = signalDialPolicy{a.Plan.SignalPolicy, c}
	cfg.OnStage = a.advance
	dialer, err := rendezvous.NewDirectDialer(cfg)
	if err != nil {
		return err
	}
	dc, err := dialer.DialV2(ctx, ep, a.Session.PeerID, a.Session.SessionID, a.MediaEpoch)
	if err != nil {
		return err
	}
	a.entry = &signalEntry{key: "out:" + a.ProfileID, direct: dc, source: rendezvous.NextSourceInstanceID()}
	return nil
}

// A message's entry is supplied only by this reader. No wire field can
// select the policy or claim a different authenticated connection.
func (c *RouteCoordinator) receive(e *signalEntry, m rendezvous.RelayMessage) {
	gen := networkGeneration()
	if c.pendingChanges.Load() != 0 {
		return
	}
	env := m.Envelope
	if env.Kind == rendezvous.KindGroupSync {
		// Group messages have their own pinned trust root and replay guard.
		// They cannot acquire a media lease, even for a known controller.
		if e.server != nil && c.groupRelay(m.From) == e {
			select {
			case c.in <- m:
			case <-c.ctx.Done():
			}
		}
		return
	}
	if env.SessionID == inboundStatusKey {
		return
	}
	k := directKey{m.From, env.SessionID}
	if (k.session == statusSession) != (env.Kind == rendezvous.KindHostStatus || env.Kind == rendezvous.KindStatusReq) {
		return
	}
	initiate := env.Kind == rendezvous.KindHello || env.Kind == rendezvous.KindOffer || env.Kind == rendezvous.KindStatusReq
	if env.Kind == rendezvous.KindStatusReq {
		k.session = inboundStatusKey
	}
	role := rendezvous.RoleController
	if !initiate {
		role = c.sessionRole(k)
		if role == "" {
			return
		}
	}
	rec, pub, err := c.store.resolve(k.peer, role)
	if err != nil || rendezvous.VerifyEnvelope(env, pub, k.peer, c.id.DeviceID, time.Now()) != nil ||
		gen != networkGeneration() || c.pendingChanges.Load() != 0 {
		return
	}
	pair := generationOf(rec)
	var a *AttemptLease
	if initiate {
		r, ok := c.inbound[inboundKey{e.key, k.peer, rendezvous.RoleController}]
		// A newly joined group has no migrated per-peer entry. Restrict it
		// to the configured default server. Explicit denies still win.
		if _, explicit := c.config.PeerPolicies[k.peer]; !ok && !explicit && e.server != nil && accessSource(rec) == "group" {
			id := c.config.DefaultProfileID
			if slot := c.pool.byProfile[id]; slot != nil && slot.entry == e {
				r = c.route(c.profiles[id])
				r.Kind = rendezvous.PathSignalServer
				ok = true
			}
		}
		if !c.allowInbound || !ok || !rec.CanBeControlledBy() || c.guard.IsTerminal(k.peer, env.SessionID) {
			return
		}
		s, err := c.binding(k, pair, true)
		if err != nil {
			return
		}
		a, err = c.admitInbound(s, r, e, env)
		if err != nil {
			return
		}
	} else {
		s, err := c.binding(k, pair, false)
		if err != nil {
			return
		}
		a = s.current()
		if a == nil {
			return
		}
		if env.Kind == rendezvous.KindBye || env.Kind == rendezvous.KindStale {
			if !s.acceptControl(e, env) {
				return
			}
			if env.Kind == rendezvous.KindStale {
				var stale rendezvous.StalePayload
				if json.Unmarshal(env.Payload, &stale) != nil || stale.CurrentEpoch != env.Epoch {
					return
				}
			}
		} else {
			if a.entry != e || !a.valid() || env.Kind != rendezvous.KindHostStatus && env.Epoch != a.MediaEpoch {
				return
			}
			if env.Kind == rendezvous.KindReady {
				a.advance(rendezvous.CommitReady)
			}
		}
	}
	if env.SessionID == statusSession && e.direct != nil {
		// A controller-only listener still supplies presence for host pushes.
		// When both directions are live, the viewer owns the presence token.
		// An incoming probe must not invalidate its signed Ready observation.
		viewer := c.active(directKey{k.peer, statusSession})
		publish := env.Kind == rendezvous.KindHostStatus || viewer == nil || !viewer.entry.live()
		c.directSignalClient.mu.Lock()
		if env.Epoch <= uint64(time.Now().Add(rendezvous.MaxClockSkew).UnixNano()) {
			c.clocks[k.peer] = max(c.clocks[k.peer], statusClock(env.Epoch))
		}
		if publish {
			if p := c.presence[k.peer]; !p.Online || p.PresenceToken.SourceInstanceID != e.source {
				c.markLocked(k.peer, true)
			}
			p := c.presence[k.peer]
			p.PresenceToken = rendezvous.PresenceToken{SourceInstanceID: e.source, PolicyGen: c.policyGen, Seq: p.Version}
			c.presence[k.peer] = p
			m.PresenceVersion, m.PresenceToken = p.Version, p.PresenceToken
		}
		c.directSignalClient.mu.Unlock()
	}
	m.Inbound, m.BindingID, m.RouteGen = e.key, a.Session.ID, a.RouteGen
	select {
	case c.in <- m:
	case <-c.ctx.Done():
	}
}

func (s *SessionBinding) acceptControl(entry *signalEntry, env rendezvous.Envelope) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Terminated || s.ActiveAttempt == nil {
		return false
	}
	if s.ActiveAttempt.entry != entry && (s.ControlReturn == nil || s.ControlReturn.entry != entry || !time.Now().Before(s.ControlReturn.until)) {
		return false
	}
	return env.Kind == rendezvous.KindStale || env.Epoch <= s.HighWaterEpoch || env.Epoch-s.HighWaterEpoch == 1
}

func (c *RouteCoordinator) admitInbound(s *SessionBinding, r RoutePlan, e *signalEntry, env rendezvous.Envelope) (*AttemptLease, error) {
	s.mu.Lock()
	old := s.ActiveAttempt
	if s.Terminated || env.Epoch == 0 || e.closed.Load() ||
		e.direct != nil && s.ControlReturn != nil && s.ControlReturn.entry == e {
		s.mu.Unlock()
		return nil, rendezvous.ErrSessionClosed
	}
	if env.Kind == rendezvous.KindHello {
		if err := s.admitHelloLocked(env, true); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if old != nil && old.entry == e && env.Epoch == old.MediaEpoch {
		s.mu.Unlock()
		if !old.valid() {
			return nil, ErrEgressUnverified
		}
		return old, nil
	}
	if env.Epoch <= s.HighWaterEpoch {
		s.mu.Unlock()
		return nil, rendezvous.ErrStaleEpoch
	}
	s.mu.Unlock()
	a := c.newAttempt(s, r, env.Epoch)
	a.entry = e
	if err := c.bindMedia(a); err != nil {
		a.revoke("media_denied")
		return nil, err
	}
	if err := s.install(a, old); err != nil {
		a.revoke("stale")
		return nil, err
	}
	return a, nil
}
