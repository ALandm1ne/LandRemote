package main

import (
	"context"

	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"

	"syscall"

	"golang.org/x/sys/windows"
)

func physical(ctx context.Context) ([]endpoint, error) {
	const script = `$rows = @(foreach ($nic in (Get-NetAdapter -Physical | Where-Object Status -eq 'Up')) {
    $hasGateway = [bool](Get-NetRoute -AddressFamily IPv4 -InterfaceIndex $nic.ifIndex -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue)
    foreach ($a in (Get-NetIPAddress -AddressFamily IPv4 -InterfaceIndex $nic.ifIndex -AddressState Preferred -ErrorAction SilentlyContinue)) {
        if (!$a.SkipAsSource) {
            [PSCustomObject]@{Interface=$nic.Name; Index=[int]$nic.ifIndex; IP=$a.IPAddress; PrefixLen=[int]$a.PrefixLength; HasGateway=$hasGateway}
        }
    }
})
ConvertTo-Json -Compress -InputObject $rows`
	out, e := exec.CommandContext(ctx, "powershell.exe", psArgs(script)...).Output()
	if e != nil {
		return nil, fmt.Errorf("candidate: query physical adapters: %w", e)
	}
	var rows []endpoint
	if e = json.Unmarshal(out, &rows); e != nil {
		return nil, e
	}
	return rows, nil
}

func bindUnicastIF(raw syscall.RawConn, index int) error {
	if index <= 0 {
		return errors.New("missing adapter index")
	}
	var sockErr error
	if e := raw.Control(func(fd uintptr) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(index))
		const ipUnicastIF = 31
		sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF, int(binary.NativeEndian.Uint32(b[:])))
	}); e != nil {
		return e
	}
	return sockErr
}
func listenLAN(ep endpoint) (*net.UDPConn, error) {
	return listenBoundUDP(ep, 0)
}
func listenBoundUDP(ep endpoint, port uint16) (*net.UDPConn, error) {
	if !testLoopback(ep.IP) {
		b, err := resolveLegacyEgress(ep)
		if err != nil {
			return nil, err
		}
		return b.ListenUDP(context.Background(), port)
	}
	c, e := net.ListenUDP(udpProtocol(ep.IP), net.UDPAddrFromAddrPort(netip.AddrPortFrom(ep.IP, port)))
	if e != nil {
		return nil, e
	}
	raw, e := c.SyscallConn()
	if e == nil {
		e = bindEgress(raw, EgressBinding{Source: ep.IP, IfIndex: uint32(ep.Index)})
	}
	if e != nil {
		c.Close()
		return nil, e
	}
	configureUDPBuffers(c)
	return c, nil
}

func dialLAN(ctx context.Context, ep endpoint, dst netip.AddrPort) (net.Conn, error) {
	if !ep.IP.Is4() || !dst.Addr().Is4() || dst.Port() == 0 {
		return nil, errors.New("candidate: expected IPv4 endpoint and destination")
	}
	if !testLoopback(ep.IP) || !testLoopback(dst.Addr()) {
		b, err := resolveLegacyEgress(ep)
		if err != nil {
			return nil, err
		}
		return b.DialContext(ctx, "tcp4", dst.String())
	}
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: net.IP(ep.IP.AsSlice())},
		Control: func(_, _ string, raw syscall.RawConn) error {
			return bindUnicastIF(raw, ep.Index)
		},
	}
	return d.DialContext(ctx, "tcp4", dst.String())
}
