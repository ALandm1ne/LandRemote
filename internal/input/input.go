// Package input models a single, explicitly authorized ordinary-desktop session.
// It has no OS input backend or network dependency.
package input

import "errors"

var (
	ErrPaused  = errors.New("input: session paused")
	ErrFrame   = errors.New("input: frame not current")
	ErrEvent   = errors.New("input: invalid event")
	ErrOutside = errors.New("input: outside shared picture")
	ErrDevice  = errors.New("input: device unavailable")
)

type Mode uint8

const (
	Desktop Mode = iota
	Game
)

type ViewState struct {
	Focused bool
	Mode    Mode
}

type Kind uint8

const (
	Key Kind = iota + 1
	Button
	Absolute
	Relative
	Wheel
)

// Absolute motion and desktop button edges arrive in encoded-canvas pixels.
// Relative motion and wheels carry signed X/Y deltas (wheel X is horizontal).
// Code is a keyboard usage or a button number (1..5); only edges use Down.
type Event struct {
	Kind Kind
	Code uint16
	Down bool
	X, Y int32
}

// Rect is the actual picture inside the encoded canvas, supplied by capture.
// The right and bottom edges are exclusive; a zero extent is not a target.
type Rect struct{ X, Y, Width, Height int32 }

func (r Rect) valid() bool { return r.Width > 0 && r.Height > 0 }

// Clamp returns the nearest in-picture pixel for local pointer positioning.
// Host rejects off-picture hits instead of turning them into edge clicks.
func (r Rect) Clamp(x, y int32) (int32, int32, bool) {
	if !r.valid() {
		return 0, 0, false
	}
	clamp := func(v, start, size int32) int32 {
		return int32(min(int64(max(start, v)), int64(start)+int64(size)-1))
	}
	return clamp(x, r.X, r.Width), clamp(y, r.Y, r.Height), true
}

// CoalesceMotion compacts one desktop epoch's queued events in place. Only
// consecutive valid absolute positions can supersede each other. Keep edges,
// deltas and invalid events in sequence for the normal Host.Input checks.
func (r Rect) CoalesceMotion(events []Event) []Event {
	out := events[:0]
	prevMove := false
	for _, e := range events {
		move := e.Kind == Absolute && e.Code == 0 && !e.Down
		if move {
			x, y, ok := r.Clamp(e.X, e.Y)
			move = ok && e.X == x && e.Y == y
		}
		if move && prevMove {
			out[len(out)-1] = e
		} else {
			out = append(out, e)
		}
		prevMove = move
	}
	return out
}

func (r Rect) absolute(x, y int32) (Event, bool) {
	dx, dy := int64(x)-int64(r.X), int64(y)-int64(r.Y)
	if dx < 0 || dy < 0 || dx >= int64(r.Width) || dy >= int64(r.Height) {
		return Event{}, false
	}
	norm := func(delta int64, extent int32) int32 {
		if extent == 1 {
			return 0
		}
		return int32(delta * 65535 / int64(extent-1))
	}
	return Event{Kind: Absolute, X: norm(dx, r.Width), Y: norm(dy, r.Height)}, true
}

// Device receives normalized absolute positions and position-free button edges.
// ReleaseAll is idempotent; it releases keys/buttons without moving the pointer.
// Calls are serialized by Host and must not call back into it.
type Device interface {
	Apply(Event) error
	ReleaseAll()
}

// Pointer models local capture only. The caller can send the returned view state
// separately; returning the cursor never relies on a channel send or remote ack.
type Pointer struct {
	state   ViewState
	capture func(bool)
}

func NewPointer(setCapture func(bool)) *Pointer { return &Pointer{capture: setCapture} }
func (p *Pointer) Focus(focused bool) ViewState {
	p.state.Focused = focused
	if !focused {
		return p.Relative(false)
	}
	return p.state
}

// Relative(false) consumes the local escape action; it emits no key event.
func (p *Pointer) Relative(on bool) ViewState {
	on = on && p.state.Focused
	if on != (p.state.Mode == Game) {
		p.state.Mode = Desktop
		if on {
			p.state.Mode = Game
		}
		p.capture(on)
	}
	return p.state
}
func (p *Pointer) Disconnect() ViewState { return p.Focus(false) }
