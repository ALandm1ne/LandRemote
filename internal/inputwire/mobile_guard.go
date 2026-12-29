package inputwire

// Kind 12 belongs to gaming. Do not autodetect old experiments by length.
const MsgMobileGuard byte = 13

const (
	OpForegroundChallenge byte = iota + 1
	OpForegroundReply
	OpBindTarget
	OpTargetBound
	OpPrepareText
	OpTextReady
	OpTextResult
	OpCancelTarget
)

const (
	StatusOK byte = iota
	StatusDenied
	StatusExpired
	StatusTargetChanged
	StatusRestricted
	StatusUnknown
)

type Direction byte

const (
	HostToController Direction = iota + 1
	ControllerToHost
)

// The size includes the fixed 20-byte header. Index zero is never valid.
var guardLayout = [...]struct {
	dir  Direction
	size int
}{
	OpForegroundChallenge: {HostToController, 44},
	OpForegroundReply:     {ControllerToHost, 76},
	OpBindTarget:          {ControllerToHost, 44},
	OpTargetBound:         {HostToController, 39},
	OpPrepareText:         {ControllerToHost, 72},
	OpTextReady:           {HostToController, 31},
	OpTextResult:          {HostToController, 29},
	OpCancelTarget:        {ControllerToHost, 36},
}

type FrameRef struct {
	FrameSerial, SourceRevision, DisplayRevision uint64
}

func (f FrameRef) Valid() bool {
	return f.FrameSerial != 0 && f.SourceRevision != 0 && f.DisplayRevision != 0
}

// MobileGuard is a tagged union. Fields absent from an op must be zero.
// Only the session owner can verify negotiation, liveness and request matching.
type MobileGuard struct {
	Op                     byte
	InputEpoch, RequestSeq uint64
	FrameRef
	PresentID, VisibilityEpoch, WindowGeneration, FocusGeneration uint64
	Status                                                        byte
	TargetRef                                                     [16]byte
	RemainingMS                                                   uint16
	Serial                                                        uint64
	ByteCount, UnitCount                                          uint16
}

func putFrame(b []byte, f FrameRef) {
	be.PutUint64(b, f.FrameSerial)
	be.PutUint64(b[8:], f.SourceRevision)
	be.PutUint64(b[16:], f.DisplayRevision)
}

func readFrame(b []byte) FrameRef {
	return FrameRef{be.Uint64(b), be.Uint64(b[8:]), be.Uint64(b[16:])}
}

func EncodeMobileGuard(m MobileGuard, dir Direction) ([]byte, error) {
	if m.Op == 0 || int(m.Op) >= len(guardLayout) || guardLayout[m.Op].dir != dir {
		return nil, ErrWire
	}
	b := make([]byte, guardLayout[m.Op].size)
	b[0], b[1], b[2] = MsgMobileGuard, 1, m.Op
	be.PutUint64(b[4:], m.InputEpoch)
	be.PutUint64(b[12:], m.RequestSeq)
	body := b[20:]
	switch m.Op {
	case OpForegroundChallenge, OpBindTarget, OpForegroundReply:
		putFrame(body, m.FrameRef)
		if m.Op == OpForegroundReply {
			be.PutUint64(body[24:], m.PresentID)
			be.PutUint64(body[32:], m.VisibilityEpoch)
			be.PutUint64(body[40:], m.WindowGeneration)
			be.PutUint64(body[48:], m.FocusGeneration)
		}
	case OpTargetBound:
		body[0] = m.Status
		copy(body[1:17], m.TargetRef[:])
		be.PutUint16(body[17:], m.RemainingMS)
	case OpCancelTarget, OpPrepareText:
		copy(body[:16], m.TargetRef[:])
		if m.Op == OpPrepareText {
			be.PutUint64(body[16:], m.Serial)
			putFrame(body[24:], m.FrameRef)
			be.PutUint16(body[48:], m.ByteCount)
			be.PutUint16(body[50:], m.UnitCount)
		}
	case OpTextReady, OpTextResult:
		body[0] = m.Status
		be.PutUint64(body[1:], m.Serial)
		if m.Op == OpTextReady {
			be.PutUint16(body[9:], m.RemainingMS)
		}
	}
	// Keep validation in one place and reject stray fields on the union.
	if decoded, err := DecodeMobileGuard(false, b, dir); err != nil || decoded != m {
		return nil, ErrWire
	}
	return b, nil
}

func DecodeMobileGuard(isString bool, b []byte, dir Direction) (MobileGuard, error) {
	if isString || len(b) < 20 || b[0] != MsgMobileGuard || b[1] != 1 || b[3] != 0 {
		return MobileGuard{}, ErrWire
	}
	op := b[2]
	if op == 0 || int(op) >= len(guardLayout) || guardLayout[op].dir != dir || len(b) != guardLayout[op].size {
		return MobileGuard{}, ErrWire
	}
	m := MobileGuard{Op: op, InputEpoch: be.Uint64(b[4:]), RequestSeq: be.Uint64(b[12:])}
	if m.InputEpoch == 0 || m.RequestSeq == 0 {
		return MobileGuard{}, ErrWire
	}
	body := b[20:]
	switch op {
	case OpForegroundChallenge, OpBindTarget, OpForegroundReply:
		m.FrameRef = readFrame(body)
		if !m.FrameRef.Valid() {
			return MobileGuard{}, ErrWire
		}
		if op == OpForegroundReply {
			m.PresentID = be.Uint64(body[24:])
			m.VisibilityEpoch = be.Uint64(body[32:])
			m.WindowGeneration = be.Uint64(body[40:])
			m.FocusGeneration = be.Uint64(body[48:])
			if m.PresentID == 0 || m.VisibilityEpoch == 0 || m.WindowGeneration == 0 || m.FocusGeneration == 0 {
				return MobileGuard{}, ErrWire
			}
		}
	case OpTargetBound:
		m.Status = body[0]
		m.TargetRef = [16]byte(body[1:17])
		m.RemainingMS = be.Uint16(body[17:])
		if (m.Status == StatusOK) != (m.TargetRef != [16]byte{}) {
			return MobileGuard{}, ErrWire
		}
	case OpCancelTarget, OpPrepareText:
		m.TargetRef = [16]byte(body[:16])
		if m.TargetRef == [16]byte{} {
			return MobileGuard{}, ErrWire
		}
		if op == OpPrepareText {
			m.Serial = be.Uint64(body[16:])
			m.FrameRef = readFrame(body[24:])
			m.ByteCount = be.Uint16(body[48:])
			m.UnitCount = be.Uint16(body[50:])
			if !m.FrameRef.Valid() || m.Serial == 0 || m.ByteCount == 0 || m.ByteCount > maxSafeBytes || m.UnitCount == 0 || m.UnitCount > maxSafeUnits {
				return MobileGuard{}, ErrWire
			}
		}
	case OpTextReady, OpTextResult:
		m.Status = body[0]
		m.Serial = be.Uint64(body[1:])
		if m.Serial == 0 {
			return MobileGuard{}, ErrWire
		}
		if op == OpTextReady {
			m.RemainingMS = be.Uint16(body[9:])
		}
	}
	if op == OpTargetBound && m.RemainingMS > 30000 || op == OpTextReady && m.RemainingMS > 500 || m.Status > StatusUnknown {
		return MobileGuard{}, ErrWire
	}
	if (op == OpTargetBound || op == OpTextReady) && (m.Status == StatusOK) != (m.RemainingMS != 0) {
		return MobileGuard{}, ErrWire
	}
	return m, nil
}
