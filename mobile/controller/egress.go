package controller

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"testing"

	"landremote/internal/rendezvous"
)

type mobileDialPolicy struct {
	networkPolicy
	allowPublic bool
	directPair  bool
}

var _ rendezvous.DialPolicy = mobileDialPolicy{}

func (p mobileDialPolicy) allows(ip netip.Addr, filter *rendezvous.CandidateFilter, literal bool) bool {
	if ip.Is4In6() || ip.Zone() != "" {
		return false
	}
	if p.loopback() {
		return literal && ip.Is4() && ip.IsLoopback() && p.authority.native == nil
	}
	if !rendezvous.ValidExternalAddress(ip) {
		// Only the numeric direct-pair fixture can run without a local profile.
		return literal && p.directPair && testing.Testing() && p.profile.ID == "" && p.authority.native == nil && ip.IsLoopback()
	}
	return p.allowPublic || ip.IsPrivate() && filter.AllowsPeerAddress(ip)
}

func (p mobileDialPolicy) DialContext(parent context.Context, network, address string) (net.Conn, error) {
	if (network != "tcp" && network != "tcp4" && network != "tcp6") || !rendezvous.ValidDirectPairAddr(address) {
		return nil, rendezvous.ErrEgressDenied
	}
	if p.authority == nil || p.authority.ctx.Err() != nil {
		return nil, rendezvous.ErrEgressUnverified
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(p.authority.ctx, cancel)
	defer stop()
	filter, err := p.filter()
	if err != nil {
		return nil, rendezvous.ErrEgressDenied
	}
	host, port, _ := net.SplitHostPort(address)
	number, _ := strconv.ParseUint(port, 10, 16)
	ip, err := netip.ParseAddr(host)
	literal := err == nil
	targets := []netip.Addr{ip}
	if !literal {
		targets, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, rendezvous.ErrEgressUnverified
		}
		// Some resolvers represent A records as IPv4-mapped addresses.
		for i := range targets {
			targets[i] = targets[i].Unmap()
		}
	}
	// Fail the entire resolution before opening any socket on mixed answers.
	for _, target := range targets {
		if !p.allows(target, filter, literal) {
			return nil, rendezvous.ErrEgressDenied
		}
	}
	last := rendezvous.ErrEgressUnverified
	for _, target := range targets {
		if network == "tcp4" && !target.Is4() || network == "tcp6" && !target.Is6() {
			continue
		}
		local := target
		if !target.IsLoopback() {
			source, err := p.source(ctx, filter, target.BitLen(), p.allowPublic)
			if err != nil {
				continue
			}
			local = source.IP
		}
		if p.authority.ctx.Err() != nil {
			return nil, rendezvous.ErrEgressUnverified
		}
		remote := netip.AddrPortFrom(target, uint16(number))
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: local.AsSlice()}}
		conn, err := d.DialContext(ctx, network, remote.String())
		if err != nil {
			if p.authority.ctx.Err() != nil {
				return nil, rendezvous.ErrEgressUnverified
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			continue
		}
		return p.verify(conn, local, remote, filter, literal)
	}
	return nil, last
}

// Keep revocation effective after verification, including during TLS,
// pairing I/O and automatic WSS retries. Close unregisters the callback.
type approvedConn struct {
	net.Conn
	stop func() bool
}

func (c *approvedConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (p mobileDialPolicy) verify(conn net.Conn, local netip.Addr, target netip.AddrPort, filter *rendezvous.CandidateFilter, literal bool) (net.Conn, error) {
	src, ok1 := conn.LocalAddr().(*net.TCPAddr)
	dst, ok2 := conn.RemoteAddr().(*net.TCPAddr)
	if !ok1 || !ok2 || src == nil || dst == nil || src.AddrPort().Addr().Unmap() != local {
		_ = conn.Close()
		return nil, rendezvous.ErrEgressUnverified
	}
	remote := dst.AddrPort().Addr().Unmap()
	if remote != target.Addr() || dst.Port != int(target.Port()) || !p.allows(remote, filter, literal) {
		_ = conn.Close()
		return nil, rendezvous.ErrEgressDenied
	}
	if p.authority.ctx.Err() != nil {
		_ = conn.Close()
		return nil, rendezvous.ErrEgressUnverified
	}
	return &approvedConn{conn, context.AfterFunc(p.authority.ctx, func() { _ = conn.Close() })}, nil
}
