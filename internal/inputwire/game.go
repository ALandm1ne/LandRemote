package inputwire

import "landremote/internal/input"

const (
	MsgGamingControlV1 = 12 // reliable, ordered on Label
	GameLabel          = "landremote-gaming-v1"
	GameRootSlot       = 0xff
	MaxGameControl     = 256
	MaxGameReport      = 128
	gameReportFamily   = 0x47
	gameHeader         = 36
	gameVersion        = 1
)

// GameOp includes the family in the high byte. The two channels reuse op
// numbers, so that e.g. a Motion can never be mistaken for an Open.
type GameOp uint16

const (
	GameOpen GameOp = MsgGamingControlV1<<8 + 1 + iota
	GamePrepared
	GameReject
	GameChallenge
	GameProve
	GamePermit
	GameMotionFence
	GameClose
	GameClosed
	GameAttach
	GameAttached
	GamePadEdge
	GameDetach
	GameDetached
	GameArmFeedback
	GameFeedbackArmed
	GameFeedbackStop
	GameDisarmFeedback
	GameStopObserved
)

const (
	GameMotion GameOp = gameReportFamily<<8 + 1 + iota
	GamePadState
	GameMotor
)

const (
	GameMaskMouseKeyboard = 1
	GameMaskGamepad       = 2
	GameTargetX360        = 1
)

const (
	GameNormal uint16 = iota
	GameUserEscape
	GameFocus
	GameMediaStale
	GameLeaseExpired
	GameDesktop
	GameRevoked
	GameSourceChanged
	GameChannel
	GameProtocol
	GameOverload
	GameDevice
	GamePartialSubmit
	GamePolicy
	GameUnsupported
	GameQuarantined
	GameMaintenance
	GameLocalOwnerLost
	GameFeedbackLimit
)

type GameDirection byte

const (
	GameToHost GameDirection = 1 << iota
	GameToViewer
)

// GameRoute comes from the authenticated data channel, never from the
// packet. Only the session owner can verify its transport and negotiation.
// Slots defaults to the v1 profile (slot 0). A wider negotiated limit may
// explicitly enable up to four logical XInput slots.
type GameRoute struct {
	Label     string
	Direction GameDirection
	Slots     uint8
}

type GameBinding struct {
	MediaEpoch        uint64
	ConfigID          uint32
	SourceRevision    uint64
	DisplayRevision   uint64
	GeometryRevision  uint64
	WindowGeneration  uint64
	VisibilityEpoch   uint64
	FocusGeneration   uint64
	RenderGeneration  uint64
	LayoutRevision    uint64
	DecoderGeneration uint64
	SurfaceGeneration uint64
}

// GameRecord holds one op's fields by value. A decoded record owns no input
// buffer. Proof in Permit contains only PresentID and TagSerial. Motor uses
// Seq, while the reliable stop and its observation carry a separate FeedbackSeq.
type GameRecord struct {
	Op                          GameOp
	Slot                        byte
	LeaseID, Generation, Seq, Q uint64

	RequestID, TagEpoch    uint64
	Mask, Target, Result   byte
	MouseHz, PadHz, Reason uint16
	Gain                   input.GameGain
	Binding                GameBinding
	Proof                  input.GameProof

	Motion          input.GameMotion
	TerminalFastSeq uint64
	Edge            input.Event
	NextSegment     uint32

	ConnectionGen, FeedbackGen, FeedbackSeq uint64
	Pad                                     input.GamepadState
	Low, High, DurationMS                   uint16
}

type gameLayout struct {
	body      int
	direction GameDirection
}

// Body lengths exclude the common 36-byte header. Index zero is reserved.
var gameControls = [...]gameLayout{
	GameOpen & 255:           {20, GameToHost},
	GamePrepared & 255:       {19, GameToViewer},
	GameReject & 255:         {10, GameToViewer},
	GameChallenge & 255:      {0, GameToViewer},
	GameProve & 255:          {132, GameToHost},
	GamePermit & 255:         {16, GameToViewer},
	GameMotionFence & 255:    {80, GameToHost},
	GameClose & 255:          {2, GameToHost | GameToViewer},
	GameClosed & 255:         {3, GameToHost | GameToViewer},
	GameAttach & 255:         {59, GameToHost},
	GameAttached & 255:       {18, GameToViewer},
	GamePadEdge & 255:        {64, GameToHost},
	GameDetach & 255:         {10, GameToHost | GameToViewer},
	GameDetached & 255:       {9, GameToViewer},
	GameArmFeedback & 255:    {64, GameToHost},
	GameFeedbackArmed & 255:  {24, GameToViewer},
	GameFeedbackStop & 255:   {26, GameToViewer},
	GameDisarmFeedback & 255: {18, GameToHost},
	GameStopObserved & 255:   {25, GameToHost},
}

var gameReports = [...]gameLayout{
	GameMotion & 255:   {56, GameToHost},
	GamePadState & 255: {64, GameToHost},
	GameMotor & 255:    {24, GameToViewer},
}

func (r GameRoute) size(op GameOp) (int, error) {
	if r.Slots > input.GamepadSlots || (r.Direction != GameToHost && r.Direction != GameToViewer) {
		return 0, ErrRoute
	}
	table, limit := gameControls[:], MaxGameControl
	switch {
	case r.Label == Label && op>>8 == MsgGamingControlV1:
	case r.Label == GameLabel && op>>8 == gameReportFamily:
		table, limit = gameReports[:], MaxGameReport
	default:
		return 0, ErrRoute
	}
	n := int(byte(op))
	if n == 0 || n >= len(table) || table[n].direction&r.Direction == 0 || gameHeader+table[n].body > limit {
		return 0, ErrWire
	}
	return gameHeader + table[n].body, nil
}

func (m *GameRecord) validHeader(slots byte) bool {
	if m.Seq == 0 || (m.Slot != GameRootSlot && m.Slot >= max(slots, 1)) {
		return false
	}
	root := m.Slot == GameRootSlot
	if m.Op == GameOpen || (m.Op == GameReject && m.LeaseID == 0) {
		return root && m.LeaseID == 0 && m.Generation == 0 && m.Q == 0
	}
	if m.LeaseID == 0 || m.Generation == 0 {
		return false
	}
	switch m.Op {
	case GameReject: // refusal of an Attach (root) or Arm (slot)
		return m.Q == 0
	case GamePrepared, GameClose, GameClosed:
		return root && m.Q == 0
	case GameChallenge:
		return root && m.Q == m.Seq
	case GameProve, GamePermit, GameMotionFence, GameAttach, GameMotion:
		return root && m.Q != 0
	case GameDetach, GameDetached, GameFeedbackStop, GameDisarmFeedback, GameStopObserved:
		return !root && m.Q == 0
	case GameMotor:
		return !root // an all-zero stop can have q=0
	case GameAttached, GamePadEdge, GamePadState, GameArmFeedback, GameFeedbackArmed:
		return !root && m.Q != 0
	}
	return false
}

// EncodeGame writes exactly one record into dst. The returned slice aliases
// dst, which must have sufficient capacity. No buffer is allocated on failure.
func EncodeGame(dst []byte, route GameRoute, m GameRecord) ([]byte, error) {
	n, err := route.size(m.Op)
	if err != nil {
		return nil, err
	}
	if cap(dst) < n || !m.validHeader(route.Slots) || m.Reason > GameFeedbackLimit {
		return nil, ErrWire
	}
	b := dst[:n]
	b[0], b[1], b[2], b[3] = byte(m.Op>>8), gameVersion, byte(m.Op), m.Slot
	be.PutUint64(b[4:], m.LeaseID)
	be.PutUint64(b[12:], m.Generation)
	be.PutUint64(b[20:], m.Seq)
	be.PutUint64(b[28:], m.Q)
	c := gameBody{b: b[gameHeader:], writing: true}
	if !c.record(&m) || len(c.b) != 0 {
		return nil, ErrWire
	}
	return b, nil
}

// DecodeGame checks syntax, never authority. Challenge expiry, held state and
// correspondence to a real presented frame must be rechecked on submission.
// On an unknown reason in an otherwise valid stop, it returns the stop and
// ErrWire. Revoke the matching object before handling that protocol error.
func DecodeGame(route GameRoute, isString bool, b []byte) (GameRecord, error) {
	if isString || len(b) < gameHeader || b[1] != gameVersion {
		return GameRecord{}, ErrWire
	}
	op := GameOp(b[0])<<8 | GameOp(b[2])
	n, err := route.size(op)
	if err != nil {
		return GameRecord{}, err
	}
	if len(b) != n {
		return GameRecord{}, ErrWire
	}
	m := GameRecord{
		Op: op, Slot: b[3], LeaseID: be.Uint64(b[4:]), Generation: be.Uint64(b[12:]),
		Seq: be.Uint64(b[20:]), Q: be.Uint64(b[28:]),
	}
	c := gameBody{b: b[gameHeader:]}
	if !m.validHeader(route.Slots) || !c.record(&m) || len(c.b) != 0 {
		return GameRecord{}, ErrWire
	}
	if m.Reason > GameFeedbackLimit {
		switch m.Op {
		case GameClose, GameDetach, GameFeedbackStop, GameDisarmFeedback:
			return m, ErrWire
		}
		return GameRecord{}, ErrWire
	}
	return m, nil
}
