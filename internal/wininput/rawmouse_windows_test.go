package wininput

import (
	"slices"
	"testing"
	"unsafe"

	"landremote/internal/input"
)

type simulatedRaw struct {
	registered                              rawRegistration
	packet                                  rawMousePacket
	background, expired, revokeWhileReading bool
	readSize                                uint32
	reads, changes                          int
}

func (s *simulatedRaw) start(sink bool) (*RawMouse, error) {
	s.readSize = uint32(unsafe.Sizeof(s.packet))
	s.packet.header = rawHeader{size: s.readSize, device: 7}
	return registerRawMouse(9, 7, sink, func() bool { return !s.expired }, rawMouseOps{
		foreground: func(h uintptr) bool { return h == 9 && !s.background },
		registered: func() (rawRegistration, bool) { return s.registered, true },
		register: func(r rawRegistration) bool {
			s.changes++
			if r.flags == ridevRemove {
				if r.hwnd != 0 {
					return false
				}
				s.registered = rawRegistration{}
			} else {
				s.registered = r
			}
			return true
		},
		read: func(h uintptr, p *rawMousePacket) uint32 {
			s.reads++
			if h != 8 {
				return ^uint32(0)
			}
			if s.revokeWhileReading {
				s.expired = true
			}
			*p = s.packet
			return s.readSize
		},
	})
}

func TestRawMouseLayoutAndEventOrder(t *testing.T) {
	ptr := unsafe.Sizeof(uintptr(0))
	var p rawMousePacket
	header := 8 + 2*ptr
	if unsafe.Sizeof(p) != header+24 || unsafe.Sizeof(rawRegistration{}) != 8+ptr ||
		unsafe.Offsetof(p.flags) != header || unsafe.Offsetof(p.buttons) != header+4 ||
		unsafe.Offsetof(p.dx) != header+12 || unsafe.Offsetof(p.dy) != header+16 {
		t.Fatal("RAWINPUT or RAWINPUTDEVICE layout mismatch")
	}
	var s simulatedRaw
	m, err := s.start(false)
	if err != nil || s.registered != (rawRegistration{1, 2, 0x2000, 9}) {
		t.Fatalf("registration=%+v err=%v", s.registered, err)
	}
	s.packet.dx, s.packet.dy = -32767, 32767
	s.packet.flags, s.packet.buttons, s.packet.data = 8, 0xfff, 0xff88
	want := []input.Event{{Kind: input.Relative, X: -32767, Y: 32767}}
	for code := uint16(1); code <= 5; code++ {
		want = append(want, input.Event{Kind: input.Button, Code: code, Down: true}, input.Event{Kind: input.Button, Code: code})
	}
	want = append(want, input.Event{Kind: input.Wheel, Y: -120}, input.Event{Kind: input.Wheel, X: -120})
	got, err := m.Read(0, 8)
	if err != nil || s.reads != 1 || !slices.Equal(got.Events[:got.Count], want) {
		t.Fatalf("events=%+v err=%v", got, err)
	}
	s.packet = rawMousePacket{header: s.packet.header, dx: 1}
	if n := testing.AllocsPerRun(1000, func() {
		if out, err := m.Read(0, 8); err != nil || out.Count != 1 {
			t.Fatal("relative sample rejected")
		}
	}); n != 0 {
		t.Fatalf("allocations per sample=%v", n)
	}
	if m.Close() != nil || m.Close() != nil || s.changes != 2 || s.registered != (rawRegistration{}) {
		t.Fatal("registration not removed exactly once")
	}
}

func TestRawMouseOneOwnerAndFocusGate(t *testing.T) {
	for _, test := range []string{"background", "expired", "sink", "changed", "mid-read"} {
		t.Run(test, func(t *testing.T) {
			var s simulatedRaw
			m, err := s.start(true)
			if err != nil || s.registered.flags != 0x2100 {
				t.Fatal("sink registration failed")
			}
			if _, err := s.start(false); err == nil || s.changes != 1 {
				t.Fatal("stole registration")
			}
			var wp uintptr
			switch test {
			case "background":
				s.background = true
			case "expired":
				s.expired = true
			case "sink":
				wp = 1
			case "mid-read":
				s.revokeWhileReading = true
			case "changed":
				s.registered.hwnd++
				if m.Close() == nil || s.changes != 1 {
					t.Fatal("removed another owner's registration")
				}
				return
			}
			if _, err := m.Read(wp, 8); err != input.ErrPaused || s.reads != 0 && test != "mid-read" {
				t.Fatal("consumed background input")
			}
			s.expired, s.background, s.revokeWhileReading = false, false, false
			if _, err := m.Read(0, 8); err != input.ErrPaused || m.Close() != nil {
				t.Fatal("revived registration")
			}
		})
	}
}

func TestRawMouseMalformedOrUnknownDeviceStops(t *testing.T) {
	for name, breakPacket := range map[string]func(*simulatedRaw){
		"size":     func(s *simulatedRaw) { s.packet.header.size++ },
		"kind":     func(s *simulatedRaw) { s.packet.header.kind = 1 },
		"device":   func(s *simulatedRaw) { s.packet.header.device++ },
		"sink":     func(s *simulatedRaw) { s.packet.header.wParam = 1 },
		"short":    func(s *simulatedRaw) { s.readSize-- },
		"failed":   func(s *simulatedRaw) { s.readSize = ^uint32(0) },
		"absolute": func(s *simulatedRaw) { s.packet.flags = 1 },
		"virtual":  func(s *simulatedRaw) { s.packet.flags = 2 },
		"changed":  func(s *simulatedRaw) { s.packet.flags = 4 },
		"buttons":  func(s *simulatedRaw) { s.packet.buttons = 0x1000 },
		"wheel":    func(s *simulatedRaw) { s.packet.buttons, s.packet.data = 0x400, 1201 },
		"overflow": func(s *simulatedRaw) { s.packet.dx = -1 << 31 },
	} {
		t.Run(name, func(t *testing.T) {
			var s simulatedRaw
			m, err := s.start(false)
			if err != nil {
				t.Fatal(err)
			}
			s.packet.dy = 2
			breakPacket(&s)
			if got, err := m.Read(0, 8); err == nil || got.Count != 0 {
				t.Fatal("malformed packet produced input")
			}
			if _, err := m.Read(0, 8); err != input.ErrPaused || s.reads != 1 || m.Close() != nil {
				t.Fatal("capture continued after error")
			}
		})
	}
}
