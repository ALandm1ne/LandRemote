package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"landremote/internal/rendezvous"
)

var (
	ErrEgressDenied     = rendezvous.ErrEgressDenied
	ErrEgressUnverified = rendezvous.ErrEgressUnverified
	meshV4              = netip.MustParsePrefix("100.64.0.0/10")
	meshV6              = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// All fields are fixed for the lifetime of the attempt. The exported network
// metadata alone cannot authorize traffic without the sampled policy.
type EgressBinding struct {
	GUID, Interface    string
	LUID, NetworkGen   uint64
	IfIndex            uint32
	Source             netip.Addr
	PrefixLen          int
	Physical, ProxyTUN bool

	proof *egressProof
}

type egressProof struct {
	// Pin the sampled tuple independently of the metadata handed to Pion.
	// Copying a binding and replacing an index or generation cannot renew it.
	guid         string
	luid, gen    uint64
	index        uint32
	source       netip.Addr
	remote, deny []netip.Prefix
	self         map[netip.Addr]bool
	dns          []netip.Addr
	// Optional approved source of the other family on the same adapter.
	// Only DNS transport uses it. TCP still requires this proof's source.
	dnsVia  *EgressBinding
	mesh    bool
	v1Media bool // Darwin keeps discovery and other routes on-link.
}

func (b EgressBinding) Current() bool {
	p := b.proof
	return p != nil && p.gen == networkGeneration() && p.gen == b.NetworkGen &&
		p.source == b.Source && p.luid == b.LUID && p.index == b.IfIndex && p.guid == b.GUID
}

func (b EgressBinding) ExcludeLocalIPs(ips ...netip.Addr) EgressBinding {
	if b.proof != nil && len(ips) > 0 {
		p := *b.proof
		p.self = maps.Clone(p.self)
		for _, ip := range ips {
			p.self[ip.Unmap()] = true
		}
		b.proof = &p
	}
	return b
}

func resolveEgress(policy rendezvous.EgressPolicyV2) (EgressBinding, error) {
	return resolveTargetEgress(policy, "")
}

func resolveTargetEgress(policy rendezvous.EgressPolicyV2, host string) (EgressBinding, error) {
	s, err := networkInventory()
	if err != nil {
		return EgressBinding{}, err
	}
	remote, _ := netip.ParseAddr(host)
	return s.selectEgress(policy, "", netip.Addr{}, remote.Unmap())
}

func resolveListenerEgress(policy rendezvous.EgressPolicyV2, l rendezvous.ListenerV2) (EgressBinding, error) {
	var want netip.Addr
	if !l.Enabled {
		return EgressBinding{}, ErrEgressDenied
	}
	if l.Bind == "adapter" {
		if l.AdapterGUID == "" {
			return EgressBinding{}, ErrEgressDenied
		}
	} else {
		ip, err := netip.ParseAddr(l.Bind)
		if err != nil || !ip.IsGlobalUnicast() || ip.Is4In6() || ip.Zone() != "" {
			return EgressBinding{}, ErrEgressDenied
		}
		want = ip
	}
	s, err := networkInventory()
	if err != nil {
		return EgressBinding{}, err
	}
	return s.selectEgress(policy, l.AdapterGUID, want, netip.Addr{})
}

func privateLANs() []string {
	return []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}
}

func resolveLegacyEgress(ep endpoint) (EgressBinding, error) {
	s, err := networkInventory()
	if err != nil {
		return EgressBinding{}, err
	}
	return s.legacyEgress(ep)
}

// Pin the physical source to its sampled subnet. The peer may be on
// another routed private LAN, subject to the same interface route check.
func (s AdapterSnapshot) legacyEgress(ep endpoint) (EgressBinding, error) {
	if !privateIPv4(ep.IP) || ep.Index <= 0 {
		return EgressBinding{}, ErrEgressDenied
	}
	for _, a := range s.Sources {
		if a.IP == ep.IP && int(a.IfIndex) == ep.Index && a.Physical && a.PrefixLen > 0 && a.PrefixLen <= 32 {
			subnet := netip.PrefixFrom(a.IP, a.PrefixLen).Masked().String()
			return s.selectEgress(rendezvous.EgressPolicyV2{
				Class: rendezvous.EgressPhysical, InterfaceIDs: []string{a.GUID},
				LocalCIDRs: []string{subnet}, RemoteCIDRs: privateLANs(),
			}, a.GUID, a.IP, netip.Addr{})
		}
	}
	return EgressBinding{}, ErrEgressUnverified
}

// Keep only the media permissions associated with this V1 selection. The
// adapter GUID must come from fresh inventory immediately before binding.
func profileMediaPolicy(p rendezvous.SignalProfile, row adapterCandidate, lanOnly bool) *rendezvous.EgressPolicyV2 {
	policy := &rendezvous.EgressPolicyV2{
		Class:      rendezvous.EgressPhysical,
		LocalCIDRs: []string{netip.PrefixFrom(row.IP, row.IP.BitLen()).String()},
	}
	if !row.Physical {
		policy.Class = rendezvous.EgressCustomVirtual
		if p.Mode == rendezvous.ModeVirtualMesh {
			policy.Class = rendezvous.EgressMesh
		}
		policy.AllowProxyTUN = p.AllowProxyTUN && len(p.AllowedInterfaces)+len(p.AllowedCIDRs) > 0
	}
	switch {
	case len(p.AllowedCIDRs) > 0:
		policy.RemoteCIDRs = slices.Clone(p.AllowedCIDRs)
	case lanOnly:
		policy.RemoteCIDRs = privateLANs()
		if row.IP.Is6() {
			policy.RemoteCIDRs = append(policy.RemoteCIDRs, "fc00::/7")
		}
	default:
		policy.RemoteCIDRs = []string{"0.0.0.0/0", "::/0"}
	}
	return policy
}

func (s AdapterSnapshot) profileMediaEgress(ep endpoint, set *candidateSet) (EgressBinding, error) {
	for _, a := range s.Sources {
		if a.IP != ep.IP || int(a.IfIndex) != ep.Index || a.Interface != ep.Interface {
			continue
		}
		c := rendezvous.Candidate{Interface: a.Interface, Description: a.Description, IP: a.IP, Physical: a.Physical}
		if !set.filter.Evaluate(c).Allow {
			return EgressBinding{}, ErrEgressDenied
		}
		policy := *set.v1Media
		policy.InterfaceIDs = []string{a.GUID}
		return s.selectEgress(policy, a.GUID, a.IP, netip.Addr{})
	}
	return EgressBinding{}, ErrEgressUnverified
}

func egressPrefixes(raw []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(raw))
	for _, text := range raw {
		p, err := netip.ParsePrefix(text)
		if err != nil || p.Addr().Is4In6() || p != p.Masked() {
			return nil, ErrEgressDenied
		}
		out = append(out, p)
	}
	return out, nil
}

func includesIP(prefixes []netip.Prefix, ip netip.Addr) bool {
	return slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func sameAdapterID(a, b string) bool {
	return a != "" && strings.EqualFold(strings.Trim(a, "{}"), strings.Trim(b, "{}"))
}

func (a adapterSource) matchesPolicy(p rendezvous.EgressPolicyV2) bool {
	if a.LUID == 0 || a.IfIndex == 0 || a.GUID == "" || a.Interface == "" ||
		a.PrefixLen < 0 || a.PrefixLen > a.IP.BitLen() {
		return false
	}
	// Proxy use requires a dedicated, explicitly selected adapter. It may
	// never become a backup when another approved adapter disappears.
	if a.ProxyTUN && (!p.AllowProxyTUN || len(p.InterfaceIDs) != 1) {
		return false
	}
	switch p.Class {
	case rendezvous.EgressPhysical:
		if !a.Physical || a.ProxyTUN {
			return false
		}
	case rendezvous.EgressMesh, rendezvous.EgressCustomVirtual:
		if a.Physical {
			return false
		}
	default:
		return false
	}
	return len(p.InterfaceGlobs) == 0 || slices.ContainsFunc(p.InterfaceGlobs, func(glob string) bool {
		ok, _ := path.Match(strings.ToLower(glob), strings.ToLower(a.Interface))
		return ok
	})
}

func (p *egressProof) safeIP(ip netip.Addr) bool {
	return rendezvous.ValidExternalAddress(ip) && !ip.Is4In6() && !includesIP(p.deny, ip) &&
		(p.mesh || !meshV4.Contains(ip) && !meshV6.Contains(ip))
}

func (s AdapterSnapshot) selectEgress(policy rendezvous.EgressPolicyV2, guid string, want, remote netip.Addr) (EgressBinding, error) {
	if s.NetworkGen != networkGeneration() || len(s.AllLocalIPs) == 0 {
		return EgressBinding{}, ErrEgressUnverified
	}
	local, err := egressPrefixes(policy.LocalCIDRs)
	if err != nil || len(local) == 0 || len(policy.InterfaceIDs) == 0 {
		return EgressBinding{}, ErrEgressDenied
	}
	peers, err := egressPrefixes(policy.RemoteCIDRs)
	if err != nil || len(peers) == 0 {
		return EgressBinding{}, ErrEgressDenied
	}
	deny, err := egressPrefixes(policy.DenyCIDRs)
	if err != nil {
		return EgressBinding{}, err
	}
	proof := &egressProof{remote: peers, deny: deny, self: maps.Clone(s.AllLocalIPs), mesh: policy.Class == rendezvous.EgressMesh}
	for _, id := range policy.InterfaceIDs {
		if guid != "" && !sameAdapterID(id, guid) {
			continue
		}
		for _, a := range s.Sources {
			if !sameAdapterID(a.GUID, id) || !a.matchesPolicy(policy) || want.IsValid() && a.IP != want ||
				!proof.self[a.IP] || !proof.safeIP(a.IP) || !includesIP(local, a.IP) ||
				!slices.ContainsFunc(peers, func(p netip.Prefix) bool { return p.Addr().BitLen() == a.IP.BitLen() }) {
				continue
			}
			proof.guid, proof.luid, proof.index, proof.source, proof.gen = a.GUID, a.LUID, a.IfIndex, a.IP, s.NetworkGen
			b := EgressBinding{
				GUID: a.GUID, Interface: a.Interface, IfIndex: a.IfIndex, LUID: a.LUID,
				Source: a.IP, PrefixLen: a.PrefixLen, Physical: a.Physical, ProxyTUN: a.ProxyTUN,
				NetworkGen: s.NetworkGen, proof: proof,
			}
			if remote.IsValid() && !b.AllowsPeer(remote) {
				continue
			}
			proof.dns = slices.Clone(a.DNS)
			return b, nil
		}
	}
	return EgressBinding{}, ErrEgressDenied
}

func (b EgressBinding) allowsIP(ip netip.Addr) bool {
	return b.Current() && b.Source.BitLen() == ip.BitLen() && b.proof.safeIP(ip) && !b.proof.self[ip]
}

// AllowsPeer is the pure address check used by the Pion filtering callback.
func (b EgressBinding) AllowsPeer(ip netip.Addr) bool {
	return b.allowsIP(ip) && includesIP(b.proof.remote, ip)
}

func (b EgressBinding) VerifyPeer(ip netip.Addr) error {
	return b.verify(ip, false)
}

// Infrastructure callers independently check the configured server authority
// and port. An approved STUN/TURN or DNS server does not authorize a peer IP.
func (b EgressBinding) VerifyInfrastructure(ip netip.Addr) error {
	return b.verify(ip, true)
}

func (b EgressBinding) verify(ip netip.Addr, infrastructure bool) error {
	if !b.Current() {
		return ErrEgressUnverified
	}
	if !b.allowsIP(ip) || !infrastructure && !includesIP(b.proof.remote, ip) {
		return ErrEgressDenied
	}
	if err := verifyDestinationRoute(b, ip); err != nil {
		return err
	}
	if !b.Current() {
		return ErrEgressUnverified
	}
	return nil
}

func (b EgressBinding) control(_, _ string, raw syscall.RawConn) error {
	if !b.Current() || bindEgress(raw, b) != nil || !b.Current() {
		return ErrEgressUnverified
	}
	return nil
}

func (b EgressBinding) address(port uint16) netip.AddrPort {
	return netip.AddrPortFrom(b.Source, port)
}

func (b EgressBinding) family(network string) string {
	if b.Source.Is6() {
		return network + "6"
	}
	return network + "4"
}

func (b EgressBinding) localOK(addr net.Addr) bool {
	a, ok := addr.(interface{ AddrPort() netip.AddrPort })
	return ok && b.Current() && a.AddrPort().Addr().Unmap() == b.Source && a.AddrPort().Port() != 0
}

func (b EgressBinding) connectedOK(local, remote net.Addr, target netip.AddrPort) bool {
	dst, ok := remote.(interface{ AddrPort() netip.AddrPort })
	if !ok || !b.localOK(local) {
		return false
	}
	actual := dst.AddrPort()
	return actual.Addr().Unmap() == target.Addr() && actual.Port() == target.Port()
}

func (b EgressBinding) DialInfrastructure(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error) {
	return b.dialNumeric(ctx, network, addr, true)
}

func (b EgressBinding) dialNumeric(ctx context.Context, network string, addr netip.AddrPort, infrastructure bool) (net.Conn, error) {
	if addr.Port() == 0 {
		return nil, ErrEgressDenied
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.verify(addr.Addr(), infrastructure); err != nil {
		return nil, err
	}
	dialer := net.Dialer{
		ControlContext: func(ctx context.Context, network, address string, raw syscall.RawConn) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return b.control(network, address, raw)
		},
	}
	switch network {
	case "tcp", b.family("tcp"):
		dialer.LocalAddr = net.TCPAddrFromAddrPort(b.address(0))
		network = b.family("tcp")
	case "udp", b.family("udp"):
		dialer.LocalAddr = net.UDPAddrFromAddrPort(b.address(0))
		network = b.family("udp")
	default:
		return nil, ErrEgressDenied
	}
	conn, err := dialer.DialContext(ctx, network, addr.String())
	if err != nil {
		return nil, err
	}
	if !b.connectedOK(conn.LocalAddr(), conn.RemoteAddr(), addr) || ctx.Err() != nil {
		conn.Close()
		return nil, ErrEgressUnverified
	}
	return conn, nil
}

func (b EgressBinding) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != b.family("tcp") && network != "udp" && network != b.family("udp") {
		return nil, ErrEgressDenied
	}
	host, rawPort, err := net.SplitHostPort(address)
	port, parseErr := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || parseErr != nil || port == 0 {
		return nil, ErrEgressDenied
	}
	ips, err := b.resolve(ctx, host, false)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		var conn net.Conn
		conn, err = b.dialNumeric(ctx, network, netip.AddrPortFrom(ip, uint16(port)), false)
		if err == nil {
			return &egressConn{conn, b}, nil
		}
		if errors.Is(err, ErrEgressDenied) || errors.Is(err, ErrEgressUnverified) || ctx.Err() != nil {
			break
		}
	}
	return nil, err
}

// Network notification invalidates permission synchronously. A signaling
// connection may still be waiting for asynchronous close in the coordinator.
type egressConn struct {
	net.Conn
	binding EgressBinding
}

func (c *egressConn) Write(p []byte) (int, error) {
	if !c.binding.Current() {
		return 0, ErrEgressUnverified
	}
	return c.Conn.Write(p)
}

func (c *egressConn) Read(p []byte) (int, error) {
	if !c.binding.Current() {
		return 0, ErrEgressUnverified
	}
	n, err := c.Conn.Read(p)
	if !c.binding.Current() {
		return 0, ErrEgressUnverified
	}
	return n, err
}

func (c *egressConn) CloseWrite() error {
	if tcp, ok := c.Conn.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
	return c.Conn.Close()
}

func (b EgressBinding) ListenUDP(ctx context.Context, port uint16) (*net.UDPConn, error) {
	if !b.Current() {
		return nil, ErrEgressUnverified
	}
	lc := net.ListenConfig{Control: b.control}
	conn, err := lc.ListenPacket(ctx, b.family("udp"), b.address(port).String())
	if err != nil {
		return nil, err
	}
	udp, ok := conn.(*net.UDPConn)
	if !ok || !b.localOK(conn.LocalAddr()) || ctx.Err() != nil {
		conn.Close()
		return nil, ErrEgressUnverified
	}
	configureUDPBuffers(udp)
	return udp, nil
}

type egressListener struct {
	net.Listener
	binding EgressBinding
}

// Pairing takes a concrete local address independently of listener profiles.
// Reject wildcards, aliases and mismatched families before opening a socket.
func (b EgressBinding) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	local, err := netip.ParseAddrPort(address)
	if err != nil || local.Addr() != b.Source || network != "tcp" && network != b.family("tcp") {
		return nil, ErrEgressDenied
	}
	return b.ListenTCP(ctx, local.Port())
}

func (b EgressBinding) ListenTCP(ctx context.Context, port uint16) (net.Listener, error) {
	if !b.Current() {
		return nil, ErrEgressUnverified
	}
	lc := net.ListenConfig{Control: b.control}
	ln, err := lc.Listen(ctx, b.family("tcp"), b.address(port).String())
	if err != nil {
		return nil, err
	}
	if !b.localOK(ln.Addr()) || ctx.Err() != nil {
		ln.Close()
		return nil, ErrEgressUnverified
	}
	return &egressListener{ln, b}, nil
}

func (l *egressListener) Accept() (net.Conn, error) {
	for l.binding.Current() {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		peer, ok := c.RemoteAddr().(*net.TCPAddr)
		if ok && l.binding.localOK(c.LocalAddr()) && l.binding.VerifyPeer(peer.AddrPort().Addr().Unmap()) == nil {
			return &egressConn{c, l.binding}, nil
		}
		c.Close()
	}
	return nil, ErrEgressUnverified
}

func (b EgressBinding) ResolveInfrastructure(ctx context.Context, host string) ([]netip.Addr, error) {
	return b.resolve(ctx, host, true)
}

func (b EgressBinding) resolve(ctx context.Context, host string, infrastructure bool) ([]netip.Addr, error) {
	if !b.Current() {
		return nil, ErrEgressUnverified
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !rendezvous.ValidEndpointHost(host) {
		return nil, ErrEgressDenied
	}
	var ips []netip.Addr
	if literal, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{literal.Unmap()}
	} else {
		name := strings.ToLower(strings.TrimSuffix(host, "."))
		if name == "localhost" || strings.HasSuffix(name, ".localhost") {
			return nil, ErrEgressDenied
		}
		ips, err = b.lookupDNS(ctx, name)
		if err != nil {
			return nil, err
		}
	}
	valid := ips[:0]
	for _, ip := range ips {
		ip = ip.Unmap()
		if b.allowsIP(ip) && (infrastructure || b.AllowsPeer(ip)) && !slices.Contains(valid, ip) {
			valid = append(valid, ip)
		}
	}
	if !b.Current() {
		return nil, ErrEgressUnverified
	}
	if len(valid) == 0 {
		return nil, ErrEgressDenied
	}
	return valid, nil
}

// A platform resolver can consult other adapters, search domains or a local
// proxy. Issue a single absolute A/AAAA question for this binding's family on
// a connected, verified socket to the approved adapter's own numeric resolver.
func (b EgressBinding) lookupDNS(ctx context.Context, host string) ([]netip.Addr, error) {
	name, err := dnsmessage.NewName(host + ".")
	if err != nil {
		return nil, ErrEgressDenied
	}
	var id [2]byte
	rand.Read(id[:])
	q := dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	if b.Source.Is6() {
		q.Type = dnsmessage.TypeAAAA
	}
	query := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true},
		Questions: []dnsmessage.Question{q},
	}
	wire, err := query.Pack()
	if err != nil {
		return nil, ErrEgressDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resolver := b
	if via := b.proof.dnsVia; via != nil {
		if !via.Current() || via.LUID != b.LUID || via.GUID != b.GUID {
			return nil, ErrEgressUnverified
		}
		resolver = *via
	}
	for _, server := range b.proof.dns {
		if !resolver.allowsIP(server) {
			continue
		}
		dst := netip.AddrPortFrom(server, 53)
		reply, err := resolver.queryDNS(ctx, "udp", dst, wire)
		if err != nil {
			return nil, err
		}
		if reply.Truncated && reply.ID == query.ID {
			reply, err = resolver.queryDNS(ctx, "tcp", dst, wire)
			if err != nil {
				return nil, err
			}
		}
		return dnsAnswers(query, reply)
	}
	return nil, ErrEgressUnverified
}

func (b EgressBinding) queryDNS(ctx context.Context, network string, dst netip.AddrPort, wire []byte) (dnsmessage.Message, error) {
	var reply dnsmessage.Message
	c, err := b.DialInfrastructure(ctx, network, dst)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok || c.SetDeadline(deadline) != nil || !b.Current() {
		return reply, ErrEgressUnverified
	}
	if network == "tcp" {
		wire = append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...)
	}
	if n, err := c.Write(wire); err != nil || n != len(wire) {
		return reply, ErrEgressUnverified
	}
	var data []byte
	if network == "tcp" {
		var size [2]byte
		if _, err = io.ReadFull(c, size[:]); err != nil {
			return reply, ErrEgressUnverified
		}
		data = make([]byte, binary.BigEndian.Uint16(size[:]))
		_, err = io.ReadFull(c, data)
	} else {
		data = make([]byte, 4096)
		var n int
		n, err = c.Read(data)
		data = data[:n]
	}
	if err != nil || reply.Unpack(data) != nil || !b.Current() {
		return dnsmessage.Message{}, ErrEgressUnverified
	}
	return reply, nil
}

// Follow only aliases in the matching question's answer chain. Additional
// records and unrelated answer names confer no destination authority.
func dnsAnswers(query, reply dnsmessage.Message) ([]netip.Addr, error) {
	if len(query.Questions) != 1 {
		return nil, ErrEgressUnverified
	}
	q := query.Questions[0]
	if reply.ID != query.ID || !reply.Response || reply.Truncated || reply.OpCode != 0 ||
		reply.RCode != dnsmessage.RCodeSuccess || len(reply.Questions) != 1 || reply.Questions[0] != q {
		return nil, ErrEgressUnverified
	}
	name := strings.ToLower(q.Name.String())
	for range 16 {
		var alias string
		var ips []netip.Addr
		for _, answer := range reply.Answers {
			if answer.Header.Class != q.Class || !strings.EqualFold(name, answer.Header.Name.String()) {
				continue
			}
			switch body := answer.Body.(type) {
			case *dnsmessage.CNAMEResource:
				if alias != "" {
					return nil, ErrEgressUnverified
				}
				alias = body.CNAME.String()
			case *dnsmessage.AResource:
				if q.Type == dnsmessage.TypeA {
					ips = append(ips, netip.AddrFrom4(body.A))
				}
			case *dnsmessage.AAAAResource:
				if q.Type == dnsmessage.TypeAAAA {
					ips = append(ips, netip.AddrFrom16(body.AAAA))
				}
			}
		}
		if alias == "" && len(ips) > 0 {
			return ips, nil
		}
		if alias == "" || len(ips) != 0 {
			break
		}
		name = alias
	}
	return nil, ErrEgressUnverified
}
