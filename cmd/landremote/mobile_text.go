package main

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/wininput"
)

var mobileDeviceSlot input.MobileSlot

type mobileGeneration struct {
	slot       *input.MobileSlot
	renew      func() *mobileGeneration
	source     mobileSource
	foreground mobileForeground
	execution  *input.MobileExecution
	inputEpoch atomic.Uint64
	now        func() time.Time
	route      func() bool
	send       func([]byte) error
	text       *input.TextGuard
	focus      wininput.FocusObserver
	matches    func(uint64) bool
	unicode    func([]byte, func() bool) error
	request    atomic.Uint64
}

func (h *pairedHostInput) newMobileGeneration(ctx context.Context, cfg PairedVideoHostConfig, epoch uint64, send func([]byte) error, route func() bool) *mobileGeneration {
	if !h.scope.OrdinaryOnly || h.access.execution != nil || h.access.instance == "" || epoch == 0 {
		return nil
	}
	m := &mobileGeneration{now: h.now, send: send, route: route}
	m.foreground.now = m.now
	m.source.epoch = epoch
	device := h.dev
	pinned := func() bool {
		return h.access.session() == h.access.instance && h.access.desktop() == hostOrdinaryDesktop
	}
	slot := &mobileDeviceSlot
	watch, cancel := context.WithCancel(ctx)
	if cfg.Fixture != nil {
		slot = &cfg.Fixture.mobileSlot
		if cfg.Fixture.mobileSetup != nil {
			cfg.Fixture.mobileSetup(m)
		}
	} else {
		device = m.nativeDevice(watch, h.access.instance, cfg.CertifyTextTarget, h.scope.Text)
	}
	m.slot = slot
	m.execution = slot.Open(device, m.live, pinned, m.source.current)
	if m.execution == nil {
		cancel()
		return nil
	}
	m.foreground.close = func() { cancel(); m.execution.Close(); m.source.revoke() }
	if h.scope.Display {
		m.renew = func() *mobileGeneration { return h.newMobileGeneration(ctx, cfg, epoch, send, route) }
	}
	if h.scope.Text {
		m.text = input.NewTextGuard(&h.textLimit, inputwire.ValidateInteractiveTextInput)
	}
	return m
}
func (m *mobileGeneration) revoke() { m.foreground.revoke() }
func (m *mobileGeneration) live(epoch uint64) bool {
	return m.inputEpoch.Load() == epoch && m.route() && m.source.reply(m.now(), 1).State == media.LeaseRunning && m.foreground.live(epoch)
}
func (m *mobileGeneration) sendGuard(g inputwire.MobileGuard) error {
	b, err := inputwire.EncodeMobileGuard(g, inputwire.HostToController)
	if err != nil {
		return err
	}
	if !m.route() {
		return inputwire.ErrRoute
	}
	return m.send(b)
}
func (m *mobileGeneration) dispatch(h *input.Host, msg webrtc.DataChannelMessage) error {
	b := msg.Data
	if msg.IsString || len(b) == 0 || m.execution.Closed() || !m.route() {
		return inputwire.ErrWire
	}
	switch b[0] {
	case inputwire.MsgView:
		if len(b) != 3 || b[1] != 1 || b[2] != byte(input.Desktop) {
			return inputwire.ErrWire
		}
		return h.SetView(input.ViewState{Focused: true})
	case inputwire.MsgPresented:
		if err := inputwire.Dispatch(h, true, false, false, b); err != nil {
			return err
		}
		epoch, serial := binary.BigEndian.Uint64(b[1:]), binary.BigEndian.Uint64(b[9:])
		g := m.source.current()
		if epoch != m.inputEpoch.Load() || !m.foreground.present(epoch, inputwire.FrameRef{FrameSerial: serial, SourceRevision: g.SourceRevision, DisplayRevision: g.DisplayRevision}) {
			return input.ErrFrame
		}
		if c, ok := m.foreground.issue(); ok {
			return m.sendGuard(c)
		}
		return nil
	case inputwire.MsgHeartbeat, inputwire.MsgInput:
		return inputwire.Dispatch(h, true, false, false, b)
	case inputwire.MsgMobileGuard:
		g, err := inputwire.DecodeMobileGuard(false, b, inputwire.ControllerToHost)
		if err != nil || !h.ActivePresentation(g.InputEpoch) || g.InputEpoch != m.inputEpoch.Load() {
			return inputwire.ErrWire
		}
		if g.Op == inputwire.OpForegroundReply {
			if !m.foreground.accept(g) {
				return input.ErrFrame
			}
			return nil
		}
		if m.text == nil || !m.live(g.InputEpoch) {
			return input.ErrPaused
		}
		return m.guard(g)
	case inputwire.MsgTextCommit:
		if m.text == nil {
			return inputwire.ErrWire
		}
		c, err := inputwire.DecodeTextCommit(false, b)
		if err != nil {
			return err
		}
		defer clear(c.UTF8)
		return m.commit(h, c)
	default:
		return inputwire.ErrWire
	}
}
func (m *mobileGeneration) guard(g inputwire.MobileGuard) error {
	last := m.request.Load()
	if g.RequestSeq <= last || !m.request.CompareAndSwap(last, g.RequestSeq) {
		return inputwire.ErrWire
	}
	if g.Op == inputwire.OpCancelTarget {
		if !m.text.CancelTarget(g.TargetRef) {
			return input.ErrFrame
		}
		return nil
	}
	if !m.foreground.matches(g.FrameRef) {
		return input.ErrFrame
	}
	now := m.now()
	target := m.focus.Target(now, g.InputEpoch, g.FrameSerial)
	if target != 0 && (m.matches == nil || !m.matches(target)) {
		target = 0
	}
	out := inputwire.MobileGuard{RequestSeq: g.RequestSeq, InputEpoch: g.InputEpoch}
	switch g.Op {
	case inputwire.OpBindTarget:
		out.Op = inputwire.OpTargetBound
		out.TargetRef, out.Status = m.text.BindTarget(now, target)
		if out.Status == inputwire.StatusOK {
			out.RemainingMS = 30000
		}
	case inputwire.OpPrepareText:
		out.Op, out.Serial = inputwire.OpTextReady, g.Serial
		out.RemainingMS, out.Status = m.text.PrepareText(now, target, g.TargetRef, input.TextPreparation{Request: g.RequestSeq, Serial: g.Serial, Bytes: g.ByteCount, Units: g.UnitCount})
	default:
		return inputwire.ErrWire
	}
	return m.sendGuard(out)
}

func (m *mobileGeneration) commit(h *input.Host, c inputwire.TextCommit) error {
	if !h.ClaimMobile(c.InputEpoch) {
		return input.ErrPaused
	}
	defer m.execution.Finish()
	now := m.now()
	target := m.focus.Current(now)
	req, status := m.text.Consume(now, target, c.CommitSerial, c.UTF8)
	if req == 0 {
		return input.ErrFrame
	}
	if status == inputwire.StatusOK {
		match := func() bool {
			return m.matches != nil && m.matches(target) && m.live(c.InputEpoch) && !m.execution.Closed()
		}
		if m.unicode == nil || !match() {
			status = inputwire.StatusTargetChanged
		} else if err := m.unicode(c.UTF8, match); err != nil {
			if errors.Is(err, input.ErrPaused) {
				status = inputwire.StatusTargetChanged
			} else {
				status = inputwire.StatusUnknown
				m.execution.Quarantine()
			}
		}
	}
	err := m.sendGuard(inputwire.MobileGuard{Op: inputwire.OpTextResult, InputEpoch: c.InputEpoch, RequestSeq: req, Serial: c.CommitSerial, Status: status})
	if status == inputwire.StatusUnknown {
		return input.ErrDevice
	}
	return err
}
