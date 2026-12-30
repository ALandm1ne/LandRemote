package inputwire

import "landremote/internal/input"

// gameBody walks exactly one pre-sized body. Reading and writing use the
// same field order and domain checks. No native struct layout goes on wire.
type gameBody struct {
	b       []byte
	writing bool
}

func (c *gameBody) u8(v *byte) {
	if c.writing {
		c.b[0] = *v
	} else {
		*v = c.b[0]
	}
	c.b = c.b[1:]
}

func (c *gameBody) boolean(v *bool) bool {
	b := bit(*v)
	c.u8(&b)
	*v = b == 1
	return b <= 1
}

func (c *gameBody) u16(v *uint16) {
	if c.writing {
		be.PutUint16(c.b, *v)
	} else {
		*v = be.Uint16(c.b)
	}
	c.b = c.b[2:]
}

func (c *gameBody) i16(v *int16) {
	u := uint16(*v)
	c.u16(&u)
	*v = int16(u)
}

func (c *gameBody) u32(v *uint32) {
	if c.writing {
		be.PutUint32(c.b, *v)
	} else {
		*v = be.Uint32(c.b)
	}
	c.b = c.b[4:]
}

func (c *gameBody) i32(v *int32) {
	u := uint32(*v)
	c.u32(&u)
	*v = int32(u)
}

func (c *gameBody) u64(v *uint64) {
	if c.writing {
		be.PutUint64(c.b, *v)
	} else {
		*v = be.Uint64(c.b)
	}
	c.b = c.b[8:]
}

func (c *gameBody) binding(b *GameBinding) bool {
	c.u64(&b.MediaEpoch)
	c.u32(&b.ConfigID)
	c.u64(&b.SourceRevision)
	c.u64(&b.DisplayRevision)
	c.u64(&b.GeometryRevision)
	c.u64(&b.WindowGeneration)
	c.u64(&b.VisibilityEpoch)
	c.u64(&b.FocusGeneration)
	c.u64(&b.RenderGeneration)
	c.u64(&b.LayoutRevision)
	c.u64(&b.DecoderGeneration)
	c.u64(&b.SurfaceGeneration)
	return b.MediaEpoch != 0 && b.ConfigID != 0 && b.SourceRevision != 0 &&
		b.DisplayRevision != 0 && b.GeometryRevision != 0 && b.WindowGeneration != 0 &&
		b.VisibilityEpoch != 0 && b.FocusGeneration != 0 && b.RenderGeneration != 0 &&
		b.LayoutRevision != 0 && b.DecoderGeneration != 0 && b.SurfaceGeneration != 0
}

func (c *gameBody) proof(p *input.GameProof) bool {
	c.u64(&p.PresentID)
	c.u64(&p.AUSeq)
	c.u64(&p.TagSerial)
	if c.writing {
		copy(c.b[:16], p.TagProof[:])
	} else {
		copy(p.TagProof[:], c.b[:16])
	}
	c.b = c.b[16:]
	return p.PresentID != 0 && p.AUSeq != 0 && p.TagSerial != 0 && p.TagProof != [16]byte{}
}

func (c *gameBody) motion(m *input.GameMotion) {
	c.u32(&m.Segment)
	c.u32(&m.CumX)
	c.u32(&m.CumY)
	c.u32(&m.SampleTimeUs)
}

func (c *gameBody) edge(e *input.Event) bool {
	kind := byte(e.Kind)
	if c.writing {
		// Wire 3 means wheel, but input.Kind(3) means absolute.
		if e.Kind == input.Absolute {
			return false
		}
		if e.Kind == input.Wheel {
			kind = 3
		}
	}
	c.u8(&kind)
	if kind > 3 || !c.boolean(&e.Down) {
		return false
	}
	e.Kind = input.Kind(kind)
	if kind == 3 {
		e.Kind = input.Wheel
	}
	c.u16(&e.Code)
	c.i32(&e.X)
	c.i32(&e.Y)
	return true
}

func (c *gameBody) pad(p *input.GamepadState) bool {
	c.u16(&p.Buttons)
	c.u8(&p.LT)
	c.u8(&p.RT)
	c.i16(&p.LX)
	c.i16(&p.LY)
	c.i16(&p.RX)
	c.i16(&p.RY)
	c.u32(&p.ButtonRevision)
	return p.Valid() && (p.ButtonRevision != 0 || p.Buttons == 0)
}

func (c *gameBody) device(m *GameRecord) bool {
	c.u64(&m.ConnectionGen)
	c.u64(&m.FeedbackGen)
	return m.ConnectionGen != 0 && m.FeedbackGen != 0
}

func (c *gameBody) open(m *GameRecord) bool {
	c.u64(&m.RequestID)
	if m.Op == GamePrepared {
		c.u64(&m.TagEpoch)
		if m.TagEpoch == 0 {
			return false
		}
	}
	c.u8(&m.Mask)
	c.u16(&m.MouseHz)
	if m.RequestID == 0 || m.Mask == 0 || m.Mask&^(GameMaskMouseKeyboard|GameMaskGamepad) != 0 {
		return false
	}
	if m.Op == GameOpen {
		c.u32(&m.Gain.X)
		c.u32(&m.Gain.Y)
		if !c.boolean(&m.Gain.InvertY) {
			return false
		}
	}
	if m.Mask&GameMaskMouseKeyboard == 0 {
		return m.MouseHz == 0 && m.Gain == (input.GameGain{})
	}
	return (m.MouseHz == 500 || m.MouseHz == 1000) && (m.Op == GamePrepared || m.Gain.Valid())
}

func (c *gameBody) mouse(m *GameRecord) bool {
	if !c.proof(&m.Proof) {
		return false
	}
	c.motion(&m.Motion)
	seq := m.Seq
	if m.Op == GameMotionFence {
		c.u64(&m.TerminalFastSeq)
		seq = m.TerminalFastSeq
		if !c.edge(&m.Edge) {
			return false
		}
		c.u32(&m.NextSegment)
		if m.NextSegment == 0 {
			return false
		}
	} else if m.NextSegment != 0 || m.TerminalFastSeq != 0 {
		return false
	}
	return (input.MouseReport{Motion: m.Motion, FastSeq: seq, Edge: m.Edge, NextSegment: m.NextSegment}).Valid()
}

func (c *gameBody) motor(m *GameRecord) bool {
	if !c.device(m) {
		return false
	}
	var reserved uint16
	c.u16(&m.Low)
	c.u16(&m.High)
	c.u16(&m.DurationMS)
	c.u16(&reserved)
	if reserved != 0 || m.Low > 16383 || m.High > 16383 {
		return false
	}
	if m.Low == 0 && m.High == 0 {
		return m.DurationMS == 0
	}
	return m.Q != 0 && m.DurationMS >= 1 && m.DurationMS <= 150
}

func (c *gameBody) record(m *GameRecord) bool {
	switch m.Op {
	case GameOpen, GamePrepared:
		return c.open(m)
	case GameReject:
		c.u64(&m.RequestID)
		c.u16(&m.Reason)
		return m.RequestID != 0
	case GameChallenge:
		return true
	case GameProve:
		return c.binding(&m.Binding) && c.proof(&m.Proof)
	case GamePermit:
		c.u64(&m.Proof.PresentID)
		c.u64(&m.Proof.TagSerial)
		return m.Proof.PresentID != 0 && m.Proof.TagSerial != 0
	case GameMotionFence, GameMotion:
		return c.mouse(m)
	case GameClose, GameClosed:
		c.u16(&m.Reason)
		if m.Op == GameClosed {
			c.u8(&m.Result)
		}
		return m.Result <= 2
	case GameAttach, GameAttached:
		c.u64(&m.RequestID)
		if m.Op == GameAttach && !c.proof(&m.Proof) {
			return false
		}
		c.u64(&m.ConnectionGen)
		if m.Op == GameAttach {
			c.u8(&m.Target)
			if m.Target != GameTargetX360 {
				return false
			}
		}
		c.u16(&m.PadHz)
		return m.RequestID != 0 && m.ConnectionGen != 0 && (m.PadHz == 125 || m.PadHz == 250 || m.PadHz == 500)
	case GamePadEdge, GamePadState:
		if !c.proof(&m.Proof) {
			return false
		}
		c.u64(&m.ConnectionGen)
		return m.ConnectionGen != 0 && c.pad(&m.Pad) && (m.Op != GamePadEdge || m.Pad.ButtonRevision != 0)
	case GameDetach:
		c.u64(&m.ConnectionGen)
		c.u16(&m.Reason)
		return m.ConnectionGen != 0
	case GameDetached:
		c.u64(&m.ConnectionGen)
		c.u8(&m.Result)
		return m.ConnectionGen != 0 && m.Result <= 2
	case GameArmFeedback, GameFeedbackArmed:
		c.u64(&m.RequestID)
		return m.RequestID != 0 && (m.Op == GameFeedbackArmed || c.proof(&m.Proof)) && c.device(m)
	case GameFeedbackStop, GameStopObserved:
		if !c.device(m) {
			return false
		}
		c.u64(&m.FeedbackSeq)
		if m.Op == GameFeedbackStop {
			c.u16(&m.Reason)
		} else {
			c.u8(&m.Result)
		}
		return m.FeedbackSeq != 0 && m.Result <= 2
	case GameDisarmFeedback:
		if !c.device(m) {
			return false
		}
		c.u16(&m.Reason)
		return true
	case GameMotor:
		return c.motor(m)
	}
	return false
}
