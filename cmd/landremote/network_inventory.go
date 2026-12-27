package main

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"

	"landremote/internal/rendezvous"
)

// Generation zero never authorizes a socket, including at process startup.
var networkChanges atomic.Uint64

func networkGeneration() uint64 { return networkChanges.Load() + 1 }
func invalidateNetwork()        { networkChanges.Add(1) }

// One row per preferred source address. GUID is the only durable identifier.
// LUID, address-family-specific index and DNS belong to this sample alone.
type adapterSource struct {
	GUID, Interface, Description string
	LUID                         uint64
	IfIndex, Metric              uint32
	IP                           netip.Addr
	PrefixLen                    int
	Physical, ProxyTUN           bool
	DNS                          []netip.Addr
}

type AdapterSnapshot struct {
	NetworkGen  uint64
	Sources     []adapterSource
	AllLocalIPs map[netip.Addr]bool
}

func networkInventory() (AdapterSnapshot, error) {
	s := AdapterSnapshot{NetworkGen: networkGeneration(), AllLocalIPs: make(map[netip.Addr]bool)}
	if err := sampleAdapters(&s); err != nil || s.NetworkGen != networkGeneration() {
		return AdapterSnapshot{}, ErrEgressUnverified
	}
	// Keep selection stable if Windows reorders its address list.
	slices.SortFunc(s.Sources, func(a, b adapterSource) int { return a.IP.Compare(b.IP) })
	return s, nil
}

// The degraded watcher must also detect route-only changes. Volatile route
// lifetime counters are excluded so polling does not revoke healthy sessions.
func networkFingerprint() ([32]byte, error) {
	s, err := networkInventory()
	if err != nil {
		return [32]byte{}, err
	}
	rows, err := networkRouteKeys()
	if err != nil || s.NetworkGen != networkGeneration() {
		return [32]byte{}, ErrEgressUnverified
	}
	for _, row := range s.Sources {
		rows = append(rows, fmt.Sprintf("source:%#v", row))
	}
	for ip := range s.AllLocalIPs {
		rows = append(rows, "local:"+ip.String())
	}
	slices.Sort(rows)
	return sha256.Sum256([]byte(strings.Join(rows, "\n"))), nil
}

func classifySource(a *adapterSource) {
	c := rendezvous.Candidate{Interface: a.Interface, Description: a.Description, IP: a.IP, Physical: a.Physical}
	var defaults rendezvous.CandidateFilter
	a.ProxyTUN = defaults.Evaluate(c).Reason == "proxy_tun"
	// A virtual-looking alias may narrow hardware eligibility. It can never
	// grant permission. In particular a renamed TUN cannot become physical.
	a.Physical = a.Physical && !c.Mesh() && !a.ProxyTUN
}
