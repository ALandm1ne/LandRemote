package main

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"

	"landremote/internal/rendezvous"
)

func directPairProfile(dir string) (rendezvous.SignalProfile, error) {
	cfg, err := loadEffectiveProfiles(dir)
	if err != nil {
		return rendezvous.SignalProfile{}, err
	}
	return peerProfile(cfg, ""), nil
}

// A configured outbound endpoint does not authorize inbound connections
// or pairing with arbitrary routed peers. Preserve explicit CIDR limits.
func lanPeerPolicy(p rendezvous.SignalProfile) profileDialPolicy {
	p.Mode = ""
	return profileDialPolicy{profile: p, direct: true}
}

func directPairPolicy(p rendezvous.SignalProfile) profileDialPolicy {
	d := lanPeerPolicy(p)
	d.routedPair = true
	return d
}

func pairControllerConfig(p rendezvous.SignalProfile, id *rendezvous.Identity, addr, code, label string) rendezvous.DirectPairControllerConfig {
	return rendezvous.DirectPairControllerConfig{Identity: id, Addr: addr, Code: code, Label: label, DialPolicy: directPairPolicy(p)}
}

func pairHostConfig(p rendezvous.SignalProfile, id *rendezvous.Identity, address string) (rendezvous.DirectPairHostConfig, error) {
	cfg := rendezvous.DirectPairHostConfig{Identity: id, ListenAddr: address}
	host, _, err := net.SplitHostPort(address)
	ip, _ := netip.ParseAddr(host)
	// Only the rendezvous test fixture can bind loopback. It requires a nil
	// policy and itself rewrites localhost to a numeric loopback address.
	if testing.Testing() && err == nil && (host == "localhost" || ip.IsLoopback() && ip.Zone() == "") {
		return cfg, nil
	}
	s, err := networkInventory()
	if err != nil {
		return cfg, err
	}
	cfg.ListenAddr, cfg.ListenPolicy, err = approvedListenWithPolicy(s, directPairPolicy(p), address)
	return cfg, err
}

// A port-only request expands to concrete sources. An explicit address
// must match inventory exactly and can never fall back to another NIC.
func approvedListen(s AdapterSnapshot, p rendezvous.SignalProfile, address string) (string, *boundListenPolicy, error) {
	return approvedListenWithPolicy(s, lanPeerPolicy(p), address)
}

func approvedListenWithPolicy(s AdapterSnapshot, policyForPeer profileDialPolicy, address string) (string, *boundListenPolicy, error) {
	host, raw, err := net.SplitHostPort(address)
	port, parseErr := strconv.ParseUint(raw, 10, 16)
	if err != nil || parseErr != nil {
		return "", nil, ErrEgressDenied
	}
	var want netip.Addr
	if host != "" {
		want, err = netip.ParseAddr(host)
		if err != nil || !rendezvous.ValidExternalAddress(want) || want.Is4In6() {
			return "", nil, ErrEgressDenied
		}
	}
	bindings, err := policyForPeer.bindings(s, want, netip.Addr{})
	if err != nil {
		return "", nil, err
	}
	policy := &boundListenPolicy{bindings: bindings, port: uint16(port)}
	return bindings[0].address(policy.port).String(), policy, nil
}

type boundListenPolicy struct {
	bindings []EgressBinding
	port     uint16
}

func (p *boundListenPolicy) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	if network != "tcp" || len(p.bindings) == 0 || address != p.bindings[0].address(p.port).String() {
		return nil, ErrEgressDenied
	}
	port := p.port
	group := &boundListeners{done: make(chan struct{}), incoming: make(chan acceptResult)}
	var err error
	for _, b := range p.bindings {
		var ln net.Listener
		ln, err = b.ListenTCP(ctx, port)
		if err != nil {
			continue
		}
		actual := ln.Addr().(*net.TCPAddr).AddrPort()
		port = actual.Port()
		group.addrs = append(group.addrs, actual)
		group.listeners = append(group.listeners, ln)
		if len(group.listeners) == 16 {
			break
		}
	}
	if len(group.listeners) == 0 {
		return nil, err
	}
	if len(group.listeners) == 1 {
		return group.listeners[0], nil
	}
	// Share one attempt counter, timeout and single-use slot across all NICs.
	for _, ln := range group.listeners {
		group.workers.Go(func() { group.forward(ln) })
	}
	return group, nil
}

type boundAddresses []netip.AddrPort

func (a boundAddresses) Network() string { return "tcp" }
func (a boundAddresses) String() string  { return a[0].String() }

func listenerAddresses(addr net.Addr) boundAddresses {
	switch a := addr.(type) {
	case boundAddresses:
		return a
	case *net.TCPAddr:
		return boundAddresses{a.AddrPort()}
	}
	return nil
}

func pairEndpoints(addr net.Addr) []string {
	var out []string
	for _, a := range listenerAddresses(addr) {
		if a.Port() != 0 && (rendezvous.ValidExternalAddress(a.Addr()) || testing.Testing() && a.Addr().IsLoopback()) {
			out = append(out, a.String())
		}
	}
	return out
}

type acceptResult struct {
	conn net.Conn
	err  error
}
type boundListeners struct {
	addrs     boundAddresses
	listeners []net.Listener
	incoming  chan acceptResult
	done      chan struct{}
	once      sync.Once
	workers   sync.WaitGroup
}

func (l *boundListeners) Addr() net.Addr { return l.addrs }
func (l *boundListeners) forward(ln net.Listener) {
	for {
		c, err := ln.Accept()
		select {
		case l.incoming <- acceptResult{c, err}:
			if err != nil {
				return
			}
		case <-l.done:
			if c != nil {
				c.Close()
			}
			return
		}
	}
}
func (l *boundListeners) Accept() (net.Conn, error) {
	select {
	case r := <-l.incoming:
		return r.conn, r.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *boundListeners) Close() error {
	l.once.Do(func() {
		close(l.done)
		for _, ln := range l.listeners {
			ln.Close()
		}
		l.workers.Wait()
	})
	return nil
}
