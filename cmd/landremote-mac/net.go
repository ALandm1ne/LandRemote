//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	rv "landremote/internal/rendezvous"
)

type link struct {
	index int
	name  string
	local netip.Prefix // keep the address, not just the network
}

func (l link) neighbor(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsPrivate() || !l.local.Contains(ip) || ip == l.local.Addr() || !(rv.CandidateFilter{}).AllowsPeerAddress(ip) {
		return false
	}
	if l.local.Bits() >= 31 {
		return true
	}
	network := l.local.Masked().Addr()
	last := network.As4()
	for i := l.local.Bits(); i < 32; i++ {
		last[i/8] |= 1 << (7 - i%8)
	}
	return ip != network && ip != netip.AddrFrom4(last)
}

func inventory(ctx context.Context) ([]link, error) {
	hardware, err := hardwarePorts(ctx)
	if err != nil {
		return nil, rv.ErrEgressUnverified
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, rv.ErrEgressUnverified
	}
	var links []link
	for _, nic := range interfaces {
		if !hardware[nic.Name] || nic.Flags&net.FlagUp == 0 || nic.Flags&(net.FlagPointToPoint|net.FlagLoopback) != 0 {
			continue
		}
		addresses, _ := nic.Addrs()
		for _, a := range addresses {
			p, e := netip.ParsePrefix(a.String())
			if e != nil {
				continue
			}
			candidate := rv.Candidate{Physical: true, Interface: nic.Name, IP: p.Addr()}
			if (rv.CandidateFilter{}).Evaluate(candidate).Allow {
				links = append(links, link{nic.Index, nic.Name, p})
			}
		}
	}
	if len(links) == 0 {
		return nil, rv.ErrEgressDenied
	}
	return links, nil
}

// Ask the kernel which local address would be used, without sending a packet.
func routeTo(ip netip.Addr, links []link) (link, error) {
	if !(rv.CandidateFilter{}).AllowsPeerAddress(ip) {
		return link{}, rv.ErrEgressDenied
	}
	for _, l := range links {
		if l.local.Addr() == ip {
			return link{}, rv.ErrEgressDenied
		}
	}
	route, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, rv.LANDiscoveryPort)))
	if err != nil {
		return link{}, err
	}
	defer route.Close()
	src := route.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	for _, l := range links {
		if l.local.Addr() == src {
			if ip.Is4() && l.local.Contains(ip) && ip.IsPrivate() && !l.neighbor(ip) {
				return link{}, rv.ErrEgressDenied
			}
			return l, nil
		}
	}
	return link{}, rv.ErrEgressUnverified
}

type macPolicy struct {
	links      []link
	discovered netip.Addr
}

func (p macPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" {
		return nil, rv.ErrEgressDenied
	}
	host, raw, err := net.SplitHostPort(address)
	port, e := strconv.ParseUint(raw, 10, 16)
	if err != nil || e != nil || port == 0 {
		return nil, rv.ErrEgressDenied
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	last := rv.ErrEgressUnverified
	for _, ip := range ips {
		ip = ip.Unmap()
		target := netip.AddrPortFrom(ip, uint16(port))
		if testing.Testing() && ip.IsLoopback() {
			return (&net.Dialer{}).DialContext(ctx, "tcp", target.String())
		}
		l, err := routeTo(ip, p.links)
		if err != nil {
			last = err
			continue
		}
		if p.discovered.IsValid() && (p.discovered != ip || !l.neighbor(ip)) {
			return nil, rv.ErrEgressDenied
		}
		family := "tcp4"
		if ip.Is6() {
			family = "tcp6"
		}
		dial := net.Dialer{Timeout: 6 * time.Second, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(l.local.Addr(), 0)), Control: l.bind}
		conn, err := dial.DialContext(ctx, family, target.String())
		if err != nil {
			last = err
			continue
		}
		local := conn.LocalAddr().(*net.TCPAddr).AddrPort().Addr()
		remote := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
		now, e := routeTo(ip, p.links)
		if e != nil || now != l || local != l.local.Addr() || remote != target || !l.current() {
			conn.Close()
			return nil, rv.ErrEgressUnverified
		}
		return conn, nil
	}
	return nil, last
}

func (l link) current() bool {
	nic, e := net.InterfaceByIndex(l.index)
	if e != nil || nic.Name != l.name || nic.Flags&net.FlagUp == 0 {
		return false
	}
	addrs, _ := nic.Addrs()
	for _, a := range addrs {
		if a.String() == l.local.String() {
			return true
		}
	}
	return false
}

// A supplied target restricts both the discovery request and accepted replies.
// The code is verified by rendezvous before a port is used for TCP.
type targeted struct {
	rv.LANPacketTransport
	ip netip.Addr
}

func (t targeted) Broadcast(data []byte) error {
	return t.SendTo(data, netip.AddrPortFrom(t.ip, rv.LANDiscoveryPort))
}

func discover(ctx context.Context, links []link, hint, code string) (netip.AddrPort, error) {
	var target netip.Addr
	var empty netip.AddrPort
	if hint != "" {
		var err error
		target, err = netip.ParseAddr(hint)
		if err != nil || !target.Is4() {
			return empty, errors.New("请输入 Windows IPv4 地址，或填写完整的地址和端口。")
		}
		l, err := routeTo(target, links)
		if err != nil || !l.neighbor(target) {
			return empty, errors.New("该地址不在可用的本地子网内。跨网段请填写 Windows 显示的完整地址和端口。")
		}
		links = []link{l}
	}
	allow := func(ip netip.Addr) bool {
		if target.IsValid() && target != ip {
			return false
		}
		for _, l := range links {
			if l.neighbor(ip) {
				return true
			}
		}
		return false
	}
	var sources []netip.Addr
	for _, l := range links {
		if ip := l.local.Addr(); ip.Is4() {
			sources = append(sources, ip)
		}
	}
	const unavailable = "局域网发现未启动。请连接 Wi-Fi 或以太网，并允许本地网络访问。"
	if len(sources) == 0 {
		return empty, errors.New(unavailable)
	}
	t, err := rv.OpenLANTransport(rv.LANDiscoveryPort, func(ip netip.Addr) bool {
		for _, l := range links {
			if l.local.Addr() == ip {
				return true
			}
		}
		return allow(ip)
	}, sources...)
	if err != nil {
		return empty, errors.New(unavailable)
	}
	defer t.Close()
	if target.IsValid() {
		t = targeted{t, target}
	}
	timeout, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	found, err := rv.DiscoverDirectPairLAN(timeout, t, code, allow)
	if err != nil {
		return empty, errors.New("未收到匹配的配对广播。请确认 Windows 已选「局域网 / 直连」并生成新码，或填写 Windows 显示的 IP:端口重试。")
	}
	return found, nil
}

func networkSummary(ctx context.Context) string {
	links, err := inventory(ctx)
	if err != nil {
		return "未找到可用的 Wi-Fi 或以太网接口"
	}
	var lines []string
	for _, l := range links {
		if l.local.Addr().Is4() && l.local.Addr().IsPrivate() {
			lines = append(lines, fmt.Sprintf("%s  ·  %s", l.name, l.local))
		}
	}
	if len(lines) == 0 {
		return "未找到本地 IPv4 子网"
	}
	return strings.Join(lines, "   ")
}

func connectionError(err error, mode string) error {
	var ne net.Error
	switch {
	case errors.Is(err, rv.ErrEgressDenied), errors.Is(err, rv.ErrEgressUnverified):
		return errors.New("当前路由未通过网卡校验。请确认目标经 Wi-Fi 或以太网连接，检查 VPN 路由。")
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return errors.New("网络访问被拒绝。请在系统设置的「隐私与安全性 → 本地网络」中检查 LandRemote。")
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("目标拒绝连接。请确认服务已启动，直连时使用最新的配对端口。")
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return errors.New("目标不可达。请检查本地网络权限、路由和两台设备的网络连接。")
	case errors.As(err, &ne) && ne.Timeout():
		return errors.New("连接超时。请检查 Windows 防火墙、地址和端口，再生成新码。")
	case mode == "wss":
		return errors.New("信令配对失败。请核对服务器、证书、令牌和配对码。如 Windows 由系统服务管理，请确认已允许配对。")
	default:
		return errors.New("直接配对握手失败。请确认 Windows 选择了局域网直连，并重新生成配对码。")
	}
}
