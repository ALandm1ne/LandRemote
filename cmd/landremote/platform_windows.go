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
	"unicode/utf16"
	"unsafe"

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
	// Binding a source address alone does not constrain Windows route selection.
	network := "udp4"
	if ep.IP.Is6() {
		network = "udp6"
	}
	c, e := net.ListenUDP(network, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ep.IP, port)))
	if e != nil {
		return nil, e
	}
	raw, e := c.SyscallConn()
	if e == nil && ep.IP.Is6() {
		var sockErr error
		e = raw.Control(func(fd uintptr) {
			sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, 31, ep.Index)
		})
		if e == nil {
			e = sockErr
		}
	} else if e == nil {
		e = bindUnicastIF(raw, ep.Index)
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
	// External ssh.exe/sftp.exe follow default routing (including TUN routes).
	// Bind both source IPv4 and IP_UNICAST_IF on the in-process outbound socket.
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: net.IP(ep.IP.AsSlice())},
		Control: func(_, _ string, raw syscall.RawConn) error {
			return bindUnicastIF(raw, ep.Index)
		},
	}
	return d.DialContext(ctx, "tcp4", dst.String())
}

func adapterCandidates() ([]adapterCandidate, error) {
	size := uint32(16 * 1024)
	for range 3 {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_INCLUDE_PREFIX, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return nil, err
		}
		var out []adapterCandidate
		for a := first; a != nil; a = a.Next {
			if a.OperStatus != windows.IfOperStatusUp {
				continue
			}
			row := windows.MibIfRow2{InterfaceLuid: a.Luid}
			// The low bit is HardwareInterface in MIB_IF_ROW2.
			physical := windows.GetIfEntry2Ex(0, &row) == nil && row.InterfaceAndOperStatusFlags&1 != 0 &&
				(a.IfType == windows.IF_TYPE_ETHERNET_CSMACD || a.IfType == windows.IF_TYPE_IEEE80211)
			candidate := rendezvous.Candidate{Interface: windows.UTF16PtrToString(a.FriendlyName), Description: windows.UTF16PtrToString(a.Description),
				Physical: physical, Loopback: a.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK}
			for u := a.FirstUnicastAddress; u != nil; u = u.Next {
				if u.Address.Sockaddr == nil || u.DadState != 4 {
					continue
				} // IpDadStatePreferred
				ip, ok := netip.AddrFromSlice(u.Address.IP())
				if !ok {
					continue
				}
				candidate.IP = ip.Unmap()
				idx := a.IfIndex
				if candidate.IP.Is6() {
					idx = a.Ipv6IfIndex
				}
				out = append(out, adapterCandidate{candidate, int(idx), int(u.OnLinkPrefixLength)})
			}
		}
		return out, nil
	}
	return nil, errors.New("candidate: adapter list changed during enumeration")
}
