package main

import (
	"context"
	"errors"
	"net/netip"

	"landremote/internal/rendezvous"
)

// Each server has its own presence stream and credential. Never fan out an
// envelope. A live authenticated session takes precedence over any fallback.
type multiSignalClient struct {
	*directSignalClient
	servers  map[string]*rendezvous.Client
	fallback string
	// One active controller session per paired host. Status probes remain independent.
	viaServer map[string]string // protected by directSignalClient.mu
}

func (m *multiSignalClient) server(peer string) *rendezvous.Client {
	p := m.signalProfile(peer)
	if !directMode(p) {
		return m.servers[p.ID]
	}
	if m.cfg.PeerPolicies[peer].AllowFallback {
		return m.servers[m.fallback]
	}
	return nil
}

func (m *multiSignalClient) forward(s *rendezvous.Client) {
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-s.PresenceChanged():
			pulse(m.changed)
		case ev, ok := <-s.Events():
			if !ok {
				return
			}
			if ev.Peer != "" && m.server(ev.Peer) != s {
				continue
			}
			if ev.Type == rendezvous.EventSignalDown && m.Connected() {
				continue
			}
			select {
			case m.events <- ev:
			default:
			}
		case msg, ok := <-s.Incoming():
			if !ok {
				return
			}
			if m.server(msg.From) != s || m.connection(directKey{msg.From, msg.Envelope.SessionID}) != nil {
				continue
			}
			msg.PresenceVersion <<= 1
			select {
			case m.in <- msg:
			case <-m.ctx.Done():
				return
			}
		}
	}
}

func (m *multiSignalClient) Watch(peer string) {
	if s := m.server(peer); s != nil {
		s.Watch(peer)
	}
	m.directSignalClient.Watch(peer)
}

func (m *multiSignalClient) PeerPresence(peer string) rendezvous.PeerPresence {
	p := m.directSignalClient.PeerPresence(peer)
	if s := m.server(peer); s != nil && !p.Online {
		w := s.PeerPresence(peer)
		if !directMode(m.signalProfile(peer)) || w.Online || p.Known && w.Known {
			w.Version <<= 1
			return w
		}
	}
	return p
}
func (m *multiSignalClient) PeerOnline(peer string) bool { return m.PeerPresence(peer).Online }

func (m *multiSignalClient) SendRelay(peer string, env rendezvous.Envelope) error {
	s := m.server(peer)
	if m.connection(directKey{peer, env.SessionID}) != nil || s == nil {
		return m.directSignalClient.SendRelay(peer, env)
	}
	preferDirect := directMode(m.signalProfile(peer)) || m.directSignalClient.PeerOnline(peer) ||
		(!s.Connected() || !s.PeerOnline(peer)) && m.hint(peer).IsValid()
	if preferDirect || m.lan != nil {
		switch env.Kind {
		case rendezvous.KindHello, rendezvous.KindOffer, rendezvous.KindStatusReq:
			m.mu.Lock()
			pinned := env.Kind != rendezvous.KindStatusReq && m.viaServer[peer] == env.SessionID
			m.mu.Unlock()
			if preferDirect && !pinned {
				err := m.directSignalClient.SendRelay(peer, env)
				if !errors.Is(err, errDirectDial) {
					return err
				}
			}
			err := s.SendRelay(peer, env)
			if err == nil && env.Kind != rendezvous.KindStatusReq {
				m.mu.Lock()
				m.viaServer[peer] = env.SessionID
				m.mu.Unlock()
			}
			return err
		case rendezvous.KindBye:
			m.mu.Lock()
			if m.viaServer[peer] == env.SessionID {
				delete(m.viaServer, peer)
			}
			m.mu.Unlock()
		}
	}
	return s.SendRelay(peer, env)
}
func (m *multiSignalClient) EndpointAvailable(prev, next netip.Addr) {
	m.directSignalClient.EndpointAvailable(prev, next)
	for _, s := range m.servers {
		s.EndpointAvailable(prev, next)
	}
}
func (m *multiSignalClient) Connected() bool {
	if m.ctx.Err() != nil {
		return false
	}
	if m.listener != nil || directMode(m.signalProfile("")) || m.hasDirectPeer() {
		return true
	}
	for _, s := range m.servers {
		if s.Connected() {
			return true
		}
	}
	for peer := range m.cfg.PeerPolicies {
		if directMode(m.signalProfile(peer)) {
			return true
		}
	}
	return false
}
func (m *multiSignalClient) WaitConnected(ctx context.Context) error {
	if m.Connected() {
		return ctx.Err()
	}
	if s := m.server(""); s != nil {
		return s.WaitConnected(ctx)
	}
	return m.ctx.Err()
}
func (m *multiSignalClient) Close() {
	m.cancel()
	for _, s := range m.servers {
		s.Close()
	}
	m.directSignalClient.Close()
}
