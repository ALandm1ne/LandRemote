package main

import (
	"context"
	"encoding/base64"
	rv "landremote/internal/rendezvous"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type inMemoryLAN struct{ in, out chan []byte }

func (l inMemoryLAN) Broadcast(d []byte) error { l.out <- d; return nil }
func (l inMemoryLAN) ReadFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	case data := <-l.in:
		return data, netip.MustParseAddrPort("127.0.0.1:51271"), nil
	}
}
func (l inMemoryLAN) SendTo(d []byte, _ netip.AddrPort) error { return l.Broadcast(d) }
func (l inMemoryLAN) Close() error                            { return nil }

// Run explicitly with LANDREMOTE_TEST_LONG_DISCOVERY=1 to cross the real
// 90-second refresh boundary. Discovery packets stay in memory.
func TestMacHintAfter90Seconds(t *testing.T) {
	if os.Getenv("LANDREMOTE_TEST_LONG_DISCOVERY") != "1" {
		t.Skip("long discovery test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	defer cancel()
	viewer, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	host, err := rv.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id *rv.Identity, role string) *localPeerStore {
		store := openPeerStore(filepath.Join(t.TempDir(), "state"))
		if e := store.Upsert(rv.PeerRecord{DeviceID: id.DeviceID, PubKey: base64.StdEncoding.EncodeToString(id.Public), PairedAt: 1, Role: role}); e != nil {
			t.Fatal(e)
		}
		return store
	}
	vs := mk(host, rv.RoleHost)
	hs := mk(viewer, rv.RoleController)
	r, _, err := vs.CheckAllowed(host.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	in, out := make(chan []byte, 32), make(chan []byte, 32)
	orig := openLANTransport
	defer func() { openLANTransport = orig }()
	openLANTransport = func(rv.SignalProfile, ...netip.Addr) (rv.LANPacketTransport, error) { return inMemoryLAN{in, out}, nil }
	c, err := newDirectSignalClient(ctx, viewer, vs, rv.ProfileConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	makeHost := func() (*directSignalClient, uint16) {
		ln, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		h, e := newDirectSignalClient(ctx, host, hs, rv.ProfileConfig{}, ln)
		if e != nil {
			t.Fatal(e)
		}
		port := ln.Addr().(*net.TCPAddr).AddrPort().Port()
		s := rv.NewLANDiscoveryService(host, hs.List)
		s.Port = port
		s.AllowAddr = func(ip netip.Addr) bool { return ip.IsLoopback() }
		h.workers.Go(func() { _ = s.Run(h.ctx, inMemoryLAN{out, in}) })
		return h, port
	}
	h, p := makeHost()
	defer h.Close()
	change := startViewerDiscovery(c, r)
	wait := func(hostClient *directSignalClient, port uint16) {
		select {
		case <-change:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if c.hint(r.DeviceID).Port() != port {
			t.Fatal("wrong host endpoint")
		}
		select {
		case m := <-hostClient.Incoming():
			if m.Envelope.Kind != rv.KindStatusReq {
				t.Fatal("not status")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	wait(h, p)
	t.Log("initial verified status")
	time.Sleep(92 * time.Second)
	if c.hint(r.DeviceID).Port() != p {
		t.Fatal("expired after 90 seconds")
	}
	t.Log("hint refreshed after 92 seconds")
	h.Close()
	h2, p2 := makeHost()
	defer h2.Close()
	pulse(c.rebind)
	c.lan.ProbeNow()
	wait(h2, p2)
}
