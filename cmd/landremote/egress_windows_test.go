package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"runtime"
	"testing"
	"time"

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

// Check the live Windows socket option without making an outbound connection.
// Even in a test binary ":0" exercises the production inventory and bind path.
func TestProductionPairWindowsBinding(t *testing.T) {
	s, err := networkInventory()
	if err != nil {
		t.Fatal(err)
	}
	p := rendezvous.SignalProfile{}
	if _, _, err = approvedListen(s, p, ":0"); err != nil {
		t.Skip("no eligible LAN source")
	}
	id, _ := rendezvous.NewEphemeralIdentity()
	cfg, err := pairHostConfig(p, id, ":0")
	if err != nil || cfg.ListenPolicy == nil {
		t.Fatal("missing host policy", err)
	}
	bind, err := netip.ParseAddrPort(cfg.ListenAddr)
	if err != nil || !rendezvous.ValidExternalAddress(bind.Addr()) || bind.Port() != 0 {
		t.Fatal("invalid host bind")
	}
	ln, err := cfg.ListenPolicy.Listen(t.Context(), "tcp", cfg.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	all := []net.Listener{ln}
	if group, ok := ln.(*boundListeners); ok {
		all = group.listeners
	}
	eps := pairEndpoints(ln.Addr())
	if len(eps) != len(all) {
		t.Fatal("missing bound address")
	}
	for i, listener := range all {
		b := listener.(*egressListener)
		if b.Addr().String() != eps[i] || !b.binding.localOK(b.Addr()) {
			t.Fatal("wrong listener endpoint")
		}
		raw, err := b.Listener.(*net.TCPListener).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		level := windows.IPPROTO_IP
		if b.binding.Source.Is6() {
			level = windows.IPPROTO_IPV6
		}
		var value int
		var sockErr error
		if err = raw.Control(func(fd uintptr) { value, sockErr = windows.GetsockoptInt(windows.Handle(fd), level, 31) }); err != nil || sockErr != nil {
			t.Fatal("UNICAST_IF", err, sockErr)
		}
		// Winsock returns the interface index in host order on readback.
		if uint32(value) != b.binding.IfIndex {
			t.Fatalf("socket bound to wrong NIC: got %d want %d", value, b.binding.IfIndex)
		}
	}
	ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	listening := false
	cfg.OnListening = func(addr net.Addr, code string) { listening = len(pairEndpoints(addr)) != 0 && code != ""; cancel() }
	if _, err := rendezvous.RunDirectPairHost(ctx, cfg); !listening || !errors.Is(err, context.Canceled) {
		t.Fatal("host did not reach listening state", err)
	}
}

func TestProductionWindowsPeerAndWorkerPolicies(t *testing.T) {
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, vs := pairStores(t, host, viewer)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := directProfile(net.TCPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.9:4321")))
	p.AllowedInterfaces = []string{"no-such-interface-for-test"}
	cfg := rendezvous.ProfileConfig{Profiles: []rendezvous.SignalProfile{p}, PeerPolicies: map[string]rendezvous.PeerConnectPolicy{host.DeviceID: {BoundProfileID: p.ID}}}
	c, err := newDirectSignalClient(ctx, viewer, vs, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A missing policy on a non-loopback target returns unverified. The
	// selected profile must actively deny the disallowed adapter instead.
	if _, err = c.dialers[p.ID].Dial(ctx, p.Endpoints[0], host.DeviceID, "probe", 1); !errors.Is(err, ErrEgressDenied) {
		t.Fatal("missing peer policy", err)
	}
	p.Mode, p.URL = rendezvous.ModeSignalServer, "wss://192.0.2.9:4321/v1/ws"
	p.Endpoints = nil
	view := trustedViewSignaling{id: viewer, host: host.DeviceID, profile: p, check: func() error { return nil }}
	if err = view.open(ctx); err != nil {
		t.Fatal(err)
	}
	defer view.close()
	select {
	case ev := <-view.wss.Events():
		if !errors.Is(ev.Err, ErrEgressDenied) {
			t.Fatal("worker lost restrictive profile", ev.Err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
