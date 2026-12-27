package main

import "sync"

// EpochAuthGate linearizes the final activation and all revocations, including
// Pion callbacks. Consumers check Active before publishing privileged state.
type EpochAuthGate struct {
	mu                 sync.Mutex
	epoch, routeGen    uint64
	pair               PairGen
	revoked, activated bool
	reason             string
}

func (g *EpochAuthGate) Revoke(reason string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.revoked {
		return false
	}
	g.revoked, g.reason = true, reason
	return true
}

// Only the bounded state transition runs under the gate. A notification may
// block or call back into Revoke. It conveys no continuing authority.
func (g *EpochAuthGate) TryActivate(epoch, routeGen uint64, pair PairGen, onActivate func()) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	if g.revoked || g.activated || g.epoch != epoch || g.routeGen != routeGen || g.pair != pair {
		g.mu.Unlock()
		return false
	}
	g.activated = true
	g.mu.Unlock()
	if onActivate != nil {
		onActivate()
	}
	return true
}

func (g *EpochAuthGate) Revoked() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.revoked
}

func (g *EpochAuthGate) Active() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.activated && !g.revoked
}
