package main

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"landremote/internal/audio"
	"landremote/internal/clipboardwire"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/netadapt"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/winaudio"
	"landremote/internal/windisplay"
	"landremote/internal/wininput"
	"landremote/internal/winmedia"
	"landremote/internal/winupdate"
)

const defaultVideoRxTimeout = 6 * time.Second
const defaultReconnectGrace = 5 * time.Minute

// Only report a desktop transition when the source actually observed
// one. A generic capture failure (or an explicit close) is not such evidence.
func sourceByeReason(err error) string {
	switch {
	case errors.Is(err, winmedia.ErrOrdinaryDesktopUnavailable):
		return byeDesktopUnavailable
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, winmedia.ErrWindowClosed):
		return rendezvous.ByeLocalClose
	default:
		return byeSourceFailed
	}
}

// Unknown or malformed signed BYEs are terminal. Only allowlisted values
// reach diagnostics. Transaction-bound terminations are handled separately.
type hostVideoEnd string

func parseHostVideoEnd(payload json.RawMessage) hostVideoEnd {
	var b struct {
		Reason string `json:"reason"`
	}
	if jsonv2.Unmarshal(payload, &b, jsonv2.RejectUnknownMembers(true)) == nil {
		switch b.Reason {
		case byeDesktopUnavailable, byeHostUnavailable, byeSourceFailed, rendezvous.ByeLocalClose,
			rendezvous.ByeReconnectTimeout, rendezvous.ByeRevoked, rendezvous.ByeFailedAuth, rendezvous.ByeModeMismatch, "busy":
			return hostVideoEnd(b.Reason)
		}
	}
	return "unknown"
}

func (r hostVideoEnd) Error() string {
	return fmt.Sprintf("session terminated by host (%s); auto-reconnect disabled", string(r))
}

func (r hostVideoEnd) cause() error {
	if r == rendezvous.ByeLocalClose {
		return nil
	}
	return r
}

func newVideoPeerWithFactory(
	factory func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error),
	ep endpoint,
) (*webrtc.PeerConnection, func(), error) {
	return newVideoPeerForCodec(factory, ep, "h264")
}

func newVideoPeerForCodec(
	factory func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error),
	ep endpoint, codec string,
) (*webrtc.PeerConnection, func(), error) {
	opts, err := newVideoAPIOptionsForCodec(codec)
	if err != nil {
		return nil, nil, err
	}
	if factory == nil {
		factory = lanPeer
	}
	return factory(ep, opts...)
}

// --- Multi-epoch Host Input Manager ---

// pairedHostInput owns the input device, verified capture geometry, and local
// control-revocation policy across reconnect epochs. Each WebRTC epoch receives
// a fresh input.Host and tears down the previous one fail-closed (ReleaseAll)
// before the next epoch can bind.
type pairedHostInput struct {
	scope          rendezvous.MobileScope
	mobile         *mobileGeneration
	mobileDisplay  mobileDisplayBinding
	textLimit      input.TextLimit
	geometry       media.SourceGeometry
	observedSource time.Time
	dev            input.Device
	memory         *inputtest.Memory
	gameFrames     gameHistory
	policy         pairPolicy
	log            winmedia.LogFunc
	observed       func(byte, error)

	mu           sync.Mutex
	active       *input.Host
	presentation remotePresentation
	previous     *input.Observation // detached transport summary only; no input or authorization objects
	rect         input.Rect
	owner        input.CursorOwner
	hasRect      bool
	revoked      bool
	access       pairedAccess
	display      *hostDisplaySession
	// Protected by mu. A non-nil topologySwitching gate bars new desktop
	// captures until the display worker closes it.
	topologySwitching chan struct{}
	captureCancel     context.CancelFunc
	captureDone       chan struct{}
	inputTarget       atomic.Uint32
	lastInputNano     atomic.Int64
	sendSAS           func(context.Context) error
	lastSAS           time.Time
	now               func() time.Time
}

func newPairedHostInput(source, controlMode string, policy pairPolicy, liveDevice func() input.Device, fixture *videoFixture, log winmedia.LogFunc) (*pairedHostInput, error) {
	if policy == "" {
		policy = defaultPolicy
	}
	if err := policy.check(); err != nil {
		return nil, err
	}
	var dev input.Device
	var obs func(byte, error)
	if fixture != nil {
		if fixture.testDevice == nil || fixture.testRect == nil || (source != "pattern" && source != "desktop") {
			return nil, errors.New("invalid headless input fixture")
		}
		dev = fixture.testDevice
		obs = fixture.observed
	} else {
		if !isDisplaySource(source) {
			return nil, errControlSource
		}
		if controlMode == "sim" {
			dev = new(inputtest.Memory)
		} else if liveDevice != nil {
			dev = liveDevice()
		} else {
			return nil, input.ErrDevice
		}
	}
	h := &pairedHostInput{
		dev:      dev,
		policy:   policy,
		log:      log,
		observed: obs,
	}
	if controlMode == "sim" {
		h.memory, _ = dev.(*inputtest.Memory)
	}
	return h, nil
}

func (h *pairedHostInput) isRevoked() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.revoked
}

func (h *pairedHostInput) denyLocked() {
	if !h.revoked {
		h.revoked = true
		h.access.state.Grant.OrdinaryInput = false
		h.access.state.Grant.UnattendedLogin = false
		h.hasRect = false
		h.invalidateLocked()
		// The media thread can be the first observer. Revoke input here and
		// let syncDesktop (or finish) restore displays outside this lock.
		if h.log != nil {
			h.log("control revoked locally; session continues read-only")
		}
	}
}

func (h *pairedHostInput) deny() { h.mu.Lock(); defer h.mu.Unlock(); h.denyLocked() }
func (h *pairedHostInput) localRevoke() error {
	h.deny()
	if h.access.execution != nil {
		h.access.execution.Invalidate()
		return errRevoked
	}
	return h.policy.set(true)
}

func (h *pairedHostInput) close() {
	h.mu.Lock()
	if h.active != nil {
		h.active.Disconnect()
		h.active = nil
	}
	h.inputTarget.Store(uint32(hostaccess.Unknown))
	h.mu.Unlock()
	if h.memory != nil && h.log != nil {
		s := h.memory.State()
		h.log(fmt.Sprintf("input-sim summary: applied=%d releases=%d neutral=%t", s.Applied, s.Releases, s.Neutral()))
	}
}

// Suspended runs before desktopSource closes its native capture, and can
// even run with a live capture awaiting its first frame. Only RunSource
// returning guarantees that the duplication handle has been released.
func (h *pairedHostInput) runDesktopCapture(ctx context.Context, run func(context.Context) error) error {
	for {
		h.mu.Lock()
		if gate := h.topologySwitching; gate != nil {
			h.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-gate:
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			h.mu.Unlock()
			return err
		}
		capture, cancel := context.WithCancel(ctx)
		h.captureCancel, h.captureDone = cancel, make(chan struct{})
		h.mu.Unlock()

		err := run(capture)
		h.mu.Lock()
		interrupted := capture.Err() != nil
		cancel()
		close(h.captureDone)
		h.captureCancel, h.captureDone = nil, nil
		h.mu.Unlock()
		// A local window close or a real source failure must still stop sharing.
		if !interrupted || ctx.Err() != nil || (err != nil && !errors.Is(err, context.Canceled) &&
			!errors.Is(err, winmedia.ErrCaptureLost) && !errors.Is(err, winmedia.ErrOrdinaryDesktopUnavailable)) {
			return err
		}
	}
}

// --- Multi-epoch Viewer Input Router ---

// pairedViewerInput keeps the D3D11 window's focus state across reconnect epochs
// and routes window events / presented frame receipts to the active epoch's
// verified input DataChannel without tearing down the viewer window on link loss.
type pairedViewerInput struct {
	tagReceived atomic.Bool // unscoped compressed AU observation: lifetime of this viewer window
	mu          sync.Mutex
	focused     bool
	active      *viewerInput
	status      *viewerInputStatus // last attachment only, retained for diagnostics after detach
	fail        func(error)
}

func newPairedViewerInput() *pairedViewerInput {
	return &pairedViewerInput{}
}

func (p *pairedViewerInput) Attach(vi *viewerInput, fail func(error)) {
	p.mu.Lock()
	vi.mu.Lock()
	vi.status = new(viewerInputStatus)
	p.status = vi.status
	vi.mu.Unlock()
	p.active = vi
	p.fail = fail
	var err error
	if p.focused {
		// Re-sync focus immediately when reconnecting while the viewer window
		// stayed focused; Win32 does not emit a duplicate WM_SETFOCUS.
		err = vi.event(winmedia.ViewerEvent{Focused: true})
	}
	p.mu.Unlock()
	if err != nil {
		p.handleErr(vi, err)
	}
}

func (p *pairedViewerInput) Detach(vi *viewerInput) {
	p.mu.Lock()
	if vi == nil {
		vi = p.active
	}
	if p.active == vi {
		p.active = nil
		p.fail = nil
	}
	p.mu.Unlock()
	if vi != nil {
		vi.mu.Lock()
		if vi.game != nil {
			vi.game.disable()
			vi.game = nil
		}
		vi.gameChannel = false
		vi.mu.Unlock()
	}
}

func (p *pairedViewerInput) handleErr(vi *viewerInput, err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	var fail func(error)
	if p.active == vi {
		fail = p.fail
		p.active = nil
		p.fail = nil
	}
	p.mu.Unlock()
	if fail != nil {
		fail(err)
	}
}

func (p *pairedViewerInput) cursorView() input.CursorView {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active == nil {
		return input.CursorView{}
	}
	return p.active.cursorView()
}
func (p *pairedViewerInput) keyboardActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active != nil && p.active.active()
}
func (p *pairedViewerInput) event(e winmedia.ViewerEvent) error {
	p.mu.Lock()
	if e.Event.Kind == 0 && e.LockState == nil && e.BitrateStep == nil && !e.SendSAS {
		p.focused = e.Focused
	}
	vi := p.active
	p.mu.Unlock()
	if vi == nil {
		return nil
	}
	if err := vi.event(e); err != nil {
		p.handleErr(vi, err)
	}
	return nil
}

func (p *pairedViewerInput) presented(shown bool, t winmedia.FrameTag, tagged bool) error {
	p.mu.Lock()
	vi := p.active
	p.mu.Unlock()
	if vi == nil {
		return nil
	}
	if err := vi.presented(shown, t, tagged); err != nil {
		p.handleErr(vi, err)
	}
	return nil
}

func (p *pairedViewerInput) visibility(shown bool) error {
	p.mu.Lock()
	vi := p.active
	p.mu.Unlock()
	if vi != nil {
		p.handleErr(vi, vi.visibility(shown))
	}
	return nil
}

func (p *pairedViewerInput) heartbeatFor(vi *viewerInput) error {
	p.mu.Lock()
	active := p.active == vi
	p.mu.Unlock()
	if !active {
		return nil
	}
	err := vi.heartbeat()
	if err != nil {
		p.handleErr(vi, err)
	}
	return err
}

// --- Monotonic RTP Timestamp Mapper across Reconnect Epochs ---

type rtpTimestampMapper struct {
	mu           sync.Mutex
	initialized  bool
	hasEpochBase bool
	lastDelta    uint32
	activeFPS    int
	lastRaw      uint32
	lastMapped   uint32
}

func (m *rtpTimestampMapper) ResetEpoch() {
	m.mu.Lock()
	m.hasEpochBase = false
	m.mu.Unlock()
}

func (m *rtpTimestampMapper) Map(raw uint32) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	step := m.lastDelta
	if step == 0 {
		fps := m.activeFPS
		if fps <= 0 {
			fps = winmedia.FPS
		}
		step = 90000 / uint32(fps)
	}
	if !m.initialized {
		m.initialized = true
		m.hasEpochBase = true
		m.lastRaw = raw
		m.lastMapped = raw
		return raw
	}
	if !m.hasEpochBase {
		m.hasEpochBase = true
		m.lastRaw = raw
		m.lastMapped += step
		return m.lastMapped
	}
	delta := raw - m.lastRaw
	if int32(delta) <= 0 { // duplicate or backwards, not a long capture gap
		delta = step
	} else if delta <= 90000/winmedia.MinFPSCap {
		m.lastDelta = delta
	}
	m.lastRaw = raw
	m.lastMapped += delta
	return m.lastMapped
}

func readVideoMapped(
	ctx context.Context,
	pli func(time.Duration),
	peerID string,
	track *webrtc.TrackRemote,
	q chan<- winmedia.Sample,
	stats *videoCounters,
	mapper *rtpTimestampMapper,
	lastRTPNano, firstSampleAt *atomic.Int64,
	decoderNeedsKey *atomic.Bool,
) error {
	codec := "h264"
	if strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeH265) {
		codec = "hevc"
	} else if strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeAV1) {
		codec = rendezvous.VideoCodecAV1
	}
	return readEpochVideo(ctx, pli, peerID, track, q, stats, mapper, lastRTPNano, firstSampleAt, decoderNeedsKey, rendezvous.VideoFormat{Codec: codec}, 0)
}

func readEpochVideo(
	ctx context.Context, pli func(time.Duration), peerID string, track *webrtc.TrackRemote,
	q chan<- winmedia.Sample, stats *videoCounters, mapper *rtpTimestampMapper,
	lastRTPNano, firstSampleAt *atomic.Int64, decoderNeedsKey *atomic.Bool,
	format rendezvous.VideoFormat, controlEpoch uint64,
) error {
	params, err := videoRTPCodec(format.Codec)
	if err != nil || !strings.EqualFold(track.Codec().MimeType, params.MimeType) {
		return errors.New("video: unexpected RTP codec")
	}
	sb := videoFrameAssembler{codec: format.Codec, recovery: recoveryForPeer(peerID)}
	var hdr winmedia.HEVCRestartInspector
	waitIDR := true
	for ctx.Err() == nil {
		p, _, err := track.ReadRTP()
		if err != nil {
			return err
		}
		if p.PayloadType != uint8(params.PayloadType) {
			return errors.New("video: RTP payload type changed")
		}
		if decoderNeedsKey.Swap(false) {
			waitIDR = true
			pli(0)
		}
		lastRTPNano.Store(time.Now().UnixNano())
		stats.bytes.Add(int64(len(p.Payload)))
		sb.Push(p)
		for s := sb.Pop(); s != nil; s = sb.Pop() {
			if s.PrevDroppedPackets != 0 {
				stats.discardedRTPPackets.Add(int64(s.PrevDroppedPackets))
				waitIDR = true
				pli(videoPLICooldown)
			}
			if len(s.Data) == 0 {
				continue
			}
			if format.MaxAU != 0 && len(s.Data) > int(format.MaxAU) {
				return errors.New("video: negotiated AU limit exceeded")
			}
			if waitIDR && !usableKeyFrame(format.Codec, s.Data) {
				stats.skippedAUs.Add(1)
				pli(videoPLICooldown)
				continue
			}
			if format.ColorSpace == rendezvous.ColorSpaceHDR10 {
				if waitIDR {
					hdr.Reset()
				}
				info, err := hdr.InspectHDR10(s.Data, winmedia.HEVCStreamLimits{
					MaxWidth: format.MaxWidth, MaxHeight: format.MaxHeight, MaxAU: format.MaxAU, ChromaFormatIDC: 1,
				})
				if err != nil || waitIDR && !info.StrictIDR {
					return errSourceFormat
				}
			}
			if controlEpoch != 0 {
				// Validate the embedded receipt, but keep it on the exact AU for
				// the sink to match after decoder reordering. Untagged frames can
				// still be displayed after local revocation, never credited as proof.
				_, tag, tagged, err := winmedia.ExtractFrameTagForCodec(format.Codec, s.Data)
				if err != nil {
					return err
				}
				if tagged && tag.Epoch>>32 != controlEpoch {
					waitIDR = true
					pli(videoPLICooldown)
					continue
				}
			}
			mappedTS := mapper.Map(s.PacketTimestamp)
			select {
			case q <- winmedia.Sample{Data: s.Data, Stamp: mappedTS}:
				if firstSampleAt.Load() == 0 {
					firstSampleAt.Store(time.Now().UnixNano())
				}
				waitIDR = false
			default:
				stats.skippedAUs.Add(1)
				waitIDR = true
				pli(videoPLICooldown)
			}
		}
	}
	return ctx.Err()
}

// OnTrack and ReadRTP can both block indefinitely. The verified path starts
// the recovery clock, and only a complete keyframe handed to the sink ends it.
type videoRecovery struct {
	verifiedAt                 time.Time
	lastRTPNano, firstSampleAt atomic.Int64
	resumedAt                  atomic.Int64
}

func (v *videoRecovery) check(now time.Time, timeout time.Duration, resumeBy int64, needsKey bool, pli func(time.Duration)) string {
	if now.UnixNano() < resumeBy {
		return ""
	}
	starting := v.firstSampleAt.Load() == 0
	// Suppressing the watchdog during a switch alone leaves its old
	// deadline expired. Give the replacement encoder a full startup budget.
	resumed := v.resumedAt.Load()
	if starting {
		if now.UnixNano()-max(v.verifiedAt.UnixNano(), resumed) >= int64(max(timeout, 8*time.Second)) {
			return "video_recovery_timeout"
		}
	} else if now.UnixNano()-max(v.lastRTPNano.Load(), resumed) >= int64(timeout) {
		return "rtp_timeout"
	}
	if starting || needsKey {
		// The reader still consumes decoderNeedsKey to gate delta frames.
		pli(videoPLICooldown)
	}
	return ""
}

// --- Paired Video Host State Machine ---

type captureSource func(context.Context, string, *atomic.Bool, func(winmedia.Sample) error, winmedia.LogFunc, winmedia.SourceControl) error

// Test fixtures may supply an encoder for synthetic loopback sources.
// Native capture and the receive path never use this adapter.
var wrapLoopbackSource func(captureSource) captureSource

var superScreenDisconnectGrace = 8 * time.Second

type PairedVideoHostConfig struct {
	RemoteUpdate      *remoteUpdateHostService
	CertifyTextTarget wininput.TargetCertification
	LocalEncodeCaps   *rendezvous.VideoEndpointCaps
	EncoderMode       string // "software" restricts negotiation to the H.264 software path.
	superScreen       superScreenController
	Display           *windisplay.Manager
	Sharing           *sharingBackend
	DisableAudio      bool
	AudioPolicy       HostAudioAuthorizer
	AudioCapture      captureAudio
	headlessDesktop   bool
	RunSource         captureSource
	Identity          *rendezvous.Identity
	Store             *localPeerStore
	Client            signalTransport
	LocalIP           netip.Addr
	SampleEndpoint    func(context.Context) (endpoint, error)
	NewPeer           func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error)
	Source            string // "desktop", "picker" or "pattern"
	ControlMode       string // "", "sim", or "desktop"
	Policy            pairPolicy
	LiveDevice        func() input.Device
	Fixture           *videoFixture
	gameFixture       func(*hostGame) // synthetic pad backend for loopback only
	AllowLoopback     bool
	Redact            bool
	ExitOnPeerClose   bool
	ReconnectGrace    time.Duration
	Resident          *HostDaemon
	ControlAllowed    func() bool
	SendSAS           func(context.Context) error
	OnSessionState    func(peer string)
	SetupTimeout      time.Duration
	PolicyPoll        time.Duration
	Out               io.Writer
	OnVerified        func(epoch uint64, peerID string, p videoPath)
	OnSourceStart     func()
	OnSourceStop      func()
	OnHostInput       func(*pairedHostInput)
	OnTearDown        func(reason string)
	OnRejected        func(reason string)
	Now               func() time.Time
	// OutputColor describes the primary capture target. When supplied,
	// LocalEncodeCaps must describe this same device.
	OutputColor func() (winmedia.OutputColorInfo, error)
}

type sourceFormatKey struct {
	format rendezvous.VideoFormat
	level  int
}

// The bandwidth controller needs the source curve before its own FPS limit.
// Reporting the applied rate here would reset TWCC every time the ladder moves.
func nominalMediaStatus(s winmedia.ActiveMediaStatus, userFPS, maxFPS uint32) winmedia.ActiveMediaStatus {
	if s.MaxFPSForRes > 0 {
		s.EffectiveFPS = s.MaxFPSForRes
	}
	if userFPS != 0 {
		s.EffectiveFPS = min(s.EffectiveFPS, int(userFPS))
	}
	if maxFPS != 0 {
		s.EffectiveFPS = min(s.EffectiveFPS, int(maxFPS))
	}
	return s
}

// LRMS v1 has a single non-H.264 layout. Reuse its checks for AV1's
// unused level byte without reporting a different codec to the viewer.
func readEpochMediaStatus(pkt rtcp.Packet, ssrc uint32, last *uint32, f rendezvous.VideoFormat) (winmedia.ActiveMediaStatus, bool) {
	codec := f.Codec
	if f.Codec == rendezvous.VideoCodecAV1 {
		f.Codec = rendezvous.VideoCodecHEVC
	}
	s, ok := readAppliedForFormat(pkt, ssrc, last, f)
	if ok {
		s.Codec = codec
	}
	return s, ok
}

func (c *autoBitrateController) onHostFeedback(ctx context.Context, tr *videoTrack, videoSSRC uint32, direction rtcpDirection, pkt rtcp.Packet) {
	if ctx.Err() != nil {
		return
	}
	if direction == rtcpAudioFeedback {
		// The demux has verified the audio SSRC. Pion reports one transport
		// sequence space under either SSRC, but the estimator is video-scoped.
		cc, ok := pkt.(*rtcp.TransportLayerCC)
		if !ok {
			return
		}
		feedback := *cc
		feedback.MediaSSRC = videoSSRC
		pkt = &feedback
	}
	c.OnRTCP(c.now(), pkt)
	tr.setTargetBitrate(c.TargetBitrateBps())
}

// A skipped reference breaks the prediction chain. Ask for one restart on
// resume, without generating a stream of forced keys during a pause.
type videoPauseGate struct{ gap, requested bool }

func (g *videoPauseGate) drop(state netadapt.State, codec string, data []byte, forceKey *atomic.Bool) bool {
	if state != netadapt.StateAdaptivePause && !g.gap {
		return false
	}
	if usableKeyFrame(codec, data) {
		*g = videoPauseGate{}
		return false
	}
	g.gap = true
	if state != netadapt.StateAdaptivePause && !g.requested {
		g.requested = true
		forceKey.Store(true)
	}
	return true
}

func baselineVideoCaps() rendezvous.VideoEndpointCaps {
	return rendezvous.VideoEndpointCaps{Codecs: map[string]rendezvous.VideoCodecCaps{
		"h264": {NV12: true, FrameProof: true},
	}}
}

// Only modes with both an encoder/decoder path and a frame proof
// implementation are live. In particular P010 does not imply 8-bit 4:4:4.
func localVideoCaps(encode bool) rendezvous.VideoEndpointCaps {
	caps := baselineVideoCaps()
	hw, err := winmedia.ProbeHardwareCapabilities()
	if err != nil {
		return caps
	}
	var formats map[string]winmedia.CodecFormats
	if encode {
		formats = hw.EncodeFormats()
	} else {
		formats = hw.DecodeFormats()
	}
	if modes := formats["hevc"]; modes.NV12 || modes.YUV444 {
		caps.Codecs["hevc"] = rendezvous.VideoCodecCaps{NV12: modes.NV12, YUV444: modes.YUV444, FrameProof: true}
	}
	if formats[rendezvous.VideoCodecAV1].NV12 {
		caps.Codecs[rendezvous.VideoCodecAV1] = rendezvous.VideoCodecCaps{NV12: true, FrameProof: true}
	}
	return caps
}

// Mobile frame geometry currently travels only in Annex B SEI. Keep the
// cached probe intact for subsequent desktop sessions.
func videoCapsForHello(caps rendezvous.VideoEndpointCaps, hello rendezvous.VideoHello) rendezvous.VideoEndpointCaps {
	if hello.HasMobileFields() {
		caps.Codecs = maps.Clone(caps.Codecs)
		delete(caps.Codecs, rendezvous.VideoCodecAV1)
	}
	return caps
}

func (cfg *PairedVideoHostConfig) encodeCaps() rendezvous.VideoEndpointCaps {
	if cfg.LocalEncodeCaps != nil {
		caps := *cfg.LocalEncodeCaps
		if cfg.EncoderMode == "software" {
			caps.Codecs = baselineVideoCaps().Codecs
		}
		return caps
	}
	if cfg.EncoderMode == "software" || cfg.Fixture != nil || cfg.Source == "pattern" {
		return baselineVideoCaps()
	}
	return localVideoCaps(true)
}

func (cfg *PairedVideoControllerConfig) decodeCaps() rendezvous.VideoEndpointCaps {
	if cfg.LocalDecodeCaps != nil {
		return *cfg.LocalDecodeCaps
	}
	// The built-in sink and Viewer Pipe v1 only accept H.264.
	if cfg.Fixture != nil || cfg.RunSink == nil || cfg.OnNegotiatedFormat == nil {
		return baselineVideoCaps()
	}
	return localVideoCaps(false)
}

// The legacy codec table also describes 10-bit SDR. Do not offer or
// select those entries: the only live 10-bit path is an exact HDR mode.
func sdrVideoCaps(caps rendezvous.VideoEndpointCaps, hdrSource bool) rendezvous.VideoEndpointCaps {
	caps.Codecs = maps.Clone(caps.Codecs)
	for codec, c := range caps.Codecs {
		c.P010 = false
		if hdrSource {
			// Native HDR capture converts directly to NV12 or P010. A BGRA
			// 444 intermediate would lose the source's precision and range.
			c.YUV444 = false
		}
		caps.Codecs[codec] = c
	}
	return caps
}

func colorVideoModes(caps rendezvous.VideoEndpointCaps, output winmedia.OutputColorInfo) []rendezvous.LocalVideoMode {
	base := rendezvous.BuildControllerVideoOffer(caps, rendezvous.VideoCodecH264, false, true)
	baseline := base.Formats[len(base.Formats)-1]
	h264 := caps.Codecs[rendezvous.VideoCodecH264]
	baseline.FrameProof = h264.FrameProof
	hevc := caps.Codecs[rendezvous.VideoCodecHEVC]
	f := rendezvous.HDR10VideoFormat()
	f.MaxWidth = min(f.MaxWidth, baseline.MaxWidth) &^ 1
	f.MaxHeight = min(f.MaxHeight, baseline.MaxHeight) &^ 1
	f.MaxFPS = min(f.MaxFPS, baseline.MaxFPS)
	local := rendezvous.LocalHDRCapabilities{
		Enabled: true, TargetVerified: output.CanCaptureHDR10(output.AdapterLUID),
		HDR10Active: output.HDRActive, SameDevice: output.AdapterLUID != 0,
		PipelineVerified: hevc.P010 && hevc.FrameProof, VideoColorEvents: rendezvous.VideoColorEventsV1,
	}
	return []rendezvous.LocalVideoMode{local.Mode(f), {Format: baseline, Available: h264.NV12}}
}

func (cfg *PairedVideoHostConfig) captureOutput() winmedia.OutputColorInfo {
	if cfg.Source != "desktop" {
		return winmedia.OutputColorInfo{}
	}
	if cfg.OutputColor != nil {
		o, err := cfg.OutputColor()
		if err == nil {
			return o
		}
		return winmedia.OutputColorInfo{}
	}
	o, _ := winmedia.QueryOutputColor(0)
	return o
}

func sameColorTarget(a, b winmedia.OutputColorInfo) bool {
	return a.AdapterLUID == b.AdapterLUID && a.TargetID == b.TargetID && a.SourceID == b.SourceID && a.Rotation == b.Rotation
}

func (cfg *PairedVideoHostConfig) colorLoss(format rendezvous.VideoFormat, prior winmedia.OutputColorInfo) string {
	out := cfg.captureOutput()
	if format.ColorSpace == rendezvous.ColorSpaceHDR10 {
		switch {
		case cfg.desktopState() != hostOrdinaryDesktop:
			return "desktop_changed"
		case !out.HDRActive:
			return "source_hdr_disabled"
		case !sameColorTarget(prior, out):
			return "capture_target_changed"
		case !out.CanCaptureHDR10(prior.AdapterLUID):
			return "capture_precision_lost"
		}
	} else if format.Chroma == rendezvous.Chroma444 && out.HDRActive {
		return hdrRequires420
	}
	return ""
}

// Only query the encoder on the adapter which owns the verified primary.
// The native path rechecks the actual capture texture and encoder on open.
func (cfg *PairedVideoHostConfig) colorEncodeCaps(caps rendezvous.VideoEndpointCaps, output winmedia.OutputColorInfo) rendezvous.VideoEndpointCaps {
	if cfg.LocalEncodeCaps != nil || cfg.EncoderMode == "software" {
		return caps
	}
	if hw, err := winmedia.ProbeHardwareCapabilities(); err == nil {
		for _, a := range hw.Adapters {
			if a.LUID == output.AdapterLUID {
				h := a.Codecs[winmedia.CodecHEVC]
				caps.Codecs = maps.Clone(caps.Codecs)
				caps.Codecs[rendezvous.VideoCodecHEVC] = rendezvous.VideoCodecCaps{P010: h.EncodeHardware && h.EncodeFormats.P010, FrameProof: true}
				break
			}
		}
	}
	return caps
}

func (cfg *PairedVideoHostConfig) selectVideoForOutput(h rendezvous.VideoHello, caps rendezvous.VideoEndpointCaps, control bool, id string, output winmedia.OutputColorInfo) (selected, baseline *rendezvous.VideoReadyV2, events uint8) {
	caps = videoCapsForHello(caps, h)
	sdr := sdrVideoCaps(caps, output.HDRActive)
	selected = selectVideo(h.VideoV2, sdr, control, id)
	if selected == nil {
		return
	}
	color := h.VideoColorEvents == rendezvous.VideoColorEventsV1 && !h.HasMobileFields() &&
		cfg.Source == "desktop" && !cfg.managedHost() && coordinatorFor(cfg.Client) == nil
	if color && output.CanCaptureHDR10(output.AdapterLUID) && cfg.desktopState() == hostOrdinaryDesktop {
		modes := colorVideoModes(cfg.colorEncodeCaps(caps, output), output)
		if f, err := rendezvous.SelectVideoMode(*h.VideoV2, modes, control); err == nil && f.ColorSpace == rendezvous.ColorSpaceHDR10 {
			selected = &rendezvous.VideoReadyV2{SelectionID: id, Format: f, Digest: f.Digest()}
		}
	}
	if selected.Format.Codec == rendezvous.VideoCodecH264 {
		return
	}
	if f, err := rendezvous.SelectVideoBaseline(*h.VideoV2, colorVideoModes(caps, winmedia.OutputColorInfo{}), control); err == nil {
		baseline = &rendezvous.VideoReadyV2{SelectionID: id, Format: f, Digest: f.Digest()}
		if color && (selected.Format.ColorSpace == rendezvous.ColorSpaceHDR10 || selected.Format.Chroma == rendezvous.Chroma444) {
			events = rendezvous.VideoColorEventsV1
			baseline.SelectionID += "-sdr"
		}
	}
	return
}

func (cfg *PairedVideoControllerConfig) hdrOutput(pref *videoPreference) (winmedia.OutputColorInfo, bool) {
	if cfg.HDROutput == nil || cfg.RunSink == nil || cfg.OnNegotiatedFormat == nil || cfg.LocalDecodeCaps == nil {
		return winmedia.OutputColorInfo{}, false
	}
	pref.mu.Lock()
	enabled := (pref.hdr || cfg.BindMedia == nil && cfg.HDR) && pref.media>>16&255 != winmedia.EncoderModeSoftware
	pref.mu.Unlock()
	if !enabled {
		return winmedia.OutputColorInfo{}, false
	}
	out, err := cfg.HDROutput()
	return out, err == nil && out.CanCaptureHDR10(out.AdapterLUID)
}

func (cfg *PairedVideoControllerConfig) videoOffer(pref *videoPreference, caps rendezvous.VideoEndpointCaps, control, baseline bool) (rendezvous.VideoHelloV2, uint8, winmedia.OutputColorInfo) {
	sdr := sdrVideoCaps(caps, false)
	if baseline {
		return rendezvous.BuildControllerVideoOffer(sdr, rendezvous.VideoCodecH264, false, control), 0, winmedia.OutputColorInfo{}
	}
	offer := pref.videoOffer(sdr, cfg.VideoCodec, cfg.BindMedia == nil && cfg.Chroma444, control)
	// Managed signaling and the legacy resident router cannot carry the
	// signed color events. Never advertise a recovery path they cannot use.
	switch cfg.Client.(type) {
	case *viewerRoute, *workbenchSignalTransport:
		return offer, 0, winmedia.OutputColorInfo{}
	}
	if cfg.Signaling != nil || coordinatorFor(cfg.Client) != nil {
		return offer, 0, winmedia.OutputColorInfo{}
	}
	if out, ok := cfg.hdrOutput(pref); ok {
		intent := rendezvous.VideoIntent{PreferredCodec: offer.PreferredCodec, AllowHDR: true, ControlMode: control}
		if extra, err := rendezvous.BuildVideoOffer(colorVideoModes(caps, out), intent); err == nil && extra.Formats[0].ColorSpace == rendezvous.ColorSpaceHDR10 {
			// Preserve the existing SDR order, including 8-bit AV1.
			offer.Formats = append([]rendezvous.VideoFormat{extra.Formats[0]}, offer.Formats...)
			return offer, rendezvous.VideoColorEventsV1, out
		}
	}
	for _, f := range offer.Formats {
		if f.Chroma == rendezvous.Chroma444 {
			return offer, rendezvous.VideoColorEventsV1, winmedia.OutputColorInfo{}
		}
	}
	return offer, 0, winmedia.OutputColorInfo{}
}

func selectedVideoFormat(ready *rendezvous.VideoReadyV2) rendezvous.VideoFormat {
	if ready == nil {
		return rendezvous.BaselineH264VideoFormat()
	}
	return ready.Format
}

// The host may narrow limits or decline proof for a read-only viewer,
// but cannot invent a mode, remove a bound or claim unsupported proof.
func validateVideoReady(hello *rendezvous.VideoHelloV2, ready *rendezvous.VideoReadyV2, control bool) error {
	if ready == nil {
		return nil
	}
	if err := rendezvous.VerifyVideoSDPAgreement(ready, (*rendezvous.VideoSDPV2)(ready)); err != nil {
		return err
	}
	f := ready.Format
	if hello == nil || control && !f.FrameProof || !liveVideoFormat(f) {
		return errors.New("video: unsupported selection")
	}
	within := func(n, limit uint32) bool { return limit == 0 || n > 0 && n <= limit }
	for _, candidate := range hello.Formats {
		if !within(f.MaxWidth, candidate.MaxWidth) || !within(f.MaxHeight, candidate.MaxHeight) || !within(f.MaxFPS, candidate.MaxFPS) || !within(f.MaxAU, candidate.MaxAU) {
			continue
		}
		candidate.MaxWidth, candidate.MaxHeight, candidate.MaxFPS, candidate.MaxAU = f.MaxWidth, f.MaxHeight, f.MaxFPS, f.MaxAU
		candidate.FrameProof = candidate.FrameProof && f.FrameProof
		if candidate == f {
			return nil
		}
	}
	return errors.New("video: selection outside controller offer")
}

func liveVideoFormat(f rendezvous.VideoFormat) bool {
	if f.ColorSpace == rendezvous.ColorSpaceHDR10 {
		return rendezvous.ValidateLiveVideoFormat(f) == nil
	}
	// H.264 v2 always advertises High 5.2. The H.264-only legacy
	// exchange can also constrain the encoder to 5.1 through SDP.
	if f.BitDepth != 8 || f.ColorSpace != rendezvous.ColorSpaceSDR {
		return false
	}
	switch f.Codec {
	case rendezvous.VideoCodecAV1:
		return f.Profile == "main" && f.Chroma == rendezvous.Chroma420 && f.Framing == rendezvous.FramingOBUSize
	case rendezvous.VideoCodecH264:
		return f.Level == winmedia.MaxH264Level && f.Chroma == rendezvous.Chroma420
	case rendezvous.VideoCodecHEVC:
		return true
	}
	return false
}

// The workbench pins the original Hello payload for the entire session.
// A signed Hello at the next epoch with this attempt requests only its
// baseline entry. Ready must preserve every non-video grant.
const videoBaselineAttempt = 0x48323634 // "H264", distinct from ordinary retry counts

// A video-only SRTCP BYE retires the failed source without terminating the
// signed session. The viewer must still complete the pinned Hello/Ready retry.
const (
	av1EncoderFailed = "av1_encoder_failed"
	hdrRequires420   = "source_hdr_requires_420"
)

var errSourceFormat = errors.New("video: source exceeds negotiated format")

func selectVideo(hello *rendezvous.VideoHelloV2, caps rendezvous.VideoEndpointCaps, control bool, id string) *rendezvous.VideoReadyV2 {
	format, v2 := rendezvous.NegotiateVideoFormat(hello, caps, control)
	if !v2 {
		return nil
	}
	if !liveVideoFormat(format) || control && !format.FrameProof {
		format = rendezvous.BaselineH264VideoFormat()
	}
	return &rendezvous.VideoReadyV2{SelectionID: id, Format: format, Digest: format.Digest()}
}

// Attribute ordering and whitespace are immaterial. Reject duplicate
// parameters instead of letting the SDP parser choose a different value.
func matchesH264FMTP(value, pt string, legacy bool) bool {
	id, params, ok := strings.Cut(value, " ")
	if !ok || id != pt {
		return false
	}
	var profile, mode, asymmetry bool
	for _, part := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.ToLower(strings.TrimSpace(part)), "=")
		if !ok {
			return false
		}
		switch k {
		case "packetization-mode":
			if mode || v != "1" {
				return false
			}
			mode = true
		case "profile-level-id":
			if profile || (v != "640034" && !(legacy && v == "640033")) {
				return false
			}
			profile = true
		case "level-asymmetry-allowed":
			if asymmetry || v != "1" {
				return false
			}
			asymmetry = true
		default:
			return false
		}
	}
	return profile && mode && (legacy || asymmetry)
}

// Check the signed echo and the actual media description before Pion
// can associate a receiver or an input channel with this epoch.
func verifyVideoSDP(ready *rendezvous.VideoReadyV2, payload rendezvous.SDPPayload, direction string) error {
	if err := rendezvous.VerifyVideoSDPAgreement(ready, payload.VideoV2); err != nil {
		return err
	}
	params, err := videoRTPCodec(selectedVideoFormat(ready).Codec)
	if err != nil {
		return err
	}
	desc, err := (&webrtc.SessionDescription{SDP: payload.SDP}).Unmarshal()
	if err != nil {
		return err
	}
	invalid := errors.New("video: SDP does not match negotiated format")
	pt := fmt.Sprint(params.PayloadType)
	mapping := pt + " " + strings.TrimPrefix(params.MimeType, "video/") + "/90000"
	seen := false
	for _, m := range desc.MediaDescriptions {
		if m.MediaName.Media != "video" {
			continue
		}
		if seen || m.MediaName.Port.Value == 0 || len(m.MediaName.Formats) != 1 || m.MediaName.Formats[0] != pt {
			return invalid
		}
		seen = true
		var mapped, directed, nack, pli, fmtp bool
		for _, a := range m.Attributes {
			switch a.Key {
			case "recvonly", "sendonly", "inactive", "sendrecv":
				if directed || a.Key != direction {
					return invalid
				}
				directed = true
			case "rtpmap":
				if mapped || !strings.EqualFold(a.Value, mapping) {
					return invalid
				}
				mapped = true
			case "fmtp":
				if fmtp || params.SDPFmtpLine == "" {
					return invalid
				}
				if !matchesH264FMTP(a.Value, pt, ready == nil) {
					return invalid
				}
				fmtp = true
			case "rtcp-fb":
				nack = nack || a.Value == pt+" nack"
				pli = pli || a.Value == pt+" nack pli"
			}
		}
		if !mapped || !directed || !nack || !pli || fmtp != (params.SDPFmtpLine != "") {
			return invalid
		}
	}
	if !seen {
		return invalid
	}
	return nil
}

type activeVideoHostEpoch struct {
	peerVersion     rendezvous.AppVersion
	verified        atomic.Bool
	admissionDenied bool // setup writes before closing done
	peerID          string
	sessionID       string
	epoch           uint64
	pc              *webrtc.PeerConnection
	closePeer       func()
	cancel          context.CancelFunc
	audio           *epochAudioSender
	workers         sync.WaitGroup
	track           *videoTrack
	inputHost       *input.Host
	inputBound      *atomic.Bool
	videoPathCh     chan rendezvous.PathPayload
	inputPathCh     chan rendezvous.PathPayload
	encoderFailed   chan struct{}
	done            chan struct{}
	tearOnce        sync.Once
	onTearDown      func(reason string)
	hostInput       *pairedHostInput
	activeTrack     *atomic.Pointer[videoTrack]
}

func (e *activeVideoHostEpoch) releaseInput() {
	if e.inputBound != nil {
		e.inputBound.Store(false)
	}
	if e.hostInput != nil && e.inputHost != nil {
		e.hostInput.endEpoch(e.inputHost)
	}
}

func (e *activeVideoHostEpoch) TearDown(reason string) {
	e.tearOnce.Do(func() {
		if e.audio != nil {
			e.audio.revoke()
		}
		e.cancel()
		e.peerVersion = ""
		e.releaseInput()
		if e.activeTrack != nil && e.track != nil {
			e.activeTrack.CompareAndSwap(e.track, nil)
		}
		e.closePeer()
		if e.onTearDown != nil {
			e.onTearDown(reason)
		}
	})
}

// Only the setup owner calls finish, even when signaling fails before
// workers launch. Closing transport first interrupts blocking RTP/RTCP.
func (e *activeVideoHostEpoch) finish(reason string) {
	e.TearDown(reason)
	e.workers.Wait()
	close(e.done)
}

func (cur *activeVideoHostEpoch) clearActiveEpoch(reason string) {
	if cur != nil {
		cur.TearDown(reason)
		<-cur.done
		// Setup can publish after the eager clear in TearDown. Once joined
		// it cannot publish again, and a replacement must stay installed.
		if cur.activeTrack != nil && cur.track != nil {
			cur.activeTrack.CompareAndSwap(cur.track, nil)
		}
	}
}

func (b *sharingBackend) hostFeatures(h rendezvous.VideoHello, mode string) peerFeatures {
	if b == nil || mode == "" || h.ReadOnly {
		return peerFeatures{}
	}
	if h.HasMobileFields() {
		return peerFeatures{Files: mode == "desktop" && h.FileTransfer && h.FileTransferVersion == fileTransferVersionV2 &&
			b.fileTransferVersion(true) == fileTransferVersionV2}
	}
	return peerFeatures{Clipboard: h.Clipboard, Files: h.FileTransfer}
}

func (cfg *PairedVideoHostConfig) hostSharingEpoch(ctx context.Context, peer string, scope rendezvous.MobileScope,
	ready rendezvous.VideoReady, caps map[string]bool, desktop func() uint64,
) *sharingEpoch {
	clipOn := ready.Clipboard && caps["clipboard"]
	filesOn := ready.FileTransfer && caps[rendezvous.CapFileTransfer]
	filesV2 := filesOn && ready.FileTransferVersion == fileTransferVersionV2 && caps[rendezvous.CapFileTransferV2]
	if scope.OrdinaryOnly {
		clipOn = false
		filesOn = scope.FileTransfer && filesV2 && cfg.Sharing.fileTransferVersion(true) == fileTransferVersionV2
	}
	if cfg.Sharing == nil || !clipOn && !filesOn {
		return nil
	}
	dir := filepath.Dir(cfg.Store.path)
	s := newSharingEpoch(ctx, cfg.Sharing, preferencesFor(dir, peer), desktop, clipOn, filesOn, false)
	// newSharingEpoch refreshes the peer's preferences. Decline the optional
	// mobile stream in the Answer when file sharing is locally disabled.
	if scope.OrdinaryOnly && !s.prefs.current.Load().features.Files {
		s.stop()
		return nil
	}
	s.v2 = clipOn && ready.ClipboardVersion == clipboardwire.Version2 && caps["clipboard_v2"]
	s.lazyFiles = s.v2 && filesOn && ready.ClipboardLazyFiles
	s.filesV2 = filesV2
	s.hostDir = dir
	return s
}

func RunPairedVideoHost(parent context.Context, cfg PairedVideoHostConfig) error {
	managed := cfg.managedHost()
	if managed && (cfg.Store == nil || cfg.Store.managed == nil || cfg.Resident.managedHello == nil ||
		cfg.Resident.managedDrained == nil || cfg.Resident.managedAdmission == nil || cfg.Display == nil ||
		cfg.superScreen == nil || cfg.Sharing != nil || !cfg.DisableAudio || cfg.SendSAS != nil ||
		cfg.Source != "desktop" || cfg.ControlMode != "desktop" || cfg.Fixture != nil || !cfg.headlessDesktop) {
		return errManagedUnavailable
	}
	if !validControlMode(cfg.ControlMode) {
		return errControlMode
	}
	if cfg.Source == "desktop" && cfg.Fixture != nil && cfg.RunSource == nil {
		return errors.New("desktop input fixture requires a synthetic source")
	}
	if cfg.RunSource == nil {
		cfg.RunSource = winmedia.SourceWithControl
	} else if cfg.AllowLoopback && cfg.NewPeer != nil && wrapLoopbackSource != nil {
		cfg.RunSource = wrapLoopbackSource(cfg.RunSource)
	}
	if cfg.Source == "" {
		cfg.Source = "desktop"
	}
	if !isDisplaySource(cfg.Source) && cfg.Source != "pattern" {
		return errVideoSource
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SetupTimeout <= 0 {
		cfg.SetupTimeout = sessionTimeout
	}
	if cfg.PolicyPoll <= 0 {
		cfg.PolicyPoll = 250 * time.Millisecond
	}
	var logMu sync.Mutex
	logLine := func(s string) {
		if cfg.Out != nil {
			logMu.Lock()
			defer logMu.Unlock()
			fmt.Fprintln(cfg.Out, s)
		}
	}
	logf := func(format string, args ...any) {
		logLine(fmt.Sprintf(format, args...))
	}
	reject := func(reason string) {
		if cfg.OnRejected != nil {
			cfg.OnRejected(reason)
		}
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ctx, clipboardExitErr := trackClipboardAgentExits(ctx)

	if !managed && cfg.Policy == "" {
		cfg.Policy = defaultPolicy
	}
	if cfg.ExitOnPeerClose && cfg.ControlMode != "" {
		if err := cfg.controlPolicy(); err != nil {
			return err
		}
	}
	superScreen := cfg.superScreen
	if superScreen == nil && cfg.Store != nil && cfg.Store.superScreenJournalPath() != "" {
		superScreen = windisplay.NewSuperScreenManagerWithLog(cfg.Store.superScreenJournalPath(), logLine)
		defer superScreen.Close()
	}
	if !managed {
		_ = restoreHostSuperScreen(superScreen, logLine)
		if cfg.Display != nil {
			_ = restoreHostDisplay(cfg.Display, cfg.desktopState(), logLine)
		}
	}
	if cfg.ReconnectGrace <= 0 && (cfg.Source == "desktop" || cfg.Display != nil || cfg.Resident != nil) {
		cfg.ReconnectGrace = defaultReconnectGrace
	}
	var sessionInput *pairedHostInput
	var denyUntilEnabled bool
	loginPolicyAllowed := func() bool {
		return !managed && !denyUntilEnabled && cfg.localControlAllowed() && cfg.Policy.loginAllowed()
	}
	allowedMode := func() string {
		if denyUntilEnabled || !cfg.localControlAllowed() || cfg.controlPolicy() != nil {
			return ""
		}
		return cfg.ControlMode
	}
	var commands <-chan hostCommand
	maintenanceActive := func() bool {
		return cfg.Resident != nil && cfg.Resident.MaintenanceStatus().Active
	}
	var changes <-chan endpoint
	var policyChanged <-chan struct{}
	if d := cfg.Resident; d != nil {
		commands = d.commands
		changes = d.changes
		policyChanged = d.policyChanged
		d.watchControllers()
	}
	var activeTrack atomic.Pointer[videoTrack]
	reporter := appliedMediaReporter{changed: make(chan struct{}, 1)}
	autoCtrl := autoBitrateController{now: cfg.Now, logf: logf}
	var sourceKey sourceFormatKey
	encodeCaps := sync.OnceValue(cfg.encodeCaps)
	hostMode, _ := winmedia.ParseEncoderMode(cfg.EncoderMode)
	var target, fpsCap, encoderMode, audioBitrateBps atomic.Uint32
	var forceKey atomic.Bool
	forceKey.Store(true)

	// Keep capture and encoding alive across reconnect epochs.
	type sourceExit struct {
		gen int
		err error
	}
	var sourceMu sync.Mutex
	var sourceGen int
	var sourceRunning bool
	var sourceCancel context.CancelFunc
	var sourceDone chan struct{}
	sourceEnd := make(chan sourceExit, 2)

	stopSource := func() {
		sourceMu.Lock()
		if !sourceRunning {
			sourceMu.Unlock()
			return
		}
		sourceGen++ // invalidate exit notifications from the intentionally stopped source
		cancelFn := sourceCancel
		doneCh := sourceDone
		sourceRunning = false
		sourceCancel = nil
		sourceDone = nil
		sourceMu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		if doneCh != nil {
			<-doneCh
			if cfg.OnSourceStop != nil {
				cfg.OnSourceStop()
			}
		}
	}
	defer stopSource()

	ensureSourceStarted := func(hostIn *pairedHostInput, mode string, key sourceFormatKey) {
		format := key.format
		sourceMu.Lock()
		if sourceRunning || activeTrack.Load() == nil {
			sourceMu.Unlock()
			return
		}
		sourceGen++
		gen := sourceGen
		sCtx, sCancel := context.WithCancel(ctx)
		doneCh := make(chan struct{})
		sourceRunning = true
		reporter.current.Store(nil)
		sourceCancel = sCancel
		sourceDone = doneCh
		sourceMu.Unlock()

		if cfg.OnSourceStart != nil {
			cfg.OnSourceStart()
		}

		go func() {
			defer close(doneCh)
			var ctl winmedia.SourceControl
			if hostIn != nil {
				ctl = winmedia.SourceControl{
					Mode:              viewerMode(mode),
					Selected:          hostIn.selected,
					SelectedDesktop:   hostIn.selectedDesktop,
					AllowLoginDesktop: hostIn.loginInputAllowed,
					Suspended:         hostIn.suspend,
					InputActivity:     hostIn.inputActivity,
					NeedsSelection:    hostIn.needsSelection,
					Issue:             hostIn.issue,
					Revoke: func() error {
						err := hostIn.localRevoke()
						if d := cfg.Resident; d != nil {
							if err != nil {
								d.blockControl.Store(true)
							}
							d.notifyPolicy()
						}
						return err
					},
					Revoked: hostIn.isRevoked,
				}
				if hostIn.scope.OrdinaryOnly {
					ctl.AllowLoginDesktop = func() bool { return false }
					ctl.SelectedGeometry = hostIn.selectedGeometry
					ctl.ObserveSource = hostIn.observeSource
					ctl.Geometry = hostIn.frameGeometry
				}
				if cfg.Fixture != nil {
					// Pattern geometry is authoritative for the memory device only.
					ctl.Issue = func() (winmedia.FrameTag, bool) {
						if hostIn.needsSelection() {
							_ = hostIn.selected(*cfg.Fixture.testRect, input.CursorSeparate)
						}
						if hostIn.scope.OrdinaryOnly {
							hostIn.observeSource()
						}
						return hostIn.issue()
					}
				}
				if mode == "desktop" && !hostIn.scope.OrdinaryOnly {
					issue := ctl.Issue
					ctl.Issue = func() (winmedia.FrameTag, bool) {
						at := time.Now()
						tag, ok := issue()
						if ok && hostIn.gameFrames.tracking.Load() {
							hostIn.gameFrames.issued(tag, at)
						}
						return tag, ok
					}
				}
			}
			if d := cfg.Resident; d != nil {
				ctl.HostControlsAvailable = d.hostControlsAvailable
				ctl.HeadlessDesktop = cfg.headlessDesktop
			}
			// SourceWithControl binds AttachFrameTagForCodec to this codec
			// and the capture timestamp before handing the AU to the sender.
			ctl.VideoCodec, ctl.Chroma444, ctl.MaxH264Level = format.Codec, format.Chroma == rendezvous.Chroma444, key.level
			// Only the signed HDR selection enables P010. For SDR, winmedia
			// observes the real capture target and maps HDR to BT.709 NV12.
			if format.ColorSpace == rendezvous.ColorSpaceHDR10 {
				ctl.VideoFormat = format
			}
			var damage winmedia.CaptureDamageStats
			ctl.OnCaptureDamage = func(s winmedia.CaptureDamageStats) { damage = s }
			defer func() {
				if damage.Frames != 0 {
					logf("capture damage: frames=%d static=%d partial=%d full=%d overflow=%d", damage.Frames, damage.StaticFrames, damage.PartialFrames, damage.FullFrames, damage.OverflowFallbacks)
				}
			}()
			var invalidStatus atomic.Bool
			ctl.OnMediaStatus = func(s winmedia.ActiveMediaStatus) {
				oversized := format.MaxWidth != 0 && s.Width > int(format.MaxWidth) || format.MaxHeight != 0 && s.Height > int(format.MaxHeight)
				if oversized && hostIn != nil && hostIn.scope.Display && s.Width > 0 && s.Height > 0 && s.Width <= 3840 && s.Height <= 3840 {
					oversized = !media.FitsVideoDimensions(uint32(s.Width), uint32(s.Height), format.MaxWidth, format.MaxHeight)
				}
				if (s.Codec != "" && s.Codec != format.Codec) || (s.Chroma != "" && s.Chroma != format.Chroma) || oversized ||
					(format.MaxFPS != 0 && s.EffectiveFPS > int(format.MaxFPS)) {
					invalidStatus.Store(true)
					return
				}
				s.Codec, s.Chroma = format.Codec, format.Chroma
				if format.Codec != "h264" {
					s.H264Level = 0
				}
				autoCtrl.OnMediaStatus(nominalMediaStatus(s, fpsCap.Load(), format.MaxFPS))
				if tr := activeTrack.Load(); tr != nil {
					tr.setFPS(s.EffectiveFPS)
					tr.setTargetBitrate(autoCtrl.TargetBitrateBps())
				}
				reporter.update(s)
			}
			ctl.Bitrate = target.Load
			ctl.AutoBitrateCap = autoCtrl.EncoderCap
			ctl.AutoFPSCap = autoCtrl.AdaptiveFPSCap
			ctl.FPSCap, ctl.EncoderMode = &fpsCap, &encoderMode
			sender := asyncVideoSender{active: &activeTrack, forceKey: &forceKey, wake: make(chan struct{}, 1)}
			var pause videoPauseGate
			enqueue := func(sample winmedia.Sample) error {
				if invalidStatus.Load() || (format.MaxAU != 0 && len(sample.Data) > int(format.MaxAU)) {
					return errSourceFormat
				}
				if pause.drop(autoCtrl.Telemetry().State, format.Codec, sample.Data, &forceKey) {
					return nil
				}
				return sender.enqueue(sample)
			}
			senderDone := make(chan struct{})
			sendCtx, stopSender := context.WithCancel(sCtx)
			go func() {
				defer close(senderDone)
				write := func(track *videoTrack, sample winmedia.Sample) error {
					// Enqueue may silently drop a frame. Only a successful RTP
					// write can make its original capture time usable for a proof.
					var tag winmedia.FrameTag
					var tagged bool
					if hostIn != nil && hostIn.gameFrames.tracking.Load() {
						var err error
						_, tag, tagged, err = winmedia.ExtractFrameTagForCodec(format.Codec, sample.Data)
						tagged = tagged && err == nil
					}
					if managed && cfg.desktopState() != hostOrdinaryDesktop {
						cancel()
						return errRevoked
					}
					if err := track.write(sample); err != nil {
						return err
					}
					if tagged {
						hostIn.gameFrames.sent(tag)
					}
					return nil
				}
				sender.run(sendCtx, write, logLine)
			}()
			var err error
			if hostIn != nil && hostIn.display != nil && cfg.Source == "desktop" {
				// Keep one sender and RTP clock across native capture restarts.
				start := time.Now()
				err = hostIn.display.prepareCapture(sCtx)
				if err == nil {
					err = hostIn.runDesktopCapture(sCtx, func(capture context.Context) error {
						forceKey.Store(true)
						offset := uint32(time.Since(start).Microseconds() * 9 / 100)
						return cfg.RunSource(capture, cfg.Source, &forceKey, func(sample winmedia.Sample) error {
							sample.Stamp += offset
							return enqueue(sample)
						}, logLine, ctl)
					})
				}
			} else {
				err = cfg.RunSource(sCtx, cfg.Source, &forceKey, enqueue, logLine, ctl)
			}
			// The source can also exit on its own. Join the writer before
			// notifying the host or allowing another source to use the track.
			stopSender()
			<-senderDone
			select {
			case sourceEnd <- sourceExit{gen: gen, err: err}:
			case <-sCtx.Done():
			}
		}()
	}

	guard := mediaReplayGuard(cfg.Client)
	// Remember the last closure for each pairing so a lost BYE can be
	// repeated on a fresh, signed offer. Never reopen a terminal session.
	type closedSession struct {
		id, reason string
		pair       rendezvous.PeerRecord
		planned    *rendezvous.Envelope
	}
	remoteCommits := make(chan remoteHostCommit)
	closed := make(map[string]closedSession)
	// Only the host loop mutates the current epoch and session reservation.
	var activeEp *activeVideoHostEpoch
	var releaseSession func()
	releaseLease := func() {
		if releaseSession != nil {
			releaseSession()
			releaseSession = nil
			cfg.Resident.setInboundState("")
		}
	}
	var reservedPair rendezvous.PeerRecord
	var sessionPeerID, sessionID string
	var sessionEpoch uint64
	// HELLOs can interleave before the first offer reserves the host.
	type helloCapabilities struct {
		update      remoteUpdateCandidate
		hello       rendezvous.VideoHello
		audio       *sessionAudio
		peerVersion rendezvous.AppVersion
		session     string
		pair        rendezvous.PeerRecord
		ready       rendezvous.VideoReady
		baseline    *rendezvous.VideoReadyV2
		original    []byte
		output      winmedia.OutputColorInfo
		colorLost   bool
		resumeEpoch uint64
	}
	// Keep one pending Hello per paired peer. An authenticated peer can retry
	// with a new session ID without accumulating abandoned negotiations.
	hellos := make(map[string]helloCapabilities)

	clearActiveEpoch := func(reason string) {
		cur := activeEp
		activeEp = nil
		cur.clearActiveEpoch(reason)
	}
	defer clearActiveEpoch("host_exit")

	sendBye := func(peerID, sessID string, ep uint64, reason string) {
		if peerID == "" || sessID == "" {
			return
		}
		if bye, err := rendezvous.SignEnvelope(cfg.Identity, peerID, rendezvous.KindBye, sessID, ep+1, 0, rendezvous.ByePayload{Reason: reason}, cfg.Now()); err == nil {
			_ = cfg.Client.SendRelay(peerID, bye)
		}
	}
	sendStale := func(e rendezvous.Envelope, current uint64) {
		if stale, err := rendezvous.SignEnvelope(cfg.Identity, e.From, rendezvous.KindStale, e.SessionID, current, 0, rendezvous.StalePayload{CurrentEpoch: current}, cfg.Now()); err == nil {
			_ = cfg.Client.SendRelay(e.From, stale)
		}
	}

	var epochDone <-chan struct{}
	var shortGrace *time.Timer
	var shortGraceC <-chan time.Time
	var grace *time.Timer
	var graceC <-chan time.Time
	stopGrace := func() {
		if shortGrace != nil {
			shortGrace.Stop()
			shortGrace = nil
			shortGraceC = nil
		}
		if grace != nil {
			grace.Stop()
		}
		graceC = nil
	}
	defer stopGrace()
	startGrace := func() {
		cfg.Resident.setInboundState("reconnecting")
		if shortGraceC == nil && sessionInput != nil && sessionInput.display != nil && superScreen != nil && superScreen.Active() {
			shortGrace = time.NewTimer(superScreenDisconnectGrace)
			shortGraceC = shortGrace.C
		}
		if cfg.ReconnectGrace > 0 && graceC == nil {
			grace = time.NewTimer(cfg.ReconnectGrace)
			graceC = grace.C
		}
	}
	// The host loop owns the pinned selection and retires it once. A lost
	// notification is recovered by the next signed sync, never by sending
	// SDR samples on a track whose Ready still identifies PQ or 4:4:4.
	loseColor := func(reason string) {
		h := hellos[sessionPeerID]
		if h.colorLost || h.ready.VideoColorEvents == 0 || h.ready.VideoV2 == h.baseline {
			return
		}
		h.colorLost = true
		hellos[sessionPeerID] = h
		// Join setup before stopping capture. Setup may still be between
		// path verification and installing the source on the new track.
		clearActiveEpoch("format_rejected")
		epochDone = nil
		stopSource()
		r := h.ready.VideoV2
		lost := rendezvous.VideoFormatLostPayload{SelectionID: r.SelectionID, Digest: r.Digest, Reason: reason}
		if msg, err := rendezvous.SignEnvelope(cfg.Identity, sessionPeerID, rendezvous.KindVideoFormatLost, sessionID, sessionEpoch, 0, lost, cfg.Now()); err == nil {
			_ = cfg.Client.SendRelay(sessionPeerID, msg)
		}
		startGrace()
	}
	// Workbench routes without color signaling can still use the existing
	// authenticated video-only BYE and pinned, signed baseline handshake.
	// CompareAndSwap makes concurrent source/policy notifications one-shot.
	requestBaseline := func() bool {
		if activeEp == nil || activeEp.encoderFailed == nil || !activeTrack.CompareAndSwap(activeEp.track, nil) {
			return false
		}
		activeEp.releaseInput()
		close(activeEp.encoderFailed)
		stopSource()
		return true
	}
	verified := make(chan *activeVideoHostEpoch, 1)
	stopping := false
	// Sample and publish a coherent tuple: an idle host offers the mode for a
	// new session; a busy one reports its actual (possibly revoked) mode.
	syncStatus := func() bool {
		mode := allowedMode()
		desktop := hostDesktopUnknown
		d := cfg.Resident
		if d != nil {
			d.configuredControl.Store(!stopping && mode == "desktop")
		}
		if sessionInput != nil {
			if mode == "" {
				sessionInput.deny()
			}
			desktop = sessionInput.refreshAccess()
		} else if !stopping {
			desktop = cfg.desktopState()
		}
		if !stopping && !managed {
			if sessionInput != nil && sessionInput.display != nil {
				sessionInput.display.syncDesktop(sessionInput)
			} else if d == nil || d.MaintenanceStatus().State != "draining" {
				_ = restoreHostSuperScreen(superScreen, logLine)
				if cfg.Display != nil && desktop == hostOrdinaryDesktop {
					_ = restoreHostDisplay(cfg.Display, desktop, logLine)
				}
			}
		}
		desktopReady := desktop == hostOrdinaryDesktop ||
			((sessionInput == nil || !sessionInput.scope.OrdinaryOnly) && desktop == hostLoginScreen && loginPolicyAllowed() && cfg.ControlMode != "" && cfg.Source == "desktop")
		if d == nil {
			return desktopReady
		}
		if sessionPeerID != "" && (sessionInput == nil || !sessionInput.controlAvailable() || activeEp == nil || !activeEp.verified.Load() || !activeEp.inputBound.Load()) {
			mode = ""
		}
		d.report(desktop, sessionPeerID, mode, desktopReady, superScreen != nil && superScreen.Active(), reservedPair)
		return desktopReady
	}
	state := func(peer string) bool {
		ordinary := syncStatus()
		if cfg.OnSessionState != nil {
			cfg.OnSessionState(peer)
		}
		return ordinary
	}
	dropInput := func() {
		if sessionInput != nil {
			sessionInput.close()
			if cfg.Resident != nil {
				cfg.Resident.input.Store(nil)
			}
			sessionInput = nil
		}
	}
	reset := func(reason, bye string) {
		if d := cfg.Resident; d != nil && !d.startRecovery(reason == "update_maintenance") {
			return // the requested maintenance was aborted before teardown
		}
		var cleanup DisplayCleanupResult
		// A terminal source failure is already classified. Deliver it before
		// WebRTC teardown and potentially slow physical topology recovery.
		earlyBye := reason == "source_end" && (bye == byeSourceFailed || bye == byeDesktopUnavailable)
		if earlyBye {
			sendBye(sessionPeerID, sessionID, sessionEpoch, bye)
		}
		stopGrace()
		epochDone = nil
		clearActiveEpoch(reason)
		stopSource()
		if sessionInput != nil && sessionInput.display != nil {
			s := sessionInput.display
			s.mu.Lock()
			sessionInput.mu.Lock()
			desktop := sessionInput.observeLocked()
			if sessionInput.revoked || maintenanceActive() {
				s.keepOnCleanClose = false
			}
			sessionInput.display = nil
			sessionInput.mu.Unlock()
			cleanup = s.finish(reason, desktop)
			s.mu.Unlock()
		} else if managed {
			// The managed host never changes topology. Pending recovery is
			// evidence against admission and must not be consumed here.
			cleanup = verifyDisplayCleanup(superScreen, cfg.Display)
		} else if reason == "update_maintenance" {
			// An idle host may still have a recovery journal from an earlier
			// session. Retry both restorations and verify the readback.
			s := hostDisplaySession{superScreen: superScreen, manager: cfg.Display, log: logLine}
			cleanup = s.finish(reason, cfg.desktopState())
		}
		if bye == rendezvous.ByeReconnectTimeout {
			// Teardown can block on capture and display restoration. Recheck
			// the original grant afterwards, before allowing a fresh HELLO.
			rec, _, err := cfg.Store.inbound(sessionPeerID)
			if sessionInput != nil {
				sessionInput.refreshAccess()
			}
			if err != nil || !sameControllerPair(reservedPair, rec) ||
				(sessionInput != nil && (sessionInput.peerRemoved() || sessionInput.isRevoked())) {
				bye = rendezvous.ByeRevoked
			} else if ctx.Err() != nil {
				bye = rendezvous.ByeLocalClose
			}
		}
		dropInput()
		if sessionID != "" {
			guard.MarkTerminal(sessionPeerID, sessionID, sessionEpoch)
			delete(closed, sessionPeerID)
			if bye != "" {
				closed[sessionPeerID] = closedSession{id: sessionID, reason: bye, pair: reservedPair}
				if !earlyBye {
					sendBye(sessionPeerID, sessionID, sessionEpoch, bye)
				}
			}
		}
		delete(hellos, sessionPeerID)
		sessionPeerID, sessionID, sessionEpoch = "", "", 0
		reservedPair = rendezvous.PeerRecord{}
		state("")
		if managed {
			cfg.Resident.managedDrained(cleanup, clipboardExitErr())
		}
		releaseLease()
		// A normal disconnect may already have been restoring the display
		// when maintenance began. Do not lose its failure to an idle retry.
		if d := cfg.Resident; d != nil {
			id := d.finishRecovery()
			if id != "" && (reason == "update_maintenance" || cleanup.Pending || cleanup.Err() != nil) {
				d.completeMaintenance(cleanup, clipboardExitErr(), id)
			}
		}
	}
	defer func() {
		stopping = true
		reset("host_exit", rendezvous.ByeLocalClose)
	}()
	// A terminal refusal of our own reservation must release the media,
	// input and lease too. Never evict it for a competing peer or SID.
	refuse := func(e rendezvous.Envelope, reason string) {
		if sessionID != "" && sessionPeerID == e.From && sessionID == e.SessionID {
			sessionEpoch = max(sessionEpoch, e.Epoch)
			reset(reason, reason)
			return
		}
		sendBye(e.From, e.SessionID, e.Epoch, reason)
	}
	// Existing media can carry untagged video during a desktop transition.
	// Admission of a new transport still checks desktop and pairing policy.
	refresh := func(peer string) string {
		ordinary := syncStatus()
		if maintenanceActive() {
			return byeHostUnavailable
		}
		if sessionInput != nil && sessionInput.peerRemoved() {
			return rendezvous.ByeRevoked
		}
		// A topology change can pause capture on an otherwise ordinary
		// desktop. The existing reservation may reattach during that pause.
		if !ordinary && (sessionInput == nil || cfg.desktopState() != hostOrdinaryDesktop) {
			return byeDesktopUnavailable
		}
		// A reserved peer samples the adapter on each OFFER. Its signaling
		// can recover before the resident's network notification arrives.
		if sessionID == "" && cfg.Resident != nil && cfg.Resident.peerAddress(peer) == "" {
			return byeHostUnavailable
		}
		return ""
	}
	if cfg.Resident != nil {
		refresh("")
	}
	policyTick := time.NewTicker(cfg.PolicyPoll)
	defer policyTick.Stop()
	for {
		// Discard any input allocated by an offer whose setup failed before reservation.
		if sessionID == "" {
			dropInput()
			releaseLease()
		}
		if d := cfg.Resident; d != nil && d.MaintenanceStatus().State == "draining" {
			clear(hellos)
			reset("update_maintenance", rendezvous.ByeLocalClose)
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case request := <-remoteCommits:
			// A planned BYE can only be issued after a matching, durable
			// service commit. Freeze the signed destination before draining.
			g, d := request.grant, cfg.Resident
			if d == nil || g.sid != sessionID || g.peer != sessionPeerID || g.epoch != sessionEpoch ||
				sessionEpoch == ^uint64(0) || activeEp == nil || !activeEp.verified.Load() ||
				maintenanceActive() || !request.authorized() {
				g.service.Abort(request.id)
				continue
			}
			status, err := d.BeginMaintenance("update_maintenance", request.id)
			if err != nil || status.ID != request.id || status.State != "draining" {
				g.service.Abort(request.id)
				continue
			}
			original := reservedPair
			decision, stop := context.WithTimeout(ctx, remoteUpdateTerminalTimeout)
			clear(hellos)
			reset("update_maintenance", "")
			status = d.MaintenanceStatus()
			current, _, pairErr := cfg.Store.inbound(g.peer)
			err = errRemoteUpdateUnavailable
			if status.Active && status.ID == request.id && status.DisplayRestored && status.LeaseReleased &&
				status.State == "drained" && pairErr == nil && sameControllerPair(original, current) &&
				cfg.remoteDesktopReady(superScreen) && decision.Err() == nil {
				err = g.service.Commit(decision, request.id)
			}
			stop()
			if err != nil {
				// A lost ACK is not proof the service failed to commit.
				// Retain its exclusion until the supervisor recovers it.
				if !errors.Is(err, winupdate.ErrCommitUnknown) {
					g.service.Abort(request.id)
					d.AbortMaintenance(request.id)
				}
				sendBye(g.peer, g.sid, g.epoch, byeHostUnavailable)
				continue
			}
			payload := rendezvous.ByePayload{Reason: rendezvous.ByeHostUpdating, UpdateID: request.id, TargetVersion: g.candidate.TargetVersion, RetryAfterMS: 2000}
			if bye, err := rendezvous.SignEnvelope(cfg.Identity, g.peer, rendezvous.KindBye, g.sid, g.epoch+1, 0, payload, cfg.Now()); err == nil {
				closed[g.peer] = closedSession{id: g.sid, reason: payload.Reason, pair: original, planned: &bye}
				if cfg.Client.SendRelay(g.peer, bye) == nil && d.managedTerminal != nil {
					d.managedTerminal()
				}
			}
		case c := <-commands:
			var err error
			switch c.kind {
			case hostDisconnect:
				if c.peer == "" || c.peer == sessionPeerID {
					reset("local_disconnect", rendezvous.ByeLocalClose)
				}
			case hostReserveIdle:
				if sessionID != "" || maintenanceActive() {
					err = errors.New("host is busy")
				} else {
					c.reply <- nil
					return nil
				}
			case hostSetPolicy:
				if managed {
					err = errManagedUnavailable
					break
				}
				if !c.allow {
					denyUntilEnabled = true
					if sessionInput != nil {
						sessionInput.deny()
					}
				}
				err = cfg.Policy.set(!c.allow)
				if err == nil {
					denyUntilEnabled = false
					cfg.Resident.blockControl.Store(false)
				}
				refresh("")
			}
			c.reply <- err
		case <-policyChanged:
			if cfg.Resident.MaintenanceStatus().State != "draining" {
				refresh("")
			}
		case ep := <-changes:
			cfg.Resident.lanIP = statusIP(ep)
			pulse(cfg.Resident.networkChanged)
			refresh("")
		case ev := <-cfg.Client.Events():
			if d := cfg.Resident; d != nil {
				switch ev.Type {
				case rendezvous.EventSignalUp:
					d.watchControllers()
					refresh("")
					d.publish("")
				case rendezvous.EventPeerOnline:
					refresh("")
					d.publish(ev.Peer)
				}
			}
		case <-epochDone:
			epochDone = nil
			if activeEp != nil && activeEp.admissionDenied {
				reset("admission_denied", byeHostUnavailable)
			} else if activeEp != nil && !activeEp.verified.Load() {
				reset("setup_rejected", rendezvous.ByeReconnectTimeout)
			} else {
				startGrace()
			}
		case s := <-verified:
			if cfg.Resident != nil {
				refresh("")
			}
			if activeEp == s && epochDone != nil {
				cfg.Resident.setInboundState("connected")
				stopGrace()
			}
		case <-shortGraceC:
			shortGraceC = nil
			if sessionInput != nil && sessionInput.display != nil {
				s := sessionInput.display
				s.mu.Lock()
				attached := activeEp != nil && epochDone != nil && activeEp.verified.Load()
				if attached {
					select {
					case <-activeEp.done:
						attached = false
					default:
					}
				}
				if !attached {
					// A deferred virtual override must not run on the restored physical output.
					s.pending = nil
					_ = s.exitSuperScreenLocked("controller_lost")
				}
				s.mu.Unlock()
			}
		case <-graceC:
			if activeEp != nil && activeEp.verified.Load() {
				select {
				case <-activeEp.done:
				default:
					stopGrace()
					continue
				}
			}
			reset("reconnect_timeout", rendezvous.ByeReconnectTimeout)
		case se := <-sourceEnd:
			sourceMu.Lock()
			stale := se.gen != sourceGen
			sourceMu.Unlock()
			if stale {
				continue
			}
			reason := sourceByeReason(se.err)
			if reason == byeSourceFailed && !errors.Is(se.err, errRevoked) && !errors.Is(se.err, winmedia.ErrSelectionRequired) {
				h := hellos[sessionPeerID]
				f := selectedVideoFormat(h.ready.VideoV2)
				if h.ready.VideoColorEvents != 0 && h.ready.VideoV2 != h.baseline {
					why := cfg.colorLoss(f, h.output)
					if why == "" {
						why = "encoder_surface_lost"
					}
					loseColor(why)
					continue
				}
				av1Failed := f.Codec == rendezvous.VideoCodecAV1 && !errors.Is(se.err, winmedia.ErrCaptureLost) && !errors.Is(se.err, errSourceFormat)
				hdrChanged := f.Chroma == rendezvous.Chroma444 && activeEp != nil && activeEp.encoderFailed != nil && cfg.captureOutput().HDRActive
				if (av1Failed || hdrChanged) && requestBaseline() {
					logLine("video source format unavailable, requesting H.264 fallback")
					continue
				}
				if hdrChanged {
					// A disconnected track cannot send SRTCP. Retire capture
					// now and recheck the output on the next verified track.
					stopSource()
					continue
				}
			}
			if reason != rendezvous.ByeLocalClose {
				logf("video source terminated (%s)", reason)
			}
			reset("source_end", reason)
			if cfg.ExitOnPeerClose {
				if errors.Is(se.err, winmedia.ErrWindowClosed) {
					return nil
				}
				return se.err
			}
		case <-policyTick.C:
			refresh("")
			if sessionPeerID != "" {
				if rec, _, err := cfg.Store.inbound(sessionPeerID); err != nil || !sameControllerPair(reservedPair, rec) || (sessionInput != nil && sessionInput.peerRemoved()) {
					reset("local_revoked", rendezvous.ByeRevoked)
				} else if h := hellos[sessionPeerID]; h.ready.VideoColorEvents != 0 && !h.colorLost && h.ready.VideoV2 != h.baseline &&
					activeEp != nil && activeEp.verified.Load() {
					if why := cfg.colorLoss(h.ready.VideoV2.Format, h.output); why != "" {
						loseColor(why)
					}
				} else if activeEp != nil && activeEp.encoderFailed != nil && activeTrack.Load() == activeEp.track &&
					selectedVideoFormat(h.ready.VideoV2).Chroma == rendezvous.Chroma444 && cfg.captureOutput().HDRActive {
					requestBaseline()
				}
			}
		case msg := <-cfg.Client.Incoming():
			env := msg.Envelope
			rec, peerPub, err := cfg.Store.inbound(msg.From)
			if msg.From == sessionPeerID && sessionID != "" && (err != nil || !sameControllerPair(reservedPair, rec)) {
				// The local store independently revoked our existing lease.
				reset("local_revoked", rendezvous.ByeRevoked)
				continue
			}
			if err != nil && !rec.IsRevoked() && !rec.CanBeControlledBy() {
				reject("wrong_role")
				continue
			}
			if err != nil {
				reject("peer_not_allowed")
				continue // Silent drop: zero oracle for unknown/revoked devices.
			}
			if err := rendezvous.VerifyEnvelope(env, peerPub, msg.From, cfg.Identity.DeviceID, cfg.Now()); err != nil {
				reject("bad_envelope:" + err.Error())
				continue
			}

			if env.Kind == rendezvous.KindStatusReq {
				if cfg.Resident == nil && env.SessionID == statusSession && cfg.SampleEndpoint != nil && guard.CheckNonce(msg.From, statusSession, env.Nonce, cfg.Now()) == nil {
					if direct, ok := cfg.Client.(interface{ nextStatus(string) uint64 }); ok {
						// The standalone host has no daemon publishing periodic transitions.
						ep, err := profileSampler(cfg.Client, msg.From, cfg.SampleEndpoint, cfg.LocalIP)(ctx)
						now := cfg.Now()
						status := rendezvous.HostStatusPayload{UpdatedAt: now.Unix(), SessionState: cfg.desktopState(), Busy: sessionID != "", LANIP: statusIP(ep)}
						status.Ready = err == nil && status.LANIP != "" && !status.Busy && status.SessionState == hostOrdinaryDesktop
						if status.Ready && allowedMode() == "desktop" {
							status.ControlMode = "desktop"
						}
						reply, e := rendezvous.SignHostStatus(cfg.Identity, peerPub, statusSession, direct.nextStatus(msg.From), status, now)
						if e == nil {
							_ = cfg.Client.SendRelay(msg.From, reply)
						}
					}
				}
				if d := cfg.Resident; d != nil && env.SessionID == statusSession && d.guard.CheckNonce(msg.From, statusSession, env.Nonce, cfg.Now()) == nil {
					refresh("")
					d.publish(msg.From)
				}
				continue
			}
			if last := closed[msg.From]; last.planned != nil && env.SessionID == last.id &&
				(env.Kind == rendezvous.KindHello || env.Kind == rendezvous.KindOffer) && sameControllerPair(last.pair, rec) {
				if consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
					_ = cfg.Client.SendRelay(msg.From, *last.planned)
				}
				continue
			}
			if (env.Kind == rendezvous.KindHello && (!managed || sessionID != "") || env.Kind == rendezvous.KindOffer) &&
				(maintenanceActive() || cfg.Resident.admissionBlocked(filepath.Dir(cfg.Store.path), msg.From, env.SessionID)) {
				reject("update_maintenance")
				refuse(env, byeHostUnavailable)
				continue
			}
			if env.Kind == rendezvous.KindHello && sessionID != "" && (sessionPeerID != msg.From || sessionID != env.SessionID) {
				sendBye(msg.From, env.SessionID, env.Epoch, "busy")
				continue
			}
			switch env.Kind {
			case rendezvous.KindHello:
				if env.Attempt == rendezvous.VideoSyncAttempt {
					if sessionID == "" {
						if consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
							why := rendezvous.ByeReconnectTimeout
							if last := closed[msg.From]; last.id == env.SessionID && sameControllerPair(last.pair, rec) {
								why = last.reason
							}
							guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
							if hellos[msg.From].session == env.SessionID {
								delete(hellos, msg.From)
							}
							sendBye(msg.From, env.SessionID, env.Epoch, why)
						}
						continue
					}
					h := hellos[msg.From]
					binding := rendezvous.VideoColorBinding{HostPublic: cfg.Identity.Public, ControllerPublic: peerPub,
						SessionID: sessionID, Epoch: sessionEpoch, OriginalHello: h.original, Ready: h.ready.VideoReadyPayload, Guard: guard}
					if h.session != sessionID || h.ready.VideoV2 == h.baseline || !sameControllerPair(h.pair, rec) ||
						binding.VerifySync(env, cfg.Now()) != nil {
						reject("invalid_color_sync")
						continue
					}
					r := h.ready.VideoV2
					high := max(sessionEpoch, guard.CurrentEpoch(msg.From, sessionID))
					p := rendezvous.VideoResumePayload{RequestNonce: env.Nonce, HighWater: high, SelectionID: r.SelectionID, Digest: r.Digest, Action: rendezvous.VideoResumeKeep}
					if refresh(msg.From) != "" || high == ^uint64(0) || h.ready.ControlMode != "" && high >= uint64(^uint32(0)) {
						p.Action = rendezvous.VideoResumeClose
					} else if h.colorLost || cfg.colorLoss(r.Format, h.output) != "" {
						h.colorLost = true
						p.Action = rendezvous.VideoResumeBaseline
					}
					clearActiveEpoch("color_sync")
					epochDone = nil
					stopSource()
					startGrace()
					if p.Action != rendezvous.VideoResumeClose {
						h.resumeEpoch = max(env.Epoch, high+1)
					}
					hellos[msg.From] = h
					if reply, err := rendezvous.SignEnvelope(cfg.Identity, msg.From, rendezvous.KindVideoResume, sessionID, env.Epoch, env.Attempt, p, cfg.Now()); err == nil {
						_ = cfg.Client.SendRelay(msg.From, reply)
					}
					if p.Action == rendezvous.VideoResumeClose {
						reset("color_sync_closed", "")
					}
					continue
				}
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					reject("hello_replay")
					continue
				}
				if guard.IsTerminal(msg.From, env.SessionID) {
					reject("hello_terminal")
					continue
				}
				if sessionID != "" {
					// Only the current peer may withdraw audio. Ignore stale
					// retries and keep non-video fields frozen on the wire.
					h := hellos[msg.From]
					if h.session != sessionID || !sameControllerPair(h.pair, rec) {
						continue
					}
					narrowAudio := func(requested bool) {
						if !h.audio.narrow(&cfg, requested) && activeEp != nil && activeEp.audio != nil {
							activeEp.audio.revoke()
						}
					}
					if env.Attempt != videoBaselineAttempt && env.Epoch == sessionEpoch {
						var retry rendezvous.VideoHello
						if rendezvous.DecodeVideoLeg(env.Payload, &retry) == nil && retry.Video {
							narrowAudio(retry.Audio)
						}
					}
					expected := sessionEpoch + 1
					if h.ready.VideoColorEvents != 0 {
						expected = h.resumeEpoch
					}
					if env.Attempt == videoBaselineAttempt && expected > sessionEpoch && env.Epoch == expected &&
						env.Epoch > guard.CurrentEpoch(msg.From, sessionID) && h.baseline != nil && bytes.Equal(env.Payload, h.original) {
						if why := refresh(msg.From); why != "" {
							refuse(env, why)
							continue
						}
						h.ready.VideoV2 = h.baseline
						h.colorLost = false
						narrowAudio(h.ready.Audio)
						hellos[msg.From] = h
						reply, err := rendezvous.SignEnvelope(cfg.Identity, msg.From, rendezvous.KindReady, sessionID, env.Epoch, env.Attempt, h.ready, cfg.Now())
						if err == nil {
							_ = cfg.Client.SendRelay(msg.From, reply)
						}
					}
					continue
				}
				if env.Epoch > 1 && env.Attempt == videoBaselineAttempt {
					continue
				}
				var hp rendezvous.VideoHello
				if rendezvous.DecodeVideoLeg(env.Payload, &hp) != nil || !hp.Video || !validUpdateHello(hp) {
					reject("bad_hello")
					continue
				}
				// Signaling may return before the replacement worker has a
				// healthy receipt. Do not terminate the single replacement SID
				// or reveal whether a particular operation exists.
				if managed && hp.ResumeUpdateID != "" && (maintenanceActive() || cfg.Resident.managedResume == nil ||
					!cfg.Resident.managedResume(msg.From, hp.ResumeUpdateID, env.SessionID)) {
					reject("update_resume_unavailable")
					continue
				}
				if managed && (hp.HasMobileFields() || maintenanceActive() ||
					cfg.Resident.managedHello(ctx, msg.From, env.SessionID, hp.ReadOnly) != nil ||
					cfg.Resident.admissionBlocked("", msg.From, env.SessionID)) {
					reject("managed_admission_denied")
					sendBye(msg.From, env.SessionID, env.Epoch, byeHostUnavailable)
					continue
				}
				if why := refresh(msg.From); why != "" {
					sendBye(msg.From, env.SessionID, env.Epoch, why)
					continue
				}
				mode := allowedMode()
				previous := hellos[msg.From]
				scope := previous.audio
				if previous.session == env.SessionID {
					if !sameControllerPair(previous.pair, rec) {
						delete(hellos, msg.From)
						guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
						sendBye(msg.From, env.SessionID, env.Epoch, rendezvous.ByeRevoked)
						continue
					}
					if hp.HostUpdate != previous.hello.HostUpdate || hp.ResumeUpdateID != previous.hello.ResumeUpdateID || !sameMobileHello(hp, previous.hello) {
						reject("mobile_scope_changed")
						continue
					}
					// Validate the signed retry before narrowing can erase a
					// forbidden clipboard or unversioned transfer request.
					if hp.HasMobileFields() {
						if _, err := rendezvous.MobileReadyScope(hp, previous.ready); err != nil {
							reject("mobile_scope_changed")
							continue
						}
					}
					hp = agreedVideoCapabilities(hp, previous.ready)
					// Retries retain the original signed session metadata.
					hp.HostUpdate = previous.hello.HostUpdate
					hp.AppVersion = previous.peerVersion
				} else {
					if previous.session != "" {
						guard.MarkTerminal(msg.From, previous.session, guard.CurrentEpoch(msg.From, previous.session))
					}
					scope = &sessionAudio{}
				}
				audioOn := scope.narrow(&cfg, hp.Audio)
				if hp.ReadOnly {
					mode = ""
				}
				displayOn := !managed && hp.Display && mode == "desktop" && cfg.Source == "desktop" && cfg.Display != nil
				features := cfg.Sharing.hostFeatures(hp, mode)
				version := cfg.Sharing.clipboardVersion(features.Clipboard && hp.ClipboardVersion == clipboardwire.Version2)
				ready := rendezvous.VideoReady{AppVersion: localAppVersion(), VideoReadyPayload: rendezvous.VideoReadyPayload{Display: displayOn, ControlMode: mode, Audio: audioOn, Clipboard: features.Clipboard, ClipboardVersion: version, FileTransfer: features.Files, FileTransferVersion: cfg.Sharing.fileTransferVersion(features.Files && hp.FileTransferVersion == fileTransferVersionV2)},
					ClipboardLazyFiles: hp.ClipboardLazyFiles && version == clipboardwire.Version2 && features.Files,
				}
				var baseline *rendezvous.VideoReadyV2
				var output winmedia.OutputColorInfo
				original := env.Payload
				if previous.session == env.SessionID {
					// An earlier signed Ready may still be in flight. Retries must
					// preserve even a legacy selection.
					ready.VideoV2 = previous.ready.VideoV2
					ready.VideoColorEvents = previous.ready.VideoColorEvents
					output, original = previous.output, previous.original
					baseline = previous.baseline
				} else if hp.VideoV2 != nil {
					output = cfg.captureOutput()
					ready.VideoV2, baseline, ready.VideoColorEvents = cfg.selectVideoForOutput(hp, encodeCaps(), mode != "", env.SessionID, output)
				}
				if _, err := rendezvous.VideoColorEventsEnabled(hp.VideoHelloPayload, ready.VideoReadyPayload); err != nil ||
					ready.VideoColorEvents != 0 && !bytes.Equal(original, env.Payload) {
					reject("video_color_mismatch")
					continue
				}
				textEnabled := cfg.CertifyTextTarget != nil || (cfg.Fixture != nil && cfg.Fixture.mobileSetup != nil)
				if hp.HasMobileFields() && (cfg.Resident != nil && cfg.Resident.execution != nil || cfg.desktopState() != hostOrdinaryDesktop || mobileReady(hp, &ready, textEnabled) != nil) {
					reject("mobile_scope_unavailable")
					sendBye(msg.From, env.SessionID, env.Epoch, rendezvous.ByeModeMismatch)
					continue
				}
				var update remoteUpdateCandidate
				if previous.session == env.SessionID {
					update = previous.update
					ready.HostVersion, ready.HostUpdate = previous.ready.HostVersion, previous.ready.HostUpdate
					ready.RemoteUpdateVersion, ready.RemoteUpdateEligible, ready.RemoteUpdateSecurityCritical = previous.ready.RemoteUpdateVersion, previous.ready.RemoteUpdateEligible, previous.ready.RemoteUpdateSecurityCritical
				} else {
					update = cfg.advertiseRemoteUpdate(ctx, hp, &ready, superScreen)
				}
				hellos[msg.From] = helloCapabilities{update: update, hello: hp, audio: scope, peerVersion: hp.AppVersion, session: env.SessionID, pair: rec, ready: ready, baseline: baseline, original: original, output: output}
				if c := coordinatorFor(cfg.Client); c != nil && baseline != nil {
					if a := c.active(directKey{msg.From, env.SessionID}); a != nil && a.RouteGen == msg.RouteGen {
						a.Session.mu.Lock()
						a.Session.baselineReady = true
						a.Session.mu.Unlock()
					}
				}
				readyEnv, err := rendezvous.SignEnvelope(
					cfg.Identity, msg.From, rendezvous.KindReady, env.SessionID, env.Epoch, 0, ready, cfg.Now(),
				)
				if err == nil {
					_ = cfg.Client.SendRelay(msg.From, readyEnv)
				}

			case rendezvous.KindVideoPath:
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					reject("video_path_replay")
					continue
				}
				var pp rendezvous.PathPayload
				if json.Unmarshal(env.Payload, &pp) != nil {
					reject("bad_video_path")
					continue
				}

				cur := activeEp

				if cur != nil && cur.peerID == msg.From && cur.sessionID == env.SessionID && cur.epoch == env.Epoch {
					select {
					case cur.videoPathCh <- pp:
					default:
					}
				}

			case rendezvous.KindInputPath:
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					reject("input_path_replay")
					continue
				}
				var pp rendezvous.PathPayload
				if json.Unmarshal(env.Payload, &pp) != nil {
					reject("bad_input_path")
					continue
				}

				cur := activeEp

				if cur != nil && cur.peerID == msg.From && cur.sessionID == env.SessionID && cur.epoch == env.Epoch {
					select {
					case cur.inputPathCh <- pp:
					default:
					}
				}

			case rendezvous.KindBye:
				if err := consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()); err != nil {
					reject("bye_replay")
					continue
				}
				var bp rendezvous.ByePayload
				_ = json.Unmarshal(env.Payload, &bp)
				guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
				if closed[msg.From].id == env.SessionID {
					delete(closed, msg.From)
				}
				if hellos[msg.From].session == env.SessionID {
					delete(hellos, msg.From)
				}

				match := sessionPeerID == msg.From && sessionID == env.SessionID

				if match {
					reset("peer_bye_"+bp.Reason, "")
					logLine("host video session closed by peer")
					if cfg.ExitOnPeerClose {
						if bp.Reason == byeRenderError {
							return errors.New("session ended: peer viewer render error")
						}
						return nil
					}
				}

			case rendezvous.KindOffer:
				// Reject retired selections before advancing the high-water
				// mark. A delayed PQ Offer must not consume the SDR epoch.
				hello := hellos[msg.From]
				var payload rendezvous.SDPPayload
				color := hello.session == env.SessionID && hello.ready.VideoColorEvents != 0
				if color && (hello.colorLost || hello.resumeEpoch != 0 && env.Epoch < hello.resumeEpoch ||
					rendezvous.DecodeVideoLeg(env.Payload, &payload) != nil || verifyVideoSDP(hello.ready.VideoV2, payload, "recvonly") != nil) {
					reject("retired_color_selection")
					continue
				}
				curEpoch, err := guard.AcceptOffer(msg.From, env.SessionID, env.Epoch, env.Nonce, cfg.Now())
				if err != nil {
					if last := closed[msg.From]; errors.Is(err, rendezvous.ErrSessionClosed) &&
						last.id == env.SessionID && sameControllerPair(last.pair, rec) &&
						consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
						sendBye(msg.From, env.SessionID, env.Epoch, last.reason)
					}
					if errors.Is(err, rendezvous.ErrStaleEpoch) {
						sendStale(env, curEpoch)
					}
					reject("offer_" + err.Error())
					continue
				}
				// Offers are independently authenticated; a previous Ready is not a lease.
				if why := refresh(msg.From); why != "" {
					refuse(env, why)
					continue
				}
				if !color && rendezvous.DecodeVideoLeg(env.Payload, &payload) != nil || payload.SDP == "" {
					reject("empty_sdp")
					continue
				}
				readOnly := payload.ControlMode == "" || (hello.session == env.SessionID && hello.ready.ControlMode == "")
				if readOnly && strings.Contains("\n"+payload.SDP, "\nm=application ") {
					reject("readonly_refused_sctp")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				if sessionID != "" && (sessionPeerID != msg.From || sessionID != env.SessionID) {
					sendBye(msg.From, env.SessionID, env.Epoch, "busy")
					continue
				}
				if !validControlMode(payload.ControlMode) {
					reject("mode_mismatch")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				if hello.session != env.SessionID {
					// A restarted host still knows the pairing but has no record
					// of the viewer's consent. Retire this SID just as on grace
					// expiry, including replay of a lost BYE on the next OFFER.
					guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
					closed[msg.From] = closedSession{id: env.SessionID, reason: rendezvous.ByeReconnectTimeout, pair: rec}
					refuse(env, rendezvous.ByeReconnectTimeout)
					continue
				}
				if !sameControllerPair(hello.pair, rec) {
					delete(hellos, msg.From)
					guard.MarkTerminal(msg.From, env.SessionID, env.Epoch)
					refuse(env, rendezvous.ByeRevoked)
					continue
				}
				// Preserve the agreed SDP shape across reconnects. Revoked
				// input stays denied by the existing sessionInput.
				mode := hello.ready.ControlMode
				if mode != "" && env.Epoch > uint64(^uint32(0)) {
					reject("input_epoch_exhausted")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				if payload.ControlMode != mode || sessionID == "" && mode != "" && allowedMode() != mode {
					reject("mode_mismatch")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				mobileScope, scopeErr := mobileAnswer(hello.hello, hello.ready, payload)
				if mobileScope.Display && (cfg.Display == nil || superScreen == nil || !superScreen.Available()) {
					// Display is optional. Never fall back to changing a physical
					// output when the virtual driver is absent.
					mobileScope.Display = false
				}
				if scopeErr != nil || sessionInput != nil && sessionInput.scope != mobileScope || mobileScope.OrdinaryOnly && (cfg.desktopState() != hostOrdinaryDesktop || cfg.Resident != nil && cfg.Resident.execution != nil) {
					reject("invalid_mobile_scope")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				// The signed Ready already intersects the two lazy capabilities.
				// A missing channel must not silently select eager file staging.
				if !validLazyChannels(hello.ready, payload.Caps) {
					reject("clipboard_mode_mismatch")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				format := selectedVideoFormat(hello.ready.VideoV2)
				if (mode != "" && !format.FrameProof) || !color && verifyVideoSDP(hello.ready.VideoV2, payload, "recvonly") != nil {
					reject("video_format_mismatch")
					refuse(env, rendezvous.ByeModeMismatch)
					continue
				}
				localEP, err := mediaEndpoint(ctx, cfg.Client, rec, env.SessionID, env.Epoch, msg.RouteGen, true, cfg.SampleEndpoint, cfg.LocalIP, cfg.AllowLoopback)
				if err != nil || (!localEP.IP.Is4() && localEP.candidates == nil) || !localEP.IP.IsValid() || localEP.IP.IsUnspecified() {
					reject("local_adapter")
					if sessionID != "" {
						// AcceptOffer consumed this epoch. Release held input and
						// bound retries by the original grace deadline.
						clearActiveEpoch("epoch_preempt")
						epochDone = nil
						sessionEpoch = env.Epoch
						startGrace()
						sendStale(env, env.Epoch)
					}
					continue
				}
				peerIP, err := localEP.verifiedPeer(payload.SDP, cfg.AllowLoopback)
				if err != nil {
					reject("bad_candidate:" + err.Error())
					continue
				}

				dir := filepath.Dir(cfg.Store.path)
				if err = cfg.Resident.reserveInbound(dir, &releaseSession); err != nil {
					reject("session_lease_unavailable")
					refuse(env, byeHostUnavailable)
					continue
				}
				// Fail-closed: tear down previous epoch & release all held input BEFORE starting new epoch.
				clearActiveEpoch("epoch_preempt")
				epochDone = nil
				if sessionID != "" {
					startGrace()
				}
				// No uncommitted offer may strand a machine admission.
				abortOffer := func() {
					if sessionID != "" {
						reset("offer_rejected", rendezvous.ByeReconnectTimeout)
					} else {
						dropInput()
						releaseLease()
					}
				}
				if mode != "" && sessionInput == nil {
					sessionInput, err = cfg.createHostInput(mode, logLine)
					if err != nil {
						reject("control_unavailable")
						abortOffer()
						continue
					}
					sessionInput.sendSAS, sessionInput.now = cfg.SendSAS, cfg.Now
					sessionInput.scope = mobileScope
					sessionInput.configureAccess(cfg, rec)
					if hello.hello.ResumeUpdateID == "" && hello.ready.Display && mode == "desktop" && (!mobileScope.OrdinaryOnly || mobileScope.Display) {
						h := sessionInput
						h.display = &hostDisplaySession{
							startup: make(chan struct{}), startupOpened: make(chan struct{}),
							host: h, manager: cfg.Display, journal: cfg.Store.displayJournal(), log: logLine, superScreen: superScreen,
							onBeforeTopologyChange: h.invalidateCaptureLocked,
						}
					}
					if d := cfg.Resident; d != nil {
						d.input.Store(sessionInput)
						if d.blockControl.Load() {
							sessionInput.deny()
						}
					}
					if cfg.OnHostInput != nil {
						cfg.OnHostInput(sessionInput)
					}
				}
				hostIn := sessionInput
				if mode == "" {
					hostIn = nil
				}

				if !managed {
					localEP.bindICEStore(filepath.Dir(cfg.Store.path))
				}
				pc, closePeer, err := newVideoPeerForCodec(cfg.NewPeer, localEP, format.Codec)
				if err != nil {
					reject("peer_init:" + err.Error())
					abortOffer()
					continue
				}
				track, err := newVideoTrackForCodec(format.Codec)
				if err != nil {
					closePeer()
					reject("track_init:" + err.Error())
					abortOffer()
					continue
				}
				tr, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
				if err != nil {
					closePeer()
					reject("transceiver_init:" + err.Error())
					abortOffer()
					continue
				}
				tx := tr.Sender()
				var aTrack *audioTrack
				var audioTx *webrtc.RTPSender
				if spec, ok := hostAudioOffer(payload.SDP); ok && hello.ready.Audio && payload.Caps["audio"] && hello.audio.narrow(&cfg, true) {
					t, err := newAudioTrack()
					if err == nil {
						t.expectBinding(env.Epoch, spec)
						var at *webrtc.RTPTransceiver
						at, err = pc.AddTransceiverFromTrack(t, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
						if err == nil {
							aTrack = t
							audioTx = at.Sender()
						}
					}
					if err != nil {
						logLine("audio: sender unavailable")
					}
				}

				epCtx, epCancel := bindMediaContext(ctx, localEP)
				var audioSender *epochAudioSender
				if aTrack != nil {
					audioSender = newPendingAudioSender(epCtx)
					aTrack.onBindingLoss(audioSender.revoke)
				}
				var inputBound atomic.Bool
				var epochIH *input.Host
				var game atomic.Pointer[hostGame]
				bound := func() bool { return epCtx.Err() == nil && inputBound.Load() && mediaAuthorized(localEP) }
				var generation *mobileGeneration
				inputOpenCh := make(chan *webrtc.DataChannel, 1)
				epFail := make(chan error, 1)
				failEp := func(e error) {
					if audioSender != nil {
						audioSender.revoke()
					}
					select {
					case epFail <- e:
					default:
					}
				}
				var pathVerified atomic.Bool
				connected := make(chan struct{})
				var connOnce sync.Once
				pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
					switch st {
					case webrtc.PeerConnectionStateConnected:
						connOnce.Do(func() { close(connected) })
					case webrtc.PeerConnectionStateClosed:
						if audioSender != nil {
							audioSender.revoke()
						}
					case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected:
						if hostIn != nil && epochIH != nil {
							hostIn.endEpoch(epochIH)
						}
						failEp(connectionFailure(st, pc.ICEConnectionState(), pathVerified.Load()))
					}
				})

				var display *displayChannel
				if hostIn != nil && hostIn.display != nil && hello.ready.Display && payload.Caps[rendezvous.CapDisplay] && (!mobileScope.OrdinaryOnly || mobileScope.Display) {
					display = newDisplayChannel()
				}
				var share *sharingEpoch
				if hostIn != nil {
					share = cfg.hostSharingEpoch(epCtx, msg.From, mobileScope, hello.ready, payload.Caps, func() uint64 {
						if !inputBound.Load() || !mediaAuthorized(localEP) {
							return 0
						}
						return hostIn.sharingRevision(cfg.Sharing.interactiveStation)
					})
				}
				if share != nil {
					share.localGeometry = func() dropGeometry {
						hostIn.mu.Lock()
						defer hostIn.mu.Unlock()
						if !hostIn.hasRect || hostIn.authorizedDesktop() != hostaccess.UserDesktop {
							return dropGeometry{}
						}
						if cfg.Fixture != nil {
							return dropGeometry{hostIn.rect, hostIn.rect.Width, hostIn.rect.Height}
						}
						w, h := winmedia.PrimaryPixels()
						return dropGeometry{hostIn.rect, w, h}
					}
					baseClose := closePeer
					closePeer = sync.OnceFunc(func() { share.closeWithPeer(baseClose) })
				}
				var updateWire chan *remoteUpdateWire
				if hostIn != nil && mode == "desktop" && !mobileScope.OrdinaryOnly && hello.hello.HostUpdate == 1 && !hello.hello.ReadOnly &&
					hello.ready.HostUpdate == 1 && hello.ready.RemoteUpdateEligible && payload.Caps[rendezvous.CapHostUpdate] {
					updateWire = make(chan *remoteUpdateWire, 1)
				}
				if hostIn != nil {
					epochIH = input.NewHostAt(hostIn.dev, nil, env.Epoch<<32)
					var claimed, updateClaimed atomic.Bool
					pc.OnDataChannel(func(d *webrtc.DataChannel) {
						if d.Label() == updateChannelLabel {
							if updateWire == nil || d.Transport() == nil || d.Transport() != pc.SCTP() || d.Negotiated() || !d.Ordered() ||
								d.Protocol() != "" || d.MaxRetransmits() != nil || d.MaxPacketLifeTime() != nil || !updateClaimed.CompareAndSwap(false, true) {
								_ = d.Close()
								return
							}
							updateWire <- bindRemoteUpdate(epCtx, env.SessionID, env.Epoch, d, func() bool {
								return pathVerified.Load() && inputBound.Load() && mediaAuthorized(localEP)
							})
							return
						}
						if d.Label() != inputwire.Label {
							if display != nil && d.Transport() == pc.SCTP() &&
								(!mobileScope.OrdinaryOnly || d.Protocol() == "" && !d.Negotiated()) && display.bind(epCtx, d) {
								return
							}
							// Desktop sharing also accepts legacy file drops. A
							// mobile grant authorizes only the v2 manager channel.
							if share == nil || d.Transport() != pc.SCTP() ||
								mobileScope.OrdinaryOnly && (d.Label() != transfer.ChannelLabelV2 || d.Protocol() != "" || d.Negotiated()) ||
								!share.bind(d) {
								_ = d.Close()
							}
							return
						}
						if !orderedInput(d) || !claimed.CompareAndSwap(false, true) {
							_ = d.Close()
							return
						}
						d.OnMessage(func(m webrtc.DataChannelMessage) {
							verified := bound()
							var err error
							if g := game.Load(); g != nil {
								err = g.dispatch(verified, m)
							} else {
								err = hostIn.dispatch(epochIH, verified, m)
							}
							if err != nil && mobileScope.OrdinaryOnly {
								inputBound.Store(false)
								failEp(err)
							}
							if len(m.Data) > 0 {
								if !mobileScope.OrdinaryOnly && m.Data[0] == inputwire.MsgSAS {
									logLine(sasDispatchResult(err))
								}
								if hostIn.observed != nil {
									hostIn.observed(m.Data[0], err)
								}
							}
						})
						d.OnClose(func() {
							inputBound.Store(false)
							hostIn.endEpoch(epochIH)
							if epCtx.Err() == nil {
								failEp(errInputChannelClosed)
							}
						})
						d.OnOpen(func() {
							select {
							case inputOpenCh <- d:
							default:
							}
						})
					})
				}

				cancelOffer := func() {
					if hostIn != nil && epochIH != nil {
						hostIn.endEpoch(epochIH)
					}
					epCancel()
					closePeer()
					abortOffer()
				}
				if err := pc.SetRemoteDescription(hostRemoteOffer(payload.SDP, aTrack != nil)); err != nil {
					cancelOffer()
					reject("set_remote:" + err.Error())
					continue
				}
				ans, err := pc.CreateAnswer(nil)
				if err != nil {
					cancelOffer()
					continue
				}
				gatherDone := webrtc.GatheringCompletePromise(pc)
				if err := pc.SetLocalDescription(ans); err != nil {
					cancelOffer()
					continue
				}
				epSess := &activeVideoHostEpoch{
					peerVersion: hello.peerVersion,
					peerID:      msg.From,
					sessionID:   env.SessionID,
					epoch:       env.Epoch,
					pc:          pc,
					closePeer:   closePeer,
					cancel:      epCancel,
					audio:       audioSender,
					track:       track,
					inputHost:   epochIH,
					inputBound:  &inputBound,
					videoPathCh: make(chan rendezvous.PathPayload, 1),
					inputPathCh: make(chan rendezvous.PathPayload, 1),
					done:        make(chan struct{}),
					onTearDown:  cfg.OnTearDown,
					hostInput:   hostIn,
					activeTrack: &activeTrack,
				}

				legacy444 := format.Chroma == rendezvous.Chroma444 && !color && cfg.Source == "desktop" && !managed && !hello.hello.HasMobileFields()
				if (format.Codec == rendezvous.VideoCodecAV1 || legacy444) && hello.baseline != nil {
					epSess.encoderFailed = make(chan struct{})
				}
				activeEp = epSess
				epochDone = epSess.done
				if sessionID == "" {
					reservedPair = rec
					delete(closed, msg.From)
				}
				sessionPeerID = msg.From
				sessionID = env.SessionID
				sessionEpoch = env.Epoch
				if hello.resumeEpoch != 0 {
					hello.resumeEpoch = 0
					hellos[msg.From] = hello
				}

				state(msg.From)

				go func(s *activeVideoHostEpoch, lEP endpoint, pIP netip.Addr, sender *webrtc.RTPSender) {
					defer s.finish("epoch_exit")
					epochWorkers := &s.workers
					setupCtx, stopSetup := context.WithTimeout(epCtx, cfg.SetupTimeout)
					defer stopSetup()

					// The host loop owns the reservation and remains free to
					// process BYE, maintenance and revocation throughout Gather.
					select {
					case <-setupCtx.Done():
						return
					case <-epFail:
						return
					case <-gatherDone:
					}
					full := pc.LocalDescription()
					current, _, checkErr := cfg.Store.inbound(s.peerID)
					if checkErr != nil || !sameControllerPair(rec, current) || maintenanceActive() || cfg.Resident.admissionBlocked(dir, s.peerID, s.sessionID) {
						s.admissionDenied = true
						return
					}
					if full == nil || lEP.checkLocal(full.SDP) != nil || setupCtx.Err() != nil {
						return
					}
					if aTrack != nil {
						aTrack.confirmBindingSDP(pc.RemoteDescription(), full)
					}
					ansCaps := mobileScope.Caps()
					if mobileScope.OrdinaryOnly && display == nil {
						delete(ansCaps, rendezvous.CapDisplay)
					}
					if mobileScope.OrdinaryOnly && aTrack == nil {
						delete(ansCaps, rendezvous.CapAudio)
					}
					if mobileScope.OrdinaryOnly && share == nil {
						delete(ansCaps, rendezvous.CapFileTransfer)
						delete(ansCaps, rendezvous.CapFileTransferV2)
					}
					ansEnv, err := rendezvous.SignEnvelope(cfg.Identity, s.peerID, rendezvous.KindAnswer, s.sessionID, s.epoch, env.Attempt,
						rendezvous.SDPPayload{SDP: full.SDP, ControlMode: mode, Caps: ansCaps, VideoV2: (*rendezvous.VideoSDPV2)(hello.ready.VideoV2)}, cfg.Now())
					if err != nil || cfg.Client.SendRelay(s.peerID, ansEnv) != nil {
						return
					}

					select {
					case <-setupCtx.Done():
						return
					case <-epFail:
						return
					case <-connected:
					}

					obs, err := observeTransport(sender.Transport(), lEP, pIP)
					if err != nil {
						return
					}
					ownPath := obs.video()

					var otherPP rendezvous.PathPayload
					select {
					case <-setupCtx.Done():
						return
					case <-epFail:
						return
					case otherPP = <-s.videoPathCh:
					}
					if !verifyPathPayload(lEP, ownPath, otherPP) || !ownPath.pinPair(sender.Transport(), failEp, lEP.authGate()) {
						reject("video_path_mismatch")
						return
					}
					if s.audio != nil && !ownPath.wan {
						// WAN pinPair already revokes via failEp. On a local
						// transport a new nomination invalidates just audio.
						sender.Transport().ICETransport().OnSelectedCandidatePairChange(func(*webrtc.ICECandidatePair) { s.audio.revoke() })
						if current, err := observeTransport(sender.Transport(), lEP, pIP); err != nil || current.video() != ownPath {
							s.audio.revoke()
						}
					}
					vpEnv, err := rendezvous.SignEnvelope(cfg.Identity, s.peerID, rendezvous.KindVideoPath, s.sessionID, s.epoch, 0, makePathPayload(ownPath), cfg.Now())
					if err != nil || cfg.Client.SendRelay(s.peerID, vpEnv) != nil {
						return
					}

					var verifiedSCTP *webrtc.SCTPTransport
					if hostIn != nil {
						var d *webrtc.DataChannel
						select {
						case <-setupCtx.Done():
							return
						case <-epFail:
							return
						case d = <-inputOpenCh:
						}
						if !orderedInput(d) || d.Transport() == nil {
							reject("input_bad_channel")
							return
						}
						ioObs, err := observeTransport(d.Transport().Transport(), lEP, pIP)
						if err != nil || ioObs.video() != ownPath || d.Transport() != pc.SCTP() || d.Transport().Transport() != sender.Transport() {
							reject("input_path_mismatch")
							return
						}
						var otherIP rendezvous.PathPayload
						select {
						case <-setupCtx.Done():
							return
						case <-epFail:
							return
						case otherIP = <-s.inputPathCh:
						}
						if otherIP != otherPP || d.ReadyState() != webrtc.DataChannelStateOpen {
							reject("input_peer_path_mismatch")
							return
						}
						verifiedSCTP = d.Transport()
						if !activateMedia(lEP) {
							return
						}
						if mobileScope.OrdinaryOnly {
							generation = hostIn.newMobileGeneration(epCtx, cfg, s.epoch, d.Send, bound)
							if generation == nil {
								reject("mobile_quarantined")
								return
							}
							defer generation.revoke()
						}
						hostIn.activateWithMobile(s.inputHost, generation)
						if !mediaAuthorized(lEP) {
							return
						}
						if mode == "desktop" {
							g := hostIn.bindGame(s.epoch, s.inputHost, &hostIn.gameFrames, d, bound)
							if g != nil && cfg.Fixture != nil && cfg.gameFixture != nil {
								cfg.gameFixture(g)
							}
							game.Store(g)
						}
						s.inputBound.Store(true)
						if g := game.Load(); g != nil {
							epochWorkers.Go(func() { g.run(epCtx, bound) })
						}
						ipEnv, err := rendezvous.SignEnvelope(cfg.Identity, s.peerID, rendezvous.KindInputPath, s.sessionID, s.epoch, 0, makePathPayload(ownPath), cfg.Now())
						if err != nil || cfg.Client.SendRelay(s.peerID, ipEnv) != nil {
							s.inputBound.Store(false)
							return
						}
						epochWorkers.Add(1)
						go func() {
							defer epochWorkers.Done()
							publishCursors(epCtx, s.inputHost, d, s.inputBound.Load, mode, cfg.Fixture, failEp)
						}()
					}

					if hostIn == nil && !activateMedia(lEP) || !mediaAuthorized(lEP) {
						return
					}
					stopSetup()
					pathVerified.Store(true)
					s.verified.Store(true)
					if updateWire != nil {
						epochWorkers.Go(func() {
							select {
							case <-epCtx.Done():
								return
							case w := <-updateWire:
								if w.dc.Transport() != verifiedSCTP {
									w.close()
									return
								}
								g := remoteHostGrant{
									service: cfg.RemoteUpdate, candidate: hello.update, peer: s.peerID, sid: s.sessionID, epoch: s.epoch,
									evidence: func() (hostaccess.Evidence, remotePresentation, bool) { return hostIn.updateEvidence(s.inputHost) },
									ready: func() bool {
										return epCtx.Err() == nil && s.inputBound.Load() && s.verified.Load() && mediaAuthorized(lEP) &&
											!maintenanceActive() && cfg.remoteDesktopReady(superScreen) && remoteSharingIdle(share)
									},
									refresh: func() { forceKey.Store(true) },
								}
								g.serve(w, remoteCommits)
							}
						})
					}
					if display != nil {
						ds := hostIn.display
						epochWorkers.Add(1)
						go func() {
							defer epochWorkers.Done()
							display.run(epCtx, verifiedSCTP, lEP, pIP, ownPath,
								func(dc *webrtc.DataChannel) { ds.opened(hostIn, s.inputHost, s.inputBound, dc) },
								func(dc *webrtc.DataChannel, msg displayWireMessage) { ds.handle(hostIn, dc, msg) })
						}()
					}
					if share != nil && mediaAuthorized(lEP) {
						share.activate()
					}
					// Install active track BEFORE requesting IDR so the next frame is a keyframe on the new track.
					var videoSSRC uint32
					encodings := sender.GetParameters().Encodings
					if len(encodings) > 0 {
						videoSSRC = uint32(encodings[0].SSRC)
					}
					target.Store(0)
					autoCtrl.SetManual(false)
					autoCtrl.ResetEpoch(cfg.Now(), videoSSRC)
					setTWCCSendObserver(pc.ID(), autoCtrl.OnPacketSent)
					defer setTWCCSendObserver(pc.ID(), nil)
					s.track.setTargetBitrate(autoCtrl.TargetBitrateBps())
					fpsCap.Store(limitVideoFPS(0, format.MaxFPS))
					encoderMode.Store(hostMode)
					audioBitrateBps.Store(audio.DefaultBitrate)
					key := sourceFormatKey{format: format}
					if format.Codec == "h264" {
						key.level = negotiatedH264Level(pc.RemoteDescription())
					}
					if sourceKey != key {
						stopSource()
						sourceKey = key
					}
					if !mediaAuthorized(lEP) {
						return
					}
					activeTrack.Store(s.track)
					forceKey.Store(true)
					ensureSourceStarted(hostIn, mode, key)
					if len(encodings) > 0 {
						epochWorkers.Add(1)
						go func() { defer epochWorkers.Done(); reporter.send(epCtx, pc, videoSSRC, s.track) }()
					}
					if aTrack != nil {
						epochWorkers.Add(2)
						go func() {
							defer epochWorkers.Done()
							if aTrack.awaitBinding(s.audio.ctx, s.epoch, audioTx, sender.Transport()) {
								s.audio.runAuthorized(hello.audio, cfg.AudioPolicy, s.epoch, aTrack, adaptAudioCapture(cfg.AudioCapture), &audioBitrateBps, logLine)
							}
						}()
						go func() {
							defer epochWorkers.Done()
							d := rtcpDemux{epoch: s.epoch, direction: rtcpAudioFeedback}
							if enc := audioTx.GetParameters().Encodings; len(enc) != 0 {
								d.ssrc = uint32(enc[0].SSRC)
							}
							d.read(epCtx, audioTx, epochWorkers, func(pkt rtcp.Packet) {
								autoCtrl.onHostFeedback(epCtx, s.track, videoSSRC, d.direction, pkt)
							})
						}()
					}
					select {
					case verified <- s:
					case <-epCtx.Done():
						return
					}

					if !managed && lEP.attemptLease() == nil {
						_ = cfg.Store.updateHint(rec, ownPath.Remote.Addr().String())
					}
					modeLabel := mode
					if modeLabel == "" {
						modeLabel = "read-only"
					}
					logf("host video verified epoch=%d | %s %s/%s | mode=%s", s.epoch, strings.ToUpper(obs.Protocol), ownPath.LocalType, ownPath.RemoteType, modeLabel)
					if cfg.OnVerified != nil {
						cfg.OnVerified(s.epoch, s.peerID, ownPath.verified(otherPP))
					}

					// Keyframe recovery stays active even in manual mode or during startup grace.
					epochWorkers.Add(1)
					go func() {
						defer epochWorkers.Done()
						var seq, mediaSeq uint32
						d := rtcpDemux{ssrc: videoSSRC, epoch: s.epoch, direction: rtcpToHost, forceKey: &forceKey}
						if generation != nil {
							d.probe = make(chan rtcp.Packet, 8)
							epochWorkers.Go(func() { hostIn.runMobile(epCtx, s.inputHost, d.probe, videoSSRC, pc.WriteRTCP, failEp) })
						}
						d.read(epCtx, sender, epochWorkers, func(pkt rtcp.Packet) {
							if applyBitratePacket(pkt, &seq, &target) {
								autoCtrl.SetManual(target.Load() != 0)
							}
							applyEpochMediaPacket(pkt, &mediaSeq, &fpsCap, &encoderMode, &audioBitrateBps, format, hostMode)
							autoCtrl.onHostFeedback(epCtx, s.track, videoSSRC, d.direction, pkt)
						})
					}()

					var endErr error
					select {
					case <-epCtx.Done():
					case endErr = <-epFail:
					case <-s.encoderFailed:
						// Repeat across packet loss, including encoder-open failures
						// before the first RTP packet. A new Offer cancels this epoch.
						reason := av1EncoderFailed
						if legacy444 {
							reason = hdrRequires420
						}
						bye := &rtcp.Goodbye{Sources: []uint32{videoSSRC}, Reason: reason}
						for range 3 {
							if pc.WriteRTCP([]rtcp.Packet{bye}) != nil || !sleepContext(epCtx, time.Second) {
								break
							}
						}
						s.TearDown("format_rejected")
						return
					}
					if endErr != nil && ctx.Err() == nil && epCtx.Err() == nil {
						logf("host video epoch=%d link lost (keeping capture alive; waiting for reconnect)", s.epoch)
					}
					s.TearDown("link_lost")
				}(epSess, localEP, peerIP, tx)

			default:
				reject("unexpected_kind")
			}
		}
	}
}

// --- Paired Video Controller State Machine ---

type viewerMediaControls struct {
	setOutputDevice func(outputRequest)
	setMedia        func(peerMediaConfig)
	setVolume       func(int)
}

type PairedVideoControllerConfig struct {
	updateReconnect      *remoteReconnect
	OnRemoteHostUpdate   func(remoteHostUpdateStatus)
	BindRemoteHostUpdate func(func(targetVersion string) error)
	VideoCodec           string
	Chroma444            bool
	HDR                  bool // standalone opt-in; a bound editor supersedes it
	// Only a sink with a verified same-device P010 decoder and PQ presenter
	// may provide its current HDR output. A codec probe alone is insufficient.
	HDROutput func() (winmedia.OutputColorInfo, error)
	// Each verified epoch gets a fresh stream from the ACKed local decoder.
	decodeLoad      func(epoch uint64) <-chan decodeLoadSample
	LocalDecodeCaps *rendezvous.VideoEndpointCaps
	formatRejected  <-chan uint64
	// Called after path verification, before the first AU or applied status.
	OnNegotiatedFormat func(epoch uint64, format rendezvous.VideoFormat)
	// BindMedia applies the latest saved settings before the sink starts and registers live updates.
	BindMedia         func(*viewerMediaControls)
	OnOutputState     func(uint64, audioOutputState)
	bindRefresh       func(func(uint32))
	onApplied         func(winmedia.ActiveMediaStatus)
	ReadOnly          bool
	DisplayConfig     peerDisplayConfig
	DisplayList       bool
	LocalDisplay      func() (windisplay.Snapshot, error)
	OnDisplayResult   func(displayWireResult)
	OnDisplayState    func(displayWireState)
	OnDisplayClient   func(*controllerDisplayClient)
	Sharing           *sharingBackend
	OnSharing         func(*sharingEpoch)
	onClipboardChange func()
	DisableAudio      bool
	AudioMuted        *atomic.Bool // legacy initial value and read-only applied mirror
	playback          *audioControl
	pendingAudio      func(<-chan struct{})
	audioDiagnostics  *audioDiagnostics // disabled unless a local diagnostic session opts in
	AudioRender       renderAudio
	OnAudioStats      func(audio.JitterStats)
	Bitrate           uint32
	CaptureKeyboard   bool

	Identity       *rendezvous.Identity
	Store          *localPeerStore
	Peers          ControllerPeerSource
	Signaling      ControllerSignaling
	UserDir        string
	PeerID         string
	Client         signalTransport
	LocalIP        netip.Addr
	SampleEndpoint func(context.Context) (endpoint, error)
	OSNotify       <-chan struct{}
	NewPeer        func(endpoint, ...func(*webrtc.API)) (*webrtc.PeerConnection, func(), error)
	Visible        bool
	Fixture        *videoFixture
	Frame          winmedia.FrameFunc
	AllowLoopback  bool
	Redact         bool
	DebounceWindow time.Duration
	PollInterval   time.Duration
	OfferTimeout   time.Duration
	RetryBackoff   time.Duration
	VideoRxTimeout time.Duration
	Out            io.Writer
	OnConnected    func(epoch uint64, p videoPath, controlMode string)
	OnViewerInput  func(*pairedViewerInput)
	RunSink        func(context.Context, bool, <-chan winmedia.Sample, winmedia.SinkControl, winmedia.LogFunc) error
	OnViewerWindow func(winmedia.RevealViewer) // local window lifetime, independent of RTP epochs
	OnEpochPeer    func(epoch uint64, pc *webrtc.PeerConnection)
	OnTearDown     func(reason string)
	OnVideoMetrics func(bytes, dropped int64, rttMs float64)
	Now            func() time.Time

	presentationStalled           func(epoch uint64, now time.Time) bool
	discardQueuedVideoOnReconnect bool // the sink resets its decoder at each transport boundary
}

func (cfg *PairedVideoControllerConfig) peerSource() ControllerPeerSource {
	if cfg.Peers != nil {
		return cfg.Peers
	}
	return outboundPeers{cfg.Store}
}

func (cfg *PairedVideoControllerConfig) sendControllerPath(ctx context.Context, peer, session string, epoch uint64, path videoPath, input bool) error {
	payload := makePathPayload(path)
	if cfg.Signaling != nil {
		if input {
			return cfg.Signaling.SendInputPath(ctx, payload)
		}
		return cfg.Signaling.SendVideoPath(ctx, payload)
	}
	kind := rendezvous.KindVideoPath
	if input {
		kind = rendezvous.KindInputPath
	}
	env, err := rendezvous.SignEnvelope(cfg.Identity, peer, kind, session, epoch, 0, payload, cfg.Now())
	if err != nil {
		return err
	}
	return cfg.Client.SendRelay(peer, env)
}

func (cfg *PairedVideoControllerConfig) notifyTearDown(reason string) {
	if cfg.OnTearDown == nil {
		return
	}
	// The Qt pipe only recognizes the existing RTP timeout transition.
	// It must clear queued frames, presentation history and control state
	// for decoder and presentation stalls too. Keep the precise reason in diagnostics.
	if cfg.discardQueuedVideoOnReconnect && (reason == "video_recovery_timeout" || reason == "presentation_timeout") {
		reason = "rtp_timeout"
	}
	cfg.OnTearDown(reason)
}

func validLazyChannels(ready rendezvous.VideoReady, caps map[string]bool) bool {
	return !ready.ClipboardLazyFiles || (caps["clipboard"] && caps["clipboard_v2"] && caps["file_transfer"])
}

func agreedVideoCapabilities(hello rendezvous.VideoHello, ready rendezvous.VideoReady) rendezvous.VideoHello {
	hello.VideoHelloPayload = agreedVideoHello(hello.VideoHelloPayload, ready.VideoReadyPayload)
	if ready.HostUpdate != 1 || !ready.RemoteUpdateEligible || ready.ControlMode != "desktop" || hello.ReadOnly {
		hello.HostUpdate = 0
	}
	hello.ClipboardLazyFiles = hello.ClipboardVersion == clipboardwire.Version2 && hello.FileTransfer &&
		hello.ClipboardLazyFiles && ready.ClipboardLazyFiles
	return hello
}

// The next HELLO may request only the intersection of the viewer's consent
// and the host's signed READY. Both ends of the workbench pipe enforce it.
func agreedVideoHello(hello rendezvous.VideoHelloPayload, ready rendezvous.VideoReadyPayload) rendezvous.VideoHelloPayload {
	hello.ReadOnly = hello.ReadOnly || ready.ControlMode == ""
	hello.Audio = hello.Audio && ready.Audio
	hello.Display = !hello.ReadOnly && ready.ControlMode == "desktop" && hello.Display && ready.Display
	hello.Clipboard = !hello.ReadOnly && hello.Clipboard && ready.Clipboard
	hello.FileTransfer = !hello.ReadOnly && hello.FileTransfer && ready.FileTransfer
	if !hello.Clipboard || hello.ClipboardVersion != clipboardwire.Version2 || ready.ClipboardVersion != clipboardwire.Version2 {
		hello.ClipboardVersion = 0
	}
	if !hello.FileTransfer || hello.FileTransferVersion != fileTransferVersionV2 || ready.FileTransferVersion != fileTransferVersionV2 {
		hello.FileTransferVersion = 0
	}
	return hello
}

// An Offer can have been consumed even when its Answer never reached the
// controller. Bind the host's high-water mark to a fresh, pinned Hello
// before reconnecting or requesting the one permitted SDR fallback.
func (cfg *PairedVideoControllerConfig) syncVideoColor(ctx context.Context, binding rendezvous.VideoColorBinding, highest uint64) (uint64, bool, error) {
	peer := rendezvous.DeviceIDFromPublic(binding.HostPublic)
	next, err := (rendezvous.VideoResumePayload{Action: rendezvous.VideoResumeKeep}).NextEpoch(highest, binding.Epoch, binding.Ready.ControlMode != "")
	if err != nil {
		return 0, false, err
	}
	for {
		request, err := rendezvous.SignEnvelope(cfg.Identity, peer, rendezvous.KindHello, binding.SessionID, next,
			rendezvous.VideoSyncAttempt, json.RawMessage(binding.OriginalHello), cfg.Now())
		if err != nil {
			return 0, false, err
		}
		if err := sendSignalContext(ctx, cfg.Client, peer, request); err != nil {
			return 0, false, err
		}
		timer := time.NewTimer(cfg.OfferTimeout)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, false, ctx.Err()
			case <-timer.C:
				break wait
			case m := <-cfg.Client.Incoming():
				e := m.Envelope
				if m.From != peer || e.SessionID != binding.SessionID {
					continue
				}
				if e.Kind == rendezvous.KindBye && rendezvous.VerifyEnvelope(e, binding.HostPublic, peer, cfg.Identity.DeviceID, cfg.Now()) == nil &&
					consumeSessionNonce(cfg.Client, binding.Guard, m, cfg.Now()) == nil {
					timer.Stop()
					binding.Guard.MarkTerminal(peer, binding.SessionID, e.Epoch)
					return 0, false, parseHostVideoEnd(e.Payload)
				}
				p, err := binding.VerifyResume(request, e, cfg.Now())
				if err != nil {
					continue
				}
				timer.Stop()
				epoch, err := p.NextEpoch(highest, binding.Epoch, binding.Ready.ControlMode != "")
				return epoch, p.Action == rendezvous.VideoResumeBaseline, err
			}
		}
	}
}

// negotiateVideo retries HELLO on the same logical session until the paired
// host authenticates its capabilities. The local sink outlives this exchange.
func negotiateVideo(ctx context.Context, cfg *PairedVideoControllerConfig, rec rendezvous.PeerRecord,
	guard *rendezvous.ReplayGuard, changes <-chan endpoint, sessionID string, hello rendezvous.VideoHello, helloEpoch uint64,
) (rendezvous.VideoReady, error) {
	var empty rendezvous.VideoReady
	for {
		if err := cfg.updateReconnect.wait(ctx); err != nil {
			return empty, err
		}
		if err := cfg.Client.WaitConnected(ctx); err != nil {
			return empty, err
		}
		current, pub, err := cfg.peerSource().CheckAllowed(rec.DeviceID)
		if err != nil {
			return empty, err
		}
		if !samePair(rec, current) {
			return empty, hostVideoEnd(rendezvous.ByeRevoked)
		}
		var attempt uint32
		if helloEpoch > 1 {
			attempt = videoBaselineAttempt
		}
		if cfg.Signaling != nil {
			err = cfg.Signaling.SendHello(ctx, hello)
		} else {
			request, e := rendezvous.SignEnvelope(cfg.Identity, rec.DeviceID, rendezvous.KindHello, sessionID, helloEpoch, attempt, hello, cfg.Now())
			if e != nil {
				return empty, e
			}
			if isMaintenanceAdmissionActive(filepath.Dir(cfg.Store.path)) {
				return empty, errUpdateMaintenanceActive
			}
			err = sendSignalContext(ctx, cfg.Client, rec.DeviceID, request)
		}
		if err != nil {
			if cfg.Signaling != nil || errors.Is(err, errUpdateMaintenanceActive) || fatalSignalError(err) {
				return empty, err
			}
			if !sleepContext(ctx, cfg.RetryBackoff) {
				return empty, ctx.Err()
			}
			continue
		}
		timer := time.NewTimer(cfg.OfferTimeout)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return empty, ctx.Err()
			case <-changes:
				timer.Stop()
				break wait
			case <-timer.C:
				break wait
			case msg := <-cfg.Client.Incoming():
				env := msg.Envelope
				if msg.From != rec.DeviceID || env.SessionID != sessionID ||
					rendezvous.VerifyEnvelope(env, pub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil ||
					consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				switch env.Kind {
				case rendezvous.KindBye:
					timer.Stop()
					guard.MarkTerminal(rec.DeviceID, sessionID, env.Epoch)
					return empty, parseHostVideoEnd(env.Payload)
				case rendezvous.KindReady:
					var ready rendezvous.VideoReady
					if env.Epoch != helloEpoch || helloEpoch > 1 && env.Attempt != attempt || rendezvous.DecodeVideoLeg(env.Payload, &ready) != nil || !validControlMode(ready.ControlMode) {
						continue
					}
					timer.Stop()
					if hello.ReadOnly && ready.ControlMode != "" {
						return empty, errors.New("host did not accept read-only session")
					}
					if err := validateVideoReady(hello.VideoV2, ready.VideoV2, ready.ControlMode != ""); err != nil {
						return empty, err
					}
					if _, err := rendezvous.VideoColorEventsEnabled(hello.VideoHelloPayload, ready.VideoReadyPayload); err != nil {
						return empty, err
					}
					return ready, nil
				}
			}
		}
	}
}

func RunPairedVideoController(parent context.Context, cfg PairedVideoControllerConfig) (result error) {
	if cfg.Identity == nil || cfg.Client == nil {
		return errManagedUnavailable
	}
	if cfg.Signaling != nil || cfg.Peers != nil {
		if cfg.Peers == nil || cfg.Signaling == nil || len(cfg.Identity.Private) != 0 || cfg.Store != nil || cfg.UserDir == "" && cfg.Sharing != nil {
			return errManagedUnavailable
		}
	} else if cfg.Store == nil || len(cfg.Identity.Private) == 0 {
		return errManagedUnavailable
	} else {
		cfg.UserDir = filepath.Dir(cfg.Store.path)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OfferTimeout <= 0 {
		cfg.OfferTimeout = defaultOfferTimeout
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 1 * time.Second
	}
	if cfg.VideoRxTimeout <= 0 {
		cfg.VideoRxTimeout = defaultVideoRxTimeout
	}
	var logMu sync.Mutex
	logLine := func(s string) {
		if cfg.Out != nil {
			logMu.Lock()
			defer logMu.Unlock()
			fmt.Fprintln(cfg.Out, s)
		}
	}
	logf := func(format string, args ...any) {
		logLine(fmt.Sprintf(format, args...))
	}

	rec, peerPub, err := cfg.peerSource().CheckAllowed(cfg.PeerID)
	if err != nil {
		return err
	}
	if !rec.CanControlHost() {
		return fmt.Errorf("paired peer %s has role %q, expected host", rendezvous.ShortID(rec.DeviceID), rec.Role)
	}
	if !cfg.AllowLoopback {
		cfg.SampleEndpoint = profileSampler(cfg.Client, rec.DeviceID, cfg.SampleEndpoint, cfg.LocalIP)
	}
	cfg.Client.Watch(rec.DeviceID)

	var sessionID string
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	watcher := newEndpointWatcher(cfg.SampleEndpoint, cfg.DebounceWindow, cfg.PollInterval)
	watcher.onWithdraw = watcher.withdraw
	if client, ok := cfg.Client.(interface{ EndpointAvailable(netip.Addr, netip.Addr) }); ok {
		watcher.onAvailable = client.EndpointAvailable
	} else if client, ok := cfg.Client.(interface{ ReconnectNow() }); ok {
		watcher.onAvailable = func(_, _ netip.Addr) { client.ReconnectNow() }
	}
	if coordinatorFor(cfg.Client) == nil {
		initialEP, err := cfg.SampleEndpoint(parent)
		if err != nil {
			initialEP = endpoint{}
		}
		go watcher.Run(ctx, initialEP, cfg.OSNotify)
	}

	guard := mediaReplayGuard(cfg.Client)
	var epoch uint64
	var managedOffers, localAudioEpoch uint64
	updates := &remoteViewer{publish: cfg.OnRemoteHostUpdate, bind: cfg.BindRemoteHostUpdate}
	defer func() {
		if r := cfg.updateReconnect; r != nil {
			r.stop()
			if parent.Err() == nil {
				if !time.Now().Before(r.until) {
					result = errUpdateReconnectTimeout
				}
				updates.show(r.plan.status, "failed", "宿主更新后未能重新连接，请稍后手动连接")
			}
		}
	}()
	sendBye := func(reason string) {
		if cfg.Signaling != nil {
			if reason == byeRenderError {
				reason = rendezvous.ByeLocalClose
			}
			_ = cfg.Signaling.SendBye(ctx, ByeIntent{Reason: reason})
			return
		}
		if bye, err := rendezvous.SignEnvelope(cfg.Identity, rec.DeviceID, rendezvous.KindBye, sessionID, epoch+1, 0, rendezvous.ByePayload{Reason: reason}, cfg.Now()); err == nil {
			_ = cfg.Client.SendRelay(rec.DeviceID, bye)
		}
	}

	// Called only after peer, signature, session and nonce validation below.
	acceptHostBye := func(env rendezvous.Envelope) hostVideoEnd {
		guard.MarkTerminal(rec.DeviceID, sessionID, env.Epoch)
		if plan := updates.pending.Swap(nil); plan != nil {
			now := time.Now()
			bye, ok := plan.match(env, now)
			current, _, err := cfg.peerSource().CheckAllowed(rec.DeviceID)
			if !ok || err != nil || !samePair(rec, current) || ctx.Err() != nil || epoch != plan.epoch || cfg.updateReconnect != nil {
				updates.show(plan.status, "failed", "未确认宿主更新，已停止自动重连")
				return "unknown"
			}
			cfg.updateReconnect = &remoteReconnect{plan: plan, until: now.Add(10 * time.Minute), delay: time.Duration(bye.RetryAfterMS) * time.Millisecond,
				timer: time.AfterFunc(10*time.Minute, cancel)}
			return rendezvous.ByeHostUpdating
		}
		return parseHostVideoEnd(env.Payload)
	}

	// Step 1: Discover host's authoritative ControlMode via E2E-signed HELLO/READY.
	var controlMode string
	if cfg.DisplayConfig.ResolutionMode == "" && cfg.DisplayConfig.DPIMode == "" {
		cfg.DisplayConfig.ResolutionMode = "keep"
		cfg.DisplayConfig.DPIMode = "keep"
	}
	if err := cfg.DisplayConfig.validate(); err != nil {
		return err
	}
	displayClient := controllerDisplayClient{config: cfg.DisplayConfig, saved: cfg.DisplayConfig, list: cfg.DisplayList, local: cfg.LocalDisplay, log: logLine, onState: cfg.OnDisplayState, onResult: cfg.OnDisplayResult}
	var clipOn, clipV2, lazyFiles, filesOn, filesV2, displayOn bool
	var currentSharing atomic.Pointer[sharingEpoch]
	requestAudio := !cfg.DisableAudio && (winaudio.Available || cfg.AudioRender != nil)
	var renderPermit *hostAudioRoute
	if requestAudio {
		renderPermit, err = acquireRenderAudioRoute()
		requestAudio = err == nil
		defer func() { renderPermit.Close() }()
	}
	var audioOn bool
	sharing := !cfg.ReadOnly && cfg.Sharing != nil
	if cfg.playback == nil {
		cfg.playback = newAudioControl(cfg.AudioMuted)
	}
	cfg.AudioMuted = cfg.playback.mirror
	playout := pairedPlayout{control: cfg.playback, diagnostics: cfg.audioDiagnostics}
	if requestAudio {
		playout.jitter = audio.NewJitterBuffer(audio.JitterConfig{})
		playout.output = newOutputWorker(cfg.OnOutputState)
		playout.output.control = cfg.playback
	} else if !winaudio.Available {
		cfg.playback.mu.Lock()
		cfg.playback.state = winaudio.PlaybackUnsupported
		cfg.playback.mu.Unlock()
	}
	pref := newVideoPreference(cfg.Bitrate, nil)
	if cfg.Visible {
		pref.report = logLine // use the configured diagnostic sink; stdout may carry the desktop RPC
	}
	if cfg.bindRefresh != nil {
		cfg.bindRefresh(pref.setRefresh)
		defer cfg.bindRefresh(nil)
	}
	if cfg.BindMedia != nil {
		controls := &viewerMediaControls{
			setMedia: func(c peerMediaConfig) {
				if c.HDR {
					ui, err := loadControllerUIConfig(cfg.UserDir)
					c.HDR = err == nil && ui.ExperimentalFeatures
				}
				pref.setMedia(c)
				playout.SetJitterMode(c.AudioJitterMode)
			},
			setVolume: cfg.playback.setVolume,
		}
		if playout.output != nil {
			controls.setOutputDevice = playout.output.request
		}
		cfg.BindMedia(controls)
		defer cfg.BindMedia(nil)
	} else if playout.output != nil {
		// Only standalone viewers implicitly follow the console. A settings
		// provider must explicitly authorize even the empty (default) ID.
		playout.output.request(outputRequest{seq: 1})
	}
	decodeCaps := cfg.decodeCaps()
	var selection *rendezvous.VideoReadyV2
	var originalHello rendezvous.VideoHello
	var originalReady rendezvous.VideoReady
	var colorBinding *rendezvous.VideoColorBinding
	var viewerOutput winmedia.OutputColorInfo
	var fallbackRequested bool
	forceBaseline := false
	hello := rendezvous.VideoHello{AppVersion: localAppVersion(), VideoHelloPayload: rendezvous.VideoHelloPayload{
		Video: true, ReadOnly: cfg.ReadOnly, Display: !cfg.ReadOnly, Audio: requestAudio,
		Clipboard: sharing, ClipboardVersion: cfg.Sharing.clipboardVersion(sharing), FileTransfer: sharing, FileTransferVersion: cfg.Sharing.fileTransferVersion(sharing),
	}}
	hello.ClipboardLazyFiles = hello.ClipboardVersion == clipboardwire.Version2 && hello.FileTransfer
	if cfg.OnRemoteHostUpdate != nil && cfg.Signaling == nil {
		hello.HostUpdate = 1
	}
	startSession := func(dialCtx context.Context) error {
		for {
			if r := cfg.updateReconnect; r != nil {
				// Never reapply old display or sharing commands after an update.
				if hello.ResumeUpdateID != "" {
					return errUpdateReconnectTimeout
				}
				hello.ResumeUpdateID = r.plan.op
				hello.HostUpdate = 0
				hello.Display, hello.Clipboard, hello.FileTransfer, hello.ClipboardLazyFiles = false, false, false, false
				hello.ClipboardVersion, hello.FileTransferVersion = 0, 0
				updates.show(r.plan.status, "reconnecting", "正在等待宿主更新并重新连接")
			} else {
				hello.ResumeUpdateID = ""
			}
			if route, managed := cfg.Signaling.(*managedSignalRoute); managed {
				// A new session needs a fresh one-use worker ticket.
				if sessionID != "" {
					return hostVideoEnd(rendezvous.ByeReconnectTimeout)
				}
				sessionID = route.route
			} else {
				id, err := rendezvous.RandomHex(16)
				if err != nil {
					return err
				}
				sessionID = id
			}
			originalReady = rendezvous.VideoReady{}
			colorBinding, fallbackRequested = nil, false
			// With a bound editor the current gated preference supersedes
			// the pipe snapshot, including when the user has turned it off.
			offer, events, output := cfg.videoOffer(pref, decodeCaps, !hello.ReadOnly, forceBaseline)
			viewerOutput = output
			hello.VideoColorEvents = events
			hello.VideoV2 = &offer
			originalHello = hello
			ready, err := negotiateVideo(dialCtx, &cfg, rec, guard, watcher.Changes(), sessionID, hello, 1)
			if err == hostVideoEnd(rendezvous.ByeReconnectTimeout) && cfg.updateReconnect == nil {
				continue
			}
			if err != nil {
				return err
			}
			// A replacement session can lose capabilities, never gain them.
			// In particular a host-selected read-only viewer stays read-only.
			if controlMode != "" && ready.ControlMode != "" && ready.ControlMode != controlMode {
				return hostVideoEnd(rendezvous.ByeModeMismatch)
			}
			originalReady = ready
			selection = ready.VideoV2
			controlMode = ready.ControlMode
			hello = agreedVideoCapabilities(hello, ready)
			audioOn, displayOn = hello.Audio, hello.Display
			clipOn, filesOn = hello.Clipboard, hello.FileTransfer
			clipV2 = hello.ClipboardVersion == clipboardwire.Version2
			lazyFiles = hello.ClipboardLazyFiles
			filesV2 = hello.FileTransferVersion == fileTransferVersionV2
			return nil
		}
	}
	if err := startSession(ctx); err != nil {
		if fatalSignalError(err) {
			return err
		}
		if ctx.Err() != nil {
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		if err == hostVideoEnd(rendezvous.ByeLocalClose) {
			return nil
		}
		return err
	}

	if !audioOn {
		renderPermit.Close()
	}
	if displayOn && cfg.OnDisplayClient != nil {
		cfg.OnDisplayClient(&displayClient)
	}
	if playout.output != nil {
		renderCtx, stopRender := context.WithCancel(ctx)
		var target outputSink
		if audioOn {
			if !playout.open(renderCtx, cfg.AudioRender, logLine) && playout.sink == nil {
				renderPermit.Close()
			}
			if cfg.AudioRender == nil && playout.sink != nil {
				target = playout.sink
			}
		}
		go playout.output.run(renderCtx, target)
		stopClose := context.AfterFunc(ctx, playout.control.close)
		defer func(negotiated bool) {
			stopClose()
			playout.close()
			var backend shutdownSink
			if playout.sink != nil {
				backend = playout.sink
			}
			shutdownAudioRoute(stopRender, playout.output.done, backend, cfg.pendingAudio, renderPermit)
			renderPermit = nil
			if negotiated {
				s := playout.stats()
				logf("audio: rx=%d played=%d fec=%d plc=%d silence=%d late=%d dup=%d overrun=%d", s.PacketsReceived, s.PacketsPlayed, s.FECFrames, s.PLCFrames, s.SilenceFrames, s.DroppedLate, s.DroppedDuplicate, s.DroppedOverrun)
				if cfg.OnAudioStats != nil {
					cfg.OnAudioStats(s)
				}
			}
		}(audioOn)
	}
	if !audioOn && cfg.OnAudioStats != nil {
		defer cfg.OnAudioStats(audio.JitterStats{})
	}
	// Step 2: Start the long-lived decoder + D3D11 viewer window ONCE across all reconnect epochs.
	q := make(chan winmedia.Sample, videoHandoffDepth)
	var stats videoCounters
	var decoderNeedsKey atomic.Bool
	start := time.Now()
	var vInput *pairedViewerInput
	if controlMode != "" {
		vInput = newPairedViewerInput()
		if cfg.OnViewerInput != nil {
			cfg.OnViewerInput(vInput)
		}
	}
	sinkCtx, cancelSink := context.WithCancel(ctx)
	sinkEnd := make(chan error, 1)
	go func(controlMode string, audioOn, filesOn bool) {
		ctl := winmedia.SinkControl{
			Window:       cfg.OnViewerWindow,
			MetadataOnly: cfg.Frame == nil,
			Mode:         viewerMode(controlMode),
			RequestKey:   func() { decoderNeedsKey.Store(true) },
		}
		if audioOn {
			ctl.AudioEnabled = true
			ctl.AudioLiveStats = playout.liveStats
			ctl.AudioMuted = cfg.AudioMuted
			ctl.OnToggleAudioMute = cfg.playback.toggle
		}
		if filesOn {
			ctl.FilesEnabled = func() bool { s := currentSharing.Load(); return s != nil && s.fileReady() }
			ctl.Files = func(paths []string, point bool, x, y int32) {
				if s := currentSharing.Load(); s != nil {
					s.viewerFiles(paths, point, x, y)
				}
			}
		}
		ctl.BitrateStep = pref.step
		if vInput != nil && cfg.CaptureKeyboard {
			ctl.KeyboardActive = vInput.keyboardActive
		}
		if vInput != nil {
			ctl.TagReceived = vInput.noteTagReceived
			ctl.Cursor = vInput.cursorView
			ctl.Event = vInput.event
			ctl.Visibility = vInput.visibility
		}
		ctl.Frame = func(b []byte, shown bool, tag winmedia.FrameTag, tagged bool) error {
			synthetic := cfg.Fixture != nil && cfg.Fixture.shown != nil && !cfg.Visible
			if synthetic {
				shown = cfg.Fixture.shown(b, shown, tag, tagged)
			}
			if vInput != nil && (cfg.Visible || synthetic) {
				if err := vInput.presented(shown, tag, tagged); err != nil {
					return err
				}
			}
			stats.decoded.Add(1)
			if shown {
				if stats.presented.Add(1) == 1 {
					stats.firstNS.Store(time.Since(start).Nanoseconds())
				}
			} else if cfg.Visible {
				stats.notPresented.Add(1)
			}
			if cfg.Frame != nil {
				cfg.Frame(b, shown)
			}
			return nil
		}
		sink := cfg.RunSink
		if sink == nil {
			sink = winmedia.SinkWithControl
		}
		err := sink(sinkCtx, cfg.Visible, q, ctl, logLine)
		playout.control.close()
		// Pause the remote device before signaling teardown, even if WSS is down.
		if vInput != nil && sinkCtx.Err() == nil {
			_ = vInput.presented(false, winmedia.FrameTag{}, false)
		}
		sinkEnd <- err
	}(controlMode, audioOn, filesOn)

	dialCtx, stopDial := context.WithCancel(ctx)
	defer stopDial()
	var sinkExited atomic.Bool
	var sinkExitErr error
	sinkDone := make(chan struct{})
	go func() {
		sinkExitErr = <-sinkEnd
		sinkExited.Store(true)
		close(sinkDone)
		stopDial()
	}()
	stopSink := func() {
		cancelSink()
		<-sinkDone
	}
	defer func() {
		stopSink()
		logLine(stats.report(start))
	}()

	sleepOrSink := func(d time.Duration) (closedBySink bool, canceled bool) {
		if d <= 0 {
			return false, false
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-sinkDone:
			return true, false
		case <-ctx.Done():
			return false, true
		case <-watcher.Changes():
			return false, false
		case <-t.C:
			return false, false
		}
	}

	sinkResult := func() error {
		playout.control.close()
		if cfg.updateReconnect != nil && ctx.Err() == nil {
			cfg.updateReconnect.stop()
			cfg.updateReconnect = nil
		}
		if ctx.Err() != nil && errors.Is(sinkExitErr, ctx.Err()) {
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		reason, err := viewerExit(sinkExitErr)
		sendBye(reason)
		return err
	}

	var tsMapper rtpTimestampMapper
	backoff := cfg.RetryBackoff

	for {
		if sinkExited.Load() {
			return sinkResult()
		}
		if ctx.Err() != nil {
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		// Only a verified timeout or a transaction-bound termination may
		// reach this loop with a closed ID.
		// Keep epochs monotonic so delayed input tags cannot match a new session.
		if guard.IsTerminal(rec.DeviceID, sessionID) {
			if err := startSession(dialCtx); err != nil {
				if fatalSignalError(err) {
					return err
				}
				if sinkExited.Load() {
					return sinkResult()
				}
				if ctx.Err() != nil {
					sendBye(rendezvous.ByeLocalClose)
					return nil
				}
				if err == hostVideoEnd(rendezvous.ByeLocalClose) {
					return nil
				}
				return err
			}
		} else if err := cfg.updateReconnect.wait(dialCtx); err != nil {
			if sinkExited.Load() {
				return sinkResult()
			}
			if parent.Err() != nil {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			return err
		}
		if err := cfg.Client.WaitConnected(dialCtx); err != nil {
			if fatalSignalError(err) {
				return err
			}
			if sinkExited.Load() {
				return sinkResult()
			}
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		current, _, err := cfg.peerSource().CheckAllowed(rec.DeviceID)
		if err != nil || !samePair(rec, current) {
			sendBye(rendezvous.ByeRevoked)
			if err != nil {
				return err
			}
			return hostVideoEnd(rendezvous.ByeRevoked)
		}

		if colorBinding != nil {
			syncCtx, stop := context.WithTimeout(dialCtx, 2*cfg.OfferTimeout)
			next, lost, err := cfg.syncVideoColor(syncCtx, *colorBinding, epoch)
			stop()
			if err != nil {
				if sinkExited.Load() {
					return sinkResult()
				}
				if ctx.Err() != nil || err == hostVideoEnd(rendezvous.ByeLocalClose) {
					return nil
				}
				if err == hostVideoEnd(rendezvous.ByeReconnectTimeout) {
					forceBaseline = forceBaseline || fallbackRequested
					continue
				}
				sendBye(byeRenderError)
				return fmt.Errorf("video: color sync: %w", err)
			}
			epoch = next - 1
			fallbackRequested = fallbackRequested || lost
			if selection.Format.ColorSpace == rendezvous.ColorSpaceHDR10 {
				out, ok := cfg.hdrOutput(pref)
				fallbackRequested = fallbackRequested || !ok || !sameColorTarget(viewerOutput, out)
			}
		}
		if fallbackRequested {
			if forceBaseline || selectedVideoFormat(selection).Codec == rendezvous.VideoCodecH264 {
				sendBye(byeRenderError)
				return errors.New("video: baseline decoder rejected")
			}
			retryCtx, stop := context.WithTimeout(dialCtx, 2*cfg.OfferTimeout)
			ready, err := negotiateVideo(retryCtx, &cfg, rec, guard, watcher.Changes(), sessionID, originalHello, epoch+1)
			stop()
			if err != nil {
				sendBye(byeRenderError)
				return fmt.Errorf("video: baseline negotiation: %w", err)
			}
			next := ready.VideoV2
			if !ready.SameBaselineSessionScope(originalReady) || next == nil || next.Format.Codec != "h264" || next.Format.Chroma != rendezvous.Chroma420 ||
				colorBinding != nil && next.SelectionID == selection.SelectionID {
				sendBye(byeRenderError)
				return errors.New("video: invalid baseline renegotiation")
			}
			originalReady, selection = ready, next
			colorBinding, fallbackRequested, forceBaseline = nil, false, true
		}

		// Queued notifications predate the authoritative sample below.
	drain:
		for {
			select {
			case <-watcher.Changes():
			default:
				break drain
			}
		}
		// A failed local setup did not send an OFFER. Only the Worker can
		// consume the next epoch for a managed route.
		if cfg.Signaling != nil {
			epoch = managedOffers + 1
		} else {
			epoch++
		}
		localEP, err := mediaEndpoint(dialCtx, cfg.Client, current, sessionID, epoch, 0, false, cfg.SampleEndpoint, cfg.LocalIP, cfg.AllowLoopback)
		if err != nil || !localEP.IP.IsValid() || localEP.IP.IsUnspecified() {
			if fatalSignalError(err) || errors.Is(err, errNoTURN) {
				return err
			}
			sleepOrSink(250 * time.Millisecond)
			continue
		}
		format := selectedVideoFormat(selection)
		expected, err := videoRTPCodec(format.Codec)
		if err != nil {
			return err
		}
		var controlEpoch uint64
		if controlMode != "" {
			if !format.FrameProof {
				return errors.New("video: control requires frame proof")
			}
			controlEpoch = epoch
		}

		if cfg.Store != nil {
			localEP.bindICEStore(cfg.UserDir)
		}
		pc, closePeer, err := newVideoPeerForCodec(cfg.NewPeer, localEP, format.Codec)
		if err != nil {
			if fatalSignalError(err) || errors.Is(err, errNoTURN) {
				return err
			}
			if sinkExited.Load() {
				return sinkResult()
			}
			logf("controller video epoch=%d local prepare failed (retrying)", epoch)
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}
		if cfg.OnEpochPeer != nil {
			cfg.OnEpochPeer(epoch, pc)
		}

		var inputDC *webrtc.DataChannel
		var updateWire *remoteUpdateWire
		inputOpenCh := make(chan *webrtc.DataChannel, 1)
		epCtx, cancelEpoch := bindMediaContext(ctx, localEP)
		// A local failure before SendOffer still consumes an audio token.
		// Never revive an old device callback when the wire epoch is reused.
		localAudioEpoch++
		audioToken := playout.beginEpoch(localAudioEpoch)
		// Pre-verification exits also own a token, even for video-only peers.
		// Fence immediately. Retire the owner binding after peer close so
		// ReadRTP never delays transport shutdown.
		epCancel := func() {
			playout.control.authorize(audioToken, false)
			cancelEpoch()
		}
		closeTransport := closePeer
		closePeer = sync.OnceFunc(func() {
			closeTransport()
			playout.revoke(audioToken)
		})
		epFail := make(chan error, 1)
		failEp := func(e error) {
			playout.control.authorize(audioToken, false)
			select {
			case epFail <- e:
			default:
			}
		}
		var pathVerified atomic.Bool
		if a := localEP.attemptLease(); a != nil {
			context.AfterFunc(epCtx, func() {
				if a.AuthGate.Revoked() {
					failEp(ErrEgressUnverified)
				}
			})
		}
		connected := make(chan struct{})
		var connOnce sync.Once
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			switch st {
			case webrtc.PeerConnectionStateConnected:
				connOnce.Do(func() { close(connected) })
			case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected:
				failEp(connectionFailure(st, pc.ICEConnectionState(), pathVerified.Load()))
			}
		})

		var display *displayChannel
		if displayOn {
			displayDC, err := pc.CreateDataChannel(displayChannelLabel, nil)
			if err != nil {
				epCancel()
				closePeer()
				return err
			}
			display = newDisplayChannel()
			display.bind(epCtx, displayDC)
		}
		var share *sharingEpoch
		if clipOn || filesOn {
			share = newSharingEpoch(epCtx, cfg.Sharing, preferencesFor(cfg.UserDir, rec.DeviceID), cfg.Sharing.controllerGate(), clipOn, filesOn, true)
			share.v2 = clipV2
			share.lazyFiles = lazyFiles
			share.filesV2 = filesV2
			share.onClipboardChange = cfg.onClipboardChange
			baseClose := closePeer
			closePeer = sync.OnceFunc(func() {
				currentSharing.CompareAndSwap(share, nil)
				share.closeWithPeer(baseClose)
				if cfg.OnSharing != nil {
					cfg.OnSharing(nil)
				}
			})
			for _, entry := range []struct {
				label   string
				enabled bool
			}{{clipboardwire.ChannelLabel, clipOn}, {transfer.ChannelLabel, filesOn}, {transfer.ChannelLabelV2, filesOn && filesV2}} {
				if entry.enabled {
					d, e := pc.CreateDataChannel(entry.label, nil)
					if e != nil {
						epCancel()
						closePeer()
						return e
					}
					share.bind(d)
				}
			}
		}
		pc.OnDataChannel(func(d *webrtc.DataChannel) { _ = d.Close() })
		if controlMode != "" {
			// Only opt in through DCEP. No game records are sent until the
			// verified host advertises support on this same ordered channel.
			d, err := createInputChannel(pc, controlMode == "desktop")
			if err != nil {
				epCancel()
				closePeer()
				continue
			}
			d.OnOpen(func() {
				select {
				case inputOpenCh <- d:
				default:
				}
			})
			d.OnClose(func() {
				if epCtx.Err() == nil {
					failEp(errInputChannelClosed)
				}
			})
			inputDC = d
		}

		tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			epCancel()
			closePeer()
			continue
		}
		rx := tr.Receiver()
		var audioRx *webrtc.RTPReceiver
		caps := map[string]bool{}
		updateStatus := remoteStatus(originalHello, originalReady)
		if updateStatus.Eligible && inputDC != nil && cfg.BindRemoteHostUpdate != nil {
			if dc, err := pc.CreateDataChannel(updateChannelLabel, nil); err == nil {
				updateWire = bindRemoteUpdate(epCtx, sessionID, epoch, dc, func() bool {
					return pathVerified.Load() && mediaAuthorized(localEP) && inputDC.ReadyState() == webrtc.DataChannelStateOpen
				})
				caps[rendezvous.CapHostUpdate] = true
			}
		}
		if displayOn {
			caps["display"] = true
		}
		if clipOn {
			caps["clipboard"] = true
			if clipV2 {
				caps["clipboard_v2"] = true
			}
		}
		if filesOn {
			caps["file_transfer"] = true
			if filesV2 {
				caps["file_transfer_v2"] = true
			}
		}
		incomingAudioTrack := make(chan *webrtc.TrackRemote, 1)
		if audioOn {
			at, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
			if err == nil {
				audioRx = at.Receiver()
				caps["audio"] = true
			} else {
				logLine("audio: receiver unavailable")
			}
		}
		incomingTrack := make(chan *webrtc.TrackRemote, 1)
		pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
			if r == audioRx {
				spec, ok := negotiatedAudio(pc.LocalDescription(), pc.RemoteDescription())
				if !ok || !strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeOpus) || t.PayloadType() != spec.pt ||
					t.Codec().ClockRate != opus.ClockRate || t.Codec().Channels != opus.Channels {
					return
				}
				select {
				case incomingAudioTrack <- t:
				default:
				}
				return
			}
			if r != rx || !strings.EqualFold(t.Codec().MimeType, expected.MimeType) || t.PayloadType() != expected.PayloadType {
				failEp(errors.New("unexpected video track"))
				return
			}
			select {
			case incomingTrack <- t:
			default:
				failEp(errors.New("duplicate video track"))
			}
		})

		offer, err := pc.CreateOffer(nil)
		if err != nil {
			epCancel()
			closePeer()
			continue
		}
		gatherDone := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			epCancel()
			closePeer()
			continue
		}
		select {
		case <-sinkDone:
			epCancel()
			closePeer()
			return sinkResult()
		case <-ctx.Done():
			epCancel()
			closePeer()
			sendBye(rendezvous.ByeLocalClose)
			return nil
		case <-gatherDone:
		case <-epCtx.Done():
			epCancel()
			closePeer()
			continue
		}
		full := pc.LocalDescription()
		if full != nil {
			err = localEP.checkLocal(full.SDP)
		}
		if full == nil || err != nil {
			epCancel()
			closePeer()
			if errors.Is(err, errNoTURN) {
				return err
			}
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		current, _, err = cfg.peerSource().CheckAllowed(rec.DeviceID)
		if err != nil || !samePair(rec, current) {
			epCancel()
			closePeer()
			sendBye(rendezvous.ByeRevoked)
			return hostVideoEnd(rendezvous.ByeRevoked)
		}
		if cfg.Signaling != nil {
			err = cfg.Signaling.SendOffer(epCtx, OfferIntent{SDP: full.SDP, Video: (*rendezvous.VideoSDPV2)(selection)})
			if err == nil {
				managedOffers = epoch
			}
		} else {
			offerEnv, e := rendezvous.SignEnvelope(
				cfg.Identity, rec.DeviceID, rendezvous.KindOffer, sessionID, epoch, 1,
				rendezvous.SDPPayload{SDP: full.SDP, ControlMode: controlMode, Caps: caps, VideoV2: (*rendezvous.VideoSDPV2)(selection)}, cfg.Now(),
			)
			if e != nil {
				epCancel()
				closePeer()
				return e
			}
			if isMaintenanceAdmissionActive(cfg.UserDir) {
				err = errUpdateMaintenanceActive
			} else {
				err = cfg.Client.SendRelay(rec.DeviceID, offerEnv)
			}
		}
		if errors.Is(err, errUpdateMaintenanceActive) {
			epCancel()
			closePeer()
			sendBye(rendezvous.ByeLocalClose)
			return nil
		}
		if err != nil {
			epCancel()
			closePeer()
			if cfg.Signaling != nil || fatalSignalError(err) {
				return err
			}
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// The host can start and invalidate capture before our path check
		// finishes. Even a lost Answer must lead through sync on retry.
		if originalReady.VideoColorEvents != 0 && format.Codec != rendezvous.VideoCodecH264 {
			if colorBinding == nil {
				raw, err := json.Marshal(originalHello)
				if err != nil {
					epCancel()
					closePeer()
					return err
				}
				colorBinding = &rendezvous.VideoColorBinding{HostPublic: peerPub, ControllerPublic: cfg.Identity.Public,
					SessionID: sessionID, OriginalHello: raw, Ready: originalReady.VideoReadyPayload, Guard: guard}
			}
			colorBinding.Epoch = epoch
		}

		// Wait for ANSWER, STALE, or terminal BYE.
		ansTimer := time.NewTimer(cfg.OfferTimeout)
		var answerSDP string
		var terminalErr error
		var hostCleanClose bool
		var retryReason string
		for answerSDP == "" && terminalErr == nil && !hostCleanClose && retryReason == "" {
			select {
			case <-sinkDone:
				ansTimer.Stop()
				epCancel()
				closePeer()
				return sinkResult()
			case <-ctx.Done():
				ansTimer.Stop()
				epCancel()
				closePeer()
				sendBye(rendezvous.ByeLocalClose)
				return nil
			case <-watcher.Changes():
				retryReason = "local_ip_changed"
			case <-localEP.attemptLease().done():
				retryReason = "lease_revoked"
			case <-ansTimer.C:
				retryReason = "answer_timeout"
			case msg := <-cfg.Client.Incoming():
				if msg.From != rec.DeviceID {
					continue
				}
				env := msg.Envelope
				if rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil {
					continue
				}
				if env.SessionID != sessionID || consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				switch env.Kind {
				case rendezvous.KindBye:
					terminalErr = acceptHostBye(env).cause()
					hostCleanClose = terminalErr == nil
				case rendezvous.KindStale:
					var sp rendezvous.StalePayload
					if json.Unmarshal(env.Payload, &sp) != nil || sp.CurrentEpoch != env.Epoch || sp.CurrentEpoch < epoch {
						continue
					}
					if sp.CurrentEpoch == epoch {
						// The host consumed this attempt while its adapter was
						// down. Back off before sampling and offering again.
						retryReason = "host_network_changed"
					} else {
						epoch = sp.CurrentEpoch
						managedOffers = epoch
						retryReason = "stale_epoch"
					}
				case rendezvous.KindAnswer:
					if env.Epoch != epoch {
						continue
					}
					var sp rendezvous.SDPPayload
					if rendezvous.DecodeVideoLeg(env.Payload, &sp) != nil || sp.SDP == "" {
						continue
					}
					if controlMode == "" && strings.Contains("\n"+sp.SDP, "\nm=application ") {
						terminalErr = errors.New("read-only video does not accept data channels")
						continue
					}
					if sp.ControlMode != controlMode {
						terminalErr = errors.New("video: answer control mode mismatch")
						continue
					}
					if err := verifyVideoSDP(selection, sp, "sendonly"); err != nil {
						terminalErr = err
						continue
					}
					answerSDP = sp.SDP
				}
			}
		}
		ansTimer.Stop()

		if hostCleanClose {
			epCancel()
			closePeer()
			logLine("session closed by host")
			return nil
		}
		if terminalErr != nil {
			epCancel()
			closePeer()
			if terminalErr == hostVideoEnd(rendezvous.ByeReconnectTimeout) {
				continue
			}
			return terminalErr
		}
		if retryReason != "" {
			epCancel()
			closePeer()
			if retryReason != "local_ip_changed" && retryReason != "stale_epoch" {
				if bySink, byCtx := sleepOrSink(backoff); bySink {
					return sinkResult()
				} else if byCtx {
					sendBye(rendezvous.ByeLocalClose)
					return nil
				}
			}
			continue
		}

		peerIP, err := localEP.verifiedPeer(answerSDP, cfg.AllowLoopback)
		if err != nil {
			epCancel()
			closePeer()
			logf("controller video epoch=%d rejected answer candidate", epoch)
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
			epCancel()
			closePeer()
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// Wait for ICE, then verify the signed video path (and input-path if controlMode != "").
		verifyTimer := time.NewTimer(cfg.OfferTimeout)
		var ownPath videoPath
		var peerProof rendezvous.PathPayload
		var videoVerified, inputVerified, verifyRetry bool
		var sentVideoPath, sentInputPath bool

		waitConnected := true
		for (!videoVerified || (controlMode != "" && !inputVerified)) && !verifyRetry && terminalErr == nil && !hostCleanClose {
			if waitConnected {
				select {
				case <-sinkDone:
					verifyTimer.Stop()
					epCancel()
					closePeer()
					return sinkResult()
				case <-ctx.Done():
					verifyTimer.Stop()
					epCancel()
					closePeer()
					sendBye(rendezvous.ByeLocalClose)
					return nil
				case <-watcher.Changes():
					verifyRetry = true
				case <-verifyTimer.C:
					verifyRetry = true
				case <-epFail:
					logf("controller video epoch=%d direct connect failed (retrying)", epoch)
					verifyRetry = true
				case <-connected:
					waitConnected = false
					obs, err := observeTransport(rx.Transport(), localEP, peerIP)
					if err != nil {
						if fatalSignalError(err) {
							terminalErr = err
							continue
						}
						logf("controller video epoch=%d path observe failed (retrying)", epoch)
						verifyRetry = true
						continue
					}
					ownPath = obs.video()
					if err := cfg.sendControllerPath(epCtx, rec.DeviceID, sessionID, epoch, ownPath, false); err != nil {
						if fatalSignalError(err) {
							terminalErr = err
						}
						verifyRetry = true
						continue
					}
					sentVideoPath = true
				case msg := <-cfg.Client.Incoming():
					if msg.From == rec.DeviceID && msg.Envelope.Kind == rendezvous.KindBye && msg.Envelope.SessionID == sessionID {
						if rendezvous.VerifyEnvelope(msg.Envelope, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) == nil &&
							consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
							terminalErr = acceptHostBye(msg.Envelope).cause()
							hostCleanClose = terminalErr == nil
						}
					}
				}
				continue
			}

			if videoVerified && controlMode != "" && !sentInputPath {
				select {
				case <-sinkDone:
					verifyTimer.Stop()
					epCancel()
					closePeer()
					return sinkResult()
				case <-ctx.Done():
					verifyTimer.Stop()
					epCancel()
					closePeer()
					sendBye(rendezvous.ByeLocalClose)
					return nil
				case <-watcher.Changes():
					verifyRetry = true
				case <-verifyTimer.C:
					verifyRetry = true
				case <-epFail:
					logf("controller video epoch=%d input open failed (retrying)", epoch)
					verifyRetry = true
				case d := <-inputOpenCh:
					if !orderedInput(d) || d.Transport() == nil {
						verifyRetry = true
						continue
					}
					ioObs, err := observeTransport(d.Transport().Transport(), localEP, peerIP)
					if fatalSignalError(err) {
						terminalErr = err
						continue
					}
					if err != nil || ioObs.video() != ownPath || d.Transport() != pc.SCTP() || d.Transport().Transport() != rx.Transport() {
						logf("controller video epoch=%d input path mismatch (retrying)", epoch)
						verifyRetry = true
						continue
					}
					inputDC = d
					if err := cfg.sendControllerPath(epCtx, rec.DeviceID, sessionID, epoch, ownPath, true); err != nil {
						if fatalSignalError(err) {
							terminalErr = err
						}
						verifyRetry = true
						continue
					}
					sentInputPath = true
				case msg := <-cfg.Client.Incoming():
					if msg.From == rec.DeviceID && msg.Envelope.Kind == rendezvous.KindBye && msg.Envelope.SessionID == sessionID {
						if rendezvous.VerifyEnvelope(msg.Envelope, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) == nil &&
							consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
							terminalErr = acceptHostBye(msg.Envelope).cause()
							hostCleanClose = terminalErr == nil
						}
					}
				}
				continue
			}

			select {
			case <-sinkDone:
				verifyTimer.Stop()
				epCancel()
				closePeer()
				return sinkResult()
			case <-ctx.Done():
				verifyTimer.Stop()
				epCancel()
				closePeer()
				sendBye(rendezvous.ByeLocalClose)
				return nil
			case <-watcher.Changes():
				verifyRetry = true
			case <-verifyTimer.C:
				verifyRetry = true
			case <-epFail:
				logf("controller video epoch=%d verify failed (retrying)", epoch)
				verifyRetry = true
			case msg := <-cfg.Client.Incoming():
				if msg.From != rec.DeviceID {
					continue
				}
				env := msg.Envelope
				if rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil {
					continue
				}
				if env.SessionID != sessionID || consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				switch env.Kind {
				case rendezvous.KindBye:
					terminalErr = acceptHostBye(env).cause()
					hostCleanClose = terminalErr == nil
				case rendezvous.KindVideoPath:
					if !sentVideoPath || env.Epoch != epoch {
						continue
					}
					var pp rendezvous.PathPayload
					if json.Unmarshal(env.Payload, &pp) != nil {
						verifyRetry = true
						continue
					}
					if videoVerified || !verifyPathPayload(localEP, ownPath, pp) {
						verifyRetry = true
						continue
					}
					peerProof = pp
					videoVerified = true
				case rendezvous.KindInputPath:
					if !sentInputPath || env.Epoch != epoch || inputDC == nil {
						continue
					}
					var pp rendezvous.PathPayload
					if json.Unmarshal(env.Payload, &pp) != nil {
						verifyRetry = true
						continue
					}
					if pp != peerProof || inputDC.ReadyState() != webrtc.DataChannelStateOpen {
						verifyRetry = true
						continue
					}
					inputVerified = true
				}
			}
		}
		verifyTimer.Stop()

		if hostCleanClose {
			epCancel()
			closePeer()
			logLine("session closed by host")
			return nil
		}
		if terminalErr != nil {
			epCancel()
			closePeer()
			if terminalErr == hostVideoEnd(rendezvous.ByeReconnectTimeout) {
				continue
			}
			return terminalErr
		}
		// The remote SDP supplies the video SSRC even before OnTrack fires.
		videoTrack := rx.Track()
		if verifyRetry || videoTrack == nil || !ownPath.pinPair(rx.Transport(), failEp, localEP.authGate()) || !activateMedia(localEP) {
			epCancel()
			closePeer()
			if bySink, byCtx := sleepOrSink(backoff); bySink {
				return sinkResult()
			} else if byCtx {
				sendBye(rendezvous.ByeLocalClose)
				return nil
			}
			continue
		}

		// Epoch verified! Bind RTP reader + optional input channel.
		if format.ColorSpace == rendezvous.ColorSpaceHDR10 {
			if out, ok := cfg.hdrOutput(pref); !ok || !sameColorTarget(viewerOutput, out) {
				epCancel()
				closePeer()
				fallbackRequested = true
				continue
			}
		}
		if cfg.OnNegotiatedFormat != nil {
			cfg.OnNegotiatedFormat(epoch, format)
		}
		pathVerified.Store(true)
		recovery := videoRecovery{verifiedAt: time.Now()}
		recovery.lastRTPNano.Store(recovery.verifiedAt.UnixNano())
		pli := newVideoPLI(pc, videoTrack)
		if share != nil && mediaAuthorized(localEP) {
			share.activate()
			currentSharing.Store(share)
			if cfg.OnSharing != nil {
				cfg.OnSharing(share)
			}
		}
		backoff = cfg.RetryBackoff
		tsMapper.ResetEpoch()
		if cfg.Store != nil && localEP.attemptLease() == nil {
			_ = cfg.Store.updateHint(rec, ownPath.Remote.Addr().String())
		}

		var epWorkers sync.WaitGroup
		verifiedPath := ownPath.verified(peerProof)
		summary := outboundSummary{at: cfg.Now().Unix(), route: connectionRoute(localEP.attemptLease(), verifiedPath)}
		epWorkers.Go(func() { summary.connected(ctx, cfg.UserDir, rec.DeviceID) })
		if display != nil {
			epWorkers.Add(1)
			go func() {
				defer epWorkers.Done()
				defer displayClient.detach()
				display.run(epCtx, inputDC.Transport(), localEP, peerIP, ownPath, nil, func(dc *webrtc.DataChannel, msg displayWireMessage) {
					if msg.Type == "display_resuming" {
						recovery.resumedAt.Store(time.Now().UnixNano())
					}
					displayClient.handle(dc, msg)
				})
			}()
		}
		if audioRx != nil && audioRx.Transport() == rx.Transport() && validAudioDescriptions(pc.LocalDescription(), pc.RemoteDescription()) {
			epWorkers.Add(1)
			go func() { defer epWorkers.Done(); playout.receive(epCtx, audioToken, incomingAudioTrack) }()
		}
		load := pref.beginDecodeLoad(epoch, uint32(videoTrack.SSRC()), format, cfg.decodeLoad)
		epWorkers.Add(1)
		go func() { defer epWorkers.Done(); pref.feedback(epCtx, pc, rx) }()
		var sourceBye chan rtcp.Packet
		if format.Codec == rendezvous.VideoCodecAV1 || format.Chroma == rendezvous.Chroma444 && colorBinding == nil {
			sourceBye = make(chan rtcp.Packet, 1)
		}
		epWorkers.Add(1)
		go func() {
			defer epWorkers.Done()
			var last uint32
			d := rtcpDemux{ssrc: uint32(videoTrack.SSRC()), epoch: epoch, direction: rtcpToViewer, bye: sourceBye}
			d.read(epCtx, rx, &epWorkers, func(pkt rtcp.Packet) {
				if s, ok := readEpochMediaStatus(pkt, d.ssrc, &last, format); ok {
					pref.decodeApplied(d.ssrc, last, s, time.Now())
					tsMapper.mu.Lock()
					tsMapper.activeFPS = s.EffectiveFPS
					tsMapper.mu.Unlock()
					if cfg.onApplied != nil {
						cfg.onApplied(s)
					}
				}
			})
		}()
		var epochVI *viewerInput
		if vInput != nil && inputDC != nil {
			if cfg.updateReconnect != nil {
				// An update cannot inherit focus from the previous session.
				vInput.mu.Lock()
				vInput.focused = false
				vInput.mu.Unlock()
			}
			epochVI = newViewerInput(inputDC, func() bool { return epCtx.Err() == nil && mediaAuthorized(localEP) })
			if cfg.Fixture != nil && cfg.Fixture.mobileChannel != nil {
				cfg.Fixture.mobileChannel(inputDC)
			}
			epochVI.transportEpoch = epoch
			vInput.Attach(epochVI, failEp)
			epWorkers.Add(1)
			go func() {
				defer epWorkers.Done()
				if err := input.RunHeartbeats(epCtx, func() error { return vInput.heartbeatFor(epochVI) }); err != nil && epCtx.Err() == nil {
					failEp(err)
				}
			}()
		}

		tearDownEpoch := func(reason string) {
			epCancel()
			closePeer()
			if vInput != nil && epochVI != nil {
				vInput.Detach(epochVI)
			}
			cfg.notifyTearDown(reason)
			epWorkers.Wait()
			pref.endDecodeLoad()
			summary.finish()
			if cfg.onApplied != nil {
				cfg.onApplied(winmedia.ActiveMediaStatus{})
			}
			if cfg.discardQueuedVideoOnReconnect || cfg.OnNegotiatedFormat != nil || format.Codec != "h264" {
				// The next epoch starts at an IDR; queued samples still
				// belong to the previous decoder state.
				for len(q) > 0 {
					select {
					case <-q:
					default:
					}
				}
			}
		}

		endSinkEpoch := func() error {
			epCancel()
			// Deliver the classified BYE before closing the peer connection.
			err := sinkResult()
			reason := "viewer_window_closed"
			if err != nil {
				reason = byeRenderError
			}
			tearDownEpoch(reason)
			return err
		}

		prefix := "CONNECTED"
		if epoch > 1 {
			prefix = "RECONNECTED"
		}
		modeLabel := controlMode
		if modeLabel == "" {
			modeLabel = "read-only"
		}
		logf("%s video epoch=%d | %s %s/%s | mode=%s", prefix, epoch, strings.ToUpper(udpProtocol(ownPath.Local.Addr())), ownPath.LocalType, ownPath.RemoteType, modeLabel)
		if cfg.OnConnected != nil {
			cfg.OnConnected(epoch, verifiedPath, controlMode)
		}
		// The Qt sink gates samples by its connected epoch. Publish that
		// transition before a buffered first IDR can reach the viewer.
		if r := cfg.updateReconnect; r != nil {
			r.stop()
			if ctx.Err() != nil || !time.Now().Before(r.until) {
				tearDownEpoch("link_lost")
				return errUpdateReconnectTimeout
			}
			cfg.updateReconnect = nil
			if updateStatus.HostVersion != r.plan.status.TargetVersion {
				updates.show(updateStatus, "failed", "已重新连接，但宿主版本与预期不符")
			} else {
				updates.show(updateStatus, "", "已重新连接到宿主")
			}
		} else if updateWire != nil && updateWire.dc.Transport() == inputDC.Transport() {
			epWorkers.Go(func() { updates.run(updateWire, updateStatus) })
		} else {
			updateStatus.Eligible = false
			updates.show(updateStatus, updateStatus.State, updateStatus.Message)
		}
		epWorkers.Add(1)
		go func() {
			defer epWorkers.Done()
			select {
			case t := <-incomingTrack:
				if err := readEpochVideo(epCtx, pli, pc.ID(), t, q, &stats, &tsMapper, &recovery.lastRTPNano, &recovery.firstSampleAt, &decoderNeedsKey, format, controlEpoch); err != nil && epCtx.Err() == nil {
					failEp(err)
				}
			case <-epCtx.Done():
			}
		}()

		// Steady state: WSS drops/reconnects do NOT tear down live UDP video or input.
		statsTick := time.NewTicker(5 * time.Second)
		rtpWatchTick := time.NewTicker(500 * time.Millisecond)
	steady:
		for {
			select {
			case <-sinkDone:
				statsTick.Stop()
				rtpWatchTick.Stop()
				return endSinkEpoch()

			case <-ctx.Done():
				statsTick.Stop()
				rtpWatchTick.Stop()
				epCancel()
				sendBye(rendezvous.ByeLocalClose)
				tearDownEpoch("local_close")
				return nil

			case sample, ok := <-load:
				if !ok {
					load = nil
				} else {
					pref.observeDecodeLoad(sample, time.Now())
				}

			case rejected := <-cfg.formatRejected:
				if rejected == epoch {
					break steady
				}

			case pkt := <-sourceBye:
				if bye, ok := pkt.(*rtcp.Goodbye); ok && len(bye.Sources) == 1 &&
					(format.Codec == rendezvous.VideoCodecAV1 && bye.Reason == av1EncoderFailed ||
						format.Chroma == rendezvous.Chroma444 && bye.Reason == hdrRequires420) {
					break steady
				}

			case <-watcher.Changes():
				statsTick.Stop()
				rtpWatchTick.Stop()
				epCancel()
				logf("controller network changed or recovered; reconnecting video with epoch=%d", epoch+1)
				tearDownEpoch("ip_changed")
				goto nextEpoch

			case failure := <-epFail:
				if format.ColorSpace == rendezvous.ColorSpaceHDR10 && errors.Is(failure, errSourceFormat) {
					break steady
				}
				statsTick.Stop()
				rtpWatchTick.Stop()
				if sinkExited.Load() {
					return endSinkEpoch()
				}
				if ctx.Err() != nil {
					sendBye(rendezvous.ByeLocalClose)
					tearDownEpoch("local_close")
					return nil
				}
				tearDownEpoch("link_lost")
				if updates.pending.Load() != nil {
					goto nextEpoch
				}
				// Wait out retry backoff while honoring any in-flight host BYE
				// (which may trail direct-LAN ICE/SCTP teardown over WSS) or an
				// immediate physical IP change.
				waitT := time.NewTimer(backoff)
				for {
					select {
					case <-sinkDone:
						waitT.Stop()
						return sinkResult()
					case <-ctx.Done():
						waitT.Stop()
						sendBye(rendezvous.ByeLocalClose)
						return nil
					case <-watcher.Changes():
						waitT.Stop()
						logf("controller video epoch=%d network recovered; reconnecting with epoch=%d", epoch, epoch+1)
						goto nextEpoch
					case msg := <-cfg.Client.Incoming():
						if msg.From == rec.DeviceID && msg.Envelope.Kind == rendezvous.KindBye && msg.Envelope.SessionID == sessionID {
							if rendezvous.VerifyEnvelope(msg.Envelope, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) == nil &&
								consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) == nil {
								waitT.Stop()
								end := acceptHostBye(msg.Envelope)
								if end == rendezvous.ByeReconnectTimeout || end == rendezvous.ByeHostUpdating {
									goto nextEpoch
								}
								if end == rendezvous.ByeLocalClose {
									logLine("session closed by host")
								}
								return end.cause()
							}
						}
					case <-waitT.C:
						logf("controller video epoch=%d link lost; reconnecting", epoch)
						goto nextEpoch
					}
				}

			case <-rtpWatchTick.C:
				if plan := updates.pending.Load(); plan != nil && !time.Now().Before(plan.expires) {
					statsTick.Stop()
					rtpWatchTick.Stop()
					updates.show(plan.status, "failed", "未收到宿主签名更新通知，已停止自动重连")
					tearDownEpoch("link_lost")
					return errUpdateReconnectTimeout
				}
				rtt := float64(0)
				if dtls := rx.Transport(); dtls != nil {
					if pair, ok := dtls.ICETransport().GetSelectedCandidatePairStats(); ok {
						rtt = pair.CurrentRoundTripTime * 1000
						summary.sample(rtt)
					}
				}
				if cfg.OnVideoMetrics != nil {
					cfg.OnVideoMetrics(stats.bytes.Load(), stats.skippedAUs.Load()+stats.notPresented.Load(), rtt)
				}
				now, resumeBy := time.Now(), displayClient.resumeBy.Load()
				pref.tickDecodeLoad(now)
				if format.ColorSpace == rendezvous.ColorSpaceHDR10 {
					if out, ok := cfg.hdrOutput(pref); !ok || !sameColorTarget(viewerOutput, out) {
						break steady
					}
				}
				reason := recovery.check(now, cfg.VideoRxTimeout, resumeBy, decoderNeedsKey.Load(), pli)
				if reason == "" && now.UnixNano() >= resumeBy && cfg.presentationStalled != nil && cfg.presentationStalled(epoch, now) {
					if format.Codec == rendezvous.VideoCodecAV1 || format.ColorSpace == rendezvous.ColorSpaceHDR10 {
						break steady
					}
					reason = "presentation_timeout"
				}
				if reason != "" {
					statsTick.Stop()
					rtpWatchTick.Stop()
					epCancel()
					logf("controller video epoch=%d reconnecting after %s", epoch, reason)
					tearDownEpoch(reason)
					goto nextEpoch
				}

			case <-statsTick.C:
				logLine(stats.report(start))

			case msg := <-cfg.Client.Incoming():
				if msg.From != rec.DeviceID {
					continue
				}
				env := msg.Envelope
				if colorBinding != nil && env.Kind == rendezvous.KindVideoFormatLost {
					// The binding verifies identity, the current selection and
					// epoch, and consumes the session nonce exactly once.
					if _, err := colorBinding.VerifyFormatLost(env, cfg.Now()); err == nil {
						break steady
					}
					continue
				}
				if rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil {
					continue
				}
				if env.SessionID != sessionID || consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
					continue
				}
				if env.Kind == rendezvous.KindBye {
					statsTick.Stop()
					rtpWatchTick.Stop()
					epCancel()
					end := acceptHostBye(env)
					if end == rendezvous.ByeHostUpdating {
						tearDownEpoch(rendezvous.ByeHostUpdating)
						goto nextEpoch
					}
					if end == rendezvous.ByeReconnectTimeout {
						tearDownEpoch("link_lost")
						goto nextEpoch
					}
					tearDownEpoch("peer_bye_" + string(end))
					if end == rendezvous.ByeLocalClose {
						logLine("session closed by host")
					}
					return end.cause()
				}
			}
		}
		// A verified format failure retires the decoder before any sync.
		statsTick.Stop()
		rtpWatchTick.Stop()
		tearDownEpoch("format_rejected")
		fallbackRequested = true
	nextEpoch:
		if plan := updates.pending.Load(); plan != nil {
			// Media may close before the signed terminal reaches signaling.
			// Do not change routing or send an OFFER on this SID while waiting.
			timer := time.NewTimer(time.Until(plan.expires))
		waitTerminal:
			for {
				select {
				case <-dialCtx.Done():
					timer.Stop()
					return nil
				case <-timer.C:
					updates.show(plan.status, "failed", "未收到宿主签名更新通知，已停止自动重连")
					return errUpdateReconnectTimeout
				case msg := <-cfg.Client.Incoming():
					env := msg.Envelope
					if msg.From != rec.DeviceID || env.SessionID != sessionID || env.Kind != rendezvous.KindBye ||
						rendezvous.VerifyEnvelope(env, peerPub, rec.DeviceID, cfg.Identity.DeviceID, cfg.Now()) != nil ||
						consumeSessionNonce(cfg.Client, guard, msg, cfg.Now()) != nil {
						continue
					}
					timer.Stop()
					end := acceptHostBye(env)
					if end != rendezvous.ByeHostUpdating {
						return end.cause()
					}
					break waitTerminal
				}
			}
		}
	}
}
