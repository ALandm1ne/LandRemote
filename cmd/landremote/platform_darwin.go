package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"landremote/internal/peerstate"
	rv "landremote/internal/rendezvous"
)

// Only physical IPv4 LAN interfaces are eligible for viewer sessions.
func sampleAdapters(s *AdapterSnapshot) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "/usr/sbin/networksetup", "-listallhardwareports").Output()
	if err != nil {
		return err
	}
	ports := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if name, ok := strings.CutPrefix(line, "Device: "); ok && strings.HasPrefix(name, "en") {
			ports[name] = true
		}
	}
	nics, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, nic := range nics {
		addrs, _ := nic.Addrs()
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			ip := prefix.Addr()
			s.AllLocalIPs[ip] = true
			if !ports[nic.Name] || nic.Flags&net.FlagUp == 0 || nic.Flags&(net.FlagPointToPoint|net.FlagLoopback) != 0 || !privateIPv4(ip) {
				continue
			}
			row := adapterSource{GUID: nic.Name, Interface: nic.Name, LUID: uint64(nic.Index), IfIndex: uint32(nic.Index), IP: ip, PrefixLen: prefix.Bits(), Physical: true}
			classifySource(&row)
			if row.Physical {
				s.Sources = append(s.Sources, row)
			}
		}
	}
	return nil
}
func networkRouteKeys() ([]string, error) { return nil, ErrEgressUnverified }
func adapterCandidates() ([]adapterCandidate, error) {
	s, err := networkInventory()
	if err != nil {
		return nil, err
	}
	var rows []adapterCandidate
	for _, a := range s.Sources {
		rows = append(rows, adapterCandidate{rv.Candidate{Interface: a.Interface, Physical: true, IP: a.IP}, int(a.IfIndex), a.PrefixLen})
	}
	return rows, nil
}
func physical(ctx context.Context) ([]endpoint, error) {
	rows, err := adapterCandidates()
	var eps []endpoint
	for _, a := range rows {
		eps = append(eps, endpoint{Interface: a.Interface, IP: a.IP, PrefixLen: a.prefix, Index: a.index})
	}
	return eps, err
}
func choose(rows []endpoint, want netip.Addr) (endpoint, error) {
	for _, ep := range rows {
		if ep.IP == want {
			return ep, nil
		}
	}
	return endpoint{}, ErrEgressDenied
}
func verifyDestinationRoute(b EgressBinding, ip netip.Addr) error {
	// Discovery stays on-link. A signed V1 media peer can be reached via
	// a private LAN router only if macOS selects the approved source below.
	routedMedia := privateIPv4(ip) && b.AllowsPeer(ip) && b.proof.v1Media
	if !ip.Is4() || !routedMedia && !netip.PrefixFrom(b.Source, b.PrefixLen).Contains(ip) {
		return ErrEgressDenied
	}
	return verifyMacSource(b, ip)
}

func verifyMacSource(b EgressBinding, ip netip.Addr) error {
	c, e := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, rv.LANDiscoveryPort)))
	if e != nil {
		return e
	}
	defer c.Close()
	if c.LocalAddr().(*net.UDPAddr).AddrPort().Addr() != b.Source {
		return ErrEgressUnverified
	}
	return nil
}

// Only the configured WSS authority can be off-link. As in pair-helper,
// resolve it once with the system resolver, then verify the kernel route
// before and after connecting a numeric socket bound to a physical NIC.
// Discovery and media continue to use verifyDestinationRoute above.
type macAssistDialPolicy string

func (p macAssistDialPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, rawPort, err := net.SplitHostPort(address)
	port, parseErr := strconv.ParseUint(rawPort, 10, 16)
	if network != "tcp" || address != string(p) || err != nil || parseErr != nil || port == 0 || !rv.ValidEndpointHost(host) {
		return nil, ErrEgressDenied
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	s, err := networkInventory()
	if err != nil {
		return nil, err
	}
	bindings, err := (profileDialPolicy{}).bindings(s, netip.Addr{}, netip.Addr{})
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		dst := netip.AddrPortFrom(ip, uint16(port))
		for _, b := range bindings {
			if !ip.Is4() || !b.Physical || !b.AllowsPeer(ip) || verifyMacSource(b, ip) != nil {
				continue
			}
			dialer := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(b.address(0)), Control: b.control}
			conn, err := dialer.DialContext(ctx, "tcp4", dst.String())
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			if !b.connectedOK(conn.LocalAddr(), conn.RemoteAddr(), dst) || verifyMacSource(b, ip) != nil || ctx.Err() != nil {
				conn.Close()
				return nil, ErrEgressUnverified
			}
			return &egressConn{conn, b}, nil
		}
	}
	return nil, ErrEgressUnverified
}

func bindEgress(raw syscall.RawConn, b EgressBinding) error {
	var e error
	if err := raw.Control(func(fd uintptr) {
		e = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_BOUND_IF, int(b.IfIndex))
	}); err != nil {
		return err
	}
	return e
}
func testLoopback(netip.Addr) bool { return false }
func listenBoundUDP(ep endpoint, port uint16) (*net.UDPConn, error) {
	b, err := resolveLegacyEgress(ep)
	if err != nil {
		return nil, err
	}
	return b.ListenUDP(context.Background(), port)
}
func listenLAN(ep endpoint) (*net.UDPConn, error) { return listenBoundUDP(ep, 0) }
func dialLAN(ctx context.Context, ep endpoint, dst netip.AddrPort) (net.Conn, error) {
	b, err := resolveLegacyEgress(ep)
	if err != nil {
		return nil, err
	}
	return b.DialContext(ctx, "tcp", dst.String())
}

// The Darwin main only opens an inherited viewer stream. No GUI pipe server,
// legacy Windows CLI, PowerShell, or desktop hosting is offered.
var errQtIdentity = errors.New("Windows desktop bridge unavailable")

type qtViewerIdentity struct{}

func (*qtViewerIdentity) live() bool                                     { return false }
func (*qtViewerIdentity) close()                                         {}
func (*qtViewerIdentity) verifyClient(net.Conn) bool                     { return false }
func pinQtParent() (*qtViewerIdentity, error)                            { return nil, errQtIdentity }
func qtViewerLogonSID() (string, error)                                  { return "", errQtIdentity }
func listenViewer(string, string) (net.Listener, error)                  { return nil, errQtIdentity }
func interactiveView(context.Context, uint32) error                      { return errQtIdentity }
func bridge(context.Context, videoEndpoints, io.Reader, io.Writer) error { return errQtIdentity }
func psArgs(string) []string                                             { return nil }

const viewerWait = 2 * time.Minute

// Serialise local goroutines as well as the independent pairing helper.
func lockStore(path string) (func(), error) {
	otherPolicyWrite.Lock()
	if filepath.Base(path) != "paired-peers.json" {
		return otherPolicyWrite.Unlock, nil
	}
	unlock, err := peerstate.LockControllerDir(filepath.Dir(path))
	if err != nil {
		otherPolicyWrite.Unlock()
		return nil, err
	}
	return func() { unlock(); otherPolicyWrite.Unlock() }, nil
}
