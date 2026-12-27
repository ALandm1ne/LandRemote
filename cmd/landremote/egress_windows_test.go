package main

import (
	"errors"
	"net/netip"
	"reflect"
	"runtime"
	"testing"

	"golang.org/x/sys/windows"
	"landremote/internal/rendezvous"
)

// GetBestRoute2 is a local table query. This smoke test never opens a socket
// or emits DNS or business traffic and can also run on a disconnected host.
func TestEgressWindowsInventory(t *testing.T) {
	s, err := networkInventory()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := networkFingerprint(); err != nil {
		t.Fatal(err)
	}
	target := netip.MustParseAddr("203.0.113.1")
	for _, row := range s.Sources {
		if !s.AllLocalIPs[row.IP] || row.GUID == "" || row.LUID == 0 || row.IfIndex == 0 {
			t.Fatal("incomplete inventory source")
		}
		if !row.Physical || !row.IP.Is4() || s.AllLocalIPs[target] {
			continue
		}
		p := rendezvous.EgressPolicyV2{
			Class: rendezvous.EgressPhysical, InterfaceIDs: []string{row.GUID},
			LocalCIDRs:  []string{netip.PrefixFrom(row.IP, 32).String()},
			RemoteCIDRs: []string{netip.PrefixFrom(target, 32).String()},
		}
		b := fixtureBinding(t, s, p)
		if err := b.VerifyPeer(target); err == nil {
			return
		} else if !errors.Is(err, ErrEgressUnverified) {
			t.Fatal("route check contradicted the sampled interface")
		}
	}
	t.Skip("no eligible physical IPv4 route")
}

func TestEgressWindowsABI(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("work order ABI matrix is amd64")
	}
	for _, tc := range []struct {
		value   any
		size    uintptr
		align   int
		offsets []uintptr
	}{
		{windows.RawSockaddrInet{}, 28, 4, []uintptr{0, 2, 4}},
		{windows.IpAddressPrefix{}, 32, 4, []uintptr{0, 28}},
		{windows.MibIpForwardRow2{}, 104, 8, []uintptr{0, 8, 12, 44, 72, 76, 80, 84, 88, 92, 93, 94, 95, 96, 100}},
	} {
		typ := reflect.TypeOf(tc.value)
		if typ.Size() != tc.size || typ.Align() != tc.align || typ.NumField() != len(tc.offsets) {
			t.Fatalf("unexpected %v ABI", typ)
		}
		for i, offset := range tc.offsets {
			if typ.Field(i).Offset != offset {
				t.Fatalf("%v.%s has offset %d", typ, typ.Field(i).Name, typ.Field(i).Offset)
			}
		}
	}
}

func TestEgressWindowsRouteChecks(t *testing.T) {
	for _, target := range []string{"192.0.2.30", "2001:db8::30"} {
		dst := netip.MustParseAddr(target)
		local := dst.Next()
		if routeIP(routeSockaddr(local)) != local {
			t.Fatal("SOCKADDR_INET conversion failed")
		}
		b := EgressBinding{Source: local, IfIndex: 1, LUID: 2}
		prefix := netip.PrefixFrom(dst, dst.BitLen()-4).Masked()
		row := windows.MibIpForwardRow2{InterfaceLuid: b.LUID, InterfaceIndex: b.IfIndex,
			DestinationPrefix: windows.IpAddressPrefix{Prefix: routeSockaddr(prefix.Addr()), PrefixLength: uint8(prefix.Bits())}}
		if err := checkRouteResult(b, dst, row, routeSockaddr(local)); err != nil {
			t.Fatal(err)
		}
		if err := checkRouteResult(b, dst, row, routeSockaddr(dst)); !errors.Is(err, ErrEgressDenied) {
			t.Fatal("wrong source allowed")
		}
		for _, mutate := range []func(*windows.MibIpForwardRow2){
			func(r *windows.MibIpForwardRow2) { r.InterfaceIndex++ },
			func(r *windows.MibIpForwardRow2) { r.InterfaceLuid++ },
			func(r *windows.MibIpForwardRow2) { r.Loopback = 1 },
			func(r *windows.MibIpForwardRow2) { r.DestinationPrefix.Prefix = routeSockaddr(prefix.Addr().Prev()) },
		} {
			wrong := row
			mutate(&wrong)
			if err := checkRouteResult(b, dst, wrong, routeSockaddr(local)); !errors.Is(err, ErrEgressDenied) {
				t.Fatal("wrong route allowed")
			}
		}
	}
}
