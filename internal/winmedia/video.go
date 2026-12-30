package winmedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"landremote/internal/av1"
	"landremote/internal/hostaccess"
	"landremote/internal/input"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"math"
	"math/bits"
	"sync/atomic"
	"time"
)

const Width, Height, FPS = 1280, 720, 60
const rawSize = Width * Height * 3 / 2
const MaxAU = 4 << 20
const Interval = time.Second / FPS

func drainInterval(fps int) time.Duration {
	return max(time.Millisecond, min(4*time.Millisecond, time.Second/time.Duration(max(1, fps))/2))
}
func encoderTick(drain, capture func() error) error {
	if err := drain(); err != nil {
		return err
	}
	if err := capture(); err != nil {
		return err
	}
	return drain()
}
func pushWithDrain(push func() (bool, error), drain func() error) (bool, error) {
	if accepted, err := push(); accepted || err != nil {
		return accepted, err
	}
	// Polling may collect a NeedInput event even when pop returns no sample.
	if err := drain(); err != nil {
		return false, err
	}
	return push()
}

// FrameBytes returns the size of a tightly packed NV12 frame, or zero for invalid dimensions.
func FrameBytes(w, h int) int {
	if w < 2 || h < 2 || w%2 != 0 || h%2 != 0 || w > math.MaxInt/h {
		return 0
	}
	y := w * h
	if y > math.MaxInt-y/2 {
		return 0
	}
	return y + y/2
}

// FitCaptureSize preserves native pixels when the source fits within the bounds.
func FitCaptureSize(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW < 2 || srcH < 2 || maxW < 2 || maxH < 2 {
		return 0, 0
	}
	scale := func(n, limit, original int) int {
		hi, lo := bits.Mul64(uint64(n), uint64(limit))
		q, _ := bits.Div64(hi, lo, uint64(original))
		return int(q)
	}
	w, h := srcW, srcH
	if srcW > maxW {
		w, h = maxW, scale(srcH, maxW, srcW)
	}
	if h > maxH {
		w, h = scale(srcW, maxH, srcH), maxH
	}
	return max(2, w&^1), max(2, h&^1)
}

const (
	MinFPSCap         = 15
	MaxFPSCap         = 240
	MaxH264Level      = 52
	FallbackH264Level = 51
)

func encoderLevel(limit int) int {
	if limit == 0 || limit >= MaxH264Level {
		return MaxH264Level
	}
	return FallbackH264Level
}
func CaptureFPS(w, h int) int { return CaptureFPSForLevel(w, h, MaxH264Level) }
func CaptureFPSForLevel(w, h, maxLevel int) int {
	if w < 2 || h < 2 || w > 3840 || h > 2160 || w%2 != 0 || h%2 != 0 {
		return 0
	}
	blocks := ((w + 15) / 16) * ((h + 15) / 16)
	if maxLevel >= MaxH264Level {
		return min(MaxFPSCap, 2073600/blocks)
	}
	return min(MaxFPSCap, 983040/blocks)
}

func dxgiAcquireTimeoutMs(fps int) int {
	if fps <= 0 {
		fps = FPS
	}
	return max(1, int(math.Round(1000/float64(fps)))/2)
}

// Commit the comparison image and refinement budget only on accepted input.
type capturePacer struct {
	pixels   []byte
	trailing int
	changed  bool
	last     time.Time
	pending  pendingCapture
}

// Only the capture thread touches this slot. Its timestamp remains the
// acquisition time even when input credit arrives on a later drain wake.
type pendingCapture struct {
	pixels []byte
	at     time.Time
	key    bool
}

func (p *pendingCapture) retain(raw []byte, at time.Time, key bool) {
	p.pixels = append(p.pixels[:0], raw...)
	p.at, p.key = at, key
}

func (p *pendingCapture) clear() { p.pixels = p.pixels[:0] }

type inputCounts struct{ due, accepted, busy uint64 }

func (c *inputCounts) record(accepted bool) {
	c.due++
	if accepted {
		c.accepted++
	} else {
		c.busy++
	}
}

func (p *capturePacer) due(now time.Time, raw []byte, delivered, key bool) bool {
	if delivered {
		p.pending.clear()
		p.changed = !bytes.Equal(raw, p.pixels)
	}
	return p.changed || key || p.trailing > 0 || now.Sub(p.last) >= 200*time.Millisecond
}
func (p *capturePacer) accepted(now time.Time, raw []byte) {
	p.pending.clear()
	if p.changed {
		p.pixels = append(p.pixels[:0], raw...)
		p.changed = false
		p.trailing = 2
	} else if p.trailing > 0 {
		p.trailing--
	}
	p.last = now
}

const keyRecoveryInterval = 10 * time.Second
const maxForceInputs = 16

// Input acceptance is not proof of an IDR. Count accepted attempts, not polls.
type keyRecovery struct {
	lastIDR  time.Time
	pending  bool
	attempts int
}

func (k *keyRecovery) request(now time.Time, pli bool) bool {
	k.pending = k.pending || pli || k.lastIDR.IsZero() || now.Sub(k.lastIDR) >= keyRecoveryInterval
	return k.pending
}
func (k *keyRecovery) accepted(forceErr error, log LogFunc) {
	if !k.pending {
		return
	}
	if forceErr != nil && k.attempts == 0 {
		log(forceErr.Error() + "; waiting for actual IDR")
	}
	k.attempts++
}
func (k *keyRecovery) needsRestart() bool { return k.attempts >= maxForceInputs }
func (k *keyRecovery) emitted(now time.Time, au []byte) bool {
	return k.emittedForCodec(now, "", au)
}
func sourceKeyFrame(codec string, au []byte) bool {
	if codec == "hevc" || codec == "av1" {
		_, usable := InspectKeyFrame(codec, au)
		return usable
	}
	return Keyframe(au)
}
func (k *keyRecovery) emittedForCodec(now time.Time, codec string, au []byte) bool {
	return k.emittedPicture(now, sourceKeyFrame(codec, au))
}
func (k *keyRecovery) emittedPicture(now time.Time, key bool) bool {
	if key {
		*k = keyRecovery{lastIDR: now}
		return true
	}
	return false
}

// Interpolate in pixels/second, so equal pixel rates always cost the same.
func TargetBitrate(w, h, fps int) uint32 {
	const low, mid, saturation = 1280 * 720 * 60, 1920 * 1080 * 60, 3840 * 2160 * 60
	const floor, ceiling = 4_000_000, 60_000_000
	if w < 2 || h < 2 || fps <= 0 {
		return floor
	}
	// Check before multiplying: even nonsensical dimensions saturate rather than wrap.
	if uint64(w) > saturation/uint64(h)/uint64(fps) {
		return ceiling
	}
	pixels := uint64(w) * uint64(h) * uint64(fps)
	switch {
	case pixels <= low:
		return uint32(max(floor, pixels*8_000_000/low))
	case pixels <= mid:
		return uint32(8_000_000 + (pixels-low)*7_000_000/(mid-low))
	default:
		return uint32(15_000_000 + (pixels-mid)*(ceiling-15_000_000)/(saturation-mid))
	}
}

var ErrWindowClosed = errors.New("local window closed")

// ErrCaptureLost means a capture session must be rebuilt for its existing target.
var ErrCaptureLost = errors.New("capture session unavailable")

// The selected target is absent or no longer usable; a fresh user choice is required.
var ErrSelectionRequired = errors.New("screen selection required")

// This check failed at the source. Preserve the original selection-required
// contract without conflating a desktop transition with a resized display.
var ErrOrdinaryDesktopUnavailable = fmt.Errorf("%w: ordinary desktop unavailable", ErrSelectionRequired)

// A sample contains a complete Annex B access unit or AV1 low-overhead temporal unit.
type Sample struct {
	Data  []byte
	Stamp uint32
}

// Pixel callbacks are synchronous. The buffer is reused on return; never persist it.
type FrameFunc func(nv12 []byte, presented bool)
type LogFunc func(string)

type ViewerMode uint8

const (
	ViewerReadOnly ViewerMode = iota
	ViewerControlSim
	ViewerControlLive
)

// ToggleAudioMute, BitrateStep, LockState and SendSAS are commands. With no
// command set, a zero Event.Kind denotes focus.
type ViewerEvent struct {
	ToggleAudioMute bool
	BitrateStep     *int
	LockState       *input.LockKeys
	SendSAS         bool
	Event           input.Event
	Focused         bool
}
type CapturePath uint8

const (
	CaptureUnknown CapturePath = iota
	CaptureDXGIVP
	CaptureDXGICPU
	CaptureGDIDIB
	CaptureWGCVP
	CaptureWGCCPU
)

func (p CapturePath) String() string {
	names := [...]string{"unknown", "dxgi-vp", "dxgi-cpu", "gdi-dib", "wgc-vp", "wgc-cpu"}
	if int(p) >= len(names) {
		return names[0]
	}
	return names[p]
}

type ActiveMediaStatus struct {
	Codec, Chroma                                        string
	Width, Height, EffectiveFPS, MaxFPSForRes, H264Level int
	BitrateBps                                           uint32
	CapturePath                                          CapturePath
	EncoderName                                          string
}
type SourceControl struct {
	// Set the complete negotiated selection for HDR. A zero value preserves
	// the existing VideoCodec and Chroma444 SDR controls.
	VideoFormat         rendezvous.VideoFormat
	VideoCodec          string // Negotiated codec. Empty selects H.264.
	Chroma444           bool   // Requires HEVC with full-resolution chroma.
	MaxH264Level        int
	OnMediaStatus       func(ActiveMediaStatus)
	FPSCap, EncoderMode *atomic.Uint32
	Bitrate             func() uint32 // nil or zero uses the source pixel-rate curve
	AutoBitrateCap      func() uint32 // optional limit on Auto only; zero means uncapped
	AutoFPSCap          func() uint32 // optional adaptive FPS limit from BWE; zero means uncapped
	Mode                ViewerMode
	Selected            func(input.Rect, input.CursorOwner) error
	// SelectedDesktop, when non-nil, attests the exact captured desktop kind
	// (UserDesktop or LoginScreen). When nil, only UserDesktop is eligible.
	SelectedDesktop func(hostaccess.Desktop, input.Rect, input.CursorOwner) error
	// Mobile capture publishes both the encoded picture and the verified
	// physical primary monitor. Geometry is immutable for each receipt epoch.
	SelectedGeometry func(hostaccess.Desktop, input.Rect, input.CursorOwner, input.Rect, int, int) error
	ObserveSource    func()
	Geometry         func(FrameTag) (media.SourceGeometry, bool)
	// AllowLoginDesktop explicitly opts into capturing LoginScreen (Winlogon)
	// when unattended login is authorized. Nil or false keeps ordinary-only mode.
	AllowLoginDesktop func() bool
	// Suspended invalidates prior input and presentation receipts. Selected is
	// called again with the first verified pixels from a recovered capture.
	Suspended func()
	// InputActivity returns the last successful desktop input injection.
	// Heartbeats and presentation receipts must not advance it.
	InputActivity func() time.Time
	// NeedsSelection reports geometry invalidated between source ticks.
	NeedsSelection func() bool
	Issue          func() (FrameTag, bool)
	Revoke         func() error
	Revoked        func() bool

	// HostControlsAvailable checks the local UI or headless daemon lifetime for
	// direct sharing. Nil or initially false selects the standalone host window.
	// Losing the managing UI or daemon during a headless capture stops the source.
	HostControlsAvailable func() bool
	// HeadlessDesktop stops direct capture if its manager is unavailable at startup.
	HeadlessDesktop bool
	// OnCaptureDamage runs synchronously on the media thread for each
	// fresh, verified desktop frame. Keep the callback nonblocking.
	OnCaptureDamage func(CaptureDamageStats)
}

// RevealViewer is a local request to foreground one existing window. It cannot
// create a session, enable input, or extend a presentation grant.
type RevealViewer func(context.Context) bool

// ViewerStats counts visible presents (including repaints) and full-frame CPU
// transfers, including uploads that did not ultimately produce a visible picture.
type ViewerStats struct {
	ZeroCopyPresents, CPUStagingReads, CPUStagingUploads, FallbackPresents uint64
}

type SinkControl struct {
	AudioLiveStats    func() (targetMs int, plcFrames, fecFrames uint64)
	FilesEnabled      func() bool
	Files             func(paths []string, inside bool, x, y int32) // nil paths request the native picker
	AudioEnabled      bool
	AudioMuted        *atomic.Bool // read-only applied state. Toggle only through OnToggleAudioMute.
	OnToggleAudioMute func() bool
	Window            func(RevealViewer)      // called on the sink thread after open, then with nil before destruction
	Cursor            func() input.CursorView // immutable snapshot, consumed only on the window thread
	BitrateStep       func(int)
	KeyboardActive    func() bool      // explicit interactive CLI opt-in + current presentation grant
	Visibility        func(bool) error // recheck an existing presentation; never issues a frame receipt

	Mode        ViewerMode
	Event       func(ViewerEvent) error
	TagReceived func() // on the sink thread, once per tagged AU; not proof of decoding or presentation
	Frame       func([]byte, bool, FrameTag, bool) error
	// MetadataOnly permits Frame to receive nil pixels on the GPU viewer path.
	MetadataOnly bool
	ViewerStats  func(ViewerStats) // final totals across decoder replacements
	RequestKey   func()
}

// Write a moving brightness band, a large decimal counter and a machine-readable
// counter. The receiver's tests read decoded pixels, not H.264 or RTP metadata.
var digits = [10][5]byte{{7, 5, 5, 5, 7}, {2, 6, 2, 2, 7}, {7, 1, 7, 4, 7}, {7, 1, 7, 1, 7}, {5, 5, 7, 1, 1}, {7, 4, 7, 1, 7}, {7, 4, 7, 5, 7}, {7, 1, 1, 1, 1}, {7, 5, 7, 5, 7}, {7, 5, 7, 1, 7}}

func Pattern(b []byte, n uint32) {
	for y := 0; y < Height; y++ {
		row := b[y*Width : (y+1)*Width]
		if y == 0 {
			for x := range row {
				row[x] = 36 + byte(((x+int(n%200)*9)%256)/3)
			}
		} else {
			copy(row, b[:Width])
		}
	}
	for i := Width * Height; i < len(b); i++ {
		b[i] = 128
	}
	rect := func(x, y, w, h int, v byte) {
		for j := y; j < y+h; j++ {
			r := b[j*Width+x : j*Width+x+w]
			for k := range r {
				r[k] = v
			}
		}
	}
	code := uint32(0xaf)<<24 | (n & 0xffffff)
	for i := 0; i < 32; i++ {
		v := byte(18)
		if code&(1<<i) != 0 {
			v = 232
		}
		rect(24+i*30, 24, 24, 32, v)
	}
	for pos := 5; pos >= 0; pos-- {
		d := digits[n%10]
		n /= 10
		for y, row := range d {
			for x := 0; x < 3; x++ {
				if row&(4>>x) != 0 {
					rect(70+pos*150+x*32, 230+y*32, 30, 30, 232)
				}
			}
		}
	}
}
func ReadCounter(b []byte) (uint32, bool) {
	if len(b) != rawSize {
		return 0, false
	}
	var v uint32
	for i := 0; i < 32; i++ {
		if b[40*Width+36+i*30] > 128 {
			v |= 1 << i
		}
	}
	return v & 0xffffff, v>>24 == 0xaf
}

var startCode = []byte{0, 0, 0, 1}

func prefix(b []byte) int {
	if bytes.HasPrefix(b, startCode) {
		return 4
	}
	if bytes.HasPrefix(b, []byte{0, 0, 1}) {
		return 3
	}
	return 0
}

// An avcC sequence header declares four-byte lengths for this encoder.
func splitAVC4(b []byte) ([][]byte, error) {
	var ns [][]byte
	for len(b) >= 4 {
		n := int(binary.BigEndian.Uint32(b))
		b = b[4:]
		if n < 1 || n > len(b) {
			return nil, errors.New("invalid length-prefixed video sample")
		}
		ns = append(ns, b[:n])
		b = b[n:]
	}
	if len(b) > 0 || len(ns) == 0 {
		return nil, errors.New("truncated length-prefixed video sample")
	}
	return ns, nil
}
func splitAnnexB(b []byte) ([][]byte, error) {
	if len(b) == 0 {
		return nil, errors.New("empty Annex B sample")
	}
	var ns [][]byte
	for len(b) > 0 {
		p := prefix(b)
		if p == 0 {
			return nil, errors.New("invalid Annex B boundary")
		}
		b = b[p:]
		at := bytes.Index(b, []byte{0, 0, 1})
		if at < 0 {
			if len(b) > 0 {
				ns = append(ns, b)
			}
			break
		}
		end := at
		if end > 0 && b[end-1] == 0 {
			end--
			at--
		}
		if end > 0 {
			ns = append(ns, b[:end])
		}
		b = b[at:]
	}
	return ns, nil
}
func Keyframe(b []byte) bool {
	ns, e := splitAnnexB(b)
	if e != nil {
		return false
	}
	for _, n := range ns {
		if n[0]&31 == 5 {
			return true
		}
	}
	return false
}

// InspectIDR distinguishes a type-5 NAL from an IDR that can start a fresh
// decoder. Our sender repeats the parameter sets before the slices of every
// IDR. Never borrow configuration from an earlier AU or transport epoch.
func InspectIDR(b []byte) (idr, usable bool) {
	ns, err := splitAnnexB(b)
	if err != nil {
		return false, false
	}
	var sps, pps, delta bool
	for _, u := range ns {
		switch u[0] & 31 {
		case 7:
			sps = u[0]&0x80 == 0 && validateSPS(u, MaxH264Level) == nil
			pps = false
		case 8:
			pps = sps && u[0]&0x80 == 0 && len(u) > 1
		case 1, 2, 3, 4:
			delta = true
		case 5:
			if !pps || delta || u[0]&0x80 != 0 || len(u) < 2 {
				return true, false
			}
			idr = true
		}
	}
	return idr, idr && !delta
}

func hevcType(u []byte) byte          { return (u[0] >> 1) & 63 }
func hevcRandomAccess(kind byte) bool { return kind >= 16 && kind <= 21 }
func validHEVCNAL(u []byte) bool {
	// Single-layer stream. Exclude forbidden_zero_bit and temporal_id_plus1 == 0.
	return len(u) >= 3 && u[0]&0x81 == 0 && u[1]>>3 == 0 && u[1]&7 != 0
}

// InspectStrictHEVCRestart checks a self-contained IDR at a recovery boundary.
// The legacy InspectKeyFrame keeps its broader IRAP semantics.
func InspectStrictHEVCRestart(au []byte, limits HEVCStreamLimits) (HEVCStreamInfo, bool) {
	var inspector HEVCRestartInspector
	info, err := inspector.Inspect(au, limits)
	return info, err == nil && info.StrictIDR
}

// InspectKeyFrame requires in-band configuration before the first picture.
func InspectKeyFrame(codec string, au []byte) (isKey, usable bool) {
	if codec == "av1" {
		key, usable, err := av1.InspectTemporalUnit(au)
		if errors.Is(err, av1.ErrUnsupported) {
			key, _, err = hdrAV1Frame(au, 0, 0, false)
			return key, key && err == nil
		}
		return key, usable
	}
	if codec == "" || codec == "h264" {
		return InspectIDR(au)
	}
	if codec != "hevc" || len(au) > MaxAU {
		return false, false
	}
	units, err := splitAnnexB(au)
	if err != nil {
		return false, false
	}
	var sets byte
	valid := true
	for _, u := range units {
		if !validHEVCNAL(u) {
			valid = false
			continue
		}
		k := hevcType(u)
		switch {
		case k >= 32 && k <= 34:
			sets |= 1 << (k - 32)
		case hevcRandomAccess(k):
			isKey = true
			valid = valid && sets == 7
		case k <= 31:
			valid = false
		}
	}
	return isKey, isKey && valid
}

type normalizer struct {
	codec         string
	maxLevel      int
	vps, sps, pps []byte
	avc4          bool
}

func validateSPS(u []byte, limit int) error {
	if len(u) < 4 {
		return errors.New("truncated encoder SPS")
	}
	// High profile can decode Main and Constrained Baseline, not arbitrary
	// Baseline-only tools. constraint_set1_flag asserts Main compatibility.
	compatible := u[1] == 100 || u[1] == 77 || (u[1] == 66 && u[2]&0x40 != 0)
	if !compatible || int(u[3]) > limit || u[3] == 0 {
		return fmt.Errorf("encoder SPS %02x%02x%02x is incompatible with level limit %d", u[1], u[2], u[3], limit)
	}
	return nil
}

func (n *normalizer) remember(u []byte) error {
	if n.codec == "hevc" {
		if !validHEVCNAL(u) {
			return errors.New("invalid HEVC NAL")
		}
		switch hevcType(u) {
		case 32:
			n.vps = append(n.vps[:0], u...)
		case 33:
			n.sps = append(n.sps[:0], u...)
		case 34:
			n.pps = append(n.pps[:0], u...)
		}
		return nil
	}
	switch u[0] & 31 {
	case 7:
		limit := MaxH264Level
		if n.maxLevel != 0 {
			limit = min(limit, n.maxLevel)
		}
		if err := validateSPS(u, limit); err != nil {
			return err
		}
		n.sps = append(n.sps[:0], u...)
	case 8:
		n.pps = append(n.pps[:0], u...)
	}
	return nil
}
func (n *normalizer) header(b []byte) error {
	if n.codec == "av1" {
		// Never use an out-of-band sequence header to repair a random access point.
		return nil
	}
	n.avc4 = false // Native byte-stream samples unless the sequence header specifies AVC.
	if len(b) == 0 {
		return nil
	}
	if b[0] != 1 {
		ns, e := splitAnnexB(b)
		if e != nil {
			return e
		}
		for _, u := range ns {
			if err := n.remember(u); err != nil {
				return err
			}
		}
		return nil
	}
	if n.codec == "hevc" {
		return n.hvcc(b)
	}
	if len(b) < 7 || b[4]&3 != 3 {
		return fmt.Errorf("unsupported AVC configuration")
	}
	count := int(b[5] & 31)
	b = b[6:]
	for group := 0; group < 2; group++ {
		if group == 1 {
			if len(b) < 1 {
				return errors.New("missing PPS count")
			}
			count = int(b[0])
			b = b[1:]
		}
		for i := 0; i < count; i++ {
			if len(b) < 2 {
				return errors.New("truncated AVC config")
			}
			l := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			if l == 0 || l > len(b) {
				return errors.New("bad AVC parameter set")
			}
			if err := n.remember(b[:l]); err != nil {
				return err
			}
			b = b[l:]
		}
	}
	n.avc4 = true
	return nil
}
func (n *normalizer) sample(b []byte) ([]byte, error) {
	if n.codec == "av1" {
		key, usable, err := av1.InspectTemporalUnit(b)
		if err != nil {
			return nil, err
		}
		if key && !usable {
			return nil, errors.New("AV1 keyframe missing in-band sequence header")
		}
		// The next encoder pop overwrites b. The consumer owns each sample.
		return bytes.Clone(b), nil
	}
	split := splitAnnexB
	if n.avc4 {
		split = splitAVC4
	}
	ns, e := split(b)
	if e != nil {
		return nil, e
	}
	if n.codec == "hevc" {
		if len(ns) == 0 {
			return nil, errors.New("empty HEVC access unit")
		}
		return n.hevcSample(ns)
	}
	isIDR := false
	for _, u := range ns {
		if err := n.remember(u); err != nil {
			return nil, err
		}
		isIDR = isIDR || u[0]&31 == 5
	}
	out := make([]byte, 0, len(b)+128)
	add := func(u []byte) { out = append(out, startCode...); out = append(out, u...) }
	if isIDR {
		if len(n.sps) == 0 || len(n.pps) == 0 {
			return nil, errors.New("IDR missing H.264 parameter sets")
		}
		// Keep an access unit delimiter first, as for HEVC. Inserting
		// SPS/PPS ahead of it can make the Windows decoder split the
		// sample and synthesize a timestamp that has no receipt.
		if ns[0][0]&31 == 9 {
			add(ns[0])
			ns = ns[1:]
		}
		add(n.sps)
		add(n.pps)
	}
	for _, u := range ns {
		if u[0]&31 != 7 && u[0]&31 != 8 {
			add(u)
		}
	}
	return out, nil
}

// HEVCDecoderConfigurationRecord with four-byte NAL lengths.
func (n *normalizer) hvcc(b []byte) error {
	bad := errors.New("invalid HEVC configuration")
	if len(b) < 23 || b[21]&3 != 3 {
		return bad
	}
	arrays := int(b[22])
	b = b[23:]
	for range arrays {
		if len(b) < 3 {
			return bad
		}
		kind, count := b[0]&63, int(binary.BigEndian.Uint16(b[1:]))
		b = b[3:]
		for range count {
			if len(b) < 2 {
				return bad
			}
			size := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			if size < 3 || size > len(b) || hevcType(b) != kind {
				return bad
			}
			if err := n.remember(b[:size]); err != nil {
				return err
			}
			b = b[size:]
		}
	}
	if len(b) != 0 {
		return bad
	}
	n.avc4 = true
	return nil
}

func (n *normalizer) hevcSample(units [][]byte) ([]byte, error) {
	var out []byte
	var key, slice bool
	for _, u := range units {
		if !validHEVCNAL(u) {
			return nil, errors.New("invalid HEVC NAL")
		}
		k := hevcType(u)
		if k >= 32 && k <= 34 {
			// Never repair a picture with parameter sets from a later picture.
			if slice {
				return nil, errors.New("HEVC parameter set after slice")
			}
			if err := n.remember(u); err != nil {
				return nil, err
			}
		} else if k <= 31 {
			if slice && key != hevcRandomAccess(k) {
				return nil, errors.New("mixed HEVC pictures")
			}
			key, slice = hevcRandomAccess(k), true
		}
	}
	if !slice {
		return nil, nil
	}
	if key {
		if len(n.vps) == 0 || len(n.sps) == 0 || len(n.pps) == 0 {
			return nil, errors.New("HEVC keyframe missing parameter sets")
		}
		if hevcType(units[0]) == 35 { // access unit delimiter always comes first
			out = addNAL(out, units[0])
			units = units[1:]
		}
		out = addNAL(out, n.vps)
		out = addNAL(out, n.sps)
		out = addNAL(out, n.pps)
	}
	for _, u := range units {
		if k := hevcType(u); k < 32 || k > 34 {
			out = addNAL(out, u)
		}
	}
	if len(out) > MaxAU {
		return nil, errors.New("oversized HEVC sample")
	}
	return out, nil
}
