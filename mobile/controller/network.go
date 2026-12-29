package controller

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"

	"landremote/internal/clientcore"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

// Each operation retains one immutable authority. Canceling it fences both
// outstanding dials and retries, even if a subsequent address is identical.
type networkAuthority struct {
	ctx        context.Context
	revoke     context.CancelFunc
	generation uint64
	native     *snapshotNet
}

func newAuthority(generation uint64, native *snapshotNet) *networkAuthority {
	ctx, cancel := context.WithCancel(context.Background())
	return &networkAuthority{ctx: ctx, revoke: cancel, generation: generation, native: native}
}

type networkSnapshot struct {
	Generation uint64   `json:"generation"`
	Interface  string   `json:"interface"`
	Addresses  []string `json:"addresses"`
}

func (c *Client) setNetwork(raw []byte) string {
	var snapshot networkSnapshot
	var native *snapshotNet
	if string(raw) != "null" {
		if viewerwire.DecodeStrictJSON(raw, &snapshot) != nil || snapshot.Generation == 0 {
			return invalid
		}
		native = snapshot.network()
		if native == nil {
			return invalid
		}
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	old := c.network
	if native != nil && snapshot.Generation <= old.generation {
		c.mu.Unlock()
		return invalid
	}
	// A revoked generation must never fall back to OS discovery. Only a
	// newer native approval can resume traffic on this client.
	next := newAuthority(max(snapshot.Generation, old.generation), native)
	if native == nil {
		next.revoke()
	}
	old.revoke()
	c.networkRevision++
	c.network = next
	if c.sink != nil {
		c.sink.stopped = true
	}
	session := c.runtime.Current()
	c.mu.Unlock()
	if session != nil {
		session.BeginClose()
	}
	return success
}

// stdnet's socket methods are independent of its interface cache. Supply
// only LinkProperties data, including when Android denies netlink access.
type snapshotNet struct {
	stdnet.Net
	nic *transport.Interface
}

var _ transport.Net = (*snapshotNet)(nil)

func (s networkSnapshot) network() *snapshotNet {
	if s.Interface == "" || strings.TrimSpace(s.Interface) != s.Interface || utf8.RuneCountInString(s.Interface) > 64 ||
		strings.IndexFunc(s.Interface, unicode.IsControl) >= 0 || len(s.Addresses) < 1 || len(s.Addresses) > 16 {
		return nil
	}
	// The index is local to this single-interface inventory. Only unscoped
	// addresses are permitted, so no OS interface index is used for routing.
	nic := transport.NewInterface(net.Interface{Index: 1, Name: s.Interface, Flags: net.FlagUp | net.FlagRunning})
	for _, value := range s.Addresses {
		p, err := netip.ParsePrefix(value)
		if err != nil {
			ip, err := netip.ParseAddr(value)
			if err != nil || ip.Zone() != "" {
				return nil
			}
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
		ip := p.Addr()
		if ip.Is4In6() || !rendezvous.ValidExternalAddress(ip) {
			return nil
		}
		nic.AddAddress(&net.IPNet{IP: ip.AsSlice(), Mask: net.CIDRMask(p.Bits(), ip.BitLen())})
	}
	return &snapshotNet{nic: nic}
}

func (n *snapshotNet) Interfaces() ([]*transport.Interface, error) {
	return []*transport.Interface{n.nic}, nil
}
func (n *snapshotNet) InterfaceByName(name string) (*transport.Interface, error) {
	if name != n.nic.Name {
		return nil, transport.ErrInterfaceNotFound
	}
	return n.nic, nil
}
func (n *snapshotNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	if index != n.nic.Index {
		return nil, transport.ErrInterfaceNotFound
	}
	return n.nic, nil
}

type networkPolicy struct {
	profile   rendezvous.SignalProfile
	authority *networkAuthority
}

func (n networkPolicy) loopback() bool {
	p := n.profile
	return p.ID != "" && !p.AllowProxyTUN && len(p.AllowedInterfaces) == 0 && slices.Equal(p.AllowedCIDRs, []string{"127.0.0.0/8"})
}

func (n networkPolicy) filter() (*rendezvous.CandidateFilter, error) {
	p := n.profile
	if len(p.AllowedInterfaces)+len(p.AllowedCIDRs) == 0 {
		// Native approval already restricts discovery to exactly one interface.
		if n.authority != nil && n.authority.native != nil {
			p.AllowedInterfaces = []string{"*"}
		} else {
			p.AllowedInterfaces = []string{"en[0-9]*", "eth[0-9]*", "enp[0-9]*", "ens[0-9]*", "wl[ao]*", "wi-fi", "ethernet"}
		}
	}
	return rendezvous.NewCandidateFilter(rendezvous.CandidatePolicy{
		AllowedInterfaces: p.AllowedInterfaces, AllowedCIDRs: p.AllowedCIDRs, AllowProxyTUN: p.AllowProxyTUN,
	})
}

func (n networkPolicy) interfaces() ([]*transport.Interface, error) {
	if a := n.authority; a != nil {
		if a.ctx.Err() != nil {
			return nil, rendezvous.ErrEgressUnverified
		}
		if a.native != nil {
			return a.native.Interfaces()
		}
	}
	nw, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return nw.Interfaces()
}

// family is 0 for LAN ICE (prefer IPv4), or the destination bit length
// for TCP. Local and remote policy checks are intentionally separate.
func (n networkPolicy) source(ctx context.Context, filter *rendezvous.CandidateFilter, family int, allowPublic bool) (rendezvous.Candidate, error) {
	var selected rendezvous.Candidate
	interfaces, err := n.interfaces()
	if err != nil {
		return selected, rendezvous.ErrEgressUnverified
	}
	loopback := n.loopback()
	for _, nic := range interfaces {
		if err := ctx.Err(); err != nil {
			return selected, err
		}
		if nic.Flags&net.FlagUp == 0 || (nic.Flags&net.FlagLoopback != 0) != loopback {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			ip := prefix.Addr()
			if err != nil || ip.Is4In6() || family != 0 && ip.BitLen() != family {
				continue
			}
			candidate := rendezvous.Candidate{Interface: nic.Name, IP: ip}
			if loopback {
				if !ip.Is4() || !ip.IsLoopback() {
					continue
				}
			} else if !rendezvous.ValidExternalAddress(ip) || !allowPublic && !ip.IsPrivate() || !filter.Evaluate(candidate).Allow {
				continue
			}
			selected = candidate
			if ip.Is4() || family != 0 {
				return selected, nil
			}
		}
	}
	if !selected.IP.IsValid() {
		return selected, rendezvous.ErrEgressUnverified
	}
	return selected, nil
}

func (n networkPolicy) Resolve(ctx context.Context, id string) (clientcore.NetworkPolicySnapshot, error) {
	var snapshot clientcore.NetworkPolicySnapshot
	if id != n.profile.ID || len(n.profile.ICEServers) != 0 {
		return snapshot, clientcore.ErrNegotiation
	}
	filter, err := n.filter()
	if err != nil {
		return snapshot, err
	}
	local, err := n.source(ctx, filter, 0, false)
	if err != nil {
		return snapshot, err
	}
	mode := clientcore.LegacyLAN
	if id != "" {
		mode = clientcore.Configured
	}
	allow := func(ap netip.AddrPort) bool {
		a := ap.Addr()
		if ap.Port() == 0 || a.BitLen() != local.IP.BitLen() || n.authority != nil && n.authority.ctx.Err() != nil {
			return false
		}
		if local.IP.IsLoopback() {
			return a == local.IP
		}
		return a.IsPrivate() && filter.AllowsPeerAddress(a)
	}
	return clientcore.NetworkPolicySnapshot{Mode: mode, ProfileID: id, Interface: local.Interface, LocalEndpoint: local.IP, CandidateFilter: allow}, nil
}
