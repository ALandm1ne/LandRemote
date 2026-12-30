package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/winmedia"
)

var errControlMode = errors.New("invalid desktop control mode")
var errInputChannelClosed = errors.New("verified input channel closed")

func validControlMode(m string) bool { return m == "" || m == "sim" || m == "desktop" }
func viewerMode(m string) winmedia.ViewerMode {
	switch m {
	case "sim":
		return winmedia.ViewerControlSim
	case "desktop":
		return winmedia.ViewerControlLive
	}
	return winmedia.ViewerReadOnly
}

// Headless integration seam. A pattern source must supply BOTH its geometry
// and a device. No CLI or IPC message can construct these options.
type videoFixture struct {
	mobileSlot    input.MobileSlot
	mobileSetup   func(*mobileGeneration)
	mobileChannel func(*webrtc.DataChannel)
	testRect      *input.Rect
	testDevice    input.Device
	cursor        input.CursorSource
	peer          func(*webrtc.PeerConnection)
	viewer        func(*viewerInput)
	host          func(*hostInput)
	shown         func([]byte, bool, winmedia.FrameTag, bool) bool
	observed      func(byte, error)
}

// Refuse SCTP negotiation itself in read-only mode, not just input messages.
type readOnlyVideo struct{ Signaling }

func (s readOnlyVideo) Receive(ctx context.Context) (signal, error) {
	m, e := s.Signaling.Receive(ctx)
	if e == nil && (m.Kind == "offer" || m.Kind == "answer") && strings.Contains("\n"+m.SDP, "\nm=application ") {
		return signal{}, errors.New("read-only video does not accept data channels")
	}
	return m, e
}

type hostInput struct {
	host                           *input.Host
	memory                         *inputtest.Memory
	policy                         pairPolicy
	log                            winmedia.LogFunc
	mu                             sync.Mutex // serialize grant vs permanent local denial for this session
	revoked                        bool
	ordinary                       func() bool
	policyGeneration               string
	selectedDesktop, deviceBlocked bool
}

func newHostInput(o videoOptions) (*hostInput, error) {
	if o.policy == "" {
		o.policy = defaultPolicy
	}
	generation, err := o.policy.snapshot()
	if err != nil {
		return nil, err
	}
	var dev input.Device
	if o.test != nil {
		if o.test.testDevice == nil || o.test.testRect == nil || o.source != "pattern" || o.visible {
			return nil, errors.New("invalid headless input fixture")
		}
		dev = o.test.testDevice
	} else {
		if o.source != "desktop" {
			return nil, errors.New("desktop control requires --source desktop")
		}
		if o.ControlMode == "sim" {
			dev = new(inputtest.Memory)
		} else if o.liveDevice != nil {
			dev = o.liveDevice()
		} else {
			return nil, input.ErrDevice
		}
	}
	h := &hostInput{host: input.NewHost(dev, nil), policy: o.policy, policyGeneration: generation, log: o.log}
	h.ordinary = func() bool { return residentDesktopState() == hostOrdinaryDesktop }
	if o.test != nil {
		h.ordinary = func() bool { return true }
	}
	if o.ControlMode == "sim" {
		h.memory, _ = dev.(*inputtest.Memory)
	}
	return h, nil
}
func (h *hostInput) selected(r input.Rect, owner input.CursorOwner) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.checkPolicyLocked() != nil {
		return nil
	}
	if !h.ordinary() {
		h.suspendLocked()
		return winmedia.ErrOrdinaryDesktopUnavailable
	}
	h.selectedDesktop, h.deviceBlocked = true, false
	h.host.SelectCapture(r, owner)
	h.host.Grant()
	return nil
}
func (h *hostInput) issue() (winmedia.FrameTag, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.eligibleLocked() {
		return winmedia.FrameTag{}, false
	}
	if h.deviceBlocked {
		h.host.Grant()
		h.deviceBlocked = false
	}
	f, ok := h.host.IssueFrame()
	return winmedia.FrameTag(f), ok
}
func (h *hostInput) suspendLocked() {
	if h.selectedDesktop {
		h.host.Revoke()
		h.selectedDesktop, h.deviceBlocked = false, false
	}
}
func (h *hostInput) suspend() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.suspendLocked()
}
func (h *hostInput) needsSelection() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.revoked && !h.selectedDesktop
}
func (h *hostInput) checkPolicyLocked() error {
	if h.revoked {
		return errRevoked
	}
	generation, err := h.policy.snapshot()
	if err == nil && generation != h.policyGeneration {
		err = errRevoked
	}
	if err != nil {
		h.denyLocked()
	}
	return err
}
func (h *hostInput) eligibleLocked() bool {
	if h.checkPolicyLocked() != nil || !h.selectedDesktop {
		return false
	}
	if !h.ordinary() {
		h.suspendLocked()
		return false
	}
	return true
}
func (h *hostInput) dispatch(bound bool, m webrtc.DataChannelMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !bound {
		return inputwire.ErrRoute
	}
	if !h.eligibleLocked() && (len(m.Data) == 0 || m.Data[0] != inputwire.MsgView) {
		return input.ErrPaused
	}
	err := dispatchDesktopInput(h.host, true, m)
	if errors.Is(err, input.ErrDevice) {
		h.deviceBlocked = true
	}
	return err
}
func (h *hostInput) isRevoked() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.revoked }
func (h *hostInput) denyLocked() {
	if !h.revoked {
		h.host.Revoke()
		h.revoked = true
		h.log("control revoked locally; session continues read-only")
	}
}
func (h *hostInput) localRevoke() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.denyLocked()
	return h.policy.set(true)
}
func (h *hostInput) watchPolicy(ctx context.Context) error {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			h.mu.Lock()
			if h.revoked {
				h.mu.Unlock()
				return nil
			}
			err := h.checkPolicyLocked()
			h.mu.Unlock()
			if errors.Is(err, errRevoked) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
}
func (h *hostInput) close() {
	h.host.Disconnect()
	if h.memory != nil {
		s := h.memory.State()
		h.log(fmt.Sprintf("input-sim summary: applied=%d releases=%d neutral=%t", s.Applied, s.Releases, s.Neutral()))
	}
}

// Register callbacks before negotiation. Exactly one eligible channel can ever
// become bound, even if it closes or the peer offers a duplicate with its label.
type inputChannel struct {
	open  chan *webrtc.DataChannel
	bound atomic.Bool
}

func orderedInput(d *webrtc.DataChannel) bool {
	return d.Label() == inputwire.Label && d.Ordered() && d.MaxPacketLifeTime() == nil && d.MaxRetransmits() == nil
}

func createInputChannel(pc *webrtc.PeerConnection, gaming bool) (*webrtc.DataChannel, error) {
	var init *webrtc.DataChannelInit
	if gaming {
		protocol := gameProtocol
		init = &webrtc.DataChannelInit{Protocol: &protocol}
	}
	return pc.CreateDataChannel(inputwire.Label, init)
}

func dispatchDesktopInput(h *input.Host, verified bool, m webrtc.DataChannelMessage) error {
	if len(m.Data) > 0 && (m.Data[0] == inputwire.MsgTextCommit || m.Data[0] == inputwire.MsgMobileGuard || gamePacket(m.Data)) {
		return inputwire.ErrWire
	}
	if len(m.Data) > 0 && m.Data[0] == input.MsgLockKeys {
		if !verified || h == nil {
			return inputwire.ErrRoute
		}
		if m.IsString {
			return inputwire.ErrWire
		}
		epoch, k, err := input.DecodeLockKeys(m.Data)
		if err != nil {
			return inputwire.ErrWire
		}
		return h.SyncLockKeys(epoch, k)
	}
	return inputwire.Dispatch(h, verified, false, m.IsString, m.Data)
}
func prepareInput(ctx context.Context, pc *webrtc.PeerConnection, h *hostInput, o videoOptions, fail func(error)) (*inputChannel, error) {
	c := &inputChannel{open: make(chan *webrtc.DataChannel, 1)}
	install := func(d *webrtc.DataChannel) {
		d.OnClose(func() {
			c.bound.Store(false)
			if h != nil {
				h.host.Disconnect()
			}
			if ctx.Err() == nil {
				fail(errInputChannelClosed)
			}
		})
		d.OnOpen(func() { c.open <- d })
	}
	if o.viewer {
		d, e := createInputChannel(pc, false)
		if e != nil {
			return nil, e
		}
		install(d)
	} else {
		var claimed atomic.Bool
		pc.OnDataChannel(func(d *webrtc.DataChannel) {
			if !orderedInput(d) || !claimed.CompareAndSwap(false, true) {
				return
			}
			d.OnMessage(func(m webrtc.DataChannelMessage) {
				err := h.dispatch(c.bound.Load(), m)
				if o.test != nil && o.test.observed != nil && len(m.Data) > 0 {
					o.test.observed(m.Data[0], err)
				}
			})
			install(d)
		})
	}
	return c, nil
}
func (c *inputChannel) verify(ctx context.Context, s Signaling, viewer bool, ep endpoint, peer netip.Addr, rtp videoPath) (*webrtc.DataChannel, error) {
	var d *webrtc.DataChannel
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d = <-c.open:
	}
	if !orderedInput(d) || d.Transport() == nil {
		return nil, inputwire.ErrRoute
	}
	o, e := observeTransport(d.Transport().Transport(), ep, peer)
	if e != nil || o.video() != rtp {
		return nil, inputwire.ErrRoute
	}
	// Viewer waits for the host's reciprocal confirmation; its initial focus
	// transition cannot race a host that hasn't verified/bound its channel yet.
	m := signal{Kind: "input-path", Path: &rtp}
	if viewer {
		if e = s.Send(m); e != nil {
			return nil, e
		}
	}
	other, e := expect(ctx, s, m.Kind)
	if e != nil {
		return nil, e
	}
	if other.Path == nil || other.SDP != "" || other.Endpoints != nil || other.Path.Local != rtp.Remote || other.Path.Remote != rtp.Local || d.ReadyState() != webrtc.DataChannelStateOpen {
		return nil, inputwire.ErrRoute
	}
	c.bound.Store(true)
	if !viewer {
		if e = s.Send(m); e != nil {
			c.bound.Store(false)
			return nil, e
		}
	}
	return d, nil
}

// Presentation, focus, user edges and heartbeat sends share one order. A loss
// erects an epoch floor; a delayed decoder output cannot resume an old drag.
type viewerInput struct {
	mu             sync.Mutex
	gameChannel    bool        // peer opted into the combined input profile
	game           *viewerGame // owned by mu, never reused across attachments
	send           func([]byte) error
	focused        bool
	cursor         input.CursorTimeline
	connected      func() bool
	locks          input.LockKeys
	haveLocks      bool
	epoch, floor   uint64
	transportEpoch uint64 // paired only; rejects delayed frames buffered before reconnect
	lastVisible    time.Time
	status         *viewerInputStatus // paired controller only
}

func newViewerInput(d *webrtc.DataChannel, verified func() bool) *viewerInput {
	v := &viewerInput{connected: func() bool { return verified() && d.ReadyState() == webrtc.DataChannelStateOpen }, send: func(b []byte) error {
		if d.BufferedAmount() > 64<<10 {
			return errors.New("input channel stalled")
		}
		if d.Send(b) != nil {
			return errors.New("input channel send failed")
		}
		return nil
	}}
	v.gameChannel = gameChannel(d)
	d.OnMessage(func(m webrtc.DataChannelMessage) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if gamePacket(m.Data) {
			if v.game != nil && v.connected() {
				if err := v.game.receive(m); err != nil {
					v.game.disable()
					v.game, v.gameChannel = nil, false
				}
			}
			return
		}
		_ = inputwire.DispatchCursor(&v.cursor, v.connected(), m.IsString, m.Data)
	})
	return v
}
func (v *viewerInput) cursorView() input.CursorView {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.focused || (v.connected != nil && !v.connected()) {
		return input.CursorView{}
	}
	return v.cursor.View()
}
func (v *viewerInput) active() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.focused && v.epoch != 0
}
func (v *viewerInput) lost() error {
	if v.game != nil {
		v.game.stop(inputwire.GameMediaStale)
	}
	epoch := v.epoch
	v.cursor.ClearThrough(epoch)
	v.floor = max(v.floor, epoch)
	v.epoch = 0
	if epoch != 0 {
		v.haveLocks = false // next activation must sample the foreground queue again
		return v.send(inputwire.EncodeNotPresented(epoch))
	}
	return nil
}
func (v *viewerInput) event(e winmedia.ViewerEvent) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.game != nil && v.game.busy() {
		switch {
		case e.SendSAS || e.Event.Kind == 0 && e.LockState == nil && !e.Focused:
			v.game.stop(inputwire.GameFocus)
		case e.LockState != nil:
			return nil
		case e.Event.Kind != 0:
			return v.game.key(e.Event)
		}
	}
	if e.SendSAS {
		if !v.focused || v.epoch == 0 {
			return nil
		}
		return v.send(inputwire.EncodeSAS(v.epoch))
	}
	if e.LockState != nil {
		v.locks = *e.LockState
		v.haveLocks = true
		if v.focused && v.epoch != 0 {
			return v.send(input.EncodeLockKeys(v.epoch, v.locks))
		}
		return nil
	}
	if e.Event.Kind == 0 {
		if e.Focused == v.focused {
			return nil
		}
		v.focused = e.Focused
		if v.focused {
			v.status.note(sawFocus)
		} else {
			v.cursor.Reset()
			v.haveLocks = false
		}
		v.floor = max(v.floor, v.epoch)
		v.epoch = 0
		return v.send(inputwire.EncodeView(input.ViewState{Focused: v.focused, Mode: input.Desktop}))
	}
	var seen, sent uint32
	switch e.Event.Kind {
	case input.Button:
		seen, sent = sawButton, sentButton
	case input.Key:
		seen, sent = sawKey, sentKey
	}
	if seen != 0 {
		v.status.note(seen)
	}
	if !v.focused || v.epoch == 0 {
		return nil
	}
	err := v.send(inputwire.EncodeInput(inputwire.StampedEvent{Epoch: v.epoch, Event: e.Event}))
	if err == nil && sent != 0 {
		v.status.note(sent)
	}
	return err
}
func (v *viewerInput) presented(shown bool, t winmedia.FrameTag, tagged bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	current := tagged && t.Epoch > v.floor && t.Epoch >= v.epoch && (v.transportEpoch == 0 || t.Epoch>>32 == v.transportEpoch)
	if current {
		flags := sawTaggedFrame
		if shown {
			flags |= showedTaggedFrame
		}
		v.status.note(flags)
	}
	if !shown || !tagged {
		return v.lost()
	}
	if !v.focused || !current {
		return nil
	}
	if err := v.send(inputwire.EncodePresented(input.Frame(t))); err != nil {
		return err
	}
	v.status.note(sentReceipt)
	if v.epoch != t.Epoch && v.haveLocks && (v.game == nil || !v.game.busy()) {
		if err := v.send(input.EncodeLockKeys(t.Epoch, v.locks)); err != nil {
			return err
		}
	}
	v.epoch = t.Epoch
	v.cursor.Present(t.Epoch)
	v.lastVisible = time.Now()
	return nil
}

// A live window can still show the same tagged frame. Only its owner may
// renew visibility; this cannot grant an epoch or replay a Presented receipt.
func (v *viewerInput) visibility(shown bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !shown {
		return v.lost()
	}
	if v.focused && v.epoch != 0 {
		v.lastVisible = time.Now()
	}
	return nil
}
func (v *viewerInput) heartbeat() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.focused || v.epoch == 0 {
		return nil
	}
	if time.Since(v.lastVisible) >= input.InputTimeout/2 {
		return v.lost()
	}
	return v.send(inputwire.EncodeHeartbeat(v.epoch))
}
