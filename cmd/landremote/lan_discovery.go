package main

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

var (
	lanDiscoveryEnabled = !testing.Testing()
	openLANTransport    = openProfileLAN
	errLANPairDiscovery = errors.New("未在当前局域网发现匹配此配对码的设备。请确认两台设备在同一局域网，或手动填写对方的直连地址和端口。")
	lanCGNAT            = netip.MustParsePrefix("100.64.0.0/10")
)

func lanAddressFilter(p rendezvous.SignalProfile) func(netip.Addr) bool {
	f, err := profileFilter(p)
	return func(ip netip.Addr) bool {
		if err != nil {
			return false
		}
		if testing.Testing() && ip.IsLoopback() {
			return true
		}
		// Candidate CIDRs can authorize public ICE addresses. Discovery cannot.
		return (privateIP(ip) != "" || ip.Is6() && ip.IsPrivate() || lanCGNAT.Contains(ip)) && f.AllowsPeerAddress(ip)
	}
}

func openProfileLAN(p rendezvous.SignalProfile) (rendezvous.LANPacketTransport, error) {
	f, err := profileFilter(p)
	if err != nil {
		return nil, err
	}
	rows, err := adapterCandidates()
	if err != nil {
		return nil, err
	}
	local := make(map[netip.Addr]bool)
	for _, row := range rows {
		local[row.IP] = f.Evaluate(row.Candidate).Allow
	}
	allowed := lanAddressFilter(p)
	return rendezvous.OpenLANTransport(rendezvous.LANDiscoveryPort, func(ip netip.Addr) bool {
		ok, ours := local[ip]
		return (!ours || ok) && allowed(ip)
	})
}

func hasLANPeer(dir string) bool {
	peers, err := openPeerStore(dir).List()
	if err == nil {
		for _, p := range peers {
			if !p.IsRevoked() {
				return true
			}
		}
	}
	return false
}

func lanListenAddr(port int) string {
	host := ""
	if testing.Testing() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// Automatic listeners have no public forwarding role. Explicit manual
// listeners retain their existing cross-subnet / TLS behavior.
type lanListener struct {
	net.Listener
	allow func(netip.Addr) bool
}

func (l lanListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.allow(c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()) {
			return c, nil
		}
		c.Close()
	}
}

func companionFilter(p rendezvous.SignalProfile, rows []adapterCandidate) func(netip.Addr) bool {
	f, err := profileFilter(p)
	var prefixes []netip.Prefix
	if err == nil {
		for _, row := range rows {
			if row.IP.Is4() && !row.Loopback && !row.IP.IsLoopback() && row.prefix > 0 && row.prefix <= 32 && f.Evaluate(row.Candidate).Allow {
				prefixes = append(prefixes, netip.PrefixFrom(row.IP, row.prefix).Masked())
			}
		}
	}
	allowed := lanAddressFilter(p)
	return func(ip netip.Addr) bool {
		if !ip.Is4() || !allowed(ip) {
			return false
		}
		if testing.Testing() && ip.IsLoopback() {
			return true
		}
		for _, prefix := range prefixes {
			if !prefix.Contains(ip) {
				continue
			}
			// /31 point-to-point links and host routes have no reserved endpoints.
			if prefix.Bits() >= 31 {
				return true
			}
			addr := ip.As4()
			mask := ^uint32(0) >> prefix.Bits()
			host := binary.BigEndian.Uint32(addr[:]) & mask
			if host != 0 && host != mask {
				return true
			}
		}
		return false
	}
}

func listenLANCompanion(p rendezvous.SignalProfile) net.Listener {
	// adapterCandidates returns preferred unicast addresses on up adapters.
	var rows []adapterCandidate
	if !testing.Testing() {
		rows, _ = adapterCandidates() // fail closed without a matching prefix
	}
	for _, port := range []int{51270, 0} {
		if testing.Testing() && port != 0 {
			continue
		}
		if ln, err := net.Listen("tcp4", lanListenAddr(port)); err == nil {
			return lanListener{ln, companionFilter(p, rows)}
		}
	}
	return nil
}

type lanHint struct {
	addr    netip.AddrPort
	expires time.Time
}

func (c *directSignalClient) hasDirectPeer() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.conns) > 0
}

func (c *directSignalClient) hint(peer string) netip.AddrPort {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h := c.lanHints[peer]; time.Now().Before(h.expires) {
		return h.addr
	}
	delete(c.lanHints, peer)
	return netip.AddrPort{}
}

func (c *directSignalClient) UpdateLANHint(peer string, addr netip.AddrPort) {
	if addr.Port() == 0 || !lanAddressFilter(c.signalProfile(peer))(addr.Addr()) {
		return
	}
	rec, _, err := c.store.CheckAllowed(peer)
	if err != nil || rec.Role != rendezvous.RoleHost {
		return
	}
	c.mu.Lock()
	c.lanHints[peer] = lanHint{addr, time.Now().Add(90 * time.Second)}
	online := c.presence[peer].Online
	c.mu.Unlock()
	if !online {
		c.watchDirect(peer)
	}
}

func (c *directSignalClient) startLAN(port uint16) {
	s := rendezvous.NewLANDiscoveryService(c.id, c.store.List)
	p := c.signalProfile("")
	s.Port = port
	s.AllowAddr = lanAddressFilter(p)
	s.OnDiscovered = c.UpdateLANHint
	s.Online = c.PeerOnline
	c.lan = s
	c.rebind = make(chan struct{}, 1)
	c.workers.Go(func() {
		for c.ctx.Err() == nil {
			t, err := openLANTransport(p)
			if err != nil {
				select {
				case <-c.ctx.Done():
					return
				case <-c.rebind:
				case <-time.After(20 * time.Second):
				}
				continue
			}
			ctx, cancel := context.WithCancel(c.ctx)
			done := make(chan struct{})
			go func() { defer close(done); _ = s.Run(ctx, t) }()
			select {
			case <-ctx.Done():
			case <-c.rebind:
			case <-done:
			}
			cancel()
			t.Close()
			<-done
		}
	})
}

func advertisePair(ctx context.Context, dir string, addr net.Addr, code string) {
	cfg, err := loadEffectiveProfiles(dir)
	if err != nil {
		return
	}
	t, err := openLANTransport(peerProfile(cfg, ""))
	if err != nil {
		return
	}
	defer t.Close()
	_ = rendezvous.AdvertiseDirectPairLAN(ctx, t, code, addr.(*net.TCPAddr).Port)
}

func discoverPair(ctx context.Context, dir, code string) (string, error) {
	if !lanDiscoveryEnabled {
		return "", errLANPairDiscovery
	}
	cfg, err := loadEffectiveProfiles(dir)
	if err != nil {
		return "", errLANPairDiscovery
	}
	p := peerProfile(cfg, "")
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	t, err := openLANTransport(p)
	if err != nil {
		return "", errLANPairDiscovery
	}
	defer t.Close()
	addr, err := rendezvous.DiscoverDirectPairLAN(ctx, t, code, lanAddressFilter(p))
	if err != nil {
		return "", errLANPairDiscovery
	}
	return addr.String(), nil
}
