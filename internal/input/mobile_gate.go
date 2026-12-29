package input

import "sync/atomic"

const (
	gateOpen uint32 = iota
	gateClaimed
	gateClosedInflight
	gateClosed
)

// MobileGate is single-use for one generation. Close never waits for an OS
// call. Only the transition to closed transfers ownership to cleanup.
type MobileGate struct {
	state   atomic.Uint32
	cleanup func()
}

func (g *MobileGate) Claim() bool  { return g.state.CompareAndSwap(gateOpen, gateClaimed) }
func (g *MobileGate) Closed() bool { return g.state.Load() >= gateClosedInflight }
func (g *MobileGate) Finish() {
	if g.state.CompareAndSwap(gateClaimed, gateOpen) {
		return
	}
	if g.state.CompareAndSwap(gateClosedInflight, gateClosed) && g.cleanup != nil {
		g.cleanup()
	}
}
func (g *MobileGate) Close() {
	for {
		switch g.state.Load() {
		case gateOpen:
			if g.state.CompareAndSwap(gateOpen, gateClosed) {
				if g.cleanup != nil {
					g.cleanup()
				}
				return
			}
		case gateClaimed:
			if g.state.CompareAndSwap(gateClaimed, gateClosedInflight) {
				return
			}
		default:
			return
		}
	}
}

// The host checks the receipt and foreground together at the execution
// boundary. Foreground is a memory-only predicate. All OS probes run outside mu.
func (h *Host) ClaimMobile(epoch uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.mobile
	return m != nil && h.gate(epoch) == nil && h.eligible() && m.foreground(epoch) && m.gate.Claim()
}
func (h *Host) EnableMobile(m *MobileExecution) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m == nil || h.mobile != nil || h.last.Serial != 0 || h.closed || h.ready || h.device == nil {
		return ErrPaused
	}
	h.mobile = m
	return nil
}
