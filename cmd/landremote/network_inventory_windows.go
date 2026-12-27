package main

import (
	"fmt"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

func sampleAdapters(s *AdapterSnapshot) error {
	const flags = windows.GAA_FLAG_INCLUDE_PREFIX | windows.GAA_FLAG_INCLUDE_ALL_INTERFACES |
		windows.GAA_FLAG_SKIP_ANYCAST | windows.GAA_FLAG_SKIP_MULTICAST
	size := uint32(16 << 10)
	for range 3 {
		if size < uint32(unsafe.Sizeof(windows.IpAdapterAddresses{})) || size > 16<<20 {
			return ErrEgressUnverified
		}
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return err
		}
		for nic := first; nic != nil; nic = nic.Next {
			if err := collectAdapter(s, nic); err != nil {
				return err
			}
		}
		return nil
	}
	return ErrEgressUnverified
}

func collectAdapter(s *AdapterSnapshot, nic *windows.IpAdapterAddresses) error {
	var dns []netip.Addr
	for d := nic.FirstDnsServerAddress; d != nil; d = d.Next {
		if d.Address.Sockaddr != nil {
			if ip, ok := netip.AddrFromSlice(d.Address.IP()); ok {
				dns = append(dns, ip.Unmap())
			}
		}
	}
	iface := windows.MibIfRow2{InterfaceLuid: nic.Luid}
	usable := nic.OperStatus == windows.IfOperStatusUp && nic.Luid != 0 &&
		nic.IfType != windows.IF_TYPE_SOFTWARE_LOOPBACK &&
		windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &iface) == nil &&
		iface.InterfaceLuid == nic.Luid && iface.InterfaceGuid != (windows.GUID{})
	for u := nic.FirstUnicastAddress; u != nil; u = u.Next {
		if u.Address.Sockaddr == nil {
			return ErrEgressUnverified
		}
		ip, ok := netip.AddrFromSlice(u.Address.IP())
		if !ok {
			return ErrEgressUnverified
		}
		ip = ip.Unmap()
		// Tentative, disabled, virtual and unapproved addresses still count
		// as self, even if Windows cannot supply a usable interface row.
		s.AllLocalIPs[ip] = true
		if !usable || u.DadState != 4 || !ip.IsGlobalUnicast() {
			continue
		}
		index, metric := nic.IfIndex, nic.Ipv4Metric
		if ip.Is6() {
			index, metric = nic.Ipv6IfIndex, nic.Ipv6Metric
		}
		raw := routeSockaddr(ip)
		src := windows.MibUnicastIpAddressRow{
			InterfaceLuid: nic.Luid, Address: *(*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)),
		}
		if windows.GetUnicastIpAddressEntry(&src) != nil || src.SkipAsSource != 0 ||
			src.InterfaceIndex != index || src.InterfaceLuid != nic.Luid || src.DadState != 4 {
			continue
		}
		row := adapterSource{
			GUID: iface.InterfaceGuid.String(), LUID: nic.Luid, IfIndex: index, Metric: metric,
			Interface: windows.UTF16PtrToString(nic.FriendlyName), Description: windows.UTF16PtrToString(nic.Description),
			IP: ip, PrefixLen: int(u.OnLinkPrefixLength), DNS: dns,
			Physical: iface.InterfaceAndOperStatusFlags&1 != 0 &&
				(nic.IfType == windows.IF_TYPE_ETHERNET_CSMACD || nic.IfType == windows.IF_TYPE_IEEE80211),
		}
		classifySource(&row)
		s.Sources = append(s.Sources, row)
	}
	return nil
}

func networkRouteKeys() ([]string, error) {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_UNSPEC, &table); err != nil || table == nil {
		return nil, ErrEgressUnverified
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	rows := make([]string, 0, table.NumEntries)
	for _, r := range table.Rows() {
		rows = append(rows, fmt.Sprintf("route:%d/%d/%v/%v/%d", r.InterfaceLuid, r.InterfaceIndex,
			r.DestinationPrefix, r.NextHop, r.Metric))
	}
	return rows, nil
}
