package wininput

import "landremote/internal/input"

// A single RAWMOUSE can contain movement, five Down/Up pairs and two
// wheel axes. Deliver Events[:Count] in order, fencing each discrete edge.
type RawMouseEvents struct {
	Events [13]input.Event
	Count  int
}

// RAWINPUTHEADER followed by the fixed RAWMOUSE member of RAWINPUT.
type rawHeader struct {
	kind, size     uint32
	device, wParam uintptr
}

type rawMousePacket struct {
	header        rawHeader
	flags, _      uint16
	buttons, data uint16
	rawButtons    uint32
	dx, dy        int32
	extra         uint32
}

func (r rawMousePacket) events() (RawMouseEvents, error) {
	// MOUSE_MOVE_RELATIVE is zero. Permit only MOUSE_MOVE_NOCOALESCE
	// alongside it. Reject absolute, virtual desktop and changed attributes.
	if r.flags&^0x08 != 0 || r.buttons&^0xfff != 0 ||
		r.dx < -32767 || r.dx > 32767 || r.dy < -32767 || r.dy > 32767 {
		return RawMouseEvents{}, input.ErrEvent
	}
	var out RawMouseEvents
	add := func(e input.Event) {
		out.Events[out.Count] = e
		out.Count++
	}
	if r.dx != 0 || r.dy != 0 {
		add(input.Event{Kind: input.Relative, X: r.dx, Y: r.dy})
	}
	for i := range 10 {
		if r.buttons&(1<<i) != 0 {
			add(input.Event{Kind: input.Button, Code: uint16(1 + i/2), Down: i%2 == 0})
		}
	}
	delta := int32(int16(r.data))
	if r.buttons&0xc00 != 0 && (delta == 0 || delta < -1200 || delta > 1200) {
		return RawMouseEvents{}, input.ErrEvent
	}
	if r.buttons&0x400 != 0 {
		add(input.Event{Kind: input.Wheel, Y: delta})
	}
	if r.buttons&0x800 != 0 {
		add(input.Event{Kind: input.Wheel, X: delta})
	}
	return out, nil
}
