package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

type signalClient interface {
	signalTransport
	Close()
	EndpointAvailable(netip.Addr, netip.Addr)
}

type directOptions struct{ listen, cert, key string }

func (o *directOptions) bind(f *flag.FlagSet) {
	f.StringVar(&o.listen, "direct-listen", "", "direct signaling bind address (host:port or :port)")
	f.StringVar(&o.cert, "direct-cert", "", "TLS listener certificate chain (PEM)")
	f.StringVar(&o.key, "direct-key", "", "TLS listener private key (PEM)")
}

func directMode(p rendezvous.SignalProfile) bool {
	return p.Mode == rendezvous.ModeDirectEndpoint || p.Mode == rendezvous.ModeVirtualMesh
}

func peerProfile(cfg rendezvous.ProfileConfig, peer string) rendezvous.SignalProfile {
	if p := findSignal(cfg, cfg.PeerPolicies[peer].BoundProfileID); p.ID != "" {
		return p
	}
	return findSignal(cfg, cfg.DefaultProfileID)
}

type directKey struct{ peer, session string }

type directSignalClient struct {
	ctx      context.Context
	cancel   context.CancelFunc
	cfg      rendezvous.ProfileConfig
	id       *rendezvous.Identity
	store    *localPeerStore
	listener *rendezvous.DirectListener
	dialers  map[string]*rendezvous.DirectDialer
	in       chan rendezvous.RelayMessage
	events   chan rendezvous.ClientEvent
	changed  chan struct{}
	workers  sync.WaitGroup
	mu       sync.Mutex
	conns    map[directKey]*rendezvous.DirectConn
	dialing  map[directKey]chan struct{}
	presence map[string]rendezvous.PeerPresence
	probing  map[string]bool
	clocks   map[string]statusClock
	lan      *rendezvous.LANDiscoveryService
	rebind   chan struct{}
	lanHints map[string]lanHint
	sourceID uint64
}

var (
	errDirectDial   = errors.New("direct: no authenticated endpoint available")
	errDirectListen = errors.New("直连监听失败，请检查端口占用和绑定地址")
	errDirectTLS    = errors.New("直连 tcp-tls 本机监听需要状态目录中存在有效的 direct.crt 和 direct.key。普通局域网直连请将传输协议切换为 tcp 后再保存。")
)

func validateDirectTLSListeners(dir string, cfg rendezvous.ProfileConfig) error {
	// All local TLS listeners share this certificate pair.
	checkCert := func() error {
		if _, err := rendezvous.ServerTLSConfig(filepath.Join(dir, "direct.crt"), filepath.Join(dir, "direct.key")); err != nil {
			return errDirectTLS
		}
		return nil
	}
	tlsProfiles := make(map[string]bool)
	for _, p := range cfg.Profiles {
		if !directMode(p) || len(p.Endpoints) == 0 || p.Endpoints[0].Transport != rendezvous.TransportTCPTLS {
			continue
		}
		if p.ListenPort > 0 {
			return checkCert()
		}
		tlsProfiles[p.ID] = true
	}
	if len(tlsProfiles) == 0 {
		return nil
	}
	peers, err := openPeerStore(dir).accessList(rendezvous.RoleController)
	if err != nil {
		return errors.New("无法读取已配对设备列表，请检查后再保存。")
	}
	for _, rec := range peers {
		if rec.CanBeControlledBy() && !rec.IsRevoked() && tlsProfiles[peerProfile(cfg, rec.DeviceID).ID] {
			return checkCert()
		}
	}
	return nil
}

func newDirectSignalClient(parent context.Context, id *rendezvous.Identity, store *localPeerStore, cfg rendezvous.ProfileConfig, ln net.Listener) (*directSignalClient, error) {
	config := func(role string) rendezvous.DirectConfig {
		return rendezvous.DirectConfig{Identity: id, HandshakeTimeout: 4 * time.Second, IOTimeout: 2 * time.Second, ReadTimeout: 24 * time.Hour,
			AuthorizePeer: func(peer string) bool {
				rec, _, err := store.resolve(peer, role)
				return err == nil && rec.DeviceID == peer
			}}
	}
	// A peer binding can select a different interface policy from the
	// default. Keep replay/epoch history shared across those dialers.
	dialers := make(map[string]*rendezvous.DirectDialer)
	base := config(rendezvous.RoleHost)
	base.History = rendezvous.NewDirectHistory()
	for _, p := range append([]rendezvous.SignalProfile{{}}, cfg.Profiles...) {
		base.DialPolicy = profileDialPolicy{profile: p, direct: true}
		dialer, err := rendezvous.NewDirectDialer(base)
		if err != nil {
			return nil, err
		}
		dialers[p.ID] = dialer
	}
	ctx, cancel := context.WithCancel(parent)
	c := &directSignalClient{ctx: ctx, cancel: cancel, id: id, store: store, cfg: cfg, dialers: dialers, sourceID: rendezvous.NextSourceInstanceID(),
		in: make(chan rendezvous.RelayMessage, 64), events: make(chan rendezvous.ClientEvent, 32), changed: make(chan struct{}, 1),
		conns: make(map[directKey]*rendezvous.DirectConn), dialing: make(map[directKey]chan struct{}), lanHints: make(map[string]lanHint),
		presence: make(map[string]rendezvous.PeerPresence), probing: make(map[string]bool), clocks: make(map[string]statusClock)}
	if ln != nil {
		var err error
		c.listener, err = rendezvous.NewDirectListener(ln, config(rendezvous.RoleController))
		if err != nil {
			cancel()
			return nil, err
		}
		c.workers.Go(func() { c.accept(ln) })
	}
	c.workers.Go(func() {
		<-ctx.Done()
		if c.listener != nil {
			c.listener.Close()
		}
		c.mu.Lock()
		retired := c.conns
		c.conns = make(map[directKey]*rendezvous.DirectConn)
		c.mu.Unlock()
		for _, dc := range retired {
			dc.Close()
		}
	})
	return c, nil
}

func (c *directSignalClient) accept(ln net.Listener) {
	slots := make(chan struct{}, 32)
	for {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			c.workers.Go(func() {
				defer func() { <-slots }()
				dc, err := c.listener.Handshake(c.ctx, raw)
				if err == nil {
					c.install(dc)
				}
			})
		default:
			raw.Close()
		}
	}
}

// Only a successfully authenticated stream can replace a session. A late
// reader from the old stream cannot remove its replacement or publish status.
func (c *directSignalClient) install(dc *rendezvous.DirectConn) bool {
	k := directKey{dc.PeerDeviceID(), dc.SessionID()}
	c.mu.Lock()
	old := c.conns[k]
	if c.ctx.Err() != nil || old != nil && old.Epoch() >= dc.Epoch() || old == nil && len(c.conns) >= 128 {
		c.mu.Unlock()
		dc.Close()
		return false
	}
	c.conns[k] = dc
	if k.session == statusSession && old != nil {
		c.markLocked(k.peer, false)
	}
	c.workers.Go(func() { c.read(k, dc) })
	c.mu.Unlock()
	if old != nil {
		old.Close()
	}
	return true
}

func (c *directSignalClient) markLocked(peer string, online bool) {
	p := c.presence[peer]
	if !online && p.Known && !p.Online {
		return
	}
	p.Version++
	p.PresenceToken = rendezvous.PresenceToken{SourceInstanceID: c.sourceID, Seq: p.Version}
	p.Known, p.Online = true, online
	c.presence[peer] = p
	pulse(c.changed)
	kind := rendezvous.EventPeerOffline
	if online {
		kind = rendezvous.EventPeerOnline
	}
	select {
	case c.events <- rendezvous.ClientEvent{Type: kind, Peer: peer}:
	default:
	}
}

func (c *directSignalClient) read(k directKey, dc *rendezvous.DirectConn) {
	defer func() {
		dc.Close()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.conns[k] == dc {
			delete(c.conns, k)
			if k.session == statusSession {
				c.markLocked(k.peer, false)
			}
		}
	}()
	// Media streams may be quiet for a long period. A status stream must
	// keep receiving signed replies within the renewal window.
	var idle *time.Timer
	if k.session == statusSession {
		idle = time.AfterFunc(peerStatusLease+5*time.Second, func() { dc.Close() })
		defer idle.Stop()
	}
	for {
		env, err := dc.ReadEnvelope()
		if err != nil {
			return
		}
		if env.Kind == rendezvous.KindGroupSync || (k.session == statusSession) != (env.Kind == rendezvous.KindStatusReq || env.Kind == rendezvous.KindHostStatus) {
			return
		}
		c.mu.Lock()
		current := c.conns[k] == dc
		if current && idle != nil {
			idle.Reset(peerStatusLease + 5*time.Second)
			if env.Epoch <= uint64(time.Now().Add(rendezvous.MaxClockSkew).UnixNano()) {
				c.clocks[k.peer] = max(c.clocks[k.peer], statusClock(env.Epoch))
			}
			if !c.presence[k.peer].Online {
				c.markLocked(k.peer, true)
			}
		}
		presence := c.presence[k.peer]
		c.mu.Unlock()
		if !current {
			return
		}
		select {
		case c.in <- rendezvous.RelayMessage{From: k.peer, Envelope: env, PresenceVersion: presence.Version, PresenceToken: presence.PresenceToken}:
		case <-c.ctx.Done():
			return
		}
		if env.Kind == rendezvous.KindBye {
			return
		}
	}
}

func (c *directSignalClient) connection(k directKey) *rendezvous.DirectConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conns[k]
}

func (c *directSignalClient) connect(k directKey, epoch uint64) (*rendezvous.DirectConn, error) {
	c.mu.Lock()
	if dc := c.conns[k]; dc != nil {
		c.mu.Unlock()
		return dc, nil
	}
	if pending := c.dialing[k]; pending != nil {
		c.mu.Unlock()
		select {
		case <-pending:
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		}
		if dc := c.connection(k); dc != nil {
			return dc, nil
		}
		return nil, errDirectDial
	}
	pending := make(chan struct{})
	c.dialing[k] = pending
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.dialing, k)
		close(pending)
		if k.session == statusSession && c.conns[k] == nil {
			c.markLocked(k.peer, false)
		}
		c.mu.Unlock()
	}()
	var endpoints []rendezvous.DirectEndpointSpec
	p := peerProfile(c.cfg, k.peer)
	dialer := c.dialers[p.ID]
	if directMode(p) {
		endpoints = p.Endpoints
	}
	deadline := time.Now().Add(4 * time.Second)
	for i, ep := range endpoints {
		ctx, cancel := context.WithTimeout(c.ctx, time.Until(deadline)/time.Duration(len(endpoints)-i))
		dc, err := dialer.Dial(ctx, ep, k.peer, k.session, epoch)
		cancel()
		if err == nil {
			if c.install(dc) {
				return dc, nil
			}
			return nil, rendezvous.ErrStaleEpoch
		}
		if !rendezvous.CanFallback(err, true) {
			return nil, err
		}
		if ep.Transport == rendezvous.TransportTCPTLS && i+1 < len(endpoints) && endpoints[i+1].Transport != rendezvous.TransportTCPTLS {
			return nil, err
		}
		if c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
	}
	// Re-read after configured attempts so a concurrently discovered address
	// can rescue a dial to a previous DHCP lease.
	// A discovered plain TCP endpoint cannot replace a TLS endpoint.
	if addr := c.hint(k.peer); addr.IsValid() && (len(endpoints) == 0 || endpoints[len(endpoints)-1].Transport != rendezvous.TransportTCPTLS) {
		ep := rendezvous.DirectEndpointSpec{Transport: rendezvous.TransportTCP, Host: addr.Addr().String(), Port: int(addr.Port())}
		dc, err := dialer.Dial(c.ctx, ep, k.peer, k.session, epoch)
		if err == nil {
			if !c.install(dc) {
				return nil, rendezvous.ErrStaleEpoch
			}
			return dc, nil
		}
		if !rendezvous.CanFallback(err, true) {
			return nil, err
		}
	}
	return nil, errDirectDial
}

func (c *directSignalClient) SendRelay(peer string, env rendezvous.Envelope) error {
	if env.Kind == rendezvous.KindGroupSync {
		return errDirectDial
	}
	k := directKey{peer, env.SessionID}
	dc := c.connection(k)
	if dc == nil {
		switch env.Kind {
		case rendezvous.KindHello, rendezvous.KindOffer, rendezvous.KindStatusReq:
			var err error
			dc, err = c.connect(k, env.Epoch)
			if err != nil {
				return err
			}
		default:
			return errDirectDial
		}
	}
	err := dc.WriteEnvelope(env)
	if env.Kind == rendezvous.KindBye {
		dc.Close()
	}
	return err
}

// Both sides of a direct handshake share a replay floor. Carry the last
// authenticated status epoch forward on reconnect even with clock skew.
func (c *directSignalClient) nextStatus(peer string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	clock := c.clocks[peer]
	epoch := clock.next()
	c.clocks[peer] = clock
	return epoch
}

func statusEpoch(c signalTransport, peer string, clock *statusClock) uint64 {
	if r, ok := c.(*signalRoute); ok {
		c = r.signalTransport
	}
	if direct, ok := c.(interface{ nextStatus(string) uint64 }); ok {
		return direct.nextStatus(peer)
	}
	return clock.next()
}

func (c *directSignalClient) Watch(peer string) {
	if c.lan != nil {
		c.lan.ProbeNow()
	}
	c.watchDirect(peer)
}

func (c *directSignalClient) watchDirect(peer string) {
	if !directMode(peerProfile(c.cfg, peer)) && !c.hint(peer).IsValid() {
		return
	}
	rec, _, err := c.store.outbound(peer)
	if err != nil || !rec.CanControlHost() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.probing[peer] || c.conns[directKey{peer, statusSession}] != nil {
		return
	}
	c.probing[peer] = true
	c.workers.Go(func() {
		defer func() { c.mu.Lock(); delete(c.probing, peer); c.mu.Unlock() }()
		env, err := rendezvous.SignEnvelope(c.id, peer, rendezvous.KindStatusReq, statusSession, c.nextStatus(peer), 0, rendezvous.StatusReqPayload{}, time.Now())
		if err == nil {
			_ = c.SendRelay(peer, env)
		}
	})
}
func (c *directSignalClient) Incoming() <-chan rendezvous.RelayMessage { return c.in }
func (c *directSignalClient) Events() <-chan rendezvous.ClientEvent    { return c.events }
func (c *directSignalClient) Connected() bool                          { return c.ctx.Err() == nil }
func (c *directSignalClient) WaitConnected(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return c.ctx.Err()
}
func (c *directSignalClient) PeerOnline(peer string) bool { return c.PeerPresence(peer).Online }
func (c *directSignalClient) PeerPresence(peer string) rendezvous.PeerPresence {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.presence[peer]
}
func (c *directSignalClient) PresenceChanged() <-chan struct{} { return c.changed }
func (c *directSignalClient) EndpointAvailable(previous, current netip.Addr) {
	// A renewed adapter can have the same IP but lose multicast membership.
	if previous == current {
		if c.lan != nil {
			pulse(c.rebind)
		}
		return
	}
	var retired []*rendezvous.DirectConn
	c.mu.Lock()
	clear(c.lanHints)
	if c.lan != nil {
		pulse(c.rebind)
	}
	for k, dc := range c.conns {
		if k.session == statusSession {
			retired = append(retired, dc)
		}
	}
	c.mu.Unlock()
	for _, dc := range retired {
		dc.Close()
	}
}
func (c *directSignalClient) Close() { c.cancel(); c.workers.Wait() }
func (c *directSignalClient) signalProfile(peer string) rendezvous.SignalProfile {
	return peerProfile(c.cfg, peer)
}

type runtimeSignal struct {
	rendezvous.ClientConfig
	v2                                  bool
	overrideURL, overridePin, tokenFile string
	profiles                            rendezvous.ProfileConfig
	direct                              directOptions
	dir                                 string
}

func (o residentOptions) resolveRuntime(id *rendezvous.Identity) (runtimeSignal, error) {
	snap, err := rendezvous.NewProfileStore(o.dir).LoadSnapshot()
	if err != nil {
		return runtimeSignal{}, errSignalConfig
	}
	if snap.State == rendezvous.ConfigStateDisabled {
		return runtimeSignal{}, errMissingSignal
	}
	if snap.V2.Version == rendezvous.ProfileVersionV2 {
		if o.direct.listen != "" {
			return runtimeSignal{}, errSignalConfig
		}
		// Defer acquiring the protected lease until start. Preflight callers
		// may discard this value without ever opening a client.
		var selected rendezvous.SignalProfileV2
		for _, p := range snap.V2.Profiles {
			if p.ID == snap.V2.DefaultProfileID {
				selected = p
				break
			}
		}
		// The coordinator reopens the protected snapshot before using any URL.
		preflight := rendezvous.ClientConfig{Identity: id, DialPolicy: singleServerPolicy(selected.SignalEgress)}
		return runtimeSignal{ClientConfig: preflight, v2: true, dir: o.dir, direct: o.direct, overrideURL: o.signal, overridePin: o.pin, tokenFile: strings.TrimSpace(o.tokenFile)}, nil
	}
	cfg := reconcileBuiltinProfile(snap.V1)
	url, pin, token, err := resolveProfileSettings(cfg, o.dir, o.signal, o.pin, o.tokenFile)
	if errors.Is(err, errMissingSignal) && (o.direct.listen != "" || lanDiscoveryEnabled && hasLANPeer(o.dir)) {
		err = nil
	}
	if err != nil {
		return runtimeSignal{}, err
	}
	primary := peerProfile(cfg, "")
	if strings.TrimSpace(o.signal) != "" || len(cfg.Profiles) == 0 {
		cfg = rendezvous.ProfileConfig{}
		if url != "" {
			cfg.DefaultProfileID = "override"
			cfg.Profiles = []rendezvous.SignalProfile{{ID: "override", Mode: rendezvous.ModeSignalServer, URL: url,
				AllowedInterfaces: primary.AllowedInterfaces, AllowedCIDRs: primary.AllowedCIDRs, AllowProxyTUN: primary.AllowProxyTUN}}
		}
	}
	primary.URL, primary.CertPinSHA256 = url, pin
	return runtimeSignal{ClientConfig: serverConfig(id, primary, token), profiles: cfg, dir: o.dir, direct: o.direct}, nil
}

func (r runtimeSignal) listen(store *localPeerStore) (net.Listener, error) {
	p := peerProfile(r.profiles, "")
	address := r.direct.listen
	// A controller-only installation must not bind a remote host's public
	// forwarding port or require a local copy of its TLS private key.
	if address == "" && p.ListenPort != 0 {
		address = lanListenAddr(p.ListenPort)
	}
	if address == "" {
		peers, err := store.accessList(rendezvous.RoleController)
		if err != nil {
			return nil, err
		}
		for _, rec := range peers {
			if !rec.CanBeControlledBy() || rec.IsRevoked() {
				continue
			}
			if bound := peerProfile(r.profiles, rec.DeviceID); directMode(bound) {
				p = bound
				port := p.ListenPort
				if port == 0 {
					port = p.Endpoints[0].Port
				}
				address = lanListenAddr(port)
				break
			}
		}
	}
	if address == "" {
		return nil, nil
	}
	var config *tls.Config
	if directMode(p) && p.Endpoints[0].Transport == rendezvous.TransportTCPTLS || r.direct.cert != "" || r.direct.key != "" {
		cert, key := r.direct.cert, r.direct.key
		if cert == "" && key == "" {
			cert = filepath.Join(r.dir, "direct.crt")
			key = filepath.Join(r.dir, "direct.key")
		}
		var err error
		config, err = rendezvous.ServerTLSConfig(cert, key)
		if err != nil {
			return nil, errDirectTLS
		}
	}
	host, port, _ := net.SplitHostPort(address)
	ip, _ := netip.ParseAddr(host)
	var ln net.Listener
	var err error
	if testing.Testing() && (ip.IsLoopback() || host == "localhost") {
		if host == "localhost" {
			address = net.JoinHostPort(net.IPv4(127, 0, 0, 1).String(), port)
		}
		ln, err = net.Listen("tcp", address)
	} else {
		s, e := networkInventory()
		if e != nil {
			return nil, e
		}
		addr, policy, e := approvedListen(s, p, address)
		if e != nil {
			return nil, e
		}
		ln, err = policy.Listen(context.Background(), "tcp", addr)
	}
	if err != nil {
		_, port, _ := net.SplitHostPort(address)
		if n, parseErr := strconv.ParseUint(port, 10, 16); parseErr == nil {
			return nil, fmt.Errorf("%w (%d)", errDirectListen, n)
		}
		return nil, errDirectListen
	}
	if config != nil {
		ln = tls.NewListener(ln, config)
	}
	return ln, nil
}

// Resolve exactly the profiles used for current bindings and opt-in fallback.
func runtimeProfiles(cfg rendezvous.ProfileConfig) (string, map[string]bool) {
	primary := peerProfile(cfg, "")
	var fallback string
	if primary.Mode == rendezvous.ModeSignalServer {
		fallback = primary.ID
	}
	for _, p := range cfg.Profiles {
		if p.Mode == rendezvous.ModeSignalServer && fallback == "" {
			fallback = p.ID
		}
	}
	required := map[string]bool{primary.ID: true}
	for peer, policy := range cfg.PeerPolicies {
		p := peerProfile(cfg, peer)
		required[p.ID] = true
		if directMode(p) && policy.AllowFallback {
			required[fallback] = true
		}
	}
	return fallback, required
}

func (r runtimeSignal) start(ctx context.Context, store *localPeerStore, inbound bool) (signalClient, error) {
	return r.startRoutes(ctx, store, inbound || r.direct.listen != "", lanDiscoveryEnabled && inbound)
}

// A controller can discover LAN hosts without advertising or opening an
// inbound listener. Standalone CLI roles keep their explicit listener policy.
func (r runtimeSignal) startRoutes(ctx context.Context, store *localPeerStore, listen, lan bool) (signalClient, error) {
	if r.v2 {
		return r.startV2(ctx, store, listen)
	}
	primary := peerProfile(r.profiles, "")
	if !lan && primary.Mode == rendezvous.ModeSignalServer && len(r.profiles.PeerPolicies) == 0 && r.direct.listen == "" && !extendedCandidates(primary) {
		return rendezvous.StartClient(ctx, r.ClientConfig)
	}
	var ln net.Listener
	var err error
	if listen {
		ln, err = r.listen(store)
		if err != nil {
			return nil, err
		}
	}
	if listen && lan && ln == nil {
		ln = listenLANCompanion(primary)
	}
	c, err := newDirectSignalClient(ctx, r.Identity, store, r.profiles, ln)
	if err != nil {
		if ln != nil {
			ln.Close()
		}
		return nil, err
	}
	if lan {
		var addrs boundAddresses
		// A TCP hint must never refer to a TLS-only listener.
		switch ln.(type) {
		case *net.TCPListener, *egressListener, *boundListeners, lanListener:
			addrs = listenerAddresses(ln.Addr())
		}
		c.startLAN(addrs)
	}
	m := &multiSignalClient{directSignalClient: c, servers: make(map[string]*rendezvous.Client), viaServer: make(map[string]string)}
	fallback, required := runtimeProfiles(r.profiles)
	m.fallback = fallback
	for _, p := range r.profiles.Profiles {
		if p.Mode != rendezvous.ModeSignalServer || !required[p.ID] {
			continue
		}
		cfg := r.ClientConfig
		if p.ID != primary.ID {
			cfg = serverConfig(r.Identity, p, "")
			var err error
			if p.TokenRef != "" {
				cfg.Token, err = readSignalToken(r.dir, p)
			} else if btok, ok := builtinTokenFor(p); ok {
				cfg.Token = btok
			}
			if err != nil || p.TokenRequired && cfg.Token == "" {
				// Missing optional credentials cannot disable a working direct route.
				continue
			}
		}
		server, e := rendezvous.StartClient(c.ctx, cfg)
		if e != nil {
			m.Close()
			return nil, e
		}
		m.servers[p.ID] = server
	}
	if len(m.servers) == 0 {
		return c, nil
	}
	for _, server := range m.servers {
		c.workers.Go(func() { m.forward(server) })
	}
	return m, nil
}
