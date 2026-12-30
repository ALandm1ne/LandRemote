package wininput

import "landremote/internal/input"

const (
	mouse       = 0
	keyboard    = 1
	move        = 0x0001
	absolute    = 0x8000
	wheel       = 0x0800
	hWheel      = 0x1000
	extendedKey = 0x0001
	keyUp       = 0x0002
	scanCode    = 0x0008
)

// Action is the platform-independent contents of Win32 INPUT's active member.
// No implicit cursor, keyboard layout, button state, or desktop lookup.
type Action struct {
	Type, Flags uint32
	X, Y        int32
	Data        uint32
	VK, Scan    uint16
}
type SendInputDevice struct {
	submit    func([]Action) error
	game      gameSender
	readLocks func() (input.LockKeys, error)
	detach    func() bool
	initial   input.LockKeys
	// A completed toggle pair may still be missing from the worker's queue snapshot.
	unobserved, submitted input.LockKeys
	syncing               bool
	keys                  [256]bool
	buttons               [6]bool
	pendingRelease        []Action // host-generated UP records that USER previously rejected
}

var _ input.Device = (*SendInputDevice)(nil)

func NewSendInputWithSubmit(submit func([]Action) error) *SendInputDevice {
	return &SendInputDevice{submit: submit}
}
func keyAction(u uint16, down bool) (Action, bool) {
	scan, extended, pause, ok := HIDUsageToScan(u)
	if !ok {
		return Action{}, false
	}
	a := Action{Type: keyboard, Scan: scan, Flags: scanCode}
	if extended {
		a.Flags |= extendedKey
	}
	// E0 45 identifies an *incoming* Num Lock, but is not its injectable
	// set-1 sequence. Use the VK form of Microsoft's Num Lock example.
	if u == 0x53 {
		a.VK, a.Flags = vkNumLock, extendedKey
	} else if pause {
		a.VK = vkPause
		a.Scan = 0
		a.Flags = 0
	}
	if !down {
		a.Flags |= keyUp
	}
	return a, true
}
func buttonAction(code uint16, down bool) Action {
	flags := [6]uint32{0, 0x02, 0x08, 0x20, 0x80, 0x80}
	a := Action{Flags: flags[code]}
	if !down {
		a.Flags <<= 1
	}
	if code >= 4 {
		a.Data = uint32(code - 3)
	}
	return a
}
func (d *SendInputDevice) send(as []Action) error {
	if len(as) == 0 {
		return nil
	}
	if d.submit == nil || d.submit(as) != nil {
		return input.ErrDevice
	}
	return nil
}

// Host serializes Apply and ReleaseAll. Remember a possibly submitted down,
// even on failure, so Host can clean up after a short native write.
func (d *SendInputDevice) edge(a Action, held *bool, down bool) error {
	if down {
		*held = true
	}
	if err := d.send([]Action{a}); err != nil {
		return err
	}
	*held = down
	return nil
}

// ReleaseAll may run after the ordinary desktop has gone away. Retain only
// neutralizing edges and retry them before the next authorized submission.
func (d *SendInputDevice) release(actions []Action) {
	if err := d.send(actions); err != nil {
		d.pendingRelease = append(d.pendingRelease, actions...)
	}
}

func (d *SendInputDevice) finishRelease() error {
	if d.game.held || d.game.quarantined {
		return input.ErrDevice
	}
	if err := d.send(d.pendingRelease); err != nil {
		return err
	}
	d.pendingRelease = nil
	return nil
}

func (d *SendInputDevice) Apply(e input.Event) error {
	if err := d.finishRelease(); err != nil {
		return err
	}
	switch e.Kind {
	case input.Key:
		a, ok := keyAction(e.Code, e.Down)
		if !ok {
			return input.ErrEvent
		}
		return d.edge(a, &d.keys[e.Code], e.Down)
	case input.Button:
		if e.Code < 1 || e.Code > 5 {
			return input.ErrEvent
		}
		return d.edge(buttonAction(e.Code, e.Down), &d.buttons[e.Code], e.Down)
	case input.Absolute:
		if e.X < 0 || e.Y < 0 || e.X > 65535 || e.Y > 65535 {
			return input.ErrEvent
		}
		return d.send([]Action{{Flags: move | absolute, X: e.X, Y: e.Y}})
	case input.Wheel:
		var a []Action
		if e.Y != 0 {
			a = append(a, Action{Flags: wheel, Data: uint32(e.Y)})
		}
		if e.X != 0 {
			a = append(a, Action{Flags: hWheel, Data: uint32(e.X)})
		}
		return d.send(a)
	default:
		return input.ErrEvent
	}
}
func (d *SendInputDevice) ApplyAtomicMoveAndButtonDown(pos input.Event, button uint16) error {
	if d.game.held || d.game.quarantined {
		return input.ErrDevice
	}
	if pos.Kind != input.Absolute || pos.X < 0 || pos.X > 65535 || pos.Y < 0 || pos.Y > 65535 || button < 1 || button > 5 || d.buttons[button] || len(d.pendingRelease) > 0 {
		return input.ErrEvent
	}
	d.buttons[button] = true
	return d.send([]Action{{Flags: move | absolute, X: pos.X, Y: pos.Y}, buttonAction(button, true)})
}
func (d *SendInputDevice) ApplyButtonUp(button uint16) error {
	if d.game.held || d.game.quarantined {
		return input.ErrDevice
	}
	if button < 1 || button > 5 {
		return input.ErrEvent
	}
	return d.edge(buttonAction(button, false), &d.buttons[button], false)
}

func (d *SendInputDevice) ReleaseAll() {
	if d.game.quarantined {
		return
	}
	var a []Action
	for i, b := range d.buttons {
		if b {
			a = append(a, buttonAction(uint16(i), false))
		}
	}
	for i, k := range d.keys {
		if k {
			v, _ := keyAction(uint16(i), false)
			a = append(a, v)
		}
	}
	if d.game.held {
		// Never retry a game Up through pendingRelease. A subsequent grant
		// might be for another desktop, logon or input owner.
		for len(a) > 0 {
			n := min(len(a), len(d.game.actions))
			if !d.game.submit(a[:n], func() bool { return true }, nil) {
				d.game.quarantined = true
				return
			}
			a = a[n:]
		}
		d.game.held = false
	} else {
		d.release(a)
	}
	clear(d.buttons[:])
	clear(d.keys[:])
	if d.detach != nil {
		d.detach()
	}
}

func (d *SendInputDevice) SyncLockKeys(target input.LockKeys) error {
	if err := d.finishRelease(); err != nil {
		return err
	}
	return d.syncLockKeys(target)
}

func (d *SendInputDevice) syncLockKeys(target input.LockKeys) error {
	if d.readLocks == nil || !target.Valid() {
		return input.ErrDevice
	}
	state, err := d.readLocks()
	if err != nil {
		return err
	}
	if !d.syncing {
		d.initial = state
		d.syncing = true
		d.unobserved = 0
	}
	// Don't toggle twice (or miss a restore) just because USER hasn't reflected
	// our own ordered edges yet. Once seen, the observed bit is authoritative
	// again, including ordinary local host changes. This is not an LED readback.
	d.unobserved &= state ^ d.submitted
	state = (state &^ d.unobserved) | (d.submitted & d.unobserved)
	for i, u := range [...]uint16{0x39, 0x53, 0x47} {
		bit := input.LockKeys(1 << i)
		if (target^state)&bit != 0 {
			down, _ := keyAction(u, true)
			up, _ := keyAction(u, false)
			if err := d.send([]Action{down, up}); err != nil {
				d.unobserved &^= bit // a short submission has an unknown result
				d.release([]Action{up})
				return err
			}
			d.submitted = (d.submitted &^ bit) | (target & bit)
			d.unobserved |= bit
		}
	}
	return nil
}
func (d *SendInputDevice) RestoreLockKeys() error {
	if !d.syncing {
		return nil
	}
	var err error
	if len(d.pendingRelease) != 0 || d.game.held || d.game.quarantined {
		err = input.ErrDevice
	} else {
		err = d.syncLockKeys(d.initial)
	}
	if d.detach != nil && !d.detach() {
		err = input.ErrDevice
	}
	d.syncing = false // never use a previous session's snapshot as a future restore target
	return err
}
