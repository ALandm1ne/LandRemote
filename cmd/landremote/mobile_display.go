package main

import (
	"encoding/binary"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
)

// The SCTP binding lasts for one transport epoch. Each selected display
// inside it needs a fresh input.Host and single-use MobileExecution.
// All fields are protected by pairedHostInput.mu.
type mobileDisplayBinding struct {
	transport       *input.Host
	slot            *input.MobileSlot
	paused, focused bool
	inputFloor      uint64
}

func (h *pairedHostInput) matchesEpochLocked(ih *input.Host) bool {
	if h.mobileDisplay.transport != nil {
		return h.mobileDisplay.transport == ih
	}
	return h.active == ih
}

// Only the host display worker may arm a replacement. Revocation, loss of
// focus, a changed desktop and arbitrary capture restarts remain terminal.
func (h *pairedHostInput) beginMobileSwitchLocked() {
	m, d := h.mobile, &h.mobileDisplay
	if m == nil || m.renew == nil || d.paused || !m.route() || m.execution.Closed() ||
		m.source.reply(m.now(), 1).State == media.LeaseRevoked || !h.mobileAuthorizedLocked() {
		return
	}
	d.inputFloor = max(d.inputFloor, m.inputEpoch.Load(), m.source.epoch<<32)
	d.paused = true
	m.revoke()
}

func (h *pairedHostInput) mobileAuthorizedLocked() bool {
	a := &h.access
	return !h.revoked && !a.peerLost && a.execution == nil && a.state.Desktop == hostaccess.UserDesktop &&
		a.instance != "" && a.state.Grant.Binding.Session == a.instance && a.state.Grant.OrdinaryInput && a.state.Grant.Paired
}

// The slot is released only after in-flight native input and any held
// edges have been neutralized. Never move the desktop underneath them.
func (h *pairedHostInput) mobileSwitchDrained() bool {
	h.mu.Lock()
	slot := h.mobileDisplay.slot
	h.mu.Unlock()
	if slot == nil {
		return true
	}
	until := time.Now().Add(750 * time.Millisecond)
	for slot.Busy() {
		if !time.Now().Before(until) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func (h *pairedHostInput) resumeMobileLocked() bool {
	old, d := h.mobile, &h.mobileDisplay
	if old == nil || !h.mobileAuthorizedLocked() || !old.route() || d.inputFloor >= ^uint64(0)-4 {
		return false
	}
	next := old.renew()
	if next == nil {
		return false
	}
	// Keep request counters monotonic for the SID. Do not inherit proofs,
	// leases, focus observations, pending challenges, or text targets.
	old.foreground.mu.Lock()
	next.foreground.seq = old.foreground.seq
	old.foreground.mu.Unlock()
	next.request.Store(old.request.Load())
	h.active.Disconnect()
	h.active = input.NewHostAt(h.dev, nil, d.inputFloor)
	if d.focused {
		_ = h.active.SetView(input.ViewState{Focused: true})
	}
	h.mobile = next
	d.paused = false
	return true
}

// Display and input use different ordered SCTP streams. Discard records
// still in flight for a retired input epoch, without applying or re-stamping
// them on the new execution. Other malformed records still fail closed.
func (d *mobileDisplayBinding) retired(msg webrtc.DataChannelMessage) bool {
	b := msg.Data
	if d.inputFloor == 0 || msg.IsString || len(b) < 9 {
		return false
	}
	var epoch uint64
	switch b[0] {
	case inputwire.MsgPresented, inputwire.MsgHeartbeat, inputwire.MsgInput, inputwire.MsgTextCommit:
		epoch = binary.BigEndian.Uint64(b[1:])
	case inputwire.MsgMobileGuard:
		g, err := inputwire.DecodeMobileGuard(false, b, inputwire.ControllerToHost)
		if err != nil {
			return false
		}
		epoch = g.InputEpoch
	}
	return epoch != 0 && epoch <= d.inputFloor
}
