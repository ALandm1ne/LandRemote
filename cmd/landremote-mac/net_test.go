//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	rv "landremote/internal/rendezvous"
)

func TestDiscoveryPrefix(t *testing.T) {
	l := link{local: netip.MustParsePrefix("192.168.10.22/23")}
	for addr, allowed := range map[string]bool{
		"192.168.11.37": true, "192.168.10.255": true, "192.168.11.0": true,
		"192.168.11.255": false, "192.168.10.0": false, "192.168.10.22": false,
		"192.168.12.1": false, "127.0.0.1": false, "::1": false, "224.0.0.1": false,
	} {
		if l.neighbor(netip.MustParseAddr(addr)) != allowed {
			t.Error(addr)
		}
	}
	l.local = netip.MustParsePrefix("192.168.10.22/24")
	if l.neighbor(netip.MustParseAddr("192.168.11.37")) {
		t.Fatal("out-of-subnet target")
	}
}

func TestRefuseUnsafeTargets(t *testing.T) {
	l := link{local: netip.MustParsePrefix("192.168.10.22/23")}
	for _, addr := range []string{"192.168.10.22", "0.0.0.0", "169.254.0.5", "100.64.0.1", "198.18.0.1", "224.0.0.1", "::1"} {
		if _, err := routeTo(netip.MustParseAddr(addr), []link{l}); !errors.Is(err, rv.ErrEgressDenied) {
			t.Error(addr, err)
		}
	}
}

type packet struct {
	data []byte
	from netip.AddrPort
}
type testLAN struct {
	self  netip.AddrPort
	other *testLAN
	in    chan packet
}

func (l *testLAN) ReadFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case p := <-l.in:
		return p.data, p.from, nil
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	}
}
func (l *testLAN) SendTo(data []byte, dst netip.AddrPort) error {
	if dst != l.other.self {
		return errors.New("incorrect destination")
	}
	l.other.in <- packet{data, l.self}
	return nil
}
func (l *testLAN) Broadcast(data []byte) error { return l.SendTo(data, l.other.self) }
func (l *testLAN) Close() error                { return nil }

func TestDiscoveryModes(t *testing.T) {
	for _, name := range []string{"target", "auto", "wrong-code", "wrong-ip"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			mac := &testLAN{self: netip.MustParseAddrPort("192.168.10.22:55001"), in: make(chan packet, 10)}
			host := &testLAN{self: netip.MustParseAddrPort("192.168.11.37:51271"), in: make(chan packet, 10)}
			mac.other = host
			host.other = mac
			l := link{local: netip.PrefixFrom(mac.self.Addr(), 23)}
			target := host.self.Addr()
			var transport rv.LANPacketTransport = mac
			if name == "wrong-ip" {
				target = netip.MustParseAddr("192.168.11.38")
			}
			if name != "auto" {
				transport = targeted{mac, target}
			}
			code, _ := rv.GeneratePairCode()
			go rv.AdvertiseDirectPairLAN(ctx, host, code, 54321)
			entered := code
			if name == "wrong-code" {
				entered, _ = rv.GeneratePairCode()
			}
			addr, err := rv.DiscoverDirectPairLAN(ctx, transport, entered, func(ip netip.Addr) bool { return l.neighbor(ip) && (name == "auto" || ip == target) })
			if name == "wrong-ip" || name == "wrong-code" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("unexpected match", err)
				}
			} else if err != nil || addr != netip.AddrPortFrom(host.self.Addr(), 54321) {
				t.Fatal("discovery", addr, err)
			}
		})
	}
}
