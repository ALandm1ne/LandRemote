//go:build windows

package main

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestNetWatchConcurrentStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var id uintptr
		var calls atomic.Int32
		entered, release, unregistered := make(chan struct{}), make(chan struct{}), make(chan struct{})
		stop, err := startIPWatch(ctx, func() { t.Error("callback admitted during unregister") },
			func(key uintptr) (uintptr, error) { id = key; return 42, nil },
			func(handle uintptr) {
				if handle != 42 {
					t.Errorf("unexpected handle %d", handle)
				}
				if calls.Add(1) == 1 {
					close(entered)
					<-release
					close(unregistered)
				}
			})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		<-entered
		dispatchIPChange(id, 0, 0)
		started, returned := make(chan struct{}), make(chan struct{})
		go func() {
			close(started)
			stop()
			select {
			case <-unregistered:
			default:
				t.Error("explicit stop returned before context cleanup finished")
			}
			close(returned)
		}()
		<-started
		close(release)
		<-returned
		stop()
		if calls.Load() != 1 {
			t.Errorf("unregister called %d times", calls.Load())
		}
	})
}

func TestNetWatchDrainsCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var id uintptr
		stop, err := startIPWatch(t.Context(), func() {
			close(entered)
			<-release
		}, func(key uintptr) (uintptr, error) { id = key; return 1, nil }, func(uintptr) {})
		if err != nil {
			t.Fatal(err)
		}
		go dispatchIPChange(id, 0, 0)
		<-entered
		returned := make(chan struct{})
		go func() {
			stop()
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
			t.Error("stop returned while callback still had access to the watch")
		default:
		}
		close(release)
		<-returned
		dispatchIPChange(id, 0, 0)
	})
}

func TestNetWatchRapidRestart(t *testing.T) {
	var stale uintptr
	for i := range 1024 {
		ctx, cancel := context.WithCancel(t.Context())
		var id uintptr
		var calls, events atomic.Int32
		stop, err := startIPWatch(ctx, func() { events.Add(1) },
			func(key uintptr) (uintptr, error) { id = key; return 1, nil },
			func(uintptr) { calls.Add(1) })
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		dispatchIPChange(stale, 0, 0)
		dispatchIPChange(id, 0, 0)
		if events.Load() != 1 {
			t.Fatal("new watch lost a notification or received an old one")
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() { <-start; cancel() })
		for range 4 {
			wg.Go(func() { <-start; dispatchIPChange(id, 0, 0) })
			wg.Go(func() { <-start; stop() })
		}
		close(start)
		stop()
		before := events.Load()
		wg.Wait()
		dispatchIPChange(id, 0, 0)
		if events.Load() != before || calls.Load() != 1 {
			t.Fatalf("watch %d: %d late callbacks, %d unregisters", i, events.Load()-before, calls.Load())
		}
		stale = id
	}
}

func TestNetWatchRegistrationFailure(t *testing.T) {
	var id uintptr
	failure := errors.New("registration failed")
	stop, err := startIPWatch(t.Context(), func() { t.Error("failed registration retained callback") },
		func(key uintptr) (uintptr, error) { id = key; return 0, failure },
		func(uintptr) { t.Error("unregistered invalid handle") })
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	stop()
	dispatchIPChange(id, 0, 0)
}

func TestNetWatchWindows(t *testing.T) {
	for range 32 {
		ctx, cancel := context.WithCancel(t.Context())
		stop, err := watchOSIPChanges(ctx, func() {})
		cancel()
		stop()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPhysicalFast(t *testing.T) {
	rows, err := physicalFast()
	if err != nil {
		t.Fatal(err)
	}
	// The host may have no eligible adapter, or several equally good ones.
	gateways := 0
	for _, row := range rows {
		if !row.IP.Is4() || !row.IP.IsPrivate() || row.Index <= 0 || row.PrefixLen <= 0 || row.PrefixLen > 32 {
			t.Fatal("physicalFast returned an ineligible endpoint")
		}
		if row.HasGateway {
			gateways++
		}
	}
	got, err := choose(rows, netip.Addr{})
	if (err == nil) != (len(rows) == 1 || gateways == 1) || (gateways == 1 && !got.HasGateway) {
		t.Fatalf("unexpected selection for %d endpoints with %d gateways", len(rows), gateways)
	}
}

func TestIPv4GatewaySelection(t *testing.T) {
	gateway := func(family uint16, addr [4]byte) *windows.IpAdapterGatewayAddress {
		raw := new(syscall.RawSockaddrAny)
		sa := (*syscall.RawSockaddrInet4)(unsafe.Pointer(raw))
		sa.Family, sa.Addr = family, addr
		return &windows.IpAdapterGatewayAddress{Address: windows.SocketAddress{
			Sockaddr: raw, SockaddrLength: int32(unsafe.Sizeof(*sa)),
		}}
	}
	var aa windows.IpAdapterAddresses
	if hasIPv4Gateway(&aa) {
		t.Fatal("empty gateway list")
	}
	v6 := gateway(windows.AF_INET6, [4]byte{1})
	zero := gateway(windows.AF_INET, [4]byte{})
	aa.FirstGatewayAddress = &windows.IpAdapterGatewayAddress{Next: v6}
	v6.Next = zero
	isolated := endpoint{Interface: "direct", Index: 1, IP: netip.MustParseAddr("10.10.1.2"), PrefixLen: 24, HasGateway: hasIPv4Gateway(&aa)}
	if isolated.HasGateway {
		t.Fatal("accepted nil, IPv6 or unspecified gateway")
	}
	zero.Next = gateway(windows.AF_INET, [4]byte{192, 0, 2, 1})
	routed := endpoint{Interface: "routed", Index: 2, IP: netip.MustParseAddr("10.10.2.2"), PrefixLen: 24, HasGateway: hasIPv4Gateway(&aa)}
	if got, err := choose([]endpoint{routed, isolated}, netip.Addr{}); err != nil || got != routed {
		t.Fatalf("expected the adapter with a valid IPv4 gateway, got %v, %v", got, err)
	}
}
