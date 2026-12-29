//go:build windows || darwin

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/webrtc/v4"

	"landremote/internal/rendezvous"
)

var errNoTURN = errors.New("candidate: relay_only requires a usable TURN server")

func (s *candidateSet) iceServers() ([]webrtc.ICEServer, error) {
	var servers []webrtc.ICEServer
	for _, spec := range s.servers {
		server := webrtc.ICEServer{Username: spec.Username}
		if spec.TURN() {
			if spec.CredentialRef == "" && !spec.CredentialRequired {
				continue
			}
			var secret string
			var err error
			if a := s.attempt; a != nil {
				plan := a.Plan
				if plan.Runtime == nil || plan.Runtime.owner != plan.OwnerSubject || plan.Profile.ID != a.ProfileID {
					return nil, ErrEgressUnverified
				}
				secret, err = plan.Runtime.readToken(a.ctx, spec.CredentialRef, true, plan.Runtime.iceBinding(plan.Profile, spec))
			} else {
				secret, err = readBoundSecret(s.dir, spec.CredentialRef, iceBinding(s.profileID, spec))
			}
			if err != nil || secret == "" || spec.Username == "" {
				return nil, &rendezvous.TransportError{Class: rendezvous.FailureCredential, Stage: rendezvous.CommitAuthenticated, Err: errSignalSecret}
			}
			server.Credential = secret
		}
		for _, raw := range spec.URLs {
			if !spec.TURN() {
				// Pion only gathers UDP Binding candidates. Never downgrade
				// a request for TCP or secure STUN to cleartext UDP.
				if s.relayOnly || !strings.HasPrefix(raw, "stun:") || strings.HasSuffix(raw, "?transport=tcp") {
					continue
				}
				raw, _, _ = strings.Cut(raw, "?")
			}
			server.URLs = append(server.URLs, raw)
		}
		if len(server.URLs) > 0 {
			servers = append(servers, server)
		}
	}
	if s.relayOnly && len(servers) == 0 {
		return nil, errNoTURN
	}
	return servers, nil
}

// The ICE stack receives only one interface and a frozen table of configured
// infrastructure endpoints. No embedded stdnet methods can perform ambient DNS,
// create proxy dialers or open unrestricted sockets.
type iceNet struct {
	set              *candidateSet
	servers          []webrtc.ICEServer
	prepare          func() error
	targets          map[iceTarget]netip.AddrPort
	stunUDP, turnUDP map[netip.AddrPort]bool
	deadline         time.Time
}

type iceTarget struct{ network, address string }

var _ transport.Net = (*iceNet)(nil)

func newICENet(s *candidateSet) (*iceNet, error) {
	if s == nil || !s.current() {
		return nil, ErrEgressUnverified
	}
	servers, err := s.iceServers()
	if err != nil {
		return nil, err
	}
	n := &iceNet{set: s, servers: servers, deadline: time.Now().Add(defaultOfferTimeout)}
	// Resolve on Pion's asynchronous gather workers. DNS must not stall the
	// host's signaling loop, and all workers must see the same answers.
	n.prepare = sync.OnceValue(func() error {
		err := n.resolveInfrastructure()
		if err != nil && s.attempt != nil {
			if s.relayOnly && s.attempt.Session != nil && s.current() {
				s.attempt.Session.fail(s.attempt, errors.Join(errNoTURN, err))
			} else {
				s.attempt.revoke("ice_egress_unverified")
			}
		}
		return err
	})
	return n, nil
}

func (n *iceNet) resolveInfrastructure() error {
	s := n.set
	ctx, cancel := context.WithDeadline(s.context(), n.deadline)
	defer cancel()
	n.targets = make(map[iceTarget]netip.AddrPort)
	n.stunUDP = make(map[netip.AddrPort]bool)
	n.turnUDP = make(map[netip.AddrPort]bool)
	// URL hostnames remain unchanged for TLS/DTLS certificate verification.
	hosts := make(map[string]netip.Addr)
	for _, server := range n.servers {
		for _, raw := range server.URLs {
			u, err := stun.ParseURI(raw)
			if err != nil || u.Port < 1 || u.Port > 65535 {
				return ErrEgressDenied
			}
			ip, ok := hosts[u.Host]
			if !ok {
				if s.egress != nil {
					ips, err := s.egress.ResolveInfrastructure(ctx, u.Host)
					if err != nil {
						return err
					}
					for _, resolved := range ips {
						if s.egress.VerifyInfrastructure(resolved.Unmap()) == nil {
							ip = resolved.Unmap()
							break
						}
					}
				} else if s.loopback {
					// Dedicated loopback fixture transport. Never resolve names.
					if literal, err := netip.ParseAddr(u.Host); err == nil && literal.IsLoopback() {
						ip = literal.Unmap()
					}
				}
				if !ip.IsValid() || !s.current() {
					return ErrEgressDenied
				}
				hosts[u.Host] = ip
			}
			target := netip.AddrPortFrom(ip, uint16(u.Port))
			proto := u.Proto.String()
			n.targets[iceTarget{proto, net.JoinHostPort(u.Host, strconv.Itoa(u.Port))}] = target
			// TURN's UDP client resolves the numeric address again.
			n.targets[iceTarget{proto, target.String()}] = target
			if proto == "udp" && u.Scheme == stun.SchemeTypeTURN {
				n.turnUDP[target] = true
			}
			if proto == "udp" && (u.Scheme == stun.SchemeTypeSTUN || u.Scheme == stun.SchemeTypeTURN) {
				n.stunUDP[target] = true
			}
		}
	}
	return nil
}

func (n *iceNet) family(network, proto string) bool {
	ip := n.set.local[0].IP
	return network == proto || network == proto+"4" && ip.Is4() || network == proto+"6" && ip.Is6()
}

func (n *iceNet) resolve(network, proto, address string) (netip.AddrPort, error) {
	if !n.family(network, proto) {
		return netip.AddrPort{}, ErrEgressDenied
	}
	if !n.set.current() || time.Now().After(n.deadline) {
		return netip.AddrPort{}, ErrEgressUnverified
	}
	if err := n.prepare(); err != nil {
		return netip.AddrPort{}, err
	}
	addr, ok := n.targets[iceTarget{proto, address}]
	if !ok {
		return netip.AddrPort{}, ErrEgressDenied
	}
	return addr, nil
}

func (n *iceNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	addr, err := n.resolve(network, "udp", address)
	if err != nil {
		return nil, err
	}
	return net.UDPAddrFromAddrPort(addr), nil
}

func (n *iceNet) ResolveTCPAddr(network, address string) (*net.TCPAddr, error) {
	addr, err := n.resolve(network, "tcp", address)
	if err != nil {
		return nil, err
	}
	return net.TCPAddrFromAddrPort(addr), nil
}

func (n *iceNet) ResolveIPAddr(string, string) (*net.IPAddr, error) { return nil, ErrEgressDenied }
func (n *iceNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, ErrEgressDenied
}
func (n *iceNet) Dial(string, string) (net.Conn, error)     { return nil, ErrEgressDenied }
func (n *iceNet) CreateDialer(*net.Dialer) transport.Dialer { return n }
func (n *iceNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	return deniedICEListener{}
}

type deniedICEListener struct{}

func (deniedICEListener) Listen(context.Context, string, string) (net.Listener, error) {
	return nil, ErrEgressDenied
}
func (deniedICEListener) ListenPacket(context.Context, string, string) (net.PacketConn, error) {
	return nil, ErrEgressDenied
}

func (n *iceNet) Interfaces() ([]*transport.Interface, error) {
	if !n.set.current() {
		return nil, ErrEgressUnverified
	}
	a := n.set.local[0]
	i := transport.NewInterface(net.Interface{Index: a.index, Name: a.Interface, Flags: net.FlagUp})
	for _, row := range n.set.local {
		i.AddAddress(&net.IPNet{IP: row.IP.AsSlice(), Mask: net.CIDRMask(row.prefix, row.IP.BitLen())})
	}
	return []*transport.Interface{i}, nil
}
func (n *iceNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	if ifaces[0].Index != index {
		return nil, transport.ErrInterfaceNotFound
	}
	return ifaces[0], nil
}
func (n *iceNet) InterfaceByName(name string) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	if ifaces[0].Name != name {
		return nil, transport.ErrInterfaceNotFound
	}
	return ifaces[0], nil
}

func (n *iceNet) local(network string, addr *net.UDPAddr) bool {
	return n.family(network, "udp") && addr != nil && addr.Zone == "" && addr.Port >= 0 && addr.Port <= 65535 &&
		addr.AddrPort().Addr().Unmap() == n.set.local[0].IP && time.Now().Before(n.deadline)
}
func (n *iceNet) ListenUDP(network string, addr *net.UDPAddr) (transport.UDPConn, error) {
	if !n.local(network, addr) || n.set.relayOnly {
		return nil, ErrEgressDenied
	}
	// A STUN socket carries the actual peer's ICE traffic after gathering.
	if err := n.prepare(); err != nil {
		return nil, err
	}
	return n.set.listenUDP(uint16(addr.Port), n.stunUDP, true)
}
func (n *iceNet) ListenPacket(network, address string) (net.PacketConn, error) {
	local, err := netip.ParseAddrPort(address)
	if err != nil || !n.local(network, net.UDPAddrFromAddrPort(local)) {
		return nil, ErrEgressDenied
	}
	// TURN UDP control only talks to the configured server.
	if err := n.prepare(); err != nil {
		return nil, err
	}
	return n.set.listenUDP(local.Port(), n.turnUDP, false)
}

func (n *iceNet) dial(network, proto string, remote netip.AddrPort) (net.Conn, error) {
	remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
	target, err := n.resolve(network, proto, remote.String())
	if err != nil {
		return nil, err
	}
	if target != remote {
		return nil, ErrEgressDenied
	}
	ctx, cancel := context.WithDeadline(n.set.context(), n.deadline)
	defer cancel()
	var conn net.Conn
	if n.set.egress != nil {
		conn, err = n.set.egress.DialInfrastructure(ctx, network, target)
	} else if n.set.loopback && target.Addr().IsLoopback() {
		local := netip.AddrPortFrom(n.set.local[0].IP, 0)
		d := net.Dialer{LocalAddr: net.UDPAddrFromAddrPort(local)}
		if proto == "tcp" {
			d.LocalAddr = net.TCPAddrFromAddrPort(local)
		}
		conn, err = d.DialContext(ctx, network, target.String())
	} else {
		return nil, ErrEgressDenied
	}
	if err != nil {
		return nil, err
	}
	if !n.set.current() || ctx.Err() != nil {
		conn.Close()
		return nil, ErrEgressUnverified
	}
	context.AfterFunc(n.set.context(), func() { conn.Close() })
	return conn, nil
}

func (n *iceNet) DialTCP(network string, local, remote *net.TCPAddr) (transport.TCPConn, error) {
	if remote == nil || remote.Zone != "" || remote.Port <= 0 || remote.Port > 65535 ||
		local != nil && (local.Zone != "" || local.Port != 0 || local.AddrPort().Addr().Unmap() != n.set.local[0].IP) {
		return nil, ErrEgressDenied
	}
	c, err := n.dial(network, "tcp", remote.AddrPort())
	if err != nil {
		return nil, err
	}
	tcp, ok := c.(transport.TCPConn)
	if !ok {
		c.Close()
		return nil, ErrEgressUnverified
	}
	return &iceTCP{tcp, n.set}, nil
}

func (n *iceNet) DialUDP(network string, local, remote *net.UDPAddr) (transport.UDPConn, error) {
	if remote == nil || remote.Zone != "" || remote.Port <= 0 || remote.Port > 65535 ||
		local != nil && (local.Port != 0 || !n.local(network, local)) {
		return nil, ErrEgressDenied
	}
	c, err := n.dial(network, "udp", remote.AddrPort())
	if err != nil {
		return nil, err
	}
	udp, ok := c.(transport.UDPConn)
	if !ok {
		c.Close()
		return nil, ErrEgressUnverified
	}
	return &iceUDP{UDPConn: udp, set: n.set, connected: true}, nil
}

type iceTCP struct {
	transport.TCPConn
	set *candidateSet
}

func (c *iceTCP) Write(b []byte) (int, error) {
	if !c.set.current() {
		return 0, ErrEgressUnverified
	}
	return c.TCPConn.Write(b)
}
func (c *iceTCP) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c}, r)
}

func (s *candidateSet) listenUDP(port uint16, infra map[netip.AddrPort]bool, peers bool) (transport.UDPConn, error) {
	if !s.current() {
		return nil, ErrEgressUnverified
	}
	var conn *net.UDPConn
	var err error
	if s.egress != nil {
		conn, err = s.egress.ListenUDP(s.context(), port)
	} else {
		row := s.local[0]
		conn, err = listenBoundUDP(endpoint{IP: row.IP, Index: row.index}, port)
	}
	if err != nil {
		return nil, err
	}
	context.AfterFunc(s.context(), func() { conn.Close() })
	return &iceUDP{UDPConn: conn, set: s, infra: infra, peers: peers}, nil
}

// Embed only the transport interface. Embedding *net.UDPConn would expose
// WriteToUDPAddrPort and allow a packet to bypass the policy.
type iceUDP struct {
	transport.UDPConn
	set       *candidateSet
	infra     map[netip.AddrPort]bool
	peers     bool
	connected bool
	last      atomic.Pointer[netip.AddrPort]
}

func (c *iceUDP) authorize(addr *net.UDPAddr) error {
	if !c.set.current() {
		return ErrEgressUnverified
	}
	if addr == nil || addr.Zone != "" || addr.Port < 1 || addr.Port > 65535 {
		return ErrEgressDenied
	}
	target := netip.AddrPortFrom(addr.AddrPort().Addr().Unmap(), uint16(addr.Port))
	if c.infra[target] {
		return nil
	}
	if !c.peers || !c.set.peerIP(target.Addr()) {
		return ErrEgressDenied
	}
	// Cache only a single destination within this immutable NetworkGen.
	if last := c.last.Load(); last != nil && *last == target {
		return nil
	}
	if c.set.egress != nil {
		if err := c.set.egress.VerifyPeer(target.Addr()); err != nil {
			return err
		}
	}
	verified := target
	c.last.Store(&verified)
	return nil
}
func (c *iceUDP) Write(b []byte) (int, error) {
	if !c.connected {
		return 0, ErrEgressDenied
	}
	if !c.set.current() {
		return 0, ErrEgressUnverified
	}
	return c.UDPConn.Write(b)
}
func (c *iceUDP) WriteTo(b []byte, addr net.Addr) (int, error) {
	a, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, ErrEgressDenied
	}
	return c.WriteToUDP(b, a)
}
func (c *iceUDP) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if err := c.authorize(addr); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteToUDP(b, addr)
}
func (c *iceUDP) WriteMsgUDP([]byte, []byte, *net.UDPAddr) (int, int, error) {
	// Never accept ancillary data that could override the source/interface.
	return 0, 0, ErrEgressDenied
}
