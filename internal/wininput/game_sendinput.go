package wininput

import "landremote/internal/input"

// Only the authorized desktop backend installs submit. Host serializes batches
// and releases, so scratch storage and the device's held ledger are shared.
type gameSender struct {
	submit            func(actions []Action, claim func() bool, down *bool) bool
	actions           [3]Action
	held, quarantined bool
}

// GameInputHealthy reports local backend readiness, never a grant. A blocked
// release requires a new device after the owner verifies cleanup.
func (d *SendInputDevice) GameInputHealthy() bool {
	return d != nil && d.game.submit != nil && !d.game.quarantined && len(d.pendingRelease) == 0
}

// ApplyGameBatch submits the residual before its dependent edge, in one call.
// A zero Event omits that part. claim is the Host's final, one-shot commit
// gate. It cannot block or call back into this device. Host must call ReleaseAll
// on failure, even if it has yet to commit its first Down.
func (d *SendInputDevice) ApplyGameBatch(motion, edge input.Event, claim func() bool) error {
	if !d.GameInputHealthy() || claim == nil || !d.game.held && (d.keys != [256]bool{} || d.buttons != [6]bool{}) {
		return input.ErrDevice
	}
	if !input.ValidGameEdge(edge) {
		return input.ErrEvent
	}
	batch := d.game.actions[:0]
	if motion != (input.Event{}) {
		const limit = 32767 * 4 // maximum scaled residual
		if motion.Kind != input.Relative || motion.Code != 0 || motion.Down ||
			motion.X < -limit || motion.X > limit || motion.Y < -limit || motion.Y > limit {
			return input.ErrEvent
		}
		if motion.X != 0 || motion.Y != 0 {
			batch = append(batch, Action{Flags: move, X: motion.X, Y: motion.Y})
		}
	}
	var held *bool
	switch edge.Kind {
	case input.Key:
		a, ok := keyAction(edge.Code, edge.Down)
		if !ok {
			return input.ErrEvent
		}
		held = &d.keys[edge.Code]
		batch = append(batch, a)
	case input.Button:
		held = &d.buttons[edge.Code]
		batch = append(batch, buttonAction(edge.Code, edge.Down))
	case input.Wheel:
		if edge.Y != 0 {
			batch = append(batch, Action{Flags: wheel, Data: uint32(edge.Y)})
		}
		if edge.X != 0 {
			batch = append(batch, Action{Flags: hWheel, Data: uint32(edge.X)})
		}
	}
	if held != nil && *held == edge.Down {
		return input.ErrEvent
	}
	var down *bool
	if edge.Down {
		down = held
	}
	if !d.game.submit(batch, claim, down) {
		return input.ErrDevice
	}
	// A failed Up must stay in the ledger until cleanup.
	if held != nil && !edge.Down {
		*held = false
		d.game.held = d.keys != [256]bool{} || d.buttons != [6]bool{}
	}
	return nil
}
