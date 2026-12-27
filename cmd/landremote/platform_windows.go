package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"landremote/internal/rendezvous"
)

func encodedPS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(b)
}
func psArgs(script string) []string {
	return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodedPS("$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false); " + script)}
}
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
func choose(rows []endpoint, want netip.Addr) (endpoint, error) {
	var ok []endpoint
	var names []string
	for _, r := range rows {
		if !r.IP.Is4() || !r.IP.IsPrivate() || r.Index <= 0 || r.PrefixLen < 0 || r.PrefixLen > 32 {
			continue
		}
		name := fmt.Sprintf("%s (%s)", r.Interface, r.IP)
		if r.HasGateway {
			name += " [gw]"
		}
		names = append(names, name)
		if !want.IsValid() || r.IP == want {
			ok = append(ok, r)
		}
	}
	if len(ok) == 1 {
		return ok[0], nil
	}
	if len(ok) > 1 && !want.IsValid() {
		var withGW []endpoint
		for _, r := range ok {
			if r.HasGateway {
				withGW = append(withGW, r)
			}
		}
		if len(withGW) == 1 {
			return withGW[0], nil
		}
	}
	return endpoint{}, fmt.Errorf("candidate: select one physical LAN IPv4 for this run; available: %s", strings.Join(names, ", "))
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

func testLoopback(ip netip.Addr) bool {
	return testing.Testing() && ip.IsLoopback() && ip.Zone() == ""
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

func adapterCandidates() ([]adapterCandidate, error) {
	inventory, err := networkInventory()
	if err != nil {
		return nil, err
	}
	var out []adapterCandidate
	for _, a := range inventory.Sources {
		if rendezvous.ValidExternalAddress(a.IP) {
			candidate := rendezvous.Candidate{IP: a.IP, Interface: a.Interface, Description: a.Description, Physical: a.Physical}
			out = append(out, adapterCandidate{candidate, int(a.IfIndex), a.PrefixLen})
		}
	}
	return out, nil
}
