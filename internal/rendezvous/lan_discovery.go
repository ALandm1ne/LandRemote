package rendezvous

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

const (
	LANDiscoveryMulticastAddr = "239.255.76.82:51271"
	LANDiscoveryPort          = 51271
	lanLimit                  = 1024
	// Each tag costs 35 JSON bytes, in addition to the header and nonces.
	lanChunk    = 25
	pairDomain  = "landremote-lan-pair-v1\x00"
	replyDomain = "landremote-lan-peer-reply-v1\x00"
)

// LANPacketTransport is owned by the caller. ReadFrom must honor cancellation.
type LANPacketTransport interface {
	ReadFrom(context.Context) ([]byte, netip.AddrPort, error)
	Broadcast([]byte) error
	SendTo([]byte, netip.AddrPort) error
	Close() error
}

type lanPacket struct {
	Version int      `json:"v"`
	Type    string   `json:"t"`
	Probe   string   `json:"pn,omitempty"`
	Nonce   string   `json:"n"`
	Port    uint16   `json:"port,omitempty"`
	Tag     string   `json:"tag,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

func lanHex(s string, n int) bool {
	if len(s) != 2*n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func parseLAN(b []byte) (lanPacket, bool) {
	var p lanPacket
	if len(b) > lanLimit || json.Unmarshal(b, &p) != nil || p.Version != 1 {
		return p, false
	}
	switch p.Type {
	case "pair-probe", "peer-probe":
		return p, lanHex(p.Nonce, 16) && p.Probe == "" && p.Port == 0 && p.Tag == "" && p.Tags == nil
	case "pair-beacon":
		return p, p.Port != 0 && lanHex(p.Nonce, 12) && (p.Probe == "" || lanHex(p.Probe, 16)) && lanHex(p.Tag, 16) && p.Tags == nil
	case "peer-reply":
		if p.Port == 0 || !lanHex(p.Nonce, 12) || !lanHex(p.Probe, 16) || p.Tag != "" || len(p.Tags) == 0 || len(p.Tags) > 32 {
			return p, false
		}
		for _, tag := range p.Tags {
			if !lanHex(tag, 16) {
				return p, false
			}
		}
		return p, true
	}
	return p, false
}

func (p lanPacket) mac(domain string, key []byte) string {
	msg := binary.BigEndian.AppendUint16([]byte(domain+p.Probe+"\x00"+p.Nonce), p.Port)
	return hex.EncodeToString(directPairMAC(key, msg)[:16])
}

// PairwiseLANKey binds the shared secret to the two pinned Ed25519 identities.
func PairwiseLANKey(id *Identity, peer ed25519.PublicKey) ([]byte, error) {
	pub, err := statusRecipient(peer)
	if err != nil {
		return nil, err
	}
	priv, err := identityX25519(id)
	if err != nil {
		return nil, err
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, err
	}
	a, b := id.DeviceID, DeviceIDFromPublic(peer)
	info := "landremote-lan-peer-v1\x00" + min(a, b) + "\x00" + max(a, b)
	key := make([]byte, 32)
	_, err = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte(info)), key)
	return key, err
}

func lanAllowed(ip netip.Addr, filter func(netip.Addr) bool) bool {
	if !ip.IsValid() || ip.Is4In6() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip.IsPrivate() || ip.Is6() && ip.IsLinkLocalUnicast() {
		return filter == nil || filter(ip)
	}
	return filter != nil && (meshCGNAT.Contains(ip) || testing.Testing() && ip.IsLoopback()) && filter(ip)
}

type lanEvent struct {
	packet lanPacket
	src    netip.AddrPort
	err    error
}

// Keep timers responsive even on a quiet network. A bounded queue applies
// backpressure before decoding more input.
func lanEvents(ctx context.Context, t LANPacketTransport, allow func(netip.Addr) bool) <-chan lanEvent {
	events := make(chan lanEvent, 8)
	go func() {
		for ctx.Err() == nil {
			b, src, err := t.ReadFrom(ctx)
			var p lanPacket
			if err == nil {
				if src.Port() == 0 || !lanAllowed(src.Addr(), allow) {
					continue
				}
				var ok bool
				if p, ok = parseLAN(b); !ok {
					continue
				}
			}
			select {
			case events <- lanEvent{p, src, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return events
}

func sendLAN(t LANPacketTransport, p lanPacket, dst netip.AddrPort) {
	b, err := json.Marshal(p)
	if err != nil || len(b) > lanLimit {
		return
	}
	if dst.IsValid() {
		_ = t.SendTo(b, dst)
	} else {
		_ = t.Broadcast(b)
	}
}

func probeLAN(t LANPacketTransport, kind string) string {
	nonce, err := RandomHex(16)
	if err == nil {
		sendLAN(t, lanPacket{Version: 1, Type: kind, Nonce: nonce}, netip.AddrPort{})
	}
	return nonce
}

func AdvertiseDirectPairLAN(ctx context.Context, t LANPacketTransport, code string, tcpPort int) error {
	norm, err := NormalizePairCode(code)
	if err != nil {
		return err
	}
	if tcpPort < 1 || tcpPort > 65535 {
		return errors.New("invalid LAN pairing port")
	}
	key := pairMACKey(norm)
	beacon := func(probe string, dst netip.AddrPort) {
		n, err := RandomHex(12)
		if err != nil || ctx.Err() != nil {
			return
		}
		p := lanPacket{Version: 1, Type: "pair-beacon", Nonce: n, Probe: probe, Port: uint16(tcpPort)}
		p.Tag = p.mac(pairDomain, key)
		sendLAN(t, p, dst)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The transport already enforces the active profile on receive.
	events := lanEvents(ctx, t, func(ip netip.Addr) bool { return true })
	tick := time.NewTicker(1200 * time.Millisecond)
	defer tick.Stop()
	beacon("", netip.AddrPort{})
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			beacon("", netip.AddrPort{})
		case e := <-events:
			if e.err != nil {
				return e.err
			}
			if e.packet.Type == "pair-probe" && !time.Now().Before(next) {
				next = time.Now().Add(100 * time.Millisecond)
				beacon(e.packet.Nonce, e.src)
			}
		}
	}
}

func DiscoverDirectPairLAN(ctx context.Context, t LANPacketTransport, code string, allow func(netip.Addr) bool) (netip.AddrPort, error) {
	norm, err := NormalizePairCode(code)
	if err != nil {
		return netip.AddrPort{}, err
	}
	key := pairMACKey(norm)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := lanEvents(ctx, t, allow)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	nonce := probeLAN(t, "pair-probe")
	for {
		select {
		case <-ctx.Done():
			return netip.AddrPort{}, ctx.Err()
		case <-tick.C:
			nonce = probeLAN(t, "pair-probe")
		case e := <-events:
			if e.err != nil {
				return netip.AddrPort{}, e.err
			}
			p := e.packet
			if p.Type == "pair-beacon" && (p.Probe == "" || p.Probe == nonce) && hmac.Equal([]byte(p.Tag), []byte(p.mac(pairDomain, key))) {
				return netip.AddrPortFrom(e.src.Addr(), p.Port), nil
			}
		}
	}
}

// LANDiscoveryService can act in both roles. A verified tag is only a dial
// hint. The direct handshake and signed status still determine presence.
type LANDiscoveryService struct {
	Identity     *Identity
	Peers        func() ([]PeerRecord, error)
	Port         uint16
	AllowAddr    func(netip.Addr) bool
	OnDiscovered func(string, netip.AddrPort)
	Online       func(string) bool
	wake         chan struct{}
}

func NewLANDiscoveryService(id *Identity, peers func() ([]PeerRecord, error)) *LANDiscoveryService {
	return &LANDiscoveryService{Identity: id, Peers: peers, wake: make(chan struct{}, 1)}
}

func (s *LANDiscoveryService) ProbeNow() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Refresh authorization on every exchange. Cache only the expensive key
// agreement, indexed by the hash of the pinned public key.
func (s *LANDiscoveryService) keys(eligible func(PeerRecord) bool, cache map[string][]byte) map[string][]byte {
	peers, err := s.Peers()
	if err != nil {
		return nil
	}
	keys := make(map[string][]byte)
	for _, peer := range peers {
		if peer.IsRevoked() || !eligible(peer) {
			continue
		}
		pub, err := peer.PublicKey()
		if err != nil {
			continue
		}
		key := cache[peer.DeviceID]
		if key == nil {
			key, err = PairwiseLANKey(s.Identity, pub)
			if err != nil {
				continue
			}
			cache[peer.DeviceID] = key
		}
		keys[peer.DeviceID] = key
	}
	return keys
}

// Drain one datagram per interval, without blocking the controller role on
// large peer lists. Never queue another probe behind the current batch.
type lanReplyBatch struct {
	dst   netip.AddrPort
	probe string
	keys  map[string][]byte
}

func (b *lanReplyBatch) send(t LANPacketTransport, port uint16) {
	nonce, err := RandomHex(12)
	if err != nil {
		b.keys = nil
		return
	}
	p := lanPacket{Version: 1, Type: "peer-reply", Probe: b.probe, Nonce: nonce, Port: port}
	for id, key := range b.keys {
		p.Tags = append(p.Tags, p.mac(replyDomain, key))
		delete(b.keys, id)
		if len(p.Tags) == lanChunk {
			break
		}
	}
	if len(p.Tags) != 0 {
		sendLAN(t, p, b.dst)
	}
}

func (s *LANDiscoveryService) Run(ctx context.Context, t LANPacketTransport) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := lanEvents(ctx, t, s.AllowAddr)
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	cache := make(map[string][]byte)
	var probe string
	var lastProbe time.Time
	var batch lanReplyBatch
	var nextReply <-chan time.Time
	var replies int
	seen := make(map[string]bool)
	// Coalesce watch bursts, retaining one trailing request for newly paired hosts.
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wake:
			timer.Reset(time.Until(lastProbe.Add(3 * time.Second)))
		case <-tick.C:
			for id := range s.keys(PeerRecord.CanControlHost, cache) {
				if s.Online == nil || !s.Online(id) {
					s.ProbeNow()
					break
				}
			}
		case <-timer.C:
			if len(s.keys(PeerRecord.CanControlHost, cache)) != 0 {
				lastProbe = time.Now()
				probe = probeLAN(t, "peer-probe")
				clear(seen)
				replies = 0
			}
		case <-nextReply:
			nextReply = nil
			if len(batch.keys) != 0 {
				batch.send(t, s.Port)
				nextReply = time.After(100 * time.Millisecond)
			}
		case e := <-events:
			if e.err != nil {
				return e.err
			}
			p := e.packet
			switch p.Type {
			case "peer-probe":
				if s.Port == 0 || nextReply != nil {
					continue
				}
				batch = lanReplyBatch{e.src, p.Nonce, s.keys(PeerRecord.CanBeControlledBy, cache)}
				batch.send(t, s.Port)
				nextReply = time.After(100 * time.Millisecond)
			case "peer-reply":
				if p.Probe != probe || time.Since(lastProbe) > 5*time.Second || replies >= 128 || s.OnDiscovered == nil || seen[p.Nonce] {
					continue
				}
				// Count packets before reading the store, but only consume a
				// nonce after authentication. A damaged copy may arrive first.
				replies++
				for id, key := range s.keys(PeerRecord.CanControlHost, cache) {
					expected := p.mac(replyDomain, key)
					for _, tag := range p.Tags {
						if hmac.Equal([]byte(expected), []byte(tag)) {
							seen[p.Nonce] = true
							s.OnDiscovered(id, netip.AddrPortFrom(e.src.Addr(), p.Port))
							break
						}
					}
				}
			}
		}
	}
}

// ListenMulticastUDP enables SO_REUSEADDR on Windows. Use separate,
// interface-bound ephemeral sockets for probes and their unicast replies:
// two local consumers of the shared port cannot reliably demultiplex unicast.
type lanBinding struct {
	conn      *net.UDPConn
	prefix    netip.Prefix
	broadcast netip.Addr
}

type lanDatagram struct {
	data []byte
	src  netip.AddrPort
}

type udpLAN struct {
	group    netip.AddrPort
	bindings []lanBinding
	sockets  []*net.UDPConn
	incoming chan lanDatagram
	done     chan struct{}
	once     sync.Once
	workers  sync.WaitGroup
}

func OpenLANTransport(port int, filter func(netip.Addr) bool, sources ...netip.Addr) (LANPacketTransport, error) {
	if testing.Testing() || port < 1 || port > 65535 {
		return nil, errors.New("LAN sockets disabled or invalid port")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	group := netip.AddrPortFrom(netip.MustParseAddrPort(LANDiscoveryMulticastAddr).Addr(), uint16(port))
	u := &udpLAN{group: group, incoming: make(chan lanDatagram, 64), done: make(chan struct{})}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		joined := false
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			ip := prefix.Addr()
			if err != nil || !ip.Is4() || len(sources) > 0 && !slices.Contains(sources, ip) || !(ip.IsPrivate() || meshCGNAT.Contains(ip)) || !lanAllowed(ip, filter) {
				continue
			}
			tx, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
			if err != nil {
				continue
			}
			u.bindings = append(u.bindings, lanBinding{tx, prefix, lanBroadcast(prefix)})
			u.sockets = append(u.sockets, tx)
			if !joined {
				if rx, err := net.ListenMulticastUDP("udp4", &iface, net.UDPAddrFromAddrPort(group)); err == nil {
					u.sockets = append(u.sockets, rx)
					joined = true
				}
			}
		}
	}
	if len(u.bindings) == 0 {
		return nil, errors.New("no available LAN interface")
	}
	if len(u.sockets) == len(u.bindings) {
		// A multicast join can fail even if directed broadcasts still work.
		if rx, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port}); err == nil {
			u.sockets = append(u.sockets, rx)
		} else {
			log.Print("LAN discovery: shared UDP port unavailable, using ephemeral probes")
		}
	}
	for _, c := range u.sockets {
		u.workers.Go(func() { u.receive(c, filter) })
	}
	return u, nil
}

func lanBroadcast(prefix netip.Prefix) netip.Addr {
	if prefix.Bits() >= 31 {
		return netip.Addr{}
	}
	b := prefix.Addr().As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])|(^uint32(0)>>prefix.Bits()))
	ip := netip.AddrFrom4(b)
	if !ip.IsPrivate() && !meshCGNAT.Contains(ip) {
		return netip.Addr{}
	}
	return ip
}

func (u *udpLAN) binding(ip netip.Addr) *net.UDPConn {
	for _, b := range u.bindings {
		if b.prefix.Contains(ip) && ip != b.broadcast && ip != b.prefix.Addr() {
			return b.conn
		}
	}
	return nil
}

func (u *udpLAN) receive(c *net.UDPConn, filter func(netip.Addr) bool) {
	var buf [lanLimit + 1]byte
	for {
		n, src, err := c.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Windows can report a truncated datagram or ICMP error on UDP reads.
			select {
			case <-u.done:
				return
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if n > lanLimit || u.binding(src.Addr()) == nil || !lanAllowed(src.Addr(), filter) {
			continue
		}
		select {
		case u.incoming <- lanDatagram{append([]byte(nil), buf[:n]...), src}:
		case <-u.done:
			return
		default:
		}
	}
}

func (u *udpLAN) ReadFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	case <-u.done:
		return nil, netip.AddrPort{}, net.ErrClosed
	case d := <-u.incoming:
		return d.data, d.src, nil
	}
}

func (u *udpLAN) Broadcast(payload []byte) error {
	if len(payload) > lanLimit {
		return errors.New("oversize LAN packet")
	}
	sent := false
	for _, b := range u.bindings {
		for _, ip := range []netip.Addr{u.group.Addr(), b.broadcast} {
			if ip.IsValid() {
				_, err := b.conn.WriteToUDPAddrPort(payload, netip.AddrPortFrom(ip, u.group.Port()))
				sent = sent || err == nil
			}
		}
	}
	if !sent {
		return errors.New("no LAN broadcast route")
	}
	return nil
}

func (u *udpLAN) SendTo(payload []byte, dst netip.AddrPort) error {
	c := u.binding(dst.Addr())
	if c == nil || len(payload) > lanLimit {
		return errors.New("invalid LAN datagram")
	}
	_, err := c.WriteToUDPAddrPort(payload, dst)
	return err
}

func (u *udpLAN) Close() error {
	u.once.Do(func() {
		close(u.done)
		for _, c := range u.sockets {
			c.Close()
		}
		u.workers.Wait()
	})
	return nil
}
