package input

import (
	"context"
	"crypto/rand"
	"sync"
	"time"
)

const HeartbeatInterval = 500 * time.Millisecond
const InputTimeout = 3 * time.Second

type Timer interface{ Stop() bool }
type Clock interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) Timer
}
type wallClock struct{}

func (wallClock) Now() time.Time                            { return time.Now() }
func (wallClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// RunHeartbeats is owned by the viewer session. The sender supplies its current
// epoch; a heartbeat is never a grant or a presentation acknowledgement.
func RunHeartbeats(ctx context.Context, send func() error) error {
	t := time.NewTicker(HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := send(); err != nil {
				return err
			}
		}
	}
}

// A receipt is carried by the media fixture, not announced over signaling.
// Proof is minted when the first frame of an epoch is issued. Accepting any
// issued serial (not just the latest) allows presentation to lag capture.
type Frame struct {
	Epoch, Serial uint64
	Proof         [16]byte
}
type control struct {
	kind Kind
	code uint16
}

type Host struct {
	mobile                 *MobileExecution
	game                   *GameSession
	gameBusy               bool // device reserved until an in-flight batch is reconciled
	gameIDs                map[uint64]struct{}
	motionBudget           tokenBucket
	seen                   Observation // local diagnostics only; never consulted by a gate
	mu                     sync.Mutex
	device                 Device
	clock                  Clock
	granted, closed, ready bool
	ownsLocks              bool // do not restore another reconnect epoch on a late Close
	view                   ViewState
	cursorOwner            CursorOwner
	picture                Rect
	last                   Frame
	held                   map[control]bool
	deadline               time.Time
	timer                  Timer
}

// Each connection gets a fresh Host. Only the local owner grants or revokes;
// no peer command can grant. An unknown/ineligible capture has an empty Rect.
func NewHost(device Device, clock Clock) *Host {
	return NewHostAt(device, clock, 0)
}

// A persistent viewer may still decode previous-connection frames after reconnect.
func NewHostAt(device Device, clock Clock, base uint64) *Host {
	if clock == nil {
		clock = wallClock{}
	}
	return &Host{last: Frame{Epoch: base}, device: device, clock: clock, held: make(map[control]bool)}
}

// barrier invalidates outstanding receipts and queued input before resuming.
func (h *Host) barrier() {
	if h.game != nil {
		h.stopGame()
	}
	if h.mobile != nil && h.last.Serial != 0 {
		h.mobile.Close()
	}
	if len(h.held) != 0 {
		h.device.ReleaseAll()
		clear(h.held)
	}
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	h.ready = false
	// Epoch zero means no presentation. A reconnect base near the uint64
	// limit must never roll over into an old generation (or zero).
	if h.last.Epoch == ^uint64(0) {
		h.closed, h.granted = true, false
		h.restoreLocks()
		return
	}
	h.last = Frame{Epoch: h.last.Epoch + 1}
}
func (h *Host) Grant() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed && !h.granted {
		h.barrier()
		h.granted = !h.closed
	}
}
func (h *Host) Revoke() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.barrier()
	if h.mobile != nil {
		h.mobile.Close()
	}
	h.restoreLocks()
	h.granted = false
}
func (h *Host) Disconnect() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.barrier()
	if h.mobile != nil {
		h.mobile.Close()
	}
	h.restoreLocks()
	h.closed = true
	h.granted = false
}

// CaptureChanged must be called even for a replacement with the same geometry.
// Only the locally authorized ordinary desktop is eligible for a nonempty rect.
func (h *Host) CaptureChanged(r Rect) { h.SelectCapture(r, CursorInVideo) }
func (h *Host) SelectCapture(r Rect, owner CursorOwner) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.barrier()
	h.picture = r
	h.cursorOwner = owner
}
func (h *Host) SwitchDevice(d Device) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.barrier()
	h.restoreLocks()
	h.device = d
}
func (h *Host) SetView(v ViewState) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if v.Mode != Desktop && v.Mode != Game {
		return ErrEvent
	}
	if !v.Focused {
		v.Mode = Desktop
	}
	if h.game != nil && v.Focused {
		return ErrPaused // only a local transition may change an active v1 lease
	}
	if v.Focused {
		h.seen.FocusSeen = true
	}
	if h.view != v {
		h.barrier()
		h.view = v
	}
	return nil
}
func (h *Host) eligible() bool {
	return (!h.gameBusy || h.game != nil) && (h.mobile == nil || !h.mobile.Closed()) && h.granted && !h.closed && h.view.Focused && h.picture.valid() && h.device != nil
}

// ActivePresentation checks the current presentation without extending its lifetime.
func (h *Host) ActivePresentation(epoch uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	return h.eligible() && h.ready && epoch != 0 && h.last.Epoch == epoch
}

// CursorPolicy observes a grant without issuing frame receipts or extending its deadline.
func (h *Host) CursorPolicy() (uint64, CursorOwner) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	if !h.eligible() {
		return 0, 0
	}
	return h.last.Epoch, h.cursorOwner
}
func (h *Host) expire() {
	if h.ready && !h.clock.Now().Before(h.deadline) {
		h.barrier()
	}
}

// Recheck the deadline under the same lock as Apply. A delayed timer cannot
// let a late heartbeat through, or release a newer generation's keys.
func (h *Host) arm(epoch uint64, delay time.Duration) {
	h.timer = h.clock.AfterFunc(delay, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.ready || h.last.Epoch != epoch {
			return
		}
		if left := h.deadline.Sub(h.clock.Now()); left > 0 {
			h.arm(epoch, left)
		} else {
			h.barrier()
		}
	})
}
func (h *Host) IssueFrame() (Frame, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	if !h.eligible() {
		return Frame{}, false
	}
	if h.last.Serial == 0 {
		rand.Read(h.last.Proof[:])
	}
	h.last.Serial++
	h.seen.FrameIssued = true
	return h.last, true
}
func (h *Host) Presented(f Frame) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	if !h.eligible() {
		return ErrPaused
	}
	if f.Epoch != h.last.Epoch || f.Serial == 0 || f.Serial > h.last.Serial || f.Proof != h.last.Proof {
		return ErrFrame
	}
	h.seen.FrameConfirmed = true
	if !h.ready {
		h.ready = true
		h.deadline = h.clock.Now().Add(InputTimeout)
		h.arm(f.Epoch, InputTimeout)
	}
	return nil
}

// NotPresented reports loss of visible output, not merely a delayed render.
// A viewer that was already controlling must prove a fresh generation before
// continuing. A delayed loss report must not mute a newer generation.
func (h *Host) NotPresented(epoch uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire()
	if !h.eligible() {
		return ErrPaused
	}
	if epoch != h.last.Epoch {
		return ErrFrame
	}
	if h.ready || h.game != nil {
		h.barrier()
	}
	return nil
}

func (h *Host) gate(epoch uint64) error {
	if h.game != nil || h.gameBusy {
		return ErrPaused
	}
	return h.presentationGate(epoch)
}

func (h *Host) presentationGate(epoch uint64) error {
	h.expire()
	if !h.ready {
		return ErrPaused
	}
	if epoch != h.last.Epoch {
		return ErrFrame
	}
	return nil
}
func (h *Host) Heartbeat(epoch uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.presentationGate(epoch); err != nil {
		return err
	}
	h.deadline = h.clock.Now().Add(InputTimeout)
	return nil
}

// A short backend submission can leave an edge down even when h.held is
// empty. Only a subsequent grant and fresh frame presentation may re-arm it.
func (h *Host) deviceRejected() error {
	h.seen.DeviceFailed = true
	h.device.ReleaseAll()
	clear(h.held)
	h.barrier()
	if h.mobile != nil {
		h.mobile.Close()
	}
	h.restoreLocks()
	h.granted = false
	return ErrDevice // backend errors can contain private input data
}

func (h *Host) apply(e Event) error {
	if err := h.device.Apply(e); err != nil {
		return h.deviceRejected()
	}
	return nil
}
func (h *Host) Input(epoch uint64, e Event) error {
	h.mu.Lock()
	if m := h.mobile; m != nil {
		h.mu.Unlock()
		if !h.ClaimMobile(epoch) {
			return ErrPaused
		}
		err := m.apply(e)
		m.Finish()
		h.mu.Lock()
 defer h.mu.Unlock()
 h.seen.record(e.Kind, e.Down, err)
		if err == ErrDevice {
			h.seen.DeviceFailed = true
		}
		return err
	}
	defer h.mu.Unlock()
 err := h.inputLocked(epoch, e)
	h.seen.record(e.Kind, e.Down, err)
	return err
}

func (h *Host) inputLocked(epoch uint64, e Event) error {
	if err := h.gate(epoch); err != nil {
		return err
	}
	switch e.Kind {
	case Key, Button:
		isKey := e.Kind == Key
		if e.Code == 0 || (isKey && e.Code > 255) || (!isKey && e.Code > 5) {
			return ErrEvent
		}
		if (isKey || h.view.Mode == Game) && (e.X != 0 || e.Y != 0) {
			return ErrEvent
		}
		c := control{e.Kind, e.Code}
		if h.held[c] == e.Down {
			return ErrEvent
		}
		if !isKey && h.view.Mode == Desktop && e.Down {
			pos, ok := h.picture.absolute(e.X, e.Y)
			if !ok {
				return ErrOutside
			}
			if err := h.apply(pos); err != nil {
				return err
			}
		}
		// A held button may be released off-picture, without warping the cursor.
		e.X, e.Y = 0, 0
		if err := h.apply(e); err != nil {
			return err
		}
		if e.Down {
			h.held[c] = true
		} else {
			delete(h.held, c)
		}
		return nil
	case Absolute, Relative, Wheel:
		if e.Code != 0 || e.Down {
			return ErrEvent
		}
		switch e.Kind {
		case Absolute:
			if h.view.Mode != Desktop {
				return ErrEvent
			}
			pos, ok := h.picture.absolute(e.X, e.Y)
			if !ok {
				return ErrOutside
			}
			return h.apply(pos)
		case Relative:
			if h.view.Mode != Game {
				return ErrEvent
			}
		}
		return h.apply(e)
	default:
		return ErrEvent
	}
}
