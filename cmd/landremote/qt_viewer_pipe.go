package main

// Qt viewer pipe protocol v1/v2 (Windows byte-mode duplex named pipe).
//
// Every record starts with an 8-byte header, little-endian:
//   uint32 payload length (excluding header), uint16 type, uint16 reserved (0).
// Records may be fragmented or combined by the transport. All payloads except
// VideoAU and VideoAU2 are one UTF-8 JSON object. See viewerPipeLimit for
// per-kind limits. Kinds above 34 require explicit, mutually offered capabilities.
// Integers are decimal in JSON. Preserve 64-bit receipt values exactly; Unix ns
// can exceed the precision of a double. Unknown incoming fields/types, invalid
// lengths, reserved header bits and malformed payloads close the connection.
// Fields marked ? may be omitted. Other fields are emitted as listed on Go messages.
//
// Qt -> Go:
//   1 Hello {version:1|2, token:string, decodeCaps?:qtDecodeCapsMsg (v2 only), capabilities?:object (v2 only), controllerWidth?:u32,
//       controllerHeight?:u32, controllerDpiPercent?:u32, controllerRefreshHz?:u32, mediaControls?:bool, appliedMedia?:bool, clipboardControls?:bool, audioOutputControls?:bool}
//   2 PresentReceipt {shown:bool, tagged:bool, captureNs:i64, receivedNs:i64,
//       seq:u64, width:u32, height:u32, active:bool}
//   3 Key {usage:u16, down:bool, lockMask?:u8, hasLockMask?:bool}
//   4 Pointer {kind:"move"|"button"|"wheel", x:number, y:number,
//       button?:u16, down?:bool, wheelX?:i32, wheelY?:i32}
//   5 ClearInput {}
//   6 SendSAS {}
//   7 SetAudioMute {muted:bool}
//   DisplayApply, DisplayRestore, SuperScreenSet and FileDrop include an
//   optional generation (one-based count of transitions to connected).
//   This also fences writes buffered on the Qt side of the duplex pipe.
//   8 DisplayApply {all Preference fields below except restoreOnDisconnect,
//       controllerWidth?:u32, controllerHeight?:u32, controllerDpiPercent?:u32, controllerRefreshHz?:u32,
//       savePreference?:bool} (default true)
//   9 DisplayRestore {resetPreference?:bool} (default false)
//  10 FileDrop {paths:[absolute local path string], x?:number, y?:number}
//       Include both coordinates or neither.
//  11 KeyframeRequest {refreshDisplay?:bool} (also return the latest host state)
//  12 CloseSession {}
//  13 SetMediaPrefs {bitrateMbps, fpsCap, encoderMode, audioBitrateKbps, audioJitterMode}
//     v2 also accepts videoCodec? and chroma444?.
//  14 SetAudioVolume {volume:int}
//  15 SetHudPrefs {visible:bool, expanded:bool, posX:number, posY:number}
//       Persists layout only. visible remains required for wire compatibility.
//
//  23 SuperScreenSet {enabled:bool, controllerWidth?:u32, controllerHeight?:u32,
//       controllerDpiPercent?:u32, controllerRefreshHz?:u32}
//
//  24 MonitorMetrics {controllerRefreshHz:u32}; zero means unknown.
//       Sending this frame also opts into applied-media telemetry.
//  25 SetClipboardSync {enabled:bool} with mutually negotiated clipboardControls.
//  40 HostUpdateCommand (qtHostUpdateIntent) with mutual hostUpdateControls.
//  70 relative_mouse_mode {type,generation,enabled}
//  71 relative_mouse_delta {type,generation,dx,dy,buttons,wheelX?,wheelY?}
//     or gamepad_state {type,generation,connected,buttons,lt,rt,lx,ly,rx,ry}
//
// Go -> Qt:
//  16 VideoAU: 32-byte prefix followed by 1..4,194,304 H.264 Annex B bytes.
//       Offset 0: i64 captureNs (0, unavailable in the current RTP protocol).
//       Offset 8: i64 receivedNs (Go Unix ns when the sink dequeued the AU).
//       Offset 16: u64 seq (starts at 1, monotonically increasing, gaps allowed).
//       Offset 24: u8 flags (bit 0 tagged, bit 1 IDR), offsets 25..31 zero.
//       The private LandRemote proof SEI is stripped. Other NALs are retained.
//  17 Cursor {visible:bool, width:u16, height:u16, hotX:u16, hotY:u16,
//       system?:u8, rgba?:string, reset?:bool}
//  18 SessionState {phase:"connecting"|"connected"|"reconnecting"|"closed",
//       readOnly:bool, controlAuthorized:bool, audioAvailable:bool,
//       audioMuted:bool, peerId:string, peerName:string, reason:string,
//       hostWidth:u32, hostHeight:u32}
//  19 DisplayState {state?:State, preference:Preference, result?:Result}
//  20 Telemetry {fps:number, bitrateKbps:number, rttMs:number, width:u32,
//       height:u32, droppedFrames:u64, pipeDrops:u64}
//       With mediaControls, also rttKnown:bool, sessionSeconds:u64, transport:string,
//       codec:string, upstreamDrops:u64, audioTargetMs:int, audioPlcFrames:u64,
//       requestedBitrateMbps:u32, requestedFpsCap:u32.
//       With appliedMedia, also monitorRefreshHz:u32,
//       effectiveFpsCap:u32, maxFpsForRes:u32, h264Level:u32, capturePath:string.
//  21 ControlCommand {action:"reveal"|"close"}
//  22 MediaState {all SetMediaPrefs fields, audioVolume, hudVisible, hudExpanded, hudPosX, hudPosY, notice}
//     v2 adds videoCodec, chroma444, activeCodec, activeChroma, experimentalFeatures.
//  26 ClipboardState {enabled:bool, effective:bool, available:bool, reason:string}
//  41 HostUpdateState with mutual hostUpdateControls.
//  72 game_capabilities or gamepad_rumble. 70-72 require gamingInputV1,
//     a pinned v2 pipe and the current connection generation.
//
// Preference = {resolutionMode:"keep"|"follow_controller"|"custom",
//   customWidth?:u32, customHeight?:u32, refreshHz?:u32,
//   dpiMode:"keep"|"recommended"|"follow_controller"|"custom",
//   customDpiPercent?:u32, dpiByResolution?:object mapping "WIDTHxHEIGHT" to u32,
//   restoreOnDisconnect?:bool,superScreenOnConnect?:bool}. A zero controller metric falls back to the
//   primary monitor's corresponding metric. Report physical pixels and DPI %.
//   Hello metrics apply to startup. DisplayApply supplies the current monitor.
//   keep/keep restores the baseline; all live applies restore on disconnect.
//   savePreference records the validated choice once sent to the host.
//   resetPreference saves keep/keep when sending an explicit restore.
// State = {currentMode:{width:u32,height:u32,refreshHz:u32},
//   resolutions?:[{Width:u32,Height:u32,RefreshRatesHz:[u32]}],
//   dpi:{supported:bool,currentPercent:u32,recommendedPercent:u32,
//        availablePercents?:[u32],error?:string},
//   hasBaseline?:bool,pendingUnlock?:bool,superScreenSupported?:bool,
//   superScreenActive?:bool,superScreenPendingRestore?:bool,superScreenError?:string}.
// Result = {ok:bool,deferred?:bool,error?:string,degradedReason?:string,
//   resolutionChanged?:bool,refreshChanged?:bool,dpiChanged?:bool,
//   superScreenChanged?:bool,superScreenActive?:bool,state?:State}.
// In a live SuperScreenSet reply superScreenChanged is explicit, even
// when false. Only a final reply matched by the bridge ends that switch.
// Each live display command first gets a state-free {ok:true,deferred:true}
// receipt in pipe order. The latest command supersedes any older edit. The
// host request ID stays in Go because the v1 viewer rejects unknown keys.
// Cursor rgba is base64 straight-alpha RGBA, top-down, width*height*4 bytes.
// System cursor IDs are the input.CursorShape ordinals (1 arrow, 2 I-beam,
// 3 wait, 4 cross, 5 up arrow, 6 NW-SE, 7 NE-SW, 8 W-E, 9 N-S, 10 all,
// 11 no, 12 hand, 13 app starting, 14 help, 15 pin, 16 person).
// An invisible/reset cursor has no separate overlay. AudioAvailable reports
// negotiated audio. ControlAuthorized reports a verified controllable path;
// the host still checks its own policy and presentation lease for each event.
// Telemetry fps counts newly presented frames per second, bitrateKbps is RTP
// payload kbit/s, rttMs is selected ICE pair RTT (0 until known).
// droppedFrames and pipeDrops count upstream and local queue drops respectively.
//
// Open the exact local pipeName returned by desktop-bridge and send Hello first.
// The one-use token is 32 random bytes encoded as 64 hex characters. The server
// grants access only to the current Windows user and rejects remote clients.
// Set mediaControls:true in Hello for an immediate MediaState and enhanced Telemetry.
// Older viewers strictly check the seven legacy telemetry keys and message IDs.
// The first SessionState acknowledges Hello. A bad Hello receives no reply.
// CloseSession or EOF ends only the outgoing session. On server close, process
// the final closed state and close command if received, then close the handle.
//
// Return a receipt only for actual visible presentations, echoing the complete
// AU metadata including seq, and supplying the displayed coded dimensions.
// active means the focused canvas owns input. While still visible/active,
// repeat the current receipt within 250 ms to maintain its visibility lease.
// A repeat cannot authorize input anew. Use shown:false when hidden and
// ClearInput synchronously on focus loss or entering toolbar/menu UI. A fresh
// presentation is required to resume. Discard decoder backlog on reconnect.
// Pointer x/y are in [0,1] relative to the coded picture, excluding Qt's
// letterboxing, with endpoints inclusive.
// Buttons 1..5 are left, right, middle, X1, X2. Wheel deltas are Win32 units
// (120 per detent; positive right/up). Key usages match internal/wininput's
// physical HID mapping and consumer aliases. Suppress auto-repeat and raw
// lock edges; lockMask is caps=1, num=2, scroll=4. Usage 0 with hasLockMask
// set sends a standalone lock snapshot. Use SendSAS for secure attention.
//
// Control/state is prioritized at record boundaries, with cursor and telemetry
// coalesced. Video has qtVideoDepth queued AUs plus one write in flight. On overflow
// or explicit KeyframeRequest, queued AUs are discarded and deltas are skipped
// until the next IDR, requested over WebRTC. Read the pipe continuously, even
// while decode/render is busy: bytes of an in-flight AU cannot be interleaved.
// A two-second write deadline disconnects an unresponsive client.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/prefs"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/windisplay"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
)

type qtFrameType uint16

// The shared registry covers 1..63. Keep the game extension separate so
// unassigned IDs, including the gap above 63, retain their existing behavior.
const (
	qtGamingModeRequest qtFrameType = 70
	qtGamingInputBatch  qtFrameType = 71
	qtGamingInputState  qtFrameType = 72
	qtGamePipePrefix                = "\\\\.\\pipe\\landremote-qt-viewer-g1-"
)

func (k qtFrameType) validSize(n uint32) bool {
	switch k {
	case qtGamingModeRequest, qtGamingInputBatch:
		return n > 2 && n <= 1024
	case qtGamingInputState:
		return n > 2 && n <= 2048
	}
	return k.sizeOK(n)
}

const (
	qtHello qtFrameType = iota + 1
	qtPresent
	qtKey
	qtPointer
	qtClearInput
	qtSendSAS
	qtSetAudioMute
	qtDisplayApply
	qtDisplayRestore
	qtFileDrop
	qtKeyframeRequest
	qtCloseSession
	qtMsgSetMediaPrefs
	qtMsgSetAudioVolume
	qtMsgSetHudPrefs
)

const (
	qtVideoAU qtFrameType = iota + 16
	qtCursor
	qtSessionState
	qtDisplayState
	qtTelemetry
	qtControlCommand
	qtMsgMediaState
)

// Local-only, negotiated with audioOutputControls in descriptor and Hello.
// 27 SetAudioOutput {audioOutputDeviceId:string|null,requestId:1..MaxInt64}
// 28 AudioOutputState (qtOutputState), 29 ListAudioOutputs {}
const (
	qtSetAudioOutput   qtFrameType = 27
	qtAudioOutputState qtFrameType = 28
	qtListAudioOutputs qtFrameType = 29
)

// v2 keeps SessionState first. VideoConfig must be acknowledged before
// VideoAU2 (replaces 16). Present2 replaces 2. All 64-bit JSON fields on
// these new messages use decimal strings. See testdata/viewer-pipe-v2-golden.json.
const (
	qtVideoConfig qtFrameType = 30
	qtVideoAU2    qtFrameType = 31
	qtConfigAck   qtFrameType = 32
	qtPresent2    qtFrameType = 33
	qtPathStats   qtFrameType = 34

	qtVideoPrefix2 = 48
	qtAckLimit     = 2 * time.Second
)

const qtSuperScreenSet qtFrameType = 23

// Qt -> Go, {"controllerRefreshHz": uint32}; zero clears the known refresh rate.
const qtMonitorMetrics qtFrameType = 24

const (
	qtSetClipboardSync qtFrameType = 25
	qtClipboardState   qtFrameType = 26
)

const (
	qtVideoPrefix = 32
	qtVideoDepth  = videoHandoffDepth
	qtWriteLimit  = 2 * time.Second
)

// One-shot commands and VideoConfig pin their epoch. Never resolve an old frame
// through the sink's current-sharing callbacks after a reconnect.
type qtTarget struct {
	epoch   uint64
	display *webrtc.DataChannel
	sharing *sharingEpoch
}

type qtFrame struct {
	kind        qtFrameType
	data        []byte
	target      *qtTarget
	rumbleUntil time.Time
}

func readQtFrame(r io.Reader, allowed func(qtFrameType) bool) (qtFrame, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return qtFrame{}, err
	}
	n := binary.LittleEndian.Uint32(header[:4])
	kind := qtFrameType(binary.LittleEndian.Uint16(header[4:6]))
	if header[6] != 0 || header[7] != 0 || !kind.validSize(n) || !allowed(kind) {
		return qtFrame{}, errors.New("invalid Qt viewer frame header")
	}
	f := qtFrame{kind: kind, data: make([]byte, n)}
	_, err := io.ReadFull(r, f.data)
	return f, err
}

func writeQtFrame(w io.Writer, f qtFrame) error {
	if uint64(len(f.data)) > math.MaxUint32 || !f.kind.validSize(uint32(len(f.data))) {
		return errors.New("invalid Qt viewer frame size")
	}
	var header [8]byte
	binary.LittleEndian.PutUint32(header[:4], uint32(len(f.data)))
	binary.LittleEndian.PutUint16(header[4:6], uint16(f.kind))
	for _, part := range [][]byte{header[:], f.data} {
		if n, err := w.Write(part); err != nil {
			return err
		} else if n != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func decodeQtJSON(data []byte, value any) error {
	if data = bytes.TrimSpace(data); len(data) == 0 || data[0] != '{' || !utf8.Valid(data) {
		return errors.New("Qt viewer payload must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("trailing Qt viewer payload")
	}
	return nil
}

func qtJSON(kind qtFrameType, value any) qtFrame {
	data, err := json.Marshal(value)
	if err != nil || !kind.validSize(uint32(len(data))) {
		return qtFrame{}
	}
	return qtFrame{kind: kind, data: data}
}

type qtCodecFormatCaps struct {
	NV12   bool `json:"nv12,omitempty"`
	P010   bool `json:"p010,omitempty"`
	YUV444 bool `json:"yuv444,omitempty"`
}

type qtDecodeCapsMsg struct {
	Codecs    map[string]qtCodecFormatCaps `json:"codecs,omitempty"`
	MaxWidth  uint32                       `json:"maxWidth,omitempty"`
	MaxHeight uint32                       `json:"maxHeight,omitempty"`
	MaxFPS    uint32                       `json:"maxFps,omitempty"`
}

func (m *qtDecodeCapsMsg) endpoint() (rendezvous.VideoEndpointCaps, error) {
	caps := baselineVideoCaps()
	if m == nil {
		return caps, nil
	}
	if m.MaxWidth > 16384 || m.MaxHeight > 16384 || m.MaxFPS > winmedia.MaxFPSCap || m.MaxWidth == 1 || m.MaxHeight == 1 {
		return caps, errors.New("invalid Qt decoder limits")
	}
	caps.MaxWidth, caps.MaxHeight, caps.MaxFPS = m.MaxWidth, m.MaxHeight, m.MaxFPS
	for codec, c := range m.Codecs {
		switch codec {
		case "h264", "hevc", "av1":
		default:
			return caps, errors.New("unknown Qt codec")
		}
		if codec == "h264" && !c.NV12 {
			return caps, errors.New("Qt baseline unavailable")
		}
		// The v2 sink extracts receipt tags for all three codecs above.
		caps.Codecs[codec] = rendezvous.VideoCodecCaps{NV12: c.NV12, P010: c.P010, YUV444: c.YUV444, FrameProof: true}
	}
	return caps, nil
}

// Decoder format support is
// independent of trusted source geometry and cannot grant strict 1:1.
type qtWireCapabilities struct {
	viewerPipeCapabilities
	GamingInputV1    bool `json:"gamingInputV1,omitempty"`
	ViewportControls bool `json:"viewportControls"`
	FrameGeometryV1  bool `json:"frameGeometryV1"`
	RenderResizeV1   bool `json:"renderResizeV1"`
	MappedFileDropV1 bool `json:"mappedFileDropV1"`
}

type qtHelloMsg struct {
	HostUpdateControls  bool                `json:"hostUpdateControls,omitempty"`
	Capabilities        *qtWireCapabilities `json:"capabilities,omitempty"`
	DecodeCaps          *qtDecodeCapsMsg    `json:"decodeCaps,omitempty"`
	AudioOutputControls bool                `json:"audioOutputControls,omitempty"`
	ClipboardControls   bool                `json:"clipboardControls,omitempty"`
	AppliedMedia        bool                `json:"appliedMedia,omitempty"`
	MediaControls       bool                `json:"mediaControls,omitempty"`
	Version             int                 `json:"version"`
	Token               string              `json:"token"`
	controllerMonitor
}

type qtVideoConfigMsg struct {
	ConfigID  uint32 `json:"configId"`
	Epoch     string `json:"epoch"`
	Codec     string `json:"codec"`
	Profile   string `json:"profile"`
	Level     int    `json:"level"`
	Tier      string `json:"tier"`
	Framing   string `json:"framing"`
	CodedW    uint32 `json:"codedW"`
	CodedH    uint32 `json:"codedH"`
	VisibleX  uint32 `json:"visibleX"`
	VisibleY  uint32 `json:"visibleY"`
	VisibleW  uint32 `json:"visibleW"`
	VisibleH  uint32 `json:"visibleH"`
	Chroma    string `json:"chroma"`
	BitDepth  int    `json:"bitDepth"`
	Primaries string `json:"primaries"`
	Transfer  string `json:"transfer"`
	Matrix    string `json:"matrix"`
	Range     string `json:"range"`
	MaxAU     uint32 `json:"maxAU"`
}

func qtConfigFor(id uint32, epoch uint64, f rendezvous.VideoFormat) qtVideoConfigMsg {
	// Negotiated maxima are not picture dimensions. The decoder discovers
	// the coded and visible rectangles from the first random access unit.
	m := qtVideoConfigMsg{ConfigID: id, Epoch: strconv.FormatUint(epoch, 10), Codec: f.Codec, Profile: f.Profile, Level: f.Level,
		Framing: f.Framing, Chroma: f.Chroma, BitDepth: f.BitDepth, Primaries: "bt709", Transfer: "bt709", Matrix: "bt709", Range: "limited", MaxAU: f.MaxAU}
	switch m.Codec {
	case "hevc":
		m.Tier = "high"
	case "av1":
		m.Tier = "main"
	}
	if m.MaxAU == 0 {
		m.MaxAU = winmedia.MaxAU
	}
	return m
}

type qtVideoAU2Msg struct {
	CaptureNS, ReceivedNS int64
	Seq                   uint64
	Flags, Codec          byte
	ConfigID              uint32
	Epoch                 uint64
	RTPTimestamp90k       uint32
	AU                    []byte
}

func qtCodecID(codec string) byte {
	switch codec {
	case "h264":
		return 1
	case "hevc":
		return 2
	case "av1":
		return 3
	}
	return 0
}

func (m qtVideoAU2Msg) valid(maxAU uint32) bool {
	return m.Seq != 0 && m.ConfigID != 0 && m.Epoch != 0 && m.Flags&^3 == 0 && m.Codec >= 1 && m.Codec <= 3 &&
		len(m.AU) > 0 && len(m.AU) <= winmedia.MaxAU && (maxAU == 0 || uint32(len(m.AU)) <= maxAU)
}

func encodeQtVideoAU2(m qtVideoAU2Msg, maxAU uint32) ([]byte, error) {
	if !m.valid(maxAU) {
		return nil, errors.New("invalid Qt VideoAU2")
	}
	b := make([]byte, qtVideoPrefix2+len(m.AU))
	le := binary.LittleEndian
	le.PutUint64(b, uint64(m.CaptureNS))
	le.PutUint64(b[8:], uint64(m.ReceivedNS))
	le.PutUint64(b[16:], m.Seq)
	b[24], b[25] = m.Flags, m.Codec
	le.PutUint16(b[26:], qtVideoPrefix2)
	le.PutUint32(b[28:], m.ConfigID)
	le.PutUint64(b[32:], m.Epoch)
	le.PutUint32(b[40:], m.RTPTimestamp90k)
	le.PutUint32(b[44:], uint32(len(m.AU)))
	copy(b[48:], m.AU)
	return b, nil
}

func decodeQtVideoAU2(b []byte, maxAU uint32) (qtVideoAU2Msg, error) {
	le := binary.LittleEndian
	if len(b) <= qtVideoPrefix2 || len(b) > qtVideoPrefix2+winmedia.MaxAU || le.Uint16(b[26:]) != qtVideoPrefix2 || le.Uint32(b[44:]) != uint32(len(b)-qtVideoPrefix2) {
		return qtVideoAU2Msg{}, errors.New("invalid Qt VideoAU2 length")
	}
	m := qtVideoAU2Msg{CaptureNS: int64(le.Uint64(b)), ReceivedNS: int64(le.Uint64(b[8:])), Seq: le.Uint64(b[16:]),
		Flags: b[24], Codec: b[25], ConfigID: le.Uint32(b[28:]), Epoch: le.Uint64(b[32:]), RTPTimestamp90k: le.Uint32(b[40:]), AU: b[48:]}
	if !m.valid(maxAU) {
		return qtVideoAU2Msg{}, errors.New("invalid Qt VideoAU2")
	}
	return m, nil
}

type qtConfigAckMsg struct {
	ConfigID uint32 `json:"configId"`
	Epoch    uint64 `json:"epoch,string"`
	OK       bool   `json:"ok"`
	Reason   string `json:"reason"`
}

type qtPresent2Msg struct {
	Shown      bool   `json:"shown"`
	Active     bool   `json:"active"`
	Tagged     bool   `json:"tagged"`
	Width      uint32 `json:"width"`
	Height     uint32 `json:"height"`
	Seq        uint64 `json:"seq,string"`
	CaptureNS  int64  `json:"captureNs,string"`
	ReceivedNS int64  `json:"receivedNs,string"`
	Epoch      uint64 `json:"epoch,string"`
	ConfigID   uint32 `json:"configId"`
}

// A presentation is a swap, not necessarily a new access unit. All 64-bit
// fields remain decimal strings even when they fit into a JSON double.
type qtPresent3Msg struct {
	qtPresent2Msg
	PresentID        uint64 `json:"presentId,string"`
	SourceRevision   uint64 `json:"sourceRevision,string"`
	DisplayRevision  uint64 `json:"displayRevision,string"`
	GeometryRevision uint64 `json:"geometryRevision,string"`
	WindowGeneration uint64 `json:"windowGeneration,string"`
	VisibilityEpoch  uint64 `json:"visibilityEpoch,string"`
	FocusGeneration  uint64 `json:"focusGeneration,string"`
	AUSeq            uint64 `json:"auSeq,string"`
}

type qtPathStatsMsg struct {
	Epoch         uint64   `json:"epoch,string"`
	Route         string   `json:"route"`
	Family        string   `json:"family"`
	RelayProtocol string   `json:"relayProtocol"`
	RTTKnown      bool     `json:"rttKnown"`
	RTTMs         *float64 `json:"rttMs"`
	VideoKbps     float64  `json:"videoKbps"`
	RxKbps        *float64 `json:"rxKbps"`
	TxKbps        *float64 `json:"txKbps"`
	LossPct       *float64 `json:"lossPct"`
	JitterMs      *float64 `json:"jitterMs"`
}

type qtPresentMsg struct {
	epoch      uint64
	configID   uint32
	swap       *qtPresent3Msg
	CaptureNS  int64  `json:"captureNs"`
	ReceivedNS int64  `json:"receivedNs"`
	Seq        uint64 `json:"seq"`
	Width      uint32 `json:"width"`
	Height     uint32 `json:"height"`
	Shown      bool   `json:"shown"`
	Tagged     bool   `json:"tagged"`
	Active     bool   `json:"active"`
}

type qtKeyMsg struct {
	Usage       uint16         `json:"usage"`
	Down        bool           `json:"down"`
	LockMask    input.LockKeys `json:"lockMask,omitempty"`
	HasLockMask bool           `json:"hasLockMask,omitempty"`
}

type qtPointerMsg struct {
	Kind   string   `json:"kind"`
	X      *float64 `json:"x"`
	Y      *float64 `json:"y"`
	Button uint16   `json:"button,omitempty"`
	Down   bool     `json:"down,omitempty"`
	WheelX int32    `json:"wheelX,omitempty"`
	WheelY int32    `json:"wheelY,omitempty"`
}

type qtKeyframeMsg struct {
	RefreshDisplay bool   `json:"refreshDisplay,omitempty"`
	Generation     uint64 `json:"generation,omitempty"`
}

type qtMuteMsg struct {
	Muted *bool `json:"muted"`
}

type qtApplyMsg struct {
	Generation uint64 `json:"generation,omitempty"`
	peerDisplayConfig
	controllerMonitor
	SavePreference *bool `json:"savePreference,omitempty"`
}

type qtSuperScreenSetMsg struct {
	Generation uint64 `json:"generation,omitempty"`
	Enabled    bool   `json:"enabled"`
	controllerMonitor
}

type qtRestoreMsg struct {
	Generation      uint64 `json:"generation,omitempty"`
	ResetPreference bool   `json:"resetPreference,omitempty"`
}

type qtDropMsg struct {
	Generation uint64   `json:"generation,omitempty"`
	Paths      []string `json:"paths"`
	X          *float64 `json:"x,omitempty"`
	Y          *float64 `json:"y,omitempty"`
}

type qtCursorMsg struct {
	Visible bool   `json:"visible"`
	InVideo bool   `json:"inVideo,omitempty"`
	Width   uint16 `json:"width"`
	Height  uint16 `json:"height"`
	HotX    uint16 `json:"hotX"`
	HotY    uint16 `json:"hotY"`
	System  byte   `json:"system,omitempty"`
	RGBA    []byte `json:"rgba,omitempty"`
	Reset   bool   `json:"reset,omitempty"`
}

type qtSessionMsg struct {
	Phase             string `json:"phase"`
	ReadOnly          bool   `json:"readOnly"`
	ControlAuthorized bool   `json:"controlAuthorized"`
	AudioAvailable    bool   `json:"audioAvailable"`
	AudioMuted        bool   `json:"audioMuted"`
	PeerID            string `json:"peerId"`
	PeerName          string `json:"peerName"`
	Reason            string `json:"reason"`
	HostWidth         uint32 `json:"hostWidth"`
	HostHeight        uint32 `json:"hostHeight"`
}

type qtDisplayMsg struct {
	State      *displayWireState  `json:"state,omitempty"`
	Preference peerDisplayConfig  `json:"preference"`
	Result     *displayWireResult `json:"result,omitempty"`
}

// Frozen v1 projection. Local endpoint preferences never travel in media frames.
type qtMediaPrefs struct {
	BitrateMbps      uint32 `json:"bitrateMbps"`
	FPSCap           uint32 `json:"fpsCap"`
	EncoderMode      string `json:"encoderMode"`
	AudioBitrateKbps uint32 `json:"audioBitrateKbps"`
	AudioJitterMode  string `json:"audioJitterMode"`
}

func projectMedia(m peerMediaConfig) qtMediaPrefs {
	return qtMediaPrefs{m.BitrateMbps, m.FPSCap, m.EncoderMode, m.AudioBitrateKbps, m.AudioJitterMode}
}

type qtMediaState struct {
	experimentalFeatures bool
	videoCodec           string
	chroma444            bool
	qtMediaPrefs
	AudioVolume int     `json:"audioVolume"`
	HudVisible  bool    `json:"hudVisible"`
	HudExpanded bool    `json:"hudExpanded"`
	HudPosX     float64 `json:"hudPosX"`
	HudPosY     float64 `json:"hudPosY"`
	Notice      string  `json:"notice"`
}

func makeQtMediaState(media peerMediaConfig, ui controllerUIConfig, notice string) qtMediaState {
	return qtMediaState{
		videoCodec: media.VideoCodec, chroma444: media.Chroma444, experimentalFeatures: ui.ExperimentalFeatures,
		qtMediaPrefs: projectMedia(media),
		AudioVolume:  ui.AudioVolume,
		HudVisible:   ui.HudVisible,
		HudExpanded:  ui.HudExpanded,
		HudPosX:      ui.HudPosX,
		HudPosY:      ui.HudPosY,
		Notice:       notice,
	}
}

type QtAppliedTelemetry struct {
	EffectiveFPSCap  int    `json:"effectiveFpsCap"`
	MaxFPSForRes     int    `json:"maxFpsForRes"`
	H264Level        int    `json:"h264Level"`
	CapturePath      string `json:"capturePath"`
	MonitorRefreshHz uint32 `json:"monitorRefreshHz"`
}
type QtMediaTelemetry struct {
	RTTKnown             bool   `json:"rttKnown"`
	SessionSeconds       uint64 `json:"sessionSeconds"`
	Transport            string `json:"transport"`
	Codec                string `json:"codec"`
	UpstreamDrops        uint64 `json:"upstreamDrops"`
	AudioTargetMs        int    `json:"audioTargetMs"`
	AudioPLCFrames       uint64 `json:"audioPlcFrames"`
	RequestedBitrateMbps uint32 `json:"requestedBitrateMbps"`
	RequestedFPSCap      uint32 `json:"requestedFpsCap"`
}
type qtTelemetryMsg struct {
	*QtAppliedTelemetry
	*QtMediaTelemetry
	FPS         float64 `json:"fps"`
	BitrateKbps float64 `json:"bitrateKbps"`
	RTTMs       float64 `json:"rttMs"`
	Width       uint32  `json:"width"`
	Height      uint32  `json:"height"`
	Dropped     uint64  `json:"droppedFrames"`
	PipeDrops   uint64  `json:"pipeDrops"`
}

type qtCommandMsg struct {
	Action string `json:"action"`
}

type qtVideoMeta struct {
	seq      uint64
	received int64
	proof    winmedia.FrameTag
	tagged   bool
}

type qtVideoFrame struct {
	frame qtFrame
	meta  qtVideoMeta
}

type qtViewerPipe struct {
	gamingInput      bool
	gameRouter       *pairedViewerInput
	hostUpdate       qtHostUpdate
	parent           *qtViewerIdentity
	viewerCtx        context.Context
	viewport         *viewportService
	viewportControls bool
	viewportMu       sync.Mutex // serialize peer acknowledgments and global refreshes
	// Hello settings are immutable after ready. All video transitions use mu.
	capabilities      viewerPipeCapabilities
	version           int
	advertised        bool
	writing           qtVideoMeta
	decodeCaps        rendezvous.VideoEndpointCaps
	format            rendezvous.VideoFormat
	configID          uint32
	ackPending, acked bool
	ackDeadline       time.Time
	rejected          *rendezvous.VideoFormat
	OnFormatRejected  func(epoch uint64)
	onPresented       func(epoch uint64)
	pathStats         qtFrame
	family            string
	clipboardControls bool
	clipboardPrefs    *peerPreferences
	sharing           *sharingEpoch
	lastClipboard     *qtClipboardMsg
	clipboardEdit     *qtClipboardEdit // latest pending edit, nil while worker is idle
	appliedMedia      bool
	mediaControls     bool            // negotiated at Hello; guarded by mu
	session           qtViewerSession // immutable; snapshot derives state under mu
	ln                net.Listener
	ready             chan struct{}
	done              chan struct{}
	wake              chan struct{}
	in                chan qtFrame

	mu                  sync.Mutex
	conn                net.Conn
	closing             bool
	authed              bool
	refresh             func(uint32)
	applied             winmedia.ActiveMediaStatus
	monitor             controllerMonitor
	media               qtMediaState
	audioOutputControls bool
	playback            *audioControl
	output              qtOutputState
	outputRevision      uint64
	setOutput           func(*string, uint64) error
	setVolume           func(int) error
	listOutputs         func()
	setMedia            func(peerMediaConfig) error
	updateUI            func(func(*controllerUIConfig)) error
	connectedAt         time.Time
	transport           string
	state               qtSessionMsg
	display             qtDisplayMsg
	controls            []qtFrame
	cursor              qtFrame
	telemetry           qtFrame
	video               []qtVideoFrame
	waitIDR             bool
	needKey             bool
	seq                 uint64
	pipeDrops           uint64
	history             [512]qtVideoMeta
	progress            qtVideoProgress
	epoch               uint64
	rtpBytes            int64
	rtpDropped          int64
	rttMs               float64

	// p.mu guards both the transport epoch and Qt's count of verified
	// connections. Failed connection attempts advance only the former.
	generation     uint64
	displayClient  *controllerDisplayClient
	displayDC      *webrtc.DataChannel
	detached       bool
	liveDisplay    bool
	pendingDisplay qtFrameType
}

func openQtViewerPipe(peer, name string, readOnly bool) (*qtViewerPipe, error) {
	id, err := rendezvous.RandomHex(16)
	if err != nil {
		return nil, err
	}
	token, err := rendezvous.RandomHex(32)
	if err != nil {
		return nil, err
	}
	sid, err := qtViewerLogonSID()
	if err != nil {
		return nil, err
	}
	// The frozen descriptor has no game field. A distinct endpoint prefix
	// lets a new Qt client opt in without sending unknown Hello keys to an
	// older server. The prefix never substitutes for either identity check.
	path := qtGamePipePrefix + id
	ln, err := listenViewer(path, sid)
	if err != nil {
		return nil, err
	}
	return newQtViewerPipe(ln, qtViewerSession{AudioOutputControls: true, ClipboardControls: true, SessionID: id, DeviceID: peer, DeviceName: name, PipeName: path, Token: token, ReadOnly: readOnly, State: "connecting"}), nil
}

func newQtViewerPipe(ln net.Listener, session qtViewerSession) *qtViewerPipe {
	p := &qtViewerPipe{
		ln: ln, session: session, ready: make(chan struct{}), done: make(chan struct{}),
		wake: make(chan struct{}, 1), in: make(chan qtFrame, 64), waitIDR: true,
		output:  qtOutputState{Status: "unavailable", Outputs: []audioOutput{}},
		media:   makeQtMediaState(defaultPeerMediaConfig(), defaultControllerUIConfig(), ""),
		state:   qtSessionMsg{Phase: "connecting", ReadOnly: session.ReadOnly, PeerID: session.DeviceID, PeerName: session.DeviceName},
		display: qtDisplayMsg{Preference: defaultPeerDisplayConfig()},
	}
	p.controls = append(p.controls, qtJSON(qtSessionState, p.state))
	return p
}

func (p *qtViewerPipe) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *qtViewerPipe) snapshot() qtViewerSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	// An unadvertised, legacy listener has no v2 negotiation. The desktop
	// publishes the descriptor before starting the authenticated session.
	p.advertised = true
	s := p.session
	s.PipeVersions = []int{1, 2}
	s.State, s.ReadOnly = p.state.Phase, p.state.ReadOnly
	if p.parent != nil && s.ServerPID != 0 {
		s.HostUpdateControls = true
		p.projectHostUpdateLocked(&s)
	}
	return s
}

func (p *qtViewerPipe) enqueueControl(f qtFrame) bool {
	if p.closing || f.kind == 0 || f.kind > qtPathStats && !p.permitsFrame(f.kind, false) {
		return false
	}
	if len(p.controls) == 64 {
		// A client that cannot keep up with non-video messages cannot receive
		// a consistent state. Close the transport and end its outgoing lease.
		if p.conn != nil {
			_ = p.conn.Close()
		}
		return false
	}
	if f.kind == qtMsgMediaState && p.version == 2 {
		// Model publications also enter here. Keep the legacy projection frozen.
		state := p.media
		if json.Unmarshal(f.data, &state) != nil {
			return false
		}
		codec := state.videoCodec
		if codec == "" {
			codec = rendezvous.VideoCodecAuto
		}
		activeCodec := p.format.Codec
		if activeCodec == rendezvous.VideoCodecAV1 {
			activeCodec = "AV1"
		}
		f = qtJSON(qtMsgMediaState, struct {
			qtMediaState
			VideoCodec           string `json:"videoCodec"`
			Chroma444            bool   `json:"chroma444"`
			ActiveCodec          string `json:"activeCodec"`
			ActiveChroma         string `json:"activeChroma"`
			ExperimentalFeatures bool   `json:"experimentalFeatures"`
		}{state, codec, state.chroma444, activeCodec, p.format.Chroma, state.experimentalFeatures})
	}
	p.controls = append(p.controls, f)
	p.notify()
	return true
}

func (p *qtViewerPipe) reveal(context.Context) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enqueueControl(qtJSON(qtControlCommand, qtCommandMsg{Action: "reveal"}))
}

func (p *qtViewerPipe) updateState(change func(*qtSessionMsg)) {
	old := p.state
	change(&p.state)
	if old != p.state {
		p.enqueueControl(qtJSON(qtSessionState, p.state))
	}
}

// The v1 viewer checks an exact JSON schema. Reserve the optional
// superScreenChanged key (including an explicit false) for replies to
// live SuperScreenSet requests. Ordinary results have no switch semantics.
type qtDisplayResult struct {
	*displayWireResult
	Switch *bool `json:"superScreenChanged,omitempty"`
}

func qtDisplayFrame(m qtDisplayMsg, switchReply bool) qtFrame {
	var result *qtDisplayResult
	if m.Result != nil {
		r := *m.Result
		if m.State == nil {
			m.State = r.State
		}
		r.State = nil // the host result and the top-level snapshot share this state
		result = &qtDisplayResult{displayWireResult: &r}
		if switchReply {
			result.Switch = &r.SuperScreenChanged
		}
	}
	encode := func() qtFrame {
		return qtJSON(qtDisplayState, struct {
			qtDisplayMsg
			Result *qtDisplayResult `json:"result,omitempty"`
		}{m, result})
	}
	if f := encode(); f.kind != 0 {
		return f
	}
	// Even one legal host snapshot plus the preference can exceed 64 KiB.
	// Never drop an acknowledgement or mistake a state-only overflow for one.
	m.State = nil
	if result != nil {
		if !result.OK && !result.Deferred && result.Error != "" {
			if f := encode(); f.kind != 0 {
				return f
			}
		}
		result.displayWireResult = &displayWireResult{Error: "display reply exceeds 64 KiB"}
		if switchReply {
			result.Switch = &result.SuperScreenChanged
		}
	}
	if f := encode(); f.kind != 0 {
		return f
	}
	m.Preference = defaultPeerDisplayConfig()
	return encode()
}

func (p *qtViewerPipe) updateDisplay(state *displayWireState, saved peerDisplayConfig, result *displayWireResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.display = qtDisplayMsg{State: state, Preference: saved, Result: result}
	p.enqueueControl(qtDisplayFrame(p.display, false))
}

func (p *qtViewerPipe) displayErrorLocked(err error, switchReply bool) {
	p.display.Result = &displayWireResult{Error: err.Error()}
	p.enqueueControl(qtDisplayFrame(p.display, switchReply))
}

// encoding/json normally accepts duplicate keys, case aliases and null
// scalars. None are valid in the v2 command objects, including nested caps.
func qtFields(data []byte, allowed ...string) (map[string]json.RawMessage, error) {
	return qtFieldsWithNullable(data, nil, allowed...)
}

func qtFieldsWithNullable(data []byte, nullable []string, allowed ...string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	bad := errors.New("invalid Qt object")
	if !prefs.ValidJSONUnicode(data) || !json.Valid(data) {
		return nil, bad
	}
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, bad
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil || !slices.Contains(allowed, key) {
			return nil, bad
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil || string(raw) == "null" && !slices.Contains(nullable, key) {
			return nil, bad
		}
		fields[key] = raw
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, bad
	}
	return fields, nil
}

func validateQtHello(data []byte, h qtHelloMsg) bool {
	if h.Version != 1 && h.Version != 2 {
		return false
	}
	fields, err := qtFields(data, "version", "token", "audioOutputControls", "clipboardControls", "appliedMedia", "mediaControls", "controllerWidth", "controllerHeight", "controllerDpiPercent", "controllerRefreshHz", "decodeCaps", "capabilities", "hostUpdateControls")
	if err != nil || h.Width > 16384 || h.Height > 16384 || fields["hostUpdateControls"] != nil && h.Version != 2 {
		return false
	}
	if raw := fields["capabilities"]; raw != nil {
		if _, err := qtFields(raw, "present3", "viewportControls", "frameGeometryV1", "renderResizeV1", "mappedFileDropV1", "gamingInputV1"); err != nil || h.Version != 2 {
			return false
		}
	}
	if h.DecodeCaps == nil {
		return true
	}
	if h.Version != 2 {
		return false
	}
	caps, err := qtFields(fields["decodeCaps"], "codecs", "maxWidth", "maxHeight", "maxFps")
	if err != nil {
		return false
	}
	if raw := caps["codecs"]; raw != nil {
		codecs, err := qtFields(raw, "h264", "hevc", "av1")
		if err != nil {
			return false
		}
		for _, entry := range codecs {
			if _, err := qtFields(entry, "nv12", "p010", "yuv444"); err != nil {
				return false
			}
		}
	}
	_, err = h.DecodeCaps.endpoint()
	return err == nil
}

func decodeQtAck(data []byte) (qtConfigAckMsg, error) {
	var m qtConfigAckMsg
	fields, err := qtFields(data, "configId", "epoch", "ok", "reason")
	if err != nil || fields["ok"] == nil || decodeQtJSON(data, &m) != nil || m.Epoch == 0 || m.ConfigID == 0 || len(m.Reason) > 128 ||
		string(fields["epoch"]) != strconv.Quote(strconv.FormatUint(m.Epoch, 10)) {
		return m, errors.New("invalid Qt ConfigAck")
	}
	return m, nil
}

func decodeQtPresent2(data []byte) (qtPresent2Msg, error) {
	var m qtPresent2Msg
	fields, err := qtFields(data, "shown", "active", "tagged", "width", "height", "seq", "captureNs", "receivedNs", "epoch", "configId")
	if err != nil || len(fields) != 10 || decodeQtJSON(data, &m) != nil || m.ConfigID == 0 || m.Epoch == 0 ||
		string(fields["seq"]) != strconv.Quote(strconv.FormatUint(m.Seq, 10)) || string(fields["epoch"]) != strconv.Quote(strconv.FormatUint(m.Epoch, 10)) ||
		string(fields["captureNs"]) != strconv.Quote(strconv.FormatInt(m.CaptureNS, 10)) || string(fields["receivedNs"]) != strconv.Quote(strconv.FormatInt(m.ReceivedNS, 10)) {
		return m, errors.New("invalid Qt Present2")
	}
	return m, nil
}

func decodeQtPresent3(data []byte) (qtPresent3Msg, error) {
	var m qtPresent3Msg
	bad := errors.New("invalid Qt Present3")
	fields, err := qtFields(data, "shown", "active", "tagged", "width", "height", "seq", "captureNs",
		"receivedNs", "epoch", "configId", "presentId", "sourceRevision", "displayRevision",
		"geometryRevision", "windowGeneration", "visibilityEpoch", "focusGeneration", "auSeq")
	if err != nil || len(fields) != 18 || decodeQtJSON(data, &m) != nil || m.ConfigID == 0 || m.Seq != m.AUSeq ||
		m.Active && !m.Shown || m.Width == 0 || m.Height == 0 || m.Width > 16384 || m.Height > 16384 ||
		string(fields["captureNs"]) != strconv.Quote(strconv.FormatInt(m.CaptureNS, 10)) ||
		string(fields["receivedNs"]) != strconv.Quote(strconv.FormatInt(m.ReceivedNS, 10)) {
		return m, bad
	}
	for key, value := range map[string]uint64{
		"seq": m.Seq, "epoch": m.Epoch, "presentId": m.PresentID, "sourceRevision": m.SourceRevision,
		"displayRevision": m.DisplayRevision, "geometryRevision": m.GeometryRevision,
		"windowGeneration": m.WindowGeneration, "visibilityEpoch": m.VisibilityEpoch,
		"focusGeneration": m.FocusGeneration, "auSeq": m.AUSeq,
	} {
		if value == 0 || string(fields[key]) != strconv.Quote(strconv.FormatUint(value, 10)) {
			return m, bad
		}
	}
	return m, nil
}

// The common registry already owns the direction and size of 50/51. Only
// the authenticated viewport intersection can enable these two entries.
func (p *qtViewerPipe) permitsFrame(kind qtFrameType, fromQt bool) bool {
	if kind >= qtGamingModeRequest && kind <= qtGamingInputState {
		return p.version == 2 && p.gamingInput && fromQt == (kind != qtGamingInputState)
	}
	if kind == qtHostUpdateCommand || kind == qtHostUpdateState {
		_, ok := viewerPipeLimit(byte(kind), fromQt)
		return ok && p.version == 2 && p.hostUpdate.negotiated
	}
	if kind == qtViewportState || kind == qtSetViewportPrefs {
		_, ok := viewerPipeLimit(byte(kind), fromQt)
		return ok && p.version == 2 && p.viewportControls
	}
	return p.permits(kind, fromQt)
}

type qtViewportStateMsg struct {
	viewportSnapshot
	Result string `json:"result"`
}

func qtViewportStateFor(s viewportSnapshot, err error) *qtViewportStateMsg {
	result := "ok"
	switch {
	case errors.Is(err, errViewportConflict):
		result = "conflict"
	case errors.Is(err, prefs.ErrVersion), errors.Is(err, prefs.ErrCorrupt):
		result = "read_only"
	case errors.Is(err, errViewportInvalid):
		result = "invalid"
	case err != nil:
		result = "io_error"
	}
	return &qtViewportStateMsg{s, result}
}

type qtViewportEdit struct {
	revision uint64
	patch    viewportPatch
}

// Scope comes from the channel, never from a peer or directory supplied
// by Qt. Match the raw revision as well as its value to reject escapes,
// numeric JSON, leading zeros and other noncanonical encodings.
func decodeQtViewportEdit(data []byte, scope viewportScope) (qtViewportEdit, error) {
	var edit qtViewportEdit
	if !qtSetViewportPrefs.sizeOK(uint32(len(data))) {
		return edit, errViewportInvalid
	}
	var fields map[string]json.RawMessage
	var err error
	switch scope {
	case viewportScopePeer:
		fields, err = qtFields(data, "scope", "expectedRevision", "patch")
		if err != nil || string(fields["scope"]) != `"peer"` {
			return edit, errViewportInvalid
		}
	case viewportScopeGlobal:
		fields, err = qtFields(data, "v", "op", "expectedRevision", "patch")
		if err != nil || string(fields["v"]) != "1" || string(fields["op"]) != `"viewport.update"` {
			return edit, errViewportInvalid
		}
	default:
		return edit, errViewportInvalid
	}
	raw := fields["expectedRevision"]
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return edit, errViewportInvalid
	}
	edit.revision, err = strconv.ParseUint(value, 10, 64)
	if err != nil || edit.revision == 0 || string(raw) != strconv.Quote(strconv.FormatUint(edit.revision, 10)) {
		return edit, errViewportInvalid
	}
	edit.patch, err = decodeViewportPatch(fields["patch"])
	return edit, err
}

func (p *qtViewerPipe) viewportAllowed() bool {
	if p.viewerCtx == nil || p.viewerCtx.Err() != nil || !p.parent.live() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authed && p.viewportControls && !p.closing
}

func (p *qtViewerPipe) handleViewport(data []byte) bool {
	edit, err := decodeQtViewportEdit(data, viewportScopePeer)
	if err != nil || !p.viewportAllowed() {
		return false
	}
	p.viewportMu.Lock()
	defer p.viewportMu.Unlock()
	snap, err := p.viewport.updateViewport(viewportScopePeer, edit.revision, edit.patch, p.viewportAllowed)
	if !p.viewportAllowed() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if snap.Revision == 0 {
		snap = p.session.ViewportState.viewportSnapshot
	} else {
		p.session.ViewportState = qtViewportStateFor(snap, nil)
	}
	return p.enqueueControl(qtJSON(qtViewportState, qtViewportStateFor(snap, err)))
}

func (p *qtViewerPipe) refreshViewport() {
	if p.viewport == nil {
		return
	}
	p.viewportMu.Lock()
	defer p.viewportMu.Unlock()
	snap, err := p.viewport.readViewport()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing || p.session.ViewportState.Revision == snap.Revision {
		return
	}
	p.session.ViewportState = qtViewportStateFor(snap, nil)
	if p.viewportControls {
		p.enqueueControl(qtJSON(qtViewportState, p.session.ViewportState))
	}
}

func (p *qtViewerPipe) authenticate(c net.Conn) (qtHelloMsg, bool) {
	var h qtHelloMsg
	if p.parent != nil || p.session.ServerPID != 0 || p.viewport != nil || p.session.ViewportState != nil || p.session.Capabilities.Present3 {
		if p.parent == nil || !p.parent.verifyClient(c) {
			return h, false
		}
	}
	if c.SetReadDeadline(time.Now().Add(qtWriteLimit)) != nil {
		return h, false
	}
	f, err := readQtFrame(c, func(k qtFrameType) bool { return k == qtHello })
	if err != nil || decodeQtJSON(f.data, &h) != nil || !validateQtHello(f.data, h) {
		return h, false
	}
	// A legacy descriptor cannot authenticate an enhanced Hello. Silently
	// intersecting its offer down to zero would accept a token-only session.
	if (h.HostUpdateControls || h.Capabilities != nil && *h.Capabilities != (qtWireCapabilities{})) && (p.parent == nil || p.session.ServerPID == 0) {
		return h, false
	}
	token, err := hex.DecodeString(h.Token)
	want, wantErr := hex.DecodeString(p.session.Token)
	return h, err == nil && wantErr == nil && len(token) == 32 && subtle.ConstantTimeCompare(token, want) == 1 &&
		(p.parent == nil || p.parent.live()) && c.SetReadDeadline(time.Time{}) == nil
}

// The local lease starts at authentication, before signed peer negotiation.
// The reader can cancel the outgoing controller even while it is awaiting READY.
func (p *qtViewerPipe) serve(cancel context.CancelFunc) {
	defer close(p.done)
	for {
		c, err := p.ln.Accept()
		if err != nil {
			cancel()
			return
		}
		p.mu.Lock()
		if p.closing {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		p.conn = c
		p.mu.Unlock()
		h, ok := p.authenticate(c)
		p.mu.Lock()
		advertised := p.advertised || slices.Contains(p.session.PipeVersions, 2)
		if !ok || p.closing || (h.Version == 2 && !advertised) {
			p.conn = nil
			p.mu.Unlock()
			_ = c.Close()
			if advertised || p.parent != nil || p.session.ServerPID != 0 {
				_ = p.ln.Close()
				cancel()
				return
			}
			continue
		}
		p.version = h.Version
		p.hostUpdate.negotiated = h.Version == 2 && h.HostUpdateControls && p.advertised && p.parent != nil && p.session.ServerPID != 0
		if h.Capabilities != nil {
			p.gamingInput = h.Version == 2 && h.Capabilities.GamingInputV1 && p.advertised &&
				p.parent != nil && p.session.ServerPID != 0 && !p.session.Ephemeral && !p.session.ReadOnly &&
				strings.HasPrefix(p.session.PipeName, qtGamePipePrefix)
			p.capabilities = p.session.Capabilities.intersect(h.Version, &h.Capabilities.viewerPipeCapabilities)
			p.viewportControls = h.Version == 2 && h.Capabilities.ViewportControls && p.parent != nil &&
				p.viewport != nil && p.session.ServerPID != 0 && p.session.ViewportState != nil
		}
		p.decodeCaps, _ = h.DecodeCaps.endpoint()
		p.authed, p.monitor = true, h.controllerMonitor
		if p.viewportControls {
			// The first SessionState remains the Hello acknowledgment.
			p.enqueueControl(qtJSON(qtViewportState, p.session.ViewportState))
		}
		if p.refresh != nil {
			p.refresh(p.monitor.RefreshHz)
		}
		p.audioOutputControls = p.session.AudioOutputControls && h.AudioOutputControls
		if p.audioOutputControls {
			p.enqueueControl(qtJSON(qtAudioOutputState, p.output))
		}
		p.mediaControls = h.MediaControls || p.version == 2
		p.clipboardControls = p.session.ClipboardControls && h.ClipboardControls
		p.appliedMedia = h.AppliedMedia || p.version == 2
		if p.mediaControls {
			p.enqueueControl(qtJSON(qtMsgMediaState, p.media))
		}
		p.mu.Unlock()
		_ = p.ln.Close()
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			defer c.Close()
			p.write(c)
		}()
		close(p.ready)
		p.read(c, cancel, writerDone)
		<-writerDone
		return
	}
}

func (p *qtViewerPipe) read(c net.Conn, cancel context.CancelFunc, writerDone <-chan struct{}) {
	defer c.Close()
	defer cancel()
	for {
		f, err := readQtFrame(c, func(k qtFrameType) bool {
			return p.permitsFrame(k, true)
		})
		if err != nil || p.parent != nil && !p.parent.live() {
			return
		}
		if f.kind == qtHostUpdateCommand {
			intent, err := decodeHostUpdateIntent(f.data)
			if err != nil {
				return
			}
			p.requestHostUpdate(intent)
			continue
		}
		if f.kind == qtSetViewportPrefs {
			if !p.handleViewport(f.data) {
				return
			}
			continue
		}
		if f.kind == qtConfigAck || f.kind == qtPresent2 || f.kind == qtPresent3 {
			// A queued receipt cannot acquire a meaning it lacked on arrival.
			p.mu.Lock()
			pending, acked := p.ackPending, p.acked
			p.mu.Unlock()
			if f.kind == qtPresent3 {
				if _, err := decodeQtPresent3(f.data); err != nil || !acked {
					return
				}
			}
			if f.kind == qtConfigAck && !pending {
				if _, err := decodeQtAck(f.data); err != nil {
					return
				}
				continue
			}
			if f.kind == qtPresent2 && !acked {
				if _, err := decodeQtPresent2(f.data); err != nil {
					return
				}
				continue
			}
		}
		// Mute, volume and route requests are accepted in reader order,
		// including during reconnects when there is no active video sink.
		if f.kind == qtSetAudioMute {
			var msg qtMuteMsg
			if _, err := qtFields(f.data, "muted"); err != nil || decodeQtJSON(f.data, &msg) != nil || msg.Muted == nil {
				return
			}
			p.mu.Lock()
			c := p.playback
			p.mu.Unlock()
			if c != nil {
				c.setMuted(*msg.Muted)
				p.mu.Lock()
				p.updateState(func(s *qtSessionMsg) { s.AudioMuted = c.mirror.Load() })
				p.mu.Unlock()
			}
			continue
		}
		if f.kind == qtSetAudioOutput || f.kind == qtListAudioOutputs {
			if !p.handleOutput(f) {
				return
			}
			continue
		}
		if f.kind == qtMonitorMetrics {
			var m struct {
				Hz *uint32 `json:"controllerRefreshHz"`
			}
			if err := json.Unmarshal(f.data, &m); err != nil || m.Hz == nil {
				return
			}
			p.mu.Lock()
			p.appliedMedia = true
			p.monitor.RefreshHz = *m.Hz
			if p.refresh != nil {
				p.refresh(*m.Hz)
			}
			p.mu.Unlock()
			continue
		}
		if f.kind >= qtMsgSetMediaPrefs && f.kind <= qtMsgSetHudPrefs {
			p.mu.Lock()
			p.mediaControls = true
			p.mu.Unlock()
			if err := p.handleMedia(f); err != nil {
				p.mu.Lock()
				state := p.media
				state.Notice = err.Error()
				p.enqueueControl(qtJSON(qtMsgMediaState, state))
				p.mu.Unlock()
			}
			continue
		}
		if f.kind == qtSetClipboardSync {
			// Validate at receipt, before a queued command can cross reconnect.
			if err := p.handleClipboardSync(f.data); err != nil {
				return
			}
			continue
		}
		switch f.kind {
		case qtSuperScreenSet, qtDisplayApply, qtDisplayRestore, qtFileDrop, qtGamingModeRequest, qtGamingInputBatch:
			var tag struct{ Generation uint64 }
			if json.Unmarshal(f.data, &tag) != nil {
				return
			}
			p.mu.Lock()
			connected := p.state.Phase == "connected" && !p.closing
			stale := tag.Generation != 0 && tag.Generation != p.generation
			f.target = &qtTarget{p.epoch, p.displayDC, p.sharing}
			p.mu.Unlock()
			if stale {
				continue
			}
			if !connected {
				// Validate before rejecting. The sink may not even exist yet.
				if err := p.handle(f, &qtPresentation{}, winmedia.SinkControl{}, false); err != nil {
					return
				}
				continue
			}
		}
		if f.kind == qtCloseSession && decodeQtJSON(f.data, &struct{}{}) == nil {
			cancel()
			<-writerDone // allow a final state + close command to reach Qt
			return
		}
		select {
		case p.in <- f:
		case <-writerDone:
			return
		default:
			return // fail closed on a flooded input queue
		}
	}
}

// finish can interrupt Accept, an incomplete Hello or a blocked socket write.
// Limit the farewell wait so the parent-owned bridge can always shut down.
func (p *qtViewerPipe) finish(reason string) {
	p.mu.Lock()
	p.closing = true
	p.clearConfigLocked()
	p.state.Phase, p.state.Reason, p.state.ControlAuthorized = "closed", reason, false
	p.state.AudioAvailable = false
	p.video, p.cursor, p.telemetry = nil, qtFrame{}, qtFrame{}
	p.controls = []qtFrame{qtJSON(qtSessionState, p.state), qtJSON(qtControlCommand, qtCommandMsg{Action: "close"})}
	c, authed := p.conn, p.authed
	p.notify()
	p.mu.Unlock()
	_ = p.ln.Close()
	if c != nil && !authed {
		_ = c.Close()
	}
	wait := time.NewTimer(250 * time.Millisecond)
	defer wait.Stop()
	select {
	case <-p.done:
	case <-wait.C:
		if c != nil {
			_ = c.Close()
		}
		<-p.done
	}
}

func (p *qtViewerPipe) next() (qtFrame, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case len(p.controls) > 0:
		f := p.controls[0]
		if f.kind == qtVideoConfig {
			p.ackPending = true
		}
		p.controls[0] = qtFrame{}
		p.controls = p.controls[1:]
		return f, false
	case p.cursor.kind != 0:
		f := p.cursor
		p.cursor = qtFrame{}
		return f, false
	case p.telemetry.kind != 0:
		f := p.telemetry
		p.telemetry = qtFrame{}
		return f, false
	case p.pathStats.kind != 0:
		f := p.pathStats
		p.pathStats = qtFrame{}
		return f, false
	case len(p.video) > 0:
		v := p.video[0]
		p.video[0] = qtVideoFrame{}
		p.video = p.video[1:]
		if v.frame.kind == qtVideoAU2 {
			// A stalled or failed write is not a presentation candidate.
			p.writing = v.meta
		} else {
			p.history[v.meta.seq%uint64(len(p.history))] = v.meta
		}
		return v.frame, false
	default:
		return qtFrame{}, p.closing
	}
}

func (p *qtViewerPipe) write(c net.Conn) {
	for {
		f, closed := p.next()
		if closed {
			return
		}
		if f.kind == 0 {
			<-p.wake
			continue
		}
		deadline := time.Now().Add(qtWriteLimit)
		if !f.rumbleUntil.IsZero() {
			// Pipe backpressure consumes the motor's lifetime. A stale
			// nonzero report must never restart vibration at the endpoint.
			if !f.ageRumble(time.Now()) {
				continue
			}
			deadline = f.rumbleUntil
		}
		if !p.permitsFrame(f.kind, false) || p.parent != nil && !p.parent.live() ||
			c.SetWriteDeadline(deadline) != nil || writeQtFrame(c, f) != nil {
			return
		}
		if f.kind == qtVideoConfig {
			p.mu.Lock()
			// Do not charge queue or pipe backpressure against Qt decoder setup.
			if p.ackPending && f.target.epoch == p.epoch {
				p.ackDeadline = time.Now().Add(qtAckLimit)
			}
			p.mu.Unlock()
		}
		if f.kind == qtVideoAU || f.kind == qtVideoAU2 {
			p.videoSent(binary.LittleEndian.Uint64(f.data[16:]), time.Now())
		}
	}
}

func (p *qtViewerPipe) resetVideo() {
	p.pipeDrops += uint64(len(p.video))
	p.video = nil
	p.waitIDR = true
	p.needKey = p.version != 2 || p.acked
}

func (p *qtViewerPipe) clearConfigLocked() {
	p.resetVideo()
	clear(p.history[:])
	p.writing = qtVideoMeta{}
	p.progress = qtVideoProgress{}
	p.ackPending, p.acked = false, false
	p.needKey = false
	p.ackDeadline = time.Time{}
	p.format = rendezvous.VideoFormat{}
	p.pathStats, p.telemetry = qtFrame{}, qtFrame{}
	p.controls = slices.DeleteFunc(p.controls, func(f qtFrame) bool { return f.kind == qtVideoConfig || f.kind == qtGamingInputState })
}

// Only the sink consumes commands and samples. Flush samples already waiting
// upstream of the pipe before accepting a fresh random access point.
func (p *qtViewerPipe) acknowledge(m qtConfigAckMsg, samples <-chan winmedia.Sample, now time.Time) error {
	p.mu.Lock()
	if p.version != 2 || !p.ackPending || p.epoch != m.Epoch || p.configID != m.ConfigID || p.closing {
		p.mu.Unlock()
		return nil
	}
	expired := !p.ackDeadline.IsZero() && !now.Before(p.ackDeadline)
	p.ackDeadline = time.Time{}
	p.ackPending = false
	p.resetVideo()
	if m.OK && !expired {
		for n := len(samples); n > 0; n-- {
			select {
			case <-samples:
			default:
			}
		}
		p.acked, p.needKey = true, true
		p.mu.Unlock()
		return nil
	}
	p.needKey = false
	f, callback := p.format, p.OnFormatRejected
	terminal := p.rejected != nil || f.Codec == "h264" && f.Chroma == rendezvous.Chroma420 || callback == nil
	p.rejected = &f
	p.mu.Unlock()
	if terminal {
		return fmt.Errorf("Qt decoder rejected %s %s (ack timeout=%t)", f.Codec, f.Chroma, expired)
	}
	callback(m.Epoch)
	return nil
}

func (p *qtViewerPipe) checkAckTimeout(now time.Time) error {
	p.mu.Lock()
	if p.ackDeadline.IsZero() || now.Before(p.ackDeadline) {
		p.mu.Unlock()
		return nil
	}
	m := qtConfigAckMsg{Epoch: p.epoch, ConfigID: p.configID}
	p.mu.Unlock()
	return p.acknowledge(m, nil, now)
}

func (p *qtViewerPipe) queueAU(au []byte, received int64, proof winmedia.FrameTag, tagged, key bool, epoch uint64) {
	p.queueStampedAU(au, received, proof, tagged, key, epoch, 0)
}

func (p *qtViewerPipe) queueStampedAU(au []byte, received int64, proof winmedia.FrameTag, tagged, key bool, epoch uint64, stamp uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing || p.epoch != epoch || p.state.Phase != "connected" {
		return
	}
	if p.version == 2 && !p.acked {
		return
	}
	if len(p.video) >= qtVideoDepth {
		p.resetVideo()
	}
	if p.waitIDR && !key {
		p.pipeDrops++
		return
	}
	p.waitIDR = false
	if key {
		p.needKey = false
	}
	p.seq++
	meta := qtVideoMeta{p.seq, received, proof, tagged}
	var flags byte
	if tagged {
		flags |= 1
	}
	if key {
		flags |= 2
	}
	var frame qtFrame
	if p.version == 2 {
		data, err := encodeQtVideoAU2(qtVideoAU2Msg{ReceivedNS: received, Seq: p.seq, Flags: flags, Codec: qtCodecID(p.format.Codec), ConfigID: p.configID, Epoch: epoch, RTPTimestamp90k: stamp, AU: au}, p.format.MaxAU)
		if err != nil {
			p.resetVideo()
			return
		}
		frame = qtFrame{kind: qtVideoAU2, data: data}
	} else {
		data := make([]byte, qtVideoPrefix, qtVideoPrefix+len(au))
		binary.LittleEndian.PutUint64(data[8:], uint64(received))
		binary.LittleEndian.PutUint64(data[16:], p.seq)
		data[24] = flags
		frame = qtFrame{kind: qtVideoAU, data: append(data, au...)}
	}
	p.video = append(p.video, qtVideoFrame{frame, meta})
	p.notify()
}

func (p *qtViewerPipe) configure(cfg *PairedVideoControllerConfig, dir string) {
	p.bindHostUpdate(cfg)
	if p.gamingInput {
		onInput := cfg.OnViewerInput
		cfg.OnViewerInput = func(router *pairedViewerInput) {
			p.mu.Lock()
			p.gameRouter = router
			p.mu.Unlock()
			if onInput != nil {
				onInput(router)
			}
		}
	}
	prefs := preferencesFor(dir, p.session.DeviceID)
	onSharing := cfg.OnSharing
	cfg.OnSharing = func(s *sharingEpoch) {
		p.mu.Lock()
		p.sharing = s
		p.pushClipboardLocked(false)
		p.mu.Unlock()
		if onSharing != nil {
			onSharing(s)
		}
	}
	cfg.onClipboardChange = func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.pushClipboardLocked(false)
	}
	cfg.ReadOnly = p.session.ReadOnly
	cfg.RunSink = p.runSink
	cfg.presentationStalled = p.presentationStalled
	cfg.discardQueuedVideoOnReconnect = true
	p.mu.Lock()
	caps := baselineVideoCaps()
	cfg.VideoCodec, cfg.Chroma444 = rendezvous.VideoCodecH264, false
	if p.version == 2 {
		caps = p.decodeCaps
		cfg.VideoCodec, cfg.Chroma444 = p.media.videoCodec, p.media.experimentalFeatures && p.media.chroma444
		reject := make(chan uint64, 1)
		cfg.formatRejected = reject
		p.OnFormatRejected = func(epoch uint64) { reject <- epoch }
	}
	cfg.LocalDecodeCaps = &caps
	p.clipboardPrefs = prefs
	if cfg.playback == nil {
		cfg.playback = newAudioControl(cfg.AudioMuted)
	}
	p.playback = cfg.playback
	p.state.AudioMuted = p.playback.mirror.Load()
	monitor, fallback := p.monitor, cfg.LocalDisplay
	p.mu.Unlock()
	cfg.bindRefresh = func(f func(uint32)) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.refresh = f
		if f != nil {
			f(p.monitor.RefreshHz)
		}
	}
	cfg.onApplied = func(s winmedia.ActiveMediaStatus) {
		p.mu.Lock()
		p.applied = s
		p.mu.Unlock()
	}
	startup := cfg.DisplayConfig
	cfg.LocalDisplay = func() (windisplay.Snapshot, error) {
		return monitor.query(fallback, startup.SuperScreenOnConnect || startup.ResolutionMode == "follow_controller", startup.SuperScreenOnConnect || startup.DPIMode == "follow_controller")
	}
	cfg.OnDisplayClient = func(c *controllerDisplayClient) {
		peer := cfg.PeerID
		// The workbench owns the on-connect switch and can change it mid-session.
		onConnect := c.saved.SuperScreenOnConnect
		c.save = func(pref peerDisplayConfig) error {
			stored, err := updateDisplayPrefs(dir, peer, func(current peerDisplayConfig) (peerDisplayConfig, error) {
				pref.SuperScreenOnConnect = current.SuperScreenOnConnect
				return pref, nil
			})
			if err == nil {
				onConnect = stored.SuperScreenOnConnect
			}
			return err
		}
		c.liveLocal = fallback
		var last *displayWireResult
		// Called under c.mu. State notifications and preference saves repeat
		// c.latest, but only a fresh result has completion semantics.
		c.onUpdate = func(state *displayWireState, saved peerDisplayConfig, result *displayWireResult) {
			saved.SuperScreenOnConnect = onConnect
			if result == last {
				result = nil
			} else {
				last = result
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.detached {
				return
			}
			p.displayDC = c.active
			// handle sets acknowledged only on the exact, final request ID.
			// Still forward topology updates for deferred or superseded edits.
			switchReply := false
			if result != nil {
				if result.Deferred || (p.liveDisplay && (!c.acknowledged || p.pendingDisplay == 0)) {
					result = nil
				} else if p.liveDisplay {
					switchReply = p.pendingDisplay == qtSuperScreenSet
					p.pendingDisplay = 0
				}
			}
			p.display = qtDisplayMsg{State: state, Preference: saved, Result: result}
			p.enqueueControl(qtDisplayFrame(p.display, switchReply))
		}
		p.mu.Lock()
		p.displayClient = c
		p.mu.Unlock()
		p.updateDisplay(nil, c.saved, nil)
	}
	// These callbacks run serially in the controller. The peer is created
	// before negotiation, but only the verified connection has usable SDP.
	var epochPeer *webrtc.PeerConnection
	var peerEpoch uint64
	onPeer := cfg.OnEpochPeer
	cfg.OnEpochPeer = func(epoch uint64, pc *webrtc.PeerConnection) {
		epochPeer, peerEpoch = pc, epoch
		// The previous display worker has joined. The new verified worker
		// can publish its first state just before OnConnected.
		p.mu.Lock()
		p.detached = false
		p.mu.Unlock()
		if onPeer != nil {
			onPeer(epoch, pc)
		}
	}
	var negotiated rendezvous.VideoFormat
	var formatEpoch uint64
	onFormat := cfg.OnNegotiatedFormat
	cfg.OnNegotiatedFormat = func(epoch uint64, f rendezvous.VideoFormat) {
		formatEpoch, negotiated = epoch, f
		if onFormat != nil {
			onFormat(epoch, f)
		}
	}
	connected := cfg.OnConnected
	cfg.OnConnected = func(epoch uint64, path videoPath, mode string) {
		audio := peerEpoch == epoch && pairedAudioAvailable(epochPeer)
		epochPeer = nil
		p.mu.Lock()
		p.clearConfigLocked()
		p.epoch = epoch
		p.format = rendezvous.BaselineH264VideoFormat()
		if formatEpoch == epoch {
			p.format = negotiated
		}
		p.detached = false
		if p.state.Phase != "connected" {
			p.generation++
		}
		if p.connectedAt.IsZero() {
			p.connectedAt = time.Now()
		}
		p.rttMs = 0
		p.transport, p.family = path.Transport, ""
		if p.transport == "" {
			p.transport = "LAN"
		}
		if path.Local.IsValid() && path.Remote.IsValid() {
			p.family = "ipv4"
			if path.Local.Addr().Is6() {
				p.family = "ipv6"
			}
		}
		p.needKey = p.version != 2
		p.updateState(func(s *qtSessionMsg) {
			s.Phase, s.Reason = "connected", ""
			s.AudioAvailable = audio
			s.ReadOnly, s.ControlAuthorized = mode == "", mode != ""
		})
		if p.version == 2 {
			p.configID++
			if p.configID == 0 || epoch == 0 || formatEpoch != epoch || rendezvous.ValidateVideoFormat(p.format) != nil || !liveVideoFormat(p.format) ||
				p.rejected != nil && (p.format.Codec != "h264" || p.format.Chroma != rendezvous.Chroma420) {
				if p.conn != nil {
					_ = p.conn.Close()
				}
			} else {
				f := qtJSON(qtVideoConfig, qtConfigFor(p.configID, epoch, p.format))
				f.target = &qtTarget{epoch: epoch}
				p.enqueueControl(f)
				p.enqueueControl(qtJSON(qtMsgMediaState, p.media))
			}
		}
		p.pushClipboardLocked(true)
		p.publishHostUpdateLocked()
		p.mu.Unlock()
		if connected != nil {
			connected(epoch, path, mode)
		}
	}
	tearDown := cfg.OnTearDown
	cfg.OnTearDown = func(reason string) {
		p.mu.Lock()
		p.detached = true
		p.hostUpdate.offer = ""
		p.hostUpdate.request = nil
		p.displayDC, p.pendingDisplay = nil, 0
		p.sharing = nil
		p.display.State, p.display.Result = nil, nil
		p.clearConfigLocked()
		switch reason {
		case "link_lost", "ip_changed", "rtp_timeout", "format_rejected", "host_updating":
			p.applied = winmedia.ActiveMediaStatus{}
			p.rttMs = 0
			p.transport = ""

			p.cursor = qtJSON(qtCursor, qtCursorMsg{Reset: true})
			p.updateState(func(s *qtSessionMsg) {
				s.Phase, s.Reason, s.ControlAuthorized = "reconnecting", reason, false
				s.HostWidth, s.HostHeight = 0, 0
				s.AudioAvailable = false
			})
			p.family = ""
			p.queueTelemetryLocked(p.telemetryMsg(time.Now(), 0, 0))
			if p.version == 2 {
				p.enqueueControl(qtJSON(qtMsgMediaState, p.media))
			}
			p.pushClipboardLocked(true)
		default:
			p.state.AudioAvailable = false
		}
		p.mu.Unlock()
		if tearDown != nil {
			if reason == "format_rejected" {
				reason = "link_lost"
			}
			tearDown(reason)
		}
	}
	cfg.OnVideoMetrics = func(bytes, dropped int64, rttMs float64) {
		p.mu.Lock()
		p.rtpBytes, p.rtpDropped, p.rttMs = bytes, dropped, rttMs
		p.mu.Unlock()
	}
}

const (
	qtPresentationNudge   = 2 * time.Second
	qtPresentationTimeout = 5 * time.Second
	qtVideoGap            = 1500 * time.Millisecond
)

// Guarded by p.mu. Measure elapsed video delivery after the last active
// presentation. A single outstanding AU or an idle gap cannot age the timer.
type qtVideoProgress struct {
	lastVideoSeq, lastPresentedSeq   uint64
	lastVideoSentAt, lastPresentedAt time.Time
	flowSince                        time.Time
	nudged                           bool
}

func (p *qtViewerPipe) videoSent(seq uint64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A write can complete after teardown cleared its receipt history.
	if p.version == 2 && p.acked && p.writing.seq == seq {
		p.history[seq%uint64(len(p.history))] = p.writing
		p.writing = qtVideoMeta{}
	}
	if p.history[seq%uint64(len(p.history))].seq != seq || p.state.Phase != "connected" {
		return
	}
	v := &p.progress
	if v.lastVideoSeq <= v.lastPresentedSeq || now.Sub(v.lastVideoSentAt) > qtVideoGap {
		v.flowSince = now
	}
	v.lastVideoSeq, v.lastVideoSentAt = seq, now
}

func (v *qtVideoProgress) stalledFor(now time.Time) time.Duration {
	if v.lastPresentedAt.IsZero() || v.lastVideoSeq <= v.lastPresentedSeq || now.Sub(v.lastVideoSentAt) > qtVideoGap {
		return 0
	}
	return min(v.lastVideoSentAt.Sub(v.flowSince), v.lastVideoSentAt.Sub(v.lastPresentedAt))
}

func (p *qtViewerPipe) presentationStalled(epoch uint64, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.epoch == epoch && p.state.Phase == "connected" && p.progress.nudged &&
		p.progress.stalledFor(now) >= qtPresentationTimeout
}

// Run on the sink thread, including when Qt sends no more receipts. Keep
// watching delivery after withdrawing the input lease until progress or blur.
func (p *qtViewerPipe) guardPresentation(q *qtPresentation, ctl winmedia.SinkControl, now time.Time) error {
	p.mu.Lock()
	nudge := !p.progress.nudged && p.progress.stalledFor(now) >= qtPresentationNudge
	if nudge {
		p.progress.nudged = true
	}
	p.mu.Unlock()
	if !nudge {
		return nil
	}
	if ctl.RequestKey != nil {
		ctl.RequestKey()
	}
	q.active = false
	if ctl.Visibility != nil {
		return ctl.Visibility(false)
	}
	return nil
}

func (p *qtViewerPipe) clearPresentation(q *qtPresentation, ctl winmedia.SinkControl) error {
	p.mu.Lock()
	p.progress.lastPresentedAt = time.Time{}
	p.progress.nudged = false
	p.mu.Unlock()
	return q.clear(ctl)
}

type qtPresentation struct {
	epoch         uint64
	width, height uint32
	active        bool
	frames        uint64
	lastSwap      qtPresent3Msg
}

// Protect the swap high-water mark independently of the frame high-water
// mark. Repainting the same AU may advance geometry, never the input proof.
func (q *qtPresentation) acceptSwap(swap qtPresent3Msg) error {
	prev := q.lastSwap
	if prev.Epoch == swap.Epoch && prev.ConfigID == swap.ConfigID {
		if swap.PresentID < prev.PresentID || swap.AUSeq < prev.AUSeq ||
			swap.VisibilityEpoch < prev.VisibilityEpoch || swap.WindowGeneration < prev.WindowGeneration ||
			swap.FocusGeneration < prev.FocusGeneration || swap.GeometryRevision < prev.GeometryRevision ||
			swap.SourceRevision < prev.SourceRevision || swap.DisplayRevision < prev.DisplayRevision {
			return errors.New("reordered Qt Present3")
		}
		// A heartbeat or hide repeats the immutable swap identity.
		if swap.PresentID == prev.PresentID {
			prev.Shown, prev.Active = swap.Shown, swap.Active
			if prev != swap {
				return errors.New("conflicting Qt Present3")
			}
		}
	}
	q.lastSwap = swap
	return nil
}

func (p *qtViewerPipe) presentation(q *qtPresentation, msg qtPresentMsg, ctl winmedia.SinkControl) error {
	p.mu.Lock()
	if p.version == 2 && (!p.acked || msg.epoch != p.epoch || msg.configID != p.configID ||
		p.format.MaxWidth != 0 && msg.Width > p.format.MaxWidth || p.format.MaxHeight != 0 && msg.Height > p.format.MaxHeight) {
		p.mu.Unlock()
		return nil
	}
	meta := p.history[msg.Seq%uint64(len(p.history))]
	lastSeq := p.progress.lastPresentedSeq
	connected := p.state.Phase == "connected"
	epoch := p.epoch
	p.mu.Unlock()
	if !connected {
		return nil
	}
	validAU := msg.Seq != 0 && msg.Seq >= lastSeq && meta.seq == msg.Seq && meta.received == msg.ReceivedNS &&
		meta.tagged == msg.Tagged && msg.CaptureNS == 0 && msg.Width > 0 && msg.Height > 0 &&
		msg.Width <= 16384 && msg.Height <= 16384 &&
		(p.version != 2 || msg.Seq != lastSeq || msg.Width == q.width && msg.Height == q.height)
	if msg.swap != nil {
		if !validAU {
			return errors.New("Qt Present3 does not match delivered AU")
		}
		if err := q.acceptSwap(*msg.swap); err != nil {
			return err
		}
	}
	if !msg.Shown || !msg.Active {
		if err := p.clearPresentation(q, ctl); err != nil {
			return err
		}
		if !msg.Shown {
			return nil
		}
	}
	if !validAU {
		return nil // stale or unknown AU cannot authorize input or update geometry
	}
	if msg.Seq == lastSeq {
		if err := p.guardPresentation(q, ctl, time.Now()); err != nil {
			return err
		}
		if q.active && msg.Active && ctl.Visibility != nil {
			return ctl.Visibility(true)
		}
		return nil
	}
	p.mu.Lock()
	if p.epoch != epoch || p.state.Phase != "connected" || p.version == 2 && (!p.acked || p.configID != msg.configID) {
		p.mu.Unlock()
		return nil
	}
	p.progress.lastPresentedSeq, p.progress.nudged = msg.Seq, false
	if msg.Active {
		p.progress.lastPresentedAt = time.Now()
	}
	q.width, q.height = msg.Width, msg.Height
	q.frames++
	p.updateState(func(s *qtSessionMsg) { s.HostWidth, s.HostHeight = q.width, q.height })
	if lastSeq == 0 {
		p.publishHostUpdateLocked()
	}
	p.mu.Unlock()
	if p.onPresented != nil {
		p.onPresented(epoch)
	}
	firstActive := msg.Active && !q.active
	q.active = msg.Active
	if q.active && ctl.Event != nil {
		if err := ctl.Event(winmedia.ViewerEvent{Focused: true}); err != nil {
			return err
		}
	}
	if p.gamingInput && firstActive {
		// Install the receiver before the first receipt goes on the wire.
		// A local peer can advertise its capabilities immediately.
		_ = p.withGame(q.epoch, 0, nil)
	}
	if err := ctl.Frame(nil, true, meta.proof, meta.tagged && msg.Active); err != nil {
		return err
	}
	if p.gamingInput && msg.Active && meta.tagged {
		return p.withGame(q.epoch, 0, func(v *viewerInput) error {
			return v.gamePresented(msg, meta.proof)
		})
	}
	return nil
}

func (q *qtPresentation) clear(ctl winmedia.SinkControl) error {
	q.active = false
	if ctl.Event != nil {
		return ctl.Event(winmedia.ViewerEvent{Focused: false})
	}
	return nil
}

func (p *qtViewerPipe) link(q *qtPresentation, ctl winmedia.SinkControl) (uint64, bool) {
	p.mu.Lock()
	epoch, connected := p.epoch, p.state.Phase == "connected"
	p.mu.Unlock()
	if !connected || q.epoch != epoch {
		if q.active {
			_ = q.clear(ctl)
		}
		q.epoch, q.width, q.height = epoch, 0, 0
		q.lastSwap = qtPresent3Msg{}
	}
	return epoch, connected
}

func qtPoint(x, y *float64) bool {
	return x != nil && y != nil && *x >= 0 && *x <= 1 && *y >= 0 && *y <= 1
}

type qtGameCapabilities struct {
	Type                   string `json:"type"`
	Generation             uint64 `json:"generation"`
	RelativeMouseSupported bool   `json:"relativeMouseSupported"`
	GamepadAvailable       bool   `json:"gamepadAvailable"`
	GamepadReason          string `json:"gamepadReason"`
	RelativeMouseActive    bool   `json:"relativeMouseActive"`
}

type qtGameRumble struct {
	Type       string `json:"type"`
	Generation uint64 `json:"generation"`
	Low        uint16 `json:"low"`
	High       uint16 `json:"high"`
	DurationMS uint16 `json:"durationMs"`
}

func (f *qtFrame) ageRumble(now time.Time) bool {
	left := f.rumbleUntil.Sub(now) / time.Millisecond
	var m qtGameRumble
	if left <= 0 || decodeQtJSON(f.data, &m) != nil {
		return false
	}
	m.DurationMS = min(m.DurationMS, uint16(left))
	f.data = qtJSON(qtGamingInputState, m).data
	return true
}

// Pin both the Qt generation and the verified transport. In particular a
// queued sample from the old pipe epoch cannot find a new controller.
func (p *qtViewerPipe) withGame(epoch, generation uint64, use func(*viewerInput) error) error {
	p.mu.Lock()
	router := p.gameRouter
	allowed := p.gamingInput && router != nil && epoch != 0 && epoch == p.epoch && p.acked &&
		!p.closing && !p.detached && p.state.Phase == "connected" && !p.state.ReadOnly &&
		p.state.ControlAuthorized && (generation == 0 || generation == p.generation)
	gen := p.generation
	p.mu.Unlock()
	if !allowed {
		return nil
	}
	router.mu.Lock()
	v := router.active
	router.mu.Unlock()
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.gameChannel || v.transportEpoch != epoch || !v.connected() {
		return nil
	}
	if v.game == nil {
		v.game = newViewerGame(epoch, v.send, func(c qtGameCapabilities, motor *input.GamepadMotor) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.epoch != epoch || p.generation != gen || p.detached || p.closing ||
				p.state.Phase != "connected" || !p.state.ControlAuthorized || p.state.ReadOnly {
				return
			}
			if motor != nil {
				// Replace pending motor updates, retaining reliable zeroes.
				p.controls = slices.DeleteFunc(p.controls, func(f qtFrame) bool { return !f.rumbleUntil.IsZero() })
				frame := qtJSON(qtGamingInputState, qtGameRumble{"gamepad_rumble", gen, motor.Low, motor.High, motor.DurationMS})
				if motor.DurationMS != 0 {
					frame.rumbleUntil = time.Now().Add(time.Duration(motor.DurationMS) * time.Millisecond)
				}
				p.enqueueControl(frame)
				return
			}
			c.Type, c.Generation = "game_capabilities", gen
			p.enqueueControl(qtJSON(qtGamingInputState, c))
		})
	}
	if use == nil {
		return nil
	}
	return use(v)
}

func (p *qtViewerPipe) handleGame(f qtFrame, q *qtPresentation, connected bool) error {
	bad := errors.New("invalid Qt game input")
	if !p.permitsFrame(f.kind, true) || !f.kind.validSize(uint32(len(f.data))) {
		return bad
	}
	var m struct {
		Type                   string
		Generation             uint64
		Enabled, Connected     bool
		DX, DY, WheelX, WheelY int32
		Buttons                uint16
		LT, RT                 uint8
		LX, LY, RX, RY         int16
	}
	if decodeQtJSON(f.data, &m) != nil || m.Generation == 0 {
		return bad
	}
	required := []string{"type", "generation"}
	var optional []string
	pad := input.GamepadState{Buttons: m.Buttons, LT: m.LT, RT: m.RT, LX: m.LX, LY: m.LY, RX: m.RX, RY: m.RY}
	switch {
	case f.kind == qtGamingModeRequest && m.Type == "relative_mouse_mode":
		required = append(required, "enabled")
	case f.kind == qtGamingInputBatch && m.Type == "relative_mouse_delta":
		required = append(required, "dx", "dy", "buttons")
		optional = []string{"wheelX", "wheelY"}
		if m.Buttons > 31 || m.DX < -32767 || m.DX > 32767 || m.DY < -32767 || m.DY > 32767 ||
			m.WheelX < -1200 || m.WheelX > 1200 || m.WheelY < -1200 || m.WheelY > 1200 {
			return bad
		}
	case f.kind == qtGamingInputBatch && m.Type == "gamepad_state":
		required = append(required, "connected", "buttons", "lt", "rt", "lx", "ly", "rx", "ry")
		if !pad.Valid() || !m.Connected && pad != (input.GamepadState{}) {
			return bad
		}
	default:
		return bad
	}
	fields, err := qtFields(f.data, append(required, optional...)...)
	if err != nil {
		return bad
	}
	for _, name := range required {
		if fields[name] == nil {
			return bad
		}
	}
	if !connected {
		return nil
	}
	return p.withGame(q.epoch, m.Generation, func(v *viewerInput) error {
		active := q.active && v.focused && v.epoch != 0
		switch m.Type {
		case "relative_mouse_mode":
			if m.Enabled && !active {
				v.game.publish()
				return nil
			}
			return v.game.mode(m.Enabled)
		case "relative_mouse_delta":
			if active {
				return v.game.delta(m.DX, m.DY, uint8(m.Buttons), m.WheelX, m.WheelY)
			}
		case "gamepad_state":
			if active || !m.Connected {
				return v.game.padState(m.Connected, pad)
			}
		}
		return nil
	})
}

func (q *qtPresentation) pixel(x, y float64) (int32, int32) {
	return int32(math.Round(x * float64(q.width-1))), int32(math.Round(y * float64(q.height-1)))
}

type qtClipboardMsg struct {
	Enabled   bool   `json:"enabled"`
	Effective bool   `json:"effective"`
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

func (p *qtViewerPipe) clipboardStateLocked() qtClipboardMsg {
	prefs, _, _ := p.clipboardPrefs.snapshot()
	m := qtClipboardMsg{Enabled: prefs.Clipboard}
	s := p.sharing
	switch {
	case p.state.ReadOnly:
		m.Reason = "readonly"
	case p.state.Phase == "reconnecting":
		m.Reason = "reconnecting"
	case !p.canEditClipboardLocked() || s == nil || !s.clipboard || s.ctx.Err() != nil || s.unavailable.Load():
		m.Reason = "unavailable"
	default:
		remote := s.remotePolicy.Load()
		local := s.grant()
		switch {
		case local.desktop == 0:
			m.Reason = "secure_desktop"
		case remote == nil:
			m.Reason = "unavailable"
		case !remote.Clipboard && (remote.Reason == "secure_desktop" || remote.Reason == "unavailable"):
			m.Reason = remote.Reason
		case !m.Enabled:
			m.Available = true
			m.Reason = "disabled_local"
		case !remote.Clipboard && remote.Reason == "host_policy_disabled":
			m.Reason = "host_policy_disabled"
		case !remote.Clipboard:
			m.Available = true
			m.Reason = "disabled_remote"
		default:
			m.Available = true
			g := s.applied.Load()
			m.Effective = g != nil && g.Clipboard && *g == s.clipboardGrant()
			if !m.Effective {
				m.Reason = "unavailable"
			}
		}
	}
	return m
}

func (p *qtViewerPipe) pushClipboardLocked(force bool) {
	if !p.clipboardControls || p.clipboardPrefs == nil || !force && p.state.Phase == "connecting" {
		return
	}
	m := p.clipboardStateLocked()
	if force || p.lastClipboard == nil || *p.lastClipboard != m {
		p.lastClipboard = &m
		p.enqueueControl(qtJSON(qtClipboardState, m))
	}
}

func (p *qtViewerPipe) handleClipboardSync(data []byte) error {
	var m struct {
		Enabled *bool `json:"enabled"`
	}
	if decodeSettings(data, &m, "enabled") != nil || m.Enabled == nil || bytes.Count(data, []byte{':'}) != 1 {
		return errors.New("invalid clipboard setting")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.clipboardControls {
		return errors.New("clipboard controls not negotiated")
	}
	if p.clipboardPrefs == nil {
		// Hello may precede configure. Never queue a pre-session toggle.
		p.enqueueControl(qtJSON(qtClipboardState, qtClipboardMsg{Reason: "unavailable"}))
		return nil
	}
	if !p.canEditClipboardLocked() {
		p.pushClipboardLocked(true)
		return nil
	}
	// One writer per viewer. Replace a queued toggle instead of blocking
	// input on a full queue or allowing an older write to finish last.
	idle := p.clipboardEdit == nil
	p.clipboardEdit = &qtClipboardEdit{epoch: p.epoch, enabled: *m.Enabled}
	if idle {
		go p.saveClipboardEdits()
	}
	return nil
}

type qtClipboardEdit struct {
	epoch   uint64
	enabled bool
}

func (p *qtViewerPipe) canEditClipboardLocked() bool {
	return !p.closing && p.state.Phase == "connected" && !p.session.ReadOnly && !p.state.ReadOnly && p.state.ControlAuthorized
}

func (p *qtViewerPipe) saveClipboardEdits() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.clipboardEdit != nil {
		edit, prefs := p.clipboardEdit, p.clipboardPrefs
		p.mu.Unlock()
		// Revalidate after waiting for other writers and before publishing.
		// Qt detects a failed optimistic toggle from the unchanged preference
		// and reports it without losing the current grant or retry capability.
		_ = prefs.setIf(false, edit.enabled, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			select {
			case <-p.done:
				return false
			default:
			}
			return p.clipboardEdit == edit && p.epoch == edit.epoch && p.canEditClipboardLocked()
		})
		p.mu.Lock()
		if p.clipboardEdit == edit {
			p.clipboardEdit = nil
			p.pushClipboardLocked(true)
		}
	}
}

func (p *qtViewerPipe) currentLocked(target *qtTarget) bool {
	return target != nil && !p.closing && !p.detached && p.state.Phase == "connected" && p.epoch == target.epoch
}

// Resolve under the display client lock, using the same preference rules as
// Apply and Restore. A nil preference means a temporary live adjustment.
func qtDisplayRequest(c *controllerDisplayClient, msg any) (displayWireMessage, *peerDisplayConfig, error) {
	restore := func(save bool) (displayWireMessage, *peerDisplayConfig, error) {
		var pref *peerDisplayConfig
		if save {
			config := defaultPeerDisplayConfig()
			pref = &config
		}
		return displayWireMessage{Type: "display_restore"}, pref, nil
	}
	switch m := msg.(type) {
	case *qtSuperScreenSetMsg:
		if m.Enabled && !c.state.SuperScreenSupported {
			return displayWireMessage{}, nil, errors.New("host super screen unavailable")
		}
		return superScreenRequest(m.Enabled, m.controllerMonitor, c.liveLocal, c.saved.RefreshHz), nil, nil
	case *qtRestoreMsg:
		return restore(m.ResetPreference)
	case *qtApplyMsg:
		config := m.peerDisplayConfig
		restoreOnDisconnect := true
		config.RestoreOnDisconnect = &restoreOnDisconnect
		if err := config.validate(); err != nil {
			return displayWireMessage{}, nil, err
		}
		save := !c.state.SuperScreenActive && (m.SavePreference == nil || *m.SavePreference)
		if !c.state.SuperScreenActive && config.ResolutionMode == "keep" && config.DPIMode == "keep" {
			return restore(save)
		}
		a, err := config.resolve(*c.state, func() (windisplay.Snapshot, error) {
			return m.controllerMonitor.query(c.liveLocal, config.ResolutionMode == "follow_controller", config.DPIMode == "follow_controller")
		})
		var pref *peerDisplayConfig
		if save {
			pref = &config
		}
		return displayWireMessage{Type: "display_apply", Apply: &a}, pref, err
	}
	return displayWireMessage{}, nil, errors.New("invalid display request")
}

// Lock order is display client then pipe, as in onUpdate. Never hold the
// pipe lock across monitor queries, WebRTC writes or preference storage.
// c.mu pins the checked channel through send and excludes detach/rebind.
func (p *qtViewerPipe) sendDisplayCommand(f qtFrame, msg any, connected bool) {
	switching := f.kind == qtSuperScreenSet
	unavailable := errors.New("display control unavailable")
	p.mu.Lock()
	c := p.displayClient
	if !connected {
		if p.state.Phase != "connected" {
			p.displayErrorLocked(unavailable, switching)
		}
		p.mu.Unlock()
		return
	}
	if !p.currentLocked(f.target) {
		p.mu.Unlock()
		return
	}
	// A reply may have been enqueued before Qt timed out and retried.
	// This receipt separates such replies from the new request on the FIFO.
	// The receipt carries no snapshot. Use the minimal required schema
	// even if the saved per-resolution preference itself is very large.
	receipt := qtDisplayMsg{Preference: defaultPeerDisplayConfig(), Result: &displayWireResult{OK: true, Deferred: true}}
	p.enqueueControl(qtJSON(qtDisplayState, receipt))
	if c == nil || p.pendingDisplay == qtSuperScreenSet {
		p.displayErrorLocked(unavailable, switching)
		p.mu.Unlock()
		return
	}
	p.liveDisplay, p.pendingDisplay = true, 0
	p.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	p.mu.Lock()
	if !p.currentLocked(f.target) {
		p.mu.Unlock()
		return
	}
	if c.active == nil || c.active != f.target.display || c.state == nil || c.active.ReadyState() != webrtc.DataChannelStateOpen {
		p.displayErrorLocked(unavailable, switching)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()

	request, pref, err := qtDisplayRequest(c, msg)
	if err == nil {
		request.RequestID, err = rendezvous.RandomHex(16)
	}
	if err == nil {
		// A monitor query can block while teardown begins.
		p.mu.Lock()
		current := p.currentLocked(f.target) && p.displayDC == c.active
		p.mu.Unlock()
		if !current {
			return
		}
		err = sendDisplay(c.active, request)
	}
	if err == nil {
		// Use the client's existing ID matcher. Supersede startup intent
		// permanently and retain only the ID, never a replayable command.
		c.config = defaultPeerDisplayConfig()
		c.request = displayWireMessage{RequestID: request.RequestID}
		c.acknowledged = false
		if pref != nil {
			pref.SuperScreenOnConnect = c.saved.SuperScreenOnConnect
			if c.save == nil || c.save(*pref) != nil {
				err = errors.New("could not save display preference")
			} else {
				c.saved = *pref
				c.update()
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.currentLocked(f.target) {
		if err != nil {
			p.displayErrorLocked(err, switching)
		} else {
			p.pendingDisplay = f.kind
		}
	}
}

func (p *qtViewerPipe) handle(f qtFrame, q *qtPresentation, ctl winmedia.SinkControl, connected bool) error {
	var msg any
	switch f.kind {
	case qtGamingModeRequest, qtGamingInputBatch:
		return p.handleGame(f, q, connected)
	case qtSetClipboardSync:
		return p.handleClipboardSync(f.data)
	case qtPresent2, qtPresent3:
		if !p.permits(f.kind, true) {
			return errors.New("unexpected Qt presentation")
		}
		var m qtPresent2Msg
		var identity *qtPresent3Msg
		if f.kind == qtPresent3 {
			swap, err := decodeQtPresent3(f.data)
			if err != nil {
				return err
			}
			identity, m = &swap, swap.qtPresent2Msg
		} else {
			var err error
			m, err = decodeQtPresent2(f.data)
			if err != nil {
				return err
			}
		}
		return p.presentation(q, qtPresentMsg{Shown: m.Shown, Active: m.Active, Tagged: m.Tagged,
			Width: m.Width, Height: m.Height, Seq: m.Seq, CaptureNS: m.CaptureNS, ReceivedNS: m.ReceivedNS,
			epoch: m.Epoch, configID: m.ConfigID, swap: identity}, ctl)
	case qtPresent:
		if p.version == 2 {
			return errors.New("legacy receipt in Qt v2")
		}
		msg = new(qtPresentMsg)
	case qtKey:
		msg = new(qtKeyMsg)
	case qtPointer:
		msg = new(qtPointerMsg)
	case qtDisplayApply:
		msg = new(qtApplyMsg)
	case qtSuperScreenSet:
		msg = new(qtSuperScreenSetMsg)
		if err := decodeSettings(f.data, msg, "enabled"); err != nil {
			return err
		}
		p.sendDisplayCommand(f, msg, connected)
		return nil
	case qtKeyframeRequest:
		msg = new(qtKeyframeMsg)
	case qtDisplayRestore:
		msg = new(qtRestoreMsg)
	case qtFileDrop:
		msg = new(qtDropMsg)
	default:
		msg = new(struct{})
	}
	if err := decodeQtJSON(f.data, msg); err != nil {
		return err
	}
	emit := func(e input.Event) error { return ctl.Event(winmedia.ViewerEvent{Event: e}) }
	hasControl := connected && q.active && ctl.KeyboardActive != nil && ctl.KeyboardActive()
	switch f.kind {
	case qtPresent:
		return p.presentation(q, *msg.(*qtPresentMsg), ctl)
	case qtClearInput:
		return p.clearPresentation(q, ctl)
	case qtKey:
		k := msg.(*qtKeyMsg)
		_, _, _, validKey := wininput.HIDUsageToScan(k.Usage)
		if !k.LockMask.Valid() || (!validKey && (k.Usage != 0 || !k.HasLockMask)) {
			return errors.New("invalid Qt viewer key")
		}
		// Save an initial lock snapshot even while waiting for the first
		// presentation grant. The existing gate controls its transmission.
		if connected && ctl.Event != nil && k.HasLockMask {
			if err := ctl.Event(winmedia.ViewerEvent{LockState: &k.LockMask}); err != nil {
				return err
			}
		}
		if hasControl && k.Usage != 0 && k.Usage != 0x39 && k.Usage != 0x47 && k.Usage != 0x53 {
			return emit(input.Event{Kind: input.Key, Code: k.Usage, Down: k.Down})
		}
	case qtPointer:
		m := msg.(*qtPointerMsg)
		if !qtPoint(m.X, m.Y) || (m.Kind == "button" && (m.Button < 1 || m.Button > 5)) {
			return errors.New("invalid Qt viewer pointer")
		}
		if m.Kind != "move" && m.Kind != "button" && m.Kind != "wheel" {
			return errors.New("unknown Qt viewer pointer kind")
		}
		if hasControl {
			x, y := q.pixel(*m.X, *m.Y)
			switch m.Kind {
			case "button":
				return emit(input.Event{Kind: input.Button, Code: m.Button, Down: m.Down, X: x, Y: y})
			case "move":
				return emit(input.Event{Kind: input.Absolute, X: x, Y: y})
			case "wheel":
				if err := emit(input.Event{Kind: input.Absolute, X: x, Y: y}); err != nil {
					return err
				}
				return emit(input.Event{Kind: input.Wheel, X: m.WheelX, Y: m.WheelY})
			}
		}
	case qtSendSAS:
		if hasControl {
			return ctl.Event(winmedia.ViewerEvent{SendSAS: true})
		}
	case qtDisplayApply, qtDisplayRestore:
		p.sendDisplayCommand(f, msg, connected)
	case qtFileDrop:
		m := msg.(*qtDropMsg)
		point := m.X != nil || m.Y != nil
		if len(m.Paths) == 0 || len(m.Paths) > transfer.MaxFilesPerOffer || (point && !qtPoint(m.X, m.Y)) {
			return errors.New("invalid Qt viewer file drop")
		}
		for _, path := range m.Paths {
			if path == "" || strings.ContainsRune(path, 0) {
				return errors.New("invalid Qt viewer file path")
			}
		}
		if connected && f.target != nil && f.target.sharing != nil && f.target.sharing.fileReady() {
			var x, y int32
			point = point && hasControl
			if point {
				x, y = q.pixel(*m.X, *m.Y)
			}
			p.mu.Lock()
			if p.currentLocked(f.target) && p.sharing == f.target.sharing {
				f.target.sharing.viewerFiles(m.Paths, point, x, y)
			}
			p.mu.Unlock()
		}
	case qtKeyframeRequest:
		p.mu.Lock()
		m := msg.(*qtKeyframeMsg)
		if m.RefreshDisplay {
			if m.Generation != p.generation || p.state.Phase != "connected" {
				p.mu.Unlock()
				return nil
			}
			p.pendingDisplay = 0
			snapshot := p.display
			snapshot.Result = nil
			p.enqueueControl(qtDisplayFrame(snapshot, false))
		}
		p.resetVideo()
		p.mu.Unlock()
	case qtCloseSession:
		return winmedia.ErrWindowClosed
	}
	return nil
}

func qtCursorForView(v input.CursorView) qtCursorMsg {
	if v.Owner == input.CursorInVideo {
		return qtCursorMsg{InVideo: true}
	}
	if v.Owner != input.CursorSeparate {
		return qtCursorMsg{}
	}
	s := v.Shape
	if s == nil {
		return qtCursorMsg{Visible: true, System: input.Arrow}
	}
	if s.Kind == input.CursorHidden {
		return qtCursorMsg{}
	}
	return qtCursorMsg{Visible: true, Width: s.Width, Height: s.Height, HotX: s.HotX, HotY: s.HotY, System: s.System, RGBA: s.RGBA}
}

func (p *qtViewerPipe) runSink(ctx context.Context, _ bool, samples <-chan winmedia.Sample, ctl winmedia.SinkControl, _ winmedia.LogFunc) error {
	var lastCursor input.CursorView
	var cursorEpoch uint64
	var q qtPresentation
	cursorTick := time.NewTicker(16 * time.Millisecond)
	defer cursorTick.Stop()
	telemetryTick := time.NewTicker(time.Second)
	defer telemetryTick.Stop()
	lastTick := time.Now()
	var lastFrames, lastEpoch uint64
	var lastBytes int64
	p.mu.Lock()
	p.updateState(func(s *qtSessionMsg) {
		if ctl.AudioMuted != nil {
			s.AudioMuted = ctl.AudioMuted.Load()
		}
	})
	p.mu.Unlock()
	for {
		p.mu.Lock()
		needKey := p.needKey
		p.needKey = false
		p.mu.Unlock()
		if needKey && ctl.RequestKey != nil {
			ctl.RequestKey()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f := <-p.in:
			if f.kind == qtConfigAck {
				m, err := decodeQtAck(f.data)
				if err != nil {
					return err
				}
				if err := p.acknowledge(m, samples, time.Now()); err != nil {
					return err
				}
				continue
			}
			epoch, connected := p.link(&q, ctl)
			if f.target != nil && (!connected || f.target.epoch != epoch) {
				continue
			}
			if err := p.handle(f, &q, ctl, connected); err != nil {
				return fmt.Errorf("Qt viewer command %d: %w", f.kind, err)
			}
		case s, ok := <-samples:
			if !ok {
				return io.EOF
			}
			received := time.Now().UnixNano()
			epoch, connected := p.link(&q, ctl)
			p.mu.Lock()
			codec, ready := p.format.Codec, p.version != 2 || p.acked
			p.mu.Unlock()
			if !connected || !ready {
				continue
			}
			clean, proof, tagged, err := winmedia.ExtractFrameTagForCodec(codec, s.Data)
			if err != nil {
				return err
			}
			if tagged && proof.Epoch>>32 != epoch {
				continue
			}
			if tagged && ctl.TagReceived != nil {
				ctl.TagReceived()
			}
			var key bool
			if p.version == 2 {
				key = usableKeyFrame(codec, clean)
			} else {
				key = winmedia.Keyframe(clean)
			}
			p.queueStampedAU(clean, received, proof, tagged, key, epoch, s.Stamp)
		case now := <-cursorTick.C:
			if err := p.checkAckTimeout(now); err != nil {
				return err
			}
			epoch, connected := p.link(&q, ctl)
			if connected && q.active {
				if err := p.guardPresentation(&q, ctl, time.Now()); err != nil {
					return err
				}
				if p.gamingInput && q.active {
					if err := p.withGame(q.epoch, 0, func(v *viewerInput) error {
						return v.game.tick(time.Now())
					}); err != nil {
						return err
					}
				}
			}
			if !connected || ctl.Cursor == nil {
				continue
			}
			v := ctl.Cursor()
			if epoch == cursorEpoch && v == lastCursor {
				continue
			}
			p.mu.Lock()
			if p.epoch == epoch && p.state.Phase == "connected" {
				lastCursor, cursorEpoch = v, epoch
				p.cursor = qtJSON(qtCursor, qtCursorForView(v))
				p.notify()
			}
			p.mu.Unlock()
		case now := <-telemetryTick.C:
			elapsed := now.Sub(lastTick).Seconds()
			var targetMs int
			var plcFrames uint64
			if ctl.AudioLiveStats != nil {
				targetMs, plcFrames, _ = ctl.AudioLiveStats()
			}
			p.mu.Lock()
			if ctl.AudioMuted != nil {
				p.updateState(func(s *qtSessionMsg) { s.AudioMuted = ctl.AudioMuted.Load() })
			}
			m := p.telemetryMsg(now, float64(q.frames-lastFrames)/elapsed, float64(max(0, p.rtpBytes-lastBytes))*.008/elapsed)
			if p.state.Phase == "connected" {
				if lastEpoch != p.epoch {
					m.FPS, m.BitrateKbps = 0, 0
				}
				lastEpoch = p.epoch
				m.Width, m.Height = p.state.HostWidth, p.state.HostHeight
				if p.state.AudioAvailable && ctl.AudioLiveStats != nil {
					m.AudioTargetMs, m.AudioPLCFrames = targetMs, plcFrames
				}
			}
			lastTick, lastFrames, lastBytes = now, q.frames, p.rtpBytes
			p.queueTelemetryLocked(m)
			p.notify()
			p.mu.Unlock()
		}
	}
}

func (p *qtViewerPipe) telemetryMsg(now time.Time, fps, kbps float64) qtTelemetryMsg {
	drops := uint64(max(0, p.rtpDropped))
	m := qtTelemetryMsg{Dropped: drops, PipeDrops: p.pipeDrops, QtAppliedTelemetry: &QtAppliedTelemetry{
		EffectiveFPSCap: p.applied.EffectiveFPS, MaxFPSForRes: p.applied.MaxFPSForRes,
		CapturePath: p.applied.CapturePath.String(), MonitorRefreshHz: p.monitor.RefreshHz,
	}, QtMediaTelemetry: &QtMediaTelemetry{UpstreamDrops: drops, RequestedBitrateMbps: p.media.BitrateMbps, RequestedFPSCap: p.media.FPSCap}}
	if !p.connectedAt.IsZero() {
		m.SessionSeconds = uint64(max(0, now.Sub(p.connectedAt)/time.Second))
	}
	if p.state.Phase == "connected" {
		m.FPS, m.BitrateKbps, m.Transport = fps, kbps, p.transport
		switch p.format.Codec {
		case "h264":
			m.Codec = "H.264"
			m.H264Level = p.applied.H264Level
		case "hevc":
			m.Codec = "HEVC"
		case "av1":
			m.Codec = "AV1"
		}
		if p.format.Chroma == rendezvous.Chroma444 {
			m.Codec += " " + p.format.Chroma
		}
		if p.rttMs > 0 && !math.IsInf(p.rttMs, 0) {
			m.RTTKnown, m.RTTMs = true, p.rttMs
		}
	}
	return m
}

func (p *qtViewerPipe) queueTelemetryLocked(m qtTelemetryMsg) {
	p.telemetry = p.telemetryFrame(m)
	if p.version != 2 || p.epoch == 0 {
		return
	}
	stats := qtPathStatsMsg{Epoch: p.epoch, Family: p.family, RTTKnown: m.RTTKnown, VideoKbps: m.BitrateKbps}
	if p.transport != "" {
		stats.Route = strings.ToLower(p.transport)
	}
	if m.RTTKnown {
		stats.RTTMs = &m.RTTMs
	}
	p.pathStats = qtJSON(qtPathStats, stats)
}

func (p *qtViewerPipe) telemetryFrame(m qtTelemetryMsg) qtFrame {
	if !p.appliedMedia {
		m.QtAppliedTelemetry = nil
	}
	if !p.mediaControls {
		m.QtMediaTelemetry = nil
	}
	return qtJSON(qtTelemetry, m)
}

var mediaFields = []string{"bitrateMbps", "fpsCap", "encoderMode", "audioBitrateKbps", "audioJitterMode"}

// Zero and false are valid settings. Require their explicit presence on the wire.
func decodeSettings(data []byte, out any, required ...string) error {
	if err := decodeQtJSON(data, out); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, key := range required {
		if v := fields[key]; len(v) == 0 || string(v) == "null" {
			return fmt.Errorf("missing %s", key)
		}
	}
	return nil
}

func (p *qtViewerPipe) handleMedia(f qtFrame) error {
	switch f.kind {
	case qtMsgSetMediaPrefs:
		var wire struct {
			qtMediaPrefs
			VideoCodec *string `json:"videoCodec"`
			Chroma444  *bool   `json:"chroma444"`
		}
		fields := mediaFields
		if p.version == 2 {
			fields = append(slices.Clone(mediaFields), "videoCodec", "chroma444")
		}
		if _, err := qtFields(f.data, fields...); err != nil {
			return err
		}
		if err := decodeSettings(f.data, &wire, mediaFields...); err != nil {
			return err
		}
		c := peerMediaConfig{
			BitrateMbps: wire.BitrateMbps, FPSCap: wire.FPSCap, EncoderMode: wire.EncoderMode,
			AudioBitrateKbps: wire.AudioBitrateKbps, AudioJitterMode: wire.AudioJitterMode,
		}
		if wire.VideoCodec != nil {
			c.VideoCodec = *wire.VideoCodec
			if c.VideoCodec == "" {
				c.VideoCodec = rendezvous.VideoCodecAuto
			}
		}
		if wire.Chroma444 != nil {
			c.Chroma444, c.chroma444Present = *wire.Chroma444, true
		}
		if err := validatePeerMediaConfig(c); err != nil {
			return err
		}
		if p.setMedia != nil {
			if err := p.setMedia(c); err != nil {
				return err
			}
			if wire.VideoCodec != nil || wire.Chroma444 != nil {
				p.mu.Lock()
				state := p.media
				state.Notice = "视频格式偏好已保存，下次建立会话时生效。"
				p.enqueueControl(qtJSON(qtMsgMediaState, state))
				p.mu.Unlock()
			}
			return nil
		}
	case qtMsgSetAudioVolume:
		var msg struct {
			Volume int `json:"volume"`
		}
		if fields, err := qtFields(f.data, "volume"); err != nil || string(fields["volume"]) == "-0" {
			return errors.New("invalid audio volume")
		}
		if err := decodeSettings(f.data, &msg, "volume"); err != nil {
			return err
		}
		if msg.Volume < 0 || msg.Volume > 100 {
			return errors.New("volume must be 0..100")
		}
		if p.setVolume != nil {
			return p.setVolume(msg.Volume)
		}
		if p.updateUI != nil {
			return p.updateUI(func(ui *controllerUIConfig) { ui.AudioVolume = msg.Volume })
		}
	case qtMsgSetHudPrefs:
		var msg struct {
			Visible  bool    `json:"visible"`
			Expanded bool    `json:"expanded"`
			PosX     float64 `json:"posX"`
			PosY     float64 `json:"posY"`
		}
		if err := decodeSettings(f.data, &msg, "visible", "expanded", "posX", "posY"); err != nil {
			return err
		}
		edit := func(ui *controllerUIConfig) {
			ui.HudExpanded, ui.HudPosX, ui.HudPosY = msg.Expanded, msg.PosX, msg.PosY
		}
		var ui controllerUIConfig
		edit(&ui)
		if err := validateControllerUI(ui); err != nil {
			return err
		}
		if p.updateUI != nil {
			return p.updateUI(edit)
		}
	}
	return errors.New("media settings unavailable")
}

type qtOutputState struct {
	Supported  bool          `json:"supported"`
	Override   bool          `json:"override"`
	OverrideID string        `json:"overrideDeviceId"`
	Effective  string        `json:"effectiveRequestedId"`
	ActiveID   string        `json:"activeId"`
	ActiveName string        `json:"activeName"`
	Status     string        `json:"status"`
	Fallbacks  uint64        `json:"fallbacks"`
	Error      string        `json:"error"`
	RequestID  uint64        `json:"requestId"`
	Outputs    []audioOutput `json:"outputs"`
}

// Account for JSON escaping, including control characters and HTML escapes.
// The route and the selected rows have priority over the rest of the catalog.
// Never truncate an endpoint ID or mutate the enumeration cache.
func (s qtOutputState) bounded() qtOutputState {
	const target = 60 << 10
	s.ActiveName = outputDisplayName(s.ActiveName)
	if !s.Supported {
		s.Status = "unavailable"
	}
	devices := s.Outputs
	s.Outputs = []audioOutput{}
	header, _ := json.Marshal(s)
	remaining := target - len(header)
	for _, priority := range []bool{true, false} {
		for _, d := range devices {
			if (d.ID == s.ActiveID || d.ID == s.Effective || d.ID == s.OverrideID) != priority ||
				d.ID == "" || !validOutputID(d.ID) {
				continue
			}
			d.Name = outputDisplayName(d.Name)
			row, _ := json.Marshal(d)
			if len(row)+1 > remaining {
				if !priority {
					return s
				}
				continue
			}
			remaining -= len(row) + 1
			s.Outputs = append(s.Outputs, d)
		}
	}
	return s
}

func (p *qtViewerPipe) handleOutput(f qtFrame) bool {
	if !p.audioOutputControls {
		return false
	}
	if f.kind == qtListAudioOutputs {
		if _, err := qtFields(f.data); err != nil || p.listOutputs == nil {
			return false
		}
		p.listOutputs()
		return true
	}
	if f.kind != qtSetAudioOutput || p.setOutput == nil || len(f.data) == 0 || f.data[len(f.data)-1] != '}' {
		return false
	}
	const device = "audioOutputDeviceId"
	fields, err := qtFieldsWithNullable(f.data, []string{device}, device, "requestId")
	if err != nil || len(fields) != 2 {
		return false
	}
	// Parse the original decimal token. JSON validation excludes leading
	// zeroes and ParseUint rejects signs, exponents and fractional forms.
	requestID, err := strconv.ParseUint(string(fields["requestId"]), 10, 63)
	if err != nil || requestID == 0 {
		return false
	}
	var id *string
	if json.Unmarshal(fields[device], &id) != nil || id != nil && !validOutputID(*id) {
		return false
	}
	if err := p.setOutput(id, requestID); err != nil && !errors.Is(err, context.Canceled) {
		p.mu.Lock()
		if requestID > p.output.RequestID {
			p.output.RequestID = requestID
			p.output.Status, p.output.Error = "unavailable", "未能保存播放设备，请重试"
			p.output.ActiveID, p.output.ActiveName = "", ""
			p.enqueueControl(qtJSON(qtAudioOutputState, p.output))
		}
		p.mu.Unlock()
	}
	return true
}
