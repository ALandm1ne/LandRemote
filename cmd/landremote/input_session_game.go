package main

import (
	"context"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/inputwire"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

// Single-channel profile. The reliable records and the replaceable reports
// keep their v1 encoding, sequence spaces and budgets. Both are carried by
// the verified ordered input transport. The controller opts in via DCEP.
// Only an opted-in host can advertise capabilities (14) after a successful
// desktop receipt. Legacy peers see no extra application data.
const (
	gameProtocol   = "landremote-input-game-v1"
	gameCapsKind   = 14
	gameVersion    = 1
	gameReportKind = byte(inputwire.GameMotion >> 8)
	gameMouseHz    = 1000
	gamePadHz      = 250
)

func gameChannel(d *webrtc.DataChannel) bool {
	return d != nil && orderedInput(d) && !d.Negotiated() && d.Protocol() == gameProtocol
}

func gamePacket(b []byte) bool {
	return len(b) != 0 && (b[0] == gameCapsKind || b[0] == inputwire.MsgGamingControlV1 || b[0] == gameReportKind)
}

type gameLink struct {
	epoch   uint64
	send    func([]byte) error
	reader  *inputwire.GameReceiver
	writer  *inputwire.GameWriter
	reports inputwire.GameRoute
}

func newGameLink(epoch uint64, to inputwire.GameDirection, send func([]byte) error) gameLink {
	from := inputwire.GameToViewer
	if to == inputwire.GameToViewer {
		from = inputwire.GameToHost
	}
	return gameLink{
		epoch: epoch, send: send,
		reader:  inputwire.NewGameReceiver(epoch, inputwire.GameRoute{Label: inputwire.Label, Direction: from}),
		writer:  inputwire.NewGameWriter(epoch, inputwire.GameRoute{Label: inputwire.Label, Direction: to}),
		reports: inputwire.GameRoute{Label: inputwire.GameLabel, Direction: to},
	}
}

func (l *gameLink) decode(m webrtc.DataChannelMessage) (inputwire.GameRecord, bool, error) {
	label := inputwire.Label
	if len(m.Data) != 0 && m.Data[0] == gameReportKind {
		label = inputwire.GameLabel
	}
	return l.reader.ReceiveGame(time.Now(), l.epoch, label, m.IsString, m.Data, gameMouseHz, gamePadHz)
}

func (l *gameLink) write(m inputwire.GameRecord) error {
	if byte(m.Op>>8) == gameReportKind {
		var buf [inputwire.MaxGameReport]byte
		b, err := inputwire.EncodeGame(buf[:], l.reports, m)
		if err != nil {
			return err
		}
		return l.send(b)
	}
	_, err := l.writer.Send(l.epoch, m, l.send)
	return err
}

// Capture time belongs to the tag, never to receipt arrival. The small
// ring is local to the capture owner and independent of the device lock.
type gameHistory struct {
	tracking atomic.Bool // only a pending or active game needs tagged AU inspection
	mu       sync.Mutex
	frames   [128]struct {
		tag  winmedia.FrameTag
		at   time.Time
		sent bool
	}
}

func (h *gameHistory) issued(tag winmedia.FrameTag, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := &h.frames[tag.Serial%uint64(len(h.frames))]
	f.tag, f.at, f.sent = tag, at, false
}

// A serial alone cannot attest delivery. The desktop proof is shared by
// all tags within an epoch, including frames dropped by the sender.
func (h *gameHistory) sent(tag winmedia.FrameTag) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := &h.frames[tag.Serial%uint64(len(h.frames))]
	if f.tag == tag {
		f.sent = true
	}
}

func (h *gameHistory) verify(epoch uint64, p input.GameProof) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.frames[p.TagSerial%uint64(len(h.frames))]
	return f.at, f.sent && f.tag.Epoch == epoch && f.tag.Serial == p.TagSerial && f.tag.Proof == p.TagProof
}

type hostGame struct {
	mu sync.Mutex
	gameLink
	host              *input.Host
	owner             *pairedHostInput
	history           *gameHistory
	probe             func() wininput.GamepadStatus
	open              func() (input.GamepadDevice, error)
	enabled, disabled bool
	padStatus         wininput.GamepadStatus
	// Only a successful, current desktop receipt can supply a proof.
	shown                    input.Frame
	session                  *input.GameSession
	id, generation           uint64
	binding                  inputwire.GameBinding
	accepted                 input.GameRef
	lastChallenge            time.Time
	pads                     *input.GamepadManager
	slot                     input.GamepadLease
	slotGeneration, feedback uint64
}

// Bind after the paired owner has verified the shared RTP/SCTP path. The
// capture history survives reconnects, the protocol and devices do not.
func (h *pairedHostInput) bindGame(epoch uint64, ih *input.Host, history *gameHistory, d *webrtc.DataChannel, bound func() bool) *hostGame {
	if !gameChannel(d) || epoch == 0 || ih == nil || history == nil || h.scope.OrdinaryOnly || h.memory != nil {
		return nil
	}
	if _, ok := h.dev.(input.GameDevice); !ok {
		return nil
	}
	return newHostGame(epoch, h, ih, history, func(b []byte) error {
		if !bound() || d.ReadyState() != webrtc.DataChannelStateOpen || d.BufferedAmount() > 64<<10 {
			return errInputChannelClosed
		}
		return d.Send(b)
	})
}

func newHostGame(epoch uint64, owner *pairedHostInput, h *input.Host, history *gameHistory, send func([]byte) error) *hostGame {
	return &hostGame{gameLink: newGameLink(epoch, inputwire.GameToViewer, send), host: h, owner: owner, history: history,
		probe: wininput.ProbeGamepad, open: wininput.OpenGamepad}
}

// The ordinary endpoint supplies its already authorized SendInput device.
// Keep the managed worker's cleanup receipts on the same underlying device.
func (d *b2InputDevice) GameInputHealthy() bool {
	dev, ok := d.Device.(input.GameDevice)
	return ok && !d.failed && dev.GameInputHealthy()
}

func (d *b2InputDevice) ApplyGameBatch(move, edge input.Event, claim func() bool) error {
	if !d.GameInputHealthy() {
		return input.ErrDevice
	}
	err := d.Device.(input.GameDevice).ApplyGameBatch(move, edge, claim)
	if err != nil {
		d.failed = true
	}
	return err
}

// No session mutex may be required by the native pad's final ReportIf
// check. The manager owns the slot lock and revocation may be waiting on it.
type gamePadRoot struct {
	session *input.GameSession
	owner   *pairedHostInput
}

func (r gamePadRoot) GamepadAllowed(id uint64) bool {
	return r.session.GamepadAllowed(id) && r.owner.authorizedDesktop() == hostaccess.UserDesktop &&
		(r.owner.access.execution == nil || r.owner.access.execution.Allows(executeInput))
}

// dispatch belongs to one verified, ordered paired channel. Do not use this
// route for assistance, simulator, mobile, login or unpaired desktop input.
func (g *hostGame) dispatch(bound bool, m webrtc.DataChannelMessage) error {
	h := g.owner
	if !gamePacket(m.Data) {
		err := h.dispatch(g.host, bound, m)
		if err == nil && len(m.Data) != 0 {
			g.observe(m.Data)
		}
		return err
	}
	if !g.allowed(bound, false) {
		return input.ErrPaused
	}

	// Do not hold owner.mu while a driver submits. Revoke/Disconnect must
	// be able to fence a call in progress through the Host's one-shot gate.
	err := g.receive(m)
	if err == input.ErrDevice {
		h.mu.Lock()
		if h.active == g.host {
			h.access.deviceBlocked = true
			h.invalidateLocked()
		}
		h.mu.Unlock()
	}
	return err
}

func (g *hostGame) allowed(bound, initial bool) bool {
	h := g.owner
	h.mu.Lock()
	defer h.mu.Unlock()
	if !bound || g.host == nil || h.active != g.host || h.scope.OrdinaryOnly || h.memory != nil {
		return false
	}
	h.observeLocked()
	dev, ok := h.dev.(input.GameDevice)
	return ok && !h.revoked && h.access.state.Desktop == hostaccess.UserDesktop &&
		h.access.allows(h.access.evidence) && h.authorizedDesktop() == hostaccess.UserDesktop &&
		(!initial || dev.GameInputHealthy())
}

func (g *hostGame) root(op inputwire.GameOp) inputwire.GameRecord {
	return inputwire.GameRecord{Op: op, Slot: inputwire.GameRootSlot, LeaseID: g.id, Generation: g.generation}
}

func (g *hostGame) device(op inputwire.GameOp) inputwire.GameRecord {
	return inputwire.GameRecord{Op: op, LeaseID: g.id, Generation: g.slot.Generation,
		ConnectionGen: g.slot.ConnectionGen, FeedbackGen: g.feedback}
}

func (g *hostGame) closeLocked(reason uint16, reply bool) error {
	if g.session == nil {
		return nil
	}
	g.session.Close() // seals both devices before any network write
	g.history.tracking.Store(false)
	op := inputwire.GameClose
	if reply {
		op = inputwire.GameClosed
	}
	m := g.root(op)
	m.Reason = reason
	g.session, g.pads, g.id, g.generation, g.feedback = nil, nil, 0, 0, 0
	g.slot, g.binding, g.accepted = input.GamepadLease{}, inputwire.GameBinding{}, input.GameRef{}
	g.lastChallenge = time.Time{}
	return g.write(m)
}

func (g *hostGame) challenge() error {
	// Set the challenge clock before sending. A loopback response can be
	// waiting on the reader as soon as Send returns.
	now := time.Now()
	if !g.lastChallenge.IsZero() && now.Sub(g.lastChallenge) < input.GameChallengeInterval {
		return nil
	}
	_, err := g.writer.Send(g.epoch, g.root(inputwire.GameChallenge), func(b []byte) error {
		q := binary.BigEndian.Uint64(b[28:])
		if err := g.session.Challenge(q); err != nil {
			return err
		}
		g.lastChallenge = time.Now()
		return g.send(b)
	})
	return err
}

func (g *hostGame) prepare(m inputwire.GameRecord) error {
	reject := func(reason uint16) error {
		r := g.root(inputwire.GameReject)
		r.RequestID, r.Reason = m.RequestID, reason
		return g.write(r)
	}
	if g.session != nil {
		// A second request may have crossed the first Prepared while the
		// user was cancelling. Never replace or extend the first lease.
		return g.write(inputwire.GameRecord{Op: inputwire.GameReject, Slot: inputwire.GameRootSlot,
			RequestID: m.RequestID, Reason: inputwire.GamePolicy})
	}
	if !g.host.ActivePresentation(g.shown.Epoch) {
		return reject(inputwire.GameMediaStale)
	}
	opts := input.GameOptions{MouseHz: m.MouseHz, Gain: m.Gain, Verify: g.history.verify}
	if m.Mask&inputwire.GameMaskGamepad != 0 {
		if !g.padStatus.Available {
			return reject(inputwire.GameUnsupported)
		}
		opts.Gamepads = input.NewGamepadManager(nil)
	}
	// PrepareGame rotates the input epoch. Start recording before capture
	// can issue its first tag in that epoch, even on a persistent source.
	g.history.tracking.Store(true)
	s, err := g.host.PrepareGame(opts)
	if err != nil {
		g.history.tracking.Store(false)
		return reject(inputwire.GameDevice)
	}
	g.session, g.pads = s, opts.Gamepads
	g.id, g.generation, _ = s.Identity()
	prepared := g.root(inputwire.GamePrepared)
	prepared.TagEpoch, prepared.RequestID, prepared.Mask, prepared.MouseHz = g.generation, m.RequestID, m.Mask, m.MouseHz
	if err := g.write(prepared); err != nil {
		return err
	}
	return g.challenge()
}

func (g *hostGame) prove(m inputwire.GameRecord) error {
	p := m.Proof
	if m.Binding.MediaEpoch != g.epoch || g.shown.Epoch != g.generation || p.TagSerial != g.shown.Serial ||
		p.TagProof != g.shown.Proof || p.PresentID <= g.accepted.Proof.PresentID ||
		p.AUSeq <= g.accepted.Proof.AUSeq || p.TagSerial <= g.accepted.Proof.TagSerial ||
		g.accepted.Q != 0 && m.Binding != g.binding {
		return input.ErrFrame
	}
	ref := input.GameRef{LeaseID: g.id, Generation: g.generation, Q: m.Q, Proof: p}
	if err := g.session.Prove(ref); err != nil {
		return err
	}
	g.binding, g.accepted = m.Binding, ref
	permit := g.root(inputwire.GamePermit)
	permit.Proof, permit.Q = p, m.Q
	return g.write(permit)
}

func (g *hostGame) pad(m inputwire.GameRecord) error {
	if g.pads == nil {
		return input.ErrPaused
	}
	if m.Op != inputwire.GameAttach && (g.slot.Generation == 0 || m.Generation != g.slot.Generation || m.ConnectionGen != g.slot.ConnectionGen) {
		return nil // the previous physical connection has already detached
	}
	switch m.Op {
	case inputwire.GameDetach:
		reply := g.device(inputwire.GameDetached)
		if err := g.pads.Detach(g.slot); err != nil {
			return err
		}
		g.slot, g.feedback = input.GamepadLease{}, 0
		return g.write(reply)
	case inputwire.GameDisarmFeedback:
		if err := g.pads.DisarmFeedback(g.slot, m.FeedbackGen); err != nil {
			return err
		}
		g.feedback = 0
		return nil
	case inputwire.GameStopObserved:
		return nil
	}
	until, err := g.session.CheckGamepad(g.id, m.Q, m.Proof)
	if err != nil {
		return err
	}
	switch m.Op {
	case inputwire.GameAttach:
		if g.slot.Generation != 0 || m.PadHz != gamePadHz {
			return input.ErrEvent
		}
		g.slotGeneration++
		slot := input.GamepadLease{LeaseID: g.id, Generation: g.slotGeneration, ConnectionGen: m.ConnectionGen, Root: gamePadRoot{g.session, g.owner}}
		if err := g.pads.Attach(slot, until, g.open); err != nil {
			r := g.root(inputwire.GameReject)
			r.RequestID, r.Reason = m.RequestID, inputwire.GameDevice
			return g.write(r)
		}
		g.slot = slot
		r := g.device(inputwire.GameAttached)
		r.RequestID, r.PadHz, r.Q = m.RequestID, m.PadHz, m.Q
		return g.write(r)
	case inputwire.GamePadState:
		if err := g.pads.Report(g.slot, m.Seq, m.Pad, until); err != nil {
			return err
		}
		return g.pads.Tick(0)
	case inputwire.GamePadEdge:
		return g.pads.Edge(g.slot, m.Pad, until)
	case inputwire.GameArmFeedback:
		if err := g.pads.ArmFeedback(g.slot, m.FeedbackGen); err != nil {
			r := g.device(inputwire.GameReject)
			r.RequestID, r.Reason = m.RequestID, inputwire.GameDevice
			return g.write(r)
		}
		g.feedback = m.FeedbackGen
		r := g.device(inputwire.GameFeedbackArmed)
		r.RequestID, r.Q = m.RequestID, m.Q
		return g.write(r)
	}
	return inputwire.ErrWire
}

func (g *hostGame) handle(m inputwire.GameRecord) error {
	if m.Op == inputwire.GameOpen {
		return g.prepare(m)
	}
	if g.session == nil || m.LeaseID != g.id || m.Slot == inputwire.GameRootSlot && m.Generation != g.generation {
		return nil // in flight when a previous root was closed
	}
	switch m.Op {
	case inputwire.GameClose:
		return g.closeLocked(m.Reason, true)
	case inputwire.GameProve:
		return g.prove(m)
	case inputwire.GameMotion, inputwire.GameMotionFence:
		if err := m.QueueMouse(g.session); err != nil {
			return err
		}
		return g.session.Tick()
	default:
		return g.pad(m)
	}
}

// observe is called only after desktop dispatch has authenticated the receipt.
func (g *hostGame) observe(b []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch b[0] {
	case inputwire.MsgPresented:
		if len(b) == 33 {
			g.shown = input.Frame{Epoch: binary.BigEndian.Uint64(b[1:]), Serial: binary.BigEndian.Uint64(b[9:]), Proof: [16]byte(b[17:])}
			if !g.disabled && !g.enabled && g.shown.Epoch>>32 == g.epoch && g.allowed(true, true) {
				g.padStatus = g.probe()
				if g.host.ActivePresentation(g.shown.Epoch) {
					g.enabled = g.capabilities() == nil
					g.disabled = !g.enabled
				}
			}
		}
	case inputwire.MsgView, inputwire.MsgNotPresented:
		if b[0] == inputwire.MsgNotPresented || len(b) == 3 && b[1] == 0 {
			g.shown = input.Frame{}
			_ = g.closeLocked(inputwire.GameFocus, false)
		}
	}
}

func (g *hostGame) receive(msg webrtc.DataChannelMessage) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disabled || !gamePacket(msg.Data) {
		return inputwire.ErrRoute
	}
	if !g.enabled {
		return inputwire.ErrRoute
	}
	m, ok, err := g.decode(msg)
	if err != nil {
		g.disabled = true
	} else if ok {
		err = g.handle(m)
		if err == nil && m.LeaseID == g.id && g.id != 0 {
			switch m.Op {
			case inputwire.GameMotion, inputwire.GameMotionFence, inputwire.GamePadEdge, inputwire.GamePadState:
				g.owner.lastInputNano.Store(time.Now().UnixNano())
			}
		}
	}
	if err != nil {
		_ = g.closeLocked(inputwire.GameProtocol, false)
	}
	return err
}

func (g *hostGame) capabilities() error {
	flags := byte(inputwire.GameMaskMouseKeyboard)
	if g.padStatus.Available {
		flags |= inputwire.GameMaskGamepad
	}
	return g.send(append([]byte{gameCapsKind, gameVersion, flags}, g.padStatus.Reason...))
}

func (g *hostGame) tick() error {
	if g.enabled && g.owner.authorizedDesktop() != hostaccess.UserDesktop {
		g.enabled = false
		g.shown = input.Frame{}
		if err := g.closeLocked(inputwire.GameRevoked, false); err != nil {
			return err
		}
		return g.send([]byte{gameCapsKind, gameVersion, 0})
	}
	if g.session == nil {
		return nil
	}
	if epoch, _ := g.host.CursorPolicy(); epoch != g.generation {
		return g.closeLocked(inputwire.GameRevoked, false)
	}
	if err := g.challenge(); err != nil {
		return err
	}
	if g.slot.Generation == 0 {
		return nil
	}
	if err := g.pads.Tick(0); err != nil {
		m := g.device(inputwire.GameDetached)
		g.slot, g.feedback = input.GamepadLease{}, 0
		return g.write(m)
	}
	if g.feedback == 0 {
		return nil
	}
	f, send, err := g.pads.PollFeedback(g.slot, g.feedback)
	if err != nil {
		g.feedback = 0
		return nil
	}
	if !send {
		return nil
	}
	r := g.device(inputwire.GameMotor)
	r.Q, r.Seq, r.Low, r.High, r.DurationMS = g.accepted.Q, f.Seq, f.Low, f.High, f.DurationMS
	if err := g.write(r); err != nil {
		return err
	}
	if f.DurationMS == 0 {
		r := g.device(inputwire.GameFeedbackStop)
		r.FeedbackSeq = f.Seq
		return g.write(r)
	}
	return nil
}

func (g *hostGame) run(ctx context.Context, bound func() bool) {
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.disabled = true
		_ = g.closeLocked(inputwire.GameChannel, false)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if !bound() {
				return
			}
			g.mu.Lock()
			err := g.tick()
			g.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// viewerGame is serialized with focus, frame receipts and ordinary input by
// viewerInput.mu. Lease and slot generations are never inferred from Qt.
type viewerGame struct {
	gameLink
	output                                    func(qtGameCapabilities, *input.GamepadMotor)
	caps                                      qtGameCapabilities
	advertised                                bool
	want, mask                                byte
	request, opening, attach, arm             uint64
	id, generation, challenge                 uint64
	proving, permit                           input.GameRef
	binding                                   inputwire.GameBinding
	deadline, proofUntil                      time.Time
	mouse                                     *input.MotionSource
	buttons                                   uint8
	keys                                      [256]bool
	connection, slot, report, feedback, motor uint64
	pad                                       input.GamepadState
	armed                                     bool
}

func newViewerGame(epoch uint64, send func([]byte) error, out func(qtGameCapabilities, *input.GamepadMotor)) *viewerGame {
	return &viewerGame{gameLink: newGameLink(epoch, inputwire.GameToHost, send), output: out}
}

func (g *viewerGame) busy() bool                  { return g.want != 0 || g.opening != 0 || g.id != 0 }
func (g *viewerGame) publish()                    { g.output(g.caps, nil) }
func (g *viewerGame) rumble(f input.GamepadMotor) { g.output(g.caps, &f) }

func (g *viewerGame) root(op inputwire.GameOp) inputwire.GameRecord {
	return inputwire.GameRecord{Op: op, Slot: inputwire.GameRootSlot, LeaseID: g.id, Generation: g.generation}
}

func (g *viewerGame) device(op inputwire.GameOp) inputwire.GameRecord {
	return inputwire.GameRecord{Op: op, LeaseID: g.id, Generation: g.slot, ConnectionGen: g.connection, FeedbackGen: g.feedback}
}

func (g *viewerGame) forgetPad() {
	if g.armed {
		g.rumble(input.GamepadMotor{})
	}
	g.attach, g.slot, g.arm, g.report, g.feedback, g.motor = 0, 0, 0, 0, 0, 0
	g.armed, g.pad = false, input.GamepadState{}
}

func (g *viewerGame) reset() {
	g.forgetPad()
	g.opening, g.id, g.generation, g.challenge, g.mask = 0, 0, 0, 0, 0
	g.mouse, g.buttons, g.keys = nil, 0, [256]bool{}
	g.permit, g.proving, g.binding = input.GameRef{}, input.GameRef{}, inputwire.GameBinding{}
	g.deadline, g.proofUntil = time.Time{}, time.Time{}
	g.caps.RelativeMouseActive = false
}

func (g *viewerGame) stop(reason uint16) {
	if !g.busy() {
		return
	}
	m := g.root(inputwire.GameClose)
	m.Reason = reason
	g.want = 0
	g.reset()
	if m.LeaseID != 0 {
		_ = g.write(m)
	}
	g.publish()
}

func (g *viewerGame) disable() {
	g.caps = qtGameCapabilities{}
	if g.busy() {
		g.stop(inputwire.GameProtocol)
	} else {
		g.publish()
	}
}

func (g *viewerGame) openRoot() error {
	if g.want == 0 || g.opening != 0 || g.id != 0 {
		return nil
	}
	g.request++
	g.opening, g.mask = g.request, g.want
	m := g.root(inputwire.GameOpen)
	m.RequestID, m.Mask = g.request, g.mask
	if m.Mask&inputwire.GameMaskMouseKeyboard != 0 {
		m.MouseHz = gameMouseHz
		m.Gain = input.GameGain{X: 65536, Y: 65536}
	}
	g.deadline = time.Now().Add(2 * time.Second)
	return g.write(m)
}

func (g *viewerGame) mode(on bool) error {
	if !on {
		g.stop(inputwire.GameUserEscape)
		return nil
	}
	if !g.caps.RelativeMouseSupported || g.want&inputwire.GameMaskMouseKeyboard != 0 {
		g.publish()
		return nil
	}
	g.want |= inputwire.GameMaskMouseKeyboard
	if g.id != 0 || g.opening != 0 {
		// Upgrading pad-only requires a new root and a new presentation.
		g.restart()
		return nil
	}
	return g.openRoot()
}

func (g *viewerGame) restart() {
	if g.opening != 0 {
		// Prepared will supply the identity needed to retire this root.
		return
	}
	m := g.root(inputwire.GameClose)
	g.reset()
	if m.LeaseID != 0 {
		_ = g.write(m)
	}
	g.deadline = time.Now().Add(2 * time.Second)
}

func (g *viewerGame) attachPad() error {
	if g.permit.Q == 0 || g.want&inputwire.GameMaskGamepad == 0 || g.attach != 0 || g.slot != 0 {
		return nil
	}
	g.request++
	g.attach, g.connection = g.request, g.request
	m := g.root(inputwire.GameAttach)
	m.RequestID, m.ConnectionGen, m.Target, m.PadHz = g.request, g.connection, inputwire.GameTargetX360, gamePadHz
	m.Q, m.Proof = g.permit.Q, g.permit.Proof
	return g.write(m)
}

func (g *viewerGame) padState(connected bool, p input.GamepadState) error {
	if !connected {
		g.want &^= inputwire.GameMaskGamepad
		if g.want == 0 && (g.id != 0 || g.opening != 0) {
			g.stop(inputwire.GameUserEscape)
		} else if g.slot != 0 {
			m := g.device(inputwire.GameDetach)
			g.forgetPad()
			return g.write(m)
		}
		return nil
	}
	if !g.caps.GamepadAvailable || g.expired(time.Now()) {
		return nil
	}
	if g.want&inputwire.GameMaskGamepad == 0 {
		if p != (input.GamepadState{}) {
			return nil
		}
		g.want |= inputwire.GameMaskGamepad
		if g.mask != 0 && g.mask&inputwire.GameMaskGamepad == 0 {
			g.restart()
			return nil
		}
		if g.id == 0 {
			return g.openRoot()
		}
		return g.attachPad()
	}
	if g.slot == 0 || g.permit.Q == 0 {
		return nil
	}
	p.ButtonRevision = g.pad.ButtonRevision
	m := g.device(inputwire.GamePadState)
	if g.pad.Buttons != p.Buttons {
		if g.caps.RelativeMouseActive {
			if err := g.edge(input.Event{}); err != nil {
				return err
			}
		}
		p.ButtonRevision++
		m.Op = inputwire.GamePadEdge
	} else {
		g.report++
		m.Seq = g.report
	}
	g.pad = p
	m.Q, m.Proof, m.Pad = g.permit.Q, g.permit.Proof, p
	return g.write(m)
}

// The ordinary receipt has already gone out on this same reliable channel.
// An inactive, repeated, untagged or prior-generation AU cannot answer q.
func (v *viewerInput) gamePresented(msg qtPresentMsg, t winmedia.FrameTag) error {
	g := v.game
	if !v.focused || v.epoch != t.Epoch || t.Epoch>>32 != g.epoch || !msg.Shown || !msg.Active || !msg.Tagged {
		return nil
	}
	if !g.advertised || g.expired(time.Now()) {
		return nil
	}
	if g.id == 0 {
		return g.openRoot()
	}
	if g.generation != t.Epoch {
		if t.Epoch > g.generation {
			g.stop(inputwire.GameSourceChanged)
		}
		return nil
	}
	if g.challenge == 0 || g.proving.Q != 0 {
		return nil
	}
	// Present2 pins a single surface/decoder/layout to the config and a
	// single visibility/focus interval to the input epoch. Present3 can
	// supply more specific revisions when negotiated.
	config := uint64(msg.configID)
	b := inputwire.GameBinding{MediaEpoch: g.epoch, ConfigID: msg.configID,
		SourceRevision: t.Epoch, DisplayRevision: config, GeometryRevision: config, WindowGeneration: g.epoch,
		VisibilityEpoch: t.Epoch, FocusGeneration: t.Epoch, RenderGeneration: config, LayoutRevision: config,
		DecoderGeneration: config, SurfaceGeneration: config}
	p := input.GameProof{PresentID: msg.Seq, AUSeq: msg.Seq, TagSerial: t.Serial, TagProof: t.Proof}
	if s := msg.swap; s != nil {
		b.SourceRevision, b.DisplayRevision, b.GeometryRevision = s.SourceRevision, s.DisplayRevision, s.GeometryRevision
		b.WindowGeneration, b.VisibilityEpoch, b.FocusGeneration = s.WindowGeneration, s.VisibilityEpoch, s.FocusGeneration
		p.PresentID, p.AUSeq = s.PresentID, s.AUSeq
	}
	if g.binding.ConfigID != 0 && g.binding != b {
		g.stop(inputwire.GameSourceChanged)
		return nil
	}
	m := g.root(inputwire.GameProve)
	m.Q, m.Proof, m.Binding = g.challenge, p, b
	g.proving = input.GameRef{LeaseID: g.id, Generation: g.generation, Q: m.Q, Proof: p}
	g.proofUntil = time.Now().Add(input.GamepadIdle)
	g.challenge, g.binding = 0, b
	return g.write(m)
}

// Reasons are stable protocol identifiers. Keep arbitrary peer text out
// of the local viewer, including invalid UTF-8 and control characters.
func validGameReason(b []byte, available bool) bool {
	if available || len(b) == 0 {
		return len(b) == 0
	}
	for _, c := range b {
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func (g *viewerGame) receive(msg webrtc.DataChannelMessage) error {
	b := msg.Data
	if msg.IsString || !gamePacket(b) {
		return inputwire.ErrWire
	}
	if b[0] == gameCapsKind {
		if len(b) < 3 || len(b) > 131 || b[1] != gameVersion || b[2]&^byte(3) != 0 ||
			!validGameReason(b[3:], b[2]&inputwire.GameMaskGamepad != 0) {
			return inputwire.ErrWire
		}
		g.advertised = true
		g.caps.RelativeMouseSupported = b[2]&inputwire.GameMaskMouseKeyboard != 0
		g.caps.GamepadAvailable = b[2]&inputwire.GameMaskGamepad != 0
		g.caps.GamepadReason = string(b[3:])
		if g.want&^b[2] != 0 {
			g.stop(inputwire.GameRevoked)
		} else {
			g.publish()
		}
		return nil
	}
	if !g.advertised {
		return inputwire.ErrRoute
	}
	m, ok, err := g.decode(msg)
	if err != nil || !ok {
		return err
	}
	g.expired(time.Now())
	if m.Op == inputwire.GamePrepared {
		if g.opening == 0 || m.RequestID != g.opening {
			// The user escaped while preparation was in flight.
			return g.write(inputwire.GameRecord{Op: inputwire.GameClose, Slot: inputwire.GameRootSlot, LeaseID: m.LeaseID, Generation: m.Generation, Reason: inputwire.GameUserEscape})
		}
		if m.Mask != g.mask || m.Generation != m.TagEpoch || m.TagEpoch>>32 != g.epoch {
			return inputwire.ErrWire
		}
		g.opening, g.id, g.generation = 0, m.LeaseID, m.Generation
		if g.want&^g.mask != 0 {
			g.restart()
			return nil
		}
		if m.MouseHz != 0 {
			g.mouse, err = input.NewMotionSource(m.MouseHz)
		}
		return err
	}
	if m.Op == inputwire.GameReject && m.LeaseID == 0 {
		if m.RequestID == g.opening {
			g.stop(m.Reason)
		}
		return nil
	}
	if m.LeaseID != g.id || m.Slot == inputwire.GameRootSlot && m.Generation != g.generation {
		return nil
	}
	switch m.Op {
	case inputwire.GameChallenge:
		g.challenge = m.Q
	case inputwire.GamePermit:
		p := g.proving
		if m.Q != p.Q || m.Proof.TagSerial != p.Proof.TagSerial || m.Proof.PresentID != p.Proof.PresentID {
			return inputwire.ErrWire
		}
		first := g.permit.Q == 0
		if !time.Now().Before(g.proofUntil) {
			g.stop(inputwire.GameLeaseExpired)
			return nil
		}
		g.permit, g.proving = p, input.GameRef{}
		g.deadline = g.proofUntil
		if first {
			g.caps.RelativeMouseActive = g.mouse != nil
			g.publish()
			return g.attachPad()
		}
	case inputwire.GameClose:
		reply := g.root(inputwire.GameClosed)
		reply.Reason = m.Reason
		g.want = 0
		g.reset()
		g.publish()
		return g.write(reply)
	case inputwire.GameReject:
		if m.RequestID == g.attach {
			g.caps.GamepadAvailable, g.caps.GamepadReason = false, "vigembus_open_failed"
			g.attach = 0
			g.want &^= inputwire.GameMaskGamepad
			if g.want == 0 {
				g.stop(m.Reason)
			} else {
				g.publish()
			}
		}
	case inputwire.GameAttached:
		if m.RequestID != g.attach || m.ConnectionGen != g.connection || m.PadHz != gamePadHz {
			return inputwire.ErrWire
		}
		g.attach, g.slot = 0, m.Generation
		if g.want&inputwire.GameMaskGamepad == 0 {
			return g.padState(false, input.GamepadState{})
		}
		// The first local sample was neutral. Start the virtual slot neutral
		// too, without replaying any intervening held report.
		if err := g.padState(true, input.GamepadState{}); err != nil {
			return err
		}
		g.request++
		g.feedback, g.arm = g.request, g.request
		r := g.device(inputwire.GameArmFeedback)
		r.RequestID, r.Q, r.Proof = g.arm, g.permit.Q, g.permit.Proof
		return g.write(r)
	case inputwire.GameDetached, inputwire.GameDetach:
		if m.ConnectionGen == g.connection && m.Generation == g.slot {
			g.forgetPad()
			g.want &^= inputwire.GameMaskGamepad
			if g.want == 0 {
				g.stop(inputwire.GameDevice)
			}
		}
	case inputwire.GameFeedbackArmed, inputwire.GameMotor, inputwire.GameFeedbackStop:
		if m.Generation != g.slot || m.ConnectionGen != g.connection || m.FeedbackGen != g.feedback {
			return nil
		}
		if m.Op == inputwire.GameFeedbackArmed {
			g.armed = m.RequestID == g.arm
			return nil
		}
		if !g.armed {
			return nil
		}
		seq := m.Seq
		if m.Op == inputwire.GameFeedbackStop {
			seq = m.FeedbackSeq
		}
		if seq > g.motor {
			g.motor = seq
			if m.DurationMS == 0 {
				g.rumble(input.GamepadMotor{Seq: seq})
			} else if left := time.Until(g.deadline) / time.Millisecond; m.Q == g.permit.Q && left > 0 {
				g.rumble(input.GamepadMotor{Seq: seq, Low: m.Low, High: m.High, DurationMS: min(m.DurationMS, uint16(left))})
			}
		}
	}
	return nil
}

func (g *viewerGame) sendMouse(r input.MouseReport) error {
	m := g.root(inputwire.GameMotion)
	m.Q, m.Proof, m.Motion = g.permit.Q, g.permit.Proof, r.Motion
	m.Seq = r.FastSeq
	if r.NextSegment != 0 {
		m.Op, m.Edge, m.TerminalFastSeq, m.NextSegment = inputwire.GameMotionFence, r.Edge, r.FastSeq, r.NextSegment
	}
	return g.write(m)
}

func (g *viewerGame) edge(e input.Event) error {
	r, err := g.mouse.Fence(e)
	if err != nil {
		return err
	}
	return g.sendMouse(r)
}

func (g *viewerGame) key(e input.Event) error {
	if !g.caps.RelativeMouseActive || g.expired(time.Now()) || e.Kind != input.Key || !input.ValidGameEdge(e) || g.keys[e.Code] == e.Down {
		return nil
	}
	g.keys[e.Code] = e.Down
	return g.edge(e)
}

func (g *viewerGame) delta(dx, dy int32, buttons uint8, wx, wy int32) error {
	now := time.Now()
	if !g.caps.RelativeMouseActive || g.expired(now) {
		return nil
	}
	r, ok, err := g.mouse.Add(dx, dy, uint32(now.UnixMicro()), now)
	if err != nil {
		return err
	}
	if ok {
		if err := g.sendMouse(r); err != nil {
			return err
		}
	}
	for code := uint16(1); code <= 5; code++ {
		bit := uint8(1) << (code - 1)
		if (buttons^g.buttons)&bit != 0 {
			if err := g.edge(input.Event{Kind: input.Button, Code: code, Down: buttons&bit != 0}); err != nil {
				return err
			}
		}
	}
	g.buttons = buttons
	if wx != 0 || wy != 0 {
		return g.edge(input.Event{Kind: input.Wheel, X: wx, Y: wy})
	}
	return g.tick(now)
}

func (g *viewerGame) expired(now time.Time) bool {
	if g.busy() && !now.Before(g.deadline) {
		g.stop(inputwire.GameLeaseExpired)
		return true
	}
	return false
}

func (g *viewerGame) tick(now time.Time) error {
	if g.expired(now) || !g.caps.RelativeMouseActive {
		return nil
	}
	r, ok, err := g.mouse.Tick(now)
	if err != nil || !ok {
		return err
	}
	return g.sendMouse(r)
}
