package rendezvous

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type mockLANTransport struct{ in, out chan lanDatagram }

func mockLAN() *mockLANTransport {
	return &mockLANTransport{make(chan lanDatagram, 64), make(chan lanDatagram, 64)}
}
func (m *mockLANTransport) ReadFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	case b := <-m.in:
		return b.data, b.src, nil
	}
}
func (m *mockLANTransport) SendTo(b []byte, dst netip.AddrPort) error {
	m.out <- lanDatagram{b, dst}
	return nil
}
func (m *mockLANTransport) Broadcast(b []byte) error { return m.SendTo(b, netip.AddrPort{}) }
func (m *mockLANTransport) Close() error             { return nil }

func (m *mockLANTransport) inject(p lanPacket, src netip.AddrPort) {
	b, _ := json.Marshal(p)
	m.in <- lanDatagram{b, src}
}
func (m *mockLANTransport) expect(t *testing.T, kind string, dst netip.AddrPort, secrets ...string) lanPacket {
	t.Helper()
	select {
	case b := <-m.out:
		p, ok := parseLAN(b.data)
		if !ok || p.Type != kind || b.src != dst || len(b.data) > 1024 {
			t.Fatal("invalid discovery datagram", kind)
		}
		for _, v := range secrets {
			if v != "" && bytes.Contains(b.data, []byte(v)) {
				t.Fatal("private value in discovery datagram")
			}
		}
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("missing", kind)
	}
	return lanPacket{}
}

func lanStop(t *testing.T, cancel context.CancelFunc, done chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("discovery did not stop")
	}
}

func TestLANDiscoveryPair(t *testing.T) {
	const code = "ABCDEFGHJKLMNPQR"
	slot, _ := PairSlotHash(code)
	secrets := []string{code, slot, hex.EncodeToString(pairMACKey(code))}
	h, c := mockLAN(), mockLAN()
	host := netip.MustParseAddrPort("192.168.1.9:4567")
	ctrl := netip.MustParseAddrPort("192.168.1.8:3456")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- AdvertiseDirectPairLAN(ctx, h, "abcd-efgh-jklm-npqr", 1234) }()
	beacon := h.expect(t, "pair-beacon", netip.AddrPort{}, secrets...)
	if beacon.Probe != "" {
		t.Fatal("unsolicited beacon contains challenge")
	}
	found := make(chan netip.AddrPort, 1)
	go func() {
		addr, _ := DiscoverDirectPairLAN(ctx, c, code, nil)
		found <- addr
	}()
	probe := c.expect(t, "pair-probe", netip.AddrPort{}, secrets...)
	for range 20 {
		h.inject(probe, ctrl)
	}
	reply := h.expect(t, "pair-beacon", ctrl, secrets...)
	if reply.Probe != probe.Nonce || reply.Nonce == beacon.Nonce || reply.Tag == beacon.Tag {
		t.Fatal("stale pairing proof")
	}
	bad := reply
	bad.Port++
	c.inject(bad, host)
	bad = reply
	bad.Tag = strings.Repeat("0", 32)
	c.inject(bad, host)
	bad = reply
	bad.Probe = strings.Repeat("0", 32)
	bad.Tag = bad.mac(pairDomain, pairMACKey(code))
	c.inject(bad, host)
	c.inject(reply, netip.MustParseAddrPort("203.0.113.1:1234"))
	select {
	case <-found:
		t.Fatal("accepted tampered or public beacon")
	case <-h.out:
		t.Fatal("probe flood amplified")
	case <-time.After(35 * time.Millisecond):
	}
	c.inject(reply, host)
	select {
	case addr := <-found:
		if addr != netip.AddrPortFrom(host.Addr(), 1234) {
			t.Fatal("wrong endpoint")
		}
	case <-time.After(time.Second):
		t.Fatal("no match")
	}
	lanStop(t, cancel, done)
	wrong := mockLAN()
	wrong.inject(beacon, host)
	timeout, stop := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer stop()
	if _, err := DiscoverDirectPairLAN(timeout, wrong, "ABCDEFGHJKLMNPQS", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("wrong code", err)
	}
}

func lanRecord(id *Identity, role string, revoked bool) PeerRecord {
	return PeerRecord{DeviceID: id.DeviceID, Role: role, PubKey: base64.StdEncoding.EncodeToString(id.Public), Revoked: &revoked, Label: "private-hostname"}
}

func TestLANDiscoveryPeer(t *testing.T) {
	a, _ := NewEphemeralIdentity()
	b, _ := NewEphemeralIdentity()
	revoked, _ := NewEphemeralIdentity()
	stranger, _ := NewEphemeralIdentity()
	ab, err := PairwiseLANKey(a, b.Public)
	ba, err2 := PairwiseLANKey(b, a.Public)
	if err != nil || err2 != nil || len(ab) != 32 || !bytes.Equal(ab, ba) {
		t.Fatal("asymmetric LAN key")
	}
	host := netip.MustParseAddrPort("192.168.1.7:1234")
	ctrl := netip.MustParseAddrPort("192.168.1.6:4567")
	hosts := []PeerRecord{lanRecord(a, RoleHost, false), lanRecord(revoked, RoleHost, true)}
	controllers := []PeerRecord{lanRecord(b, RoleController, false), lanRecord(revoked, RoleController, true)}
	for range 34 {
		other, _ := NewEphemeralIdentity()
		controllers = append(controllers, lanRecord(other, RoleController, false))
	}
	secrets := []string{a.DeviceID, b.DeviceID, hosts[0].Label, hosts[0].PubKey, controllers[0].PubKey, hex.EncodeToString(ab), host.Addr().String(), ctrl.Addr().String()}
	h, c := mockLAN(), mockLAN()
	hs := NewLANDiscoveryService(a, func() ([]PeerRecord, error) { return controllers, nil })
	cs := NewLANDiscoveryService(b, func() ([]PeerRecord, error) { return hosts, nil })
	hs.Port = 51270
	found := make(chan netip.AddrPort, 8)
	cs.OnDiscovered = func(id string, addr netip.AddrPort) {
		if id != a.DeviceID {
			addr = netip.AddrPort{}
		}
		found <- addr
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 2)
	go func() { done <- hs.Run(ctx, h) }()
	go func() { done <- cs.Run(ctx, c) }()
	probe := c.expect(t, "peer-probe", netip.AddrPort{}, secrets...)
	for range 12 {
		cs.ProbeNow()
		h.inject(probe, ctrl)
	}
	var good lanPacket
	count := 0
	var nonce string
	for range 2 {
		p := h.expect(t, "peer-reply", ctrl, secrets...)
		if p.Probe != probe.Nonce || p.Nonce == nonce || len(p.Tags) > 32 {
			t.Fatal("bad chunk")
		}
		nonce = p.Nonce
		count += len(p.Tags)
		for _, tag := range p.Tags {
			if tag == p.mac(replyDomain, ba) {
				good = p
			}
			key, _ := PairwiseLANKey(a, revoked.Public)
			if tag == p.mac(replyDomain, key) {
				t.Fatal("advertised revoked controller")
			}
		}
	}
	if count != 35 || good.Port != hs.Port {
		t.Fatal("missing authorized peer")
	}
	for _, id := range []*Identity{revoked, stranger} {
		bad := good
		key, _ := PairwiseLANKey(id, b.Public)
		bad.Tags = []string{bad.mac(replyDomain, key)}
		c.inject(bad, host)
	}
	bad := good
	bad.Port++
	c.inject(bad, host)
	bad = good
	bad.Nonce = strings.Repeat("1", 24)
	c.inject(bad, host)
	bad = good
	bad.Probe = strings.Repeat("0", 32)
	bad.Tags = []string{bad.mac(replyDomain, ab)}
	c.inject(bad, host)
	c.inject(good, netip.MustParseAddrPort("203.0.113.5:1234"))
	select {
	case <-found:
		t.Fatal("matched untrusted reply")
	case <-c.out:
		t.Fatal("probe not debounced")
	case <-h.out:
		t.Fatal("reply not rate limited")
	case <-time.After(35 * time.Millisecond):
	}
	c.inject(good, host)
	select {
	case addr := <-found:
		if addr != netip.AddrPortFrom(host.Addr(), hs.Port) {
			t.Fatal("wrong peer endpoint")
		}
	case <-time.After(time.Second):
		t.Fatal("peer not discovered")
	}
	c.inject(good, host)
	select {
	case <-found:
		t.Fatal("replayed reply triggered another dial")
	case <-time.After(35 * time.Millisecond):
	}
	lanStop(t, cancel, done)
	lanStop(t, cancel, done)
}

func TestLANDiscoveryBounds(t *testing.T) {
	for _, raw := range []string{"203.0.113.1", "2001:db8::1", "0.0.0.0", "::", "224.0.0.1", "ff02::1"} {
		if lanAllowed(netip.MustParseAddr(raw), func(netip.Addr) bool { return true }) {
			t.Fatal("permissive filter enabled non-LAN source")
		}
	}
	if _, err := OpenLANTransport(LANDiscoveryPort, nil); err == nil {
		t.Fatal("real UDP enabled in tests")
	}
	if got := lanBroadcast(netip.MustParsePrefix("192.168.42.9/23")); got.String() != "192.168.43.255" {
		t.Fatal("incorrect subnet broadcast")
	}
	p := lanPacket{Version: 1, Type: "peer-probe", Nonce: strings.Repeat("0", 32)}
	b, _ := json.Marshal(p)
	if _, ok := parseLAN(append(b, bytes.Repeat([]byte(" "), 1025-len(b))...)); ok {
		t.Fatal("oversize accepted")
	}
	for _, s := range []string{"", "null", "{}", "[]", strings.Replace(string(b), "peer-probe", "unknown", 1), strings.Replace(string(b), "000", "abcg", 1), strings.Replace(string(b), "1", "2", 1)} {
		if _, ok := parseLAN([]byte(s)); ok {
			t.Fatal("accepted malformed packet")
		}
	}
}
