package main

import (
	"net/netip"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetBestRoute2 = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetBestRoute2")

func routeSockaddr(ip netip.Addr) (raw windows.RawSockaddrInet) {
	if ip.Is4() {
		*(*windows.RawSockaddrInet4)(unsafe.Pointer(&raw)) = windows.RawSockaddrInet4{
			Family: windows.AF_INET, Addr: ip.As4(),
		}
	} else {
		*(*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)) = windows.RawSockaddrInet6{
			Family: windows.AF_INET6, Addr: ip.As16(),
		}
	}
	return raw
}

func routeIP(raw windows.RawSockaddrInet) netip.Addr {
	switch raw.Family {
	case windows.AF_INET:
		return netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(&raw)).Addr)
	case windows.AF_INET6:
		return netip.AddrFrom16((*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)).Addr)
	default:
		return netip.Addr{}
	}
}

// Use the actual x/sys SOCKADDR_INET union and MIB_IPFORWARD_ROW2. Both
// source and interface constrain the lookup. Neither alone is authorization.
func verifyDestinationRoute(b EgressBinding, ip netip.Addr) error {
	if procGetBestRoute2.Find() != nil {
		return ErrEgressUnverified
	}
	luid := b.LUID
	src, dst := routeSockaddr(b.Source), routeSockaddr(ip)
	var row windows.MibIpForwardRow2
	var best windows.RawSockaddrInet
	rc, _, _ := procGetBestRoute2.Call(
		uintptr(unsafe.Pointer(&luid)), 0,
		uintptr(unsafe.Pointer(&src)), uintptr(unsafe.Pointer(&dst)), 0,
		uintptr(unsafe.Pointer(&row)), uintptr(unsafe.Pointer(&best)),
	)
	if rc != 0 {
		return ErrEgressUnverified
	}
	return checkRouteResult(b, ip, row, best)
}

func checkRouteResult(b EgressBinding, ip netip.Addr, row windows.MibIpForwardRow2, best windows.RawSockaddrInet) error {
	p := row.DestinationPrefix
	prefix := netip.PrefixFrom(routeIP(p.Prefix), int(p.PrefixLength))
	if row.InterfaceLuid != b.LUID || row.InterfaceIndex != b.IfIndex || row.Loopback != 0 ||
		routeIP(best) != b.Source || !prefix.Contains(ip) {
		return ErrEgressDenied
	}
	return nil
}

func bindEgress(raw syscall.RawConn, b EgressBinding) error {
	if !b.Source.Is6() {
		// IP_UNICAST_IF uses network byte order.
		return bindUnicastIF(raw, int(b.IfIndex))
	}
	// IPV6_UNICAST_IF uses host byte order.
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, 31, int(b.IfIndex))
	}); err != nil {
		return err
	}
	return sockErr
}
