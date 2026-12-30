//go:build windows && cgo

// Package winmedia wraps the thread-affine Windows video APIs. Desktop mode
// binds the primary monitor; picker mode uses the chosen item. Neither persists frames.
package winmedia

/*
#cgo CXXFLAGS: -std=c++17 -O2 -fno-exceptions -fno-rtti
#cgo LDFLAGS: -limm32 -ldwmapi -lmfuuid -ld3d11 -ldxgi -lole32 -loleaut32 -luuid -lapi-ms-win-core-winrt-l1-1-0 -lapi-ms-win-core-winrt-string-l1-1-0 -luser32 -lgdi32
#include "media.h"
#include "nvenc_abi.hpp"
#include "decode_surface.h"
*/
import "C"
import (
	"errors"
	"fmt"
	"landremote/internal/input"
	"landremote/internal/wininput"
	"os"
	"runtime"
	"strings"
	"time"
	"unsafe"
)

const (
	Available     = true
	targetChanged = C.LR_E_TARGET_CHANGED
)

// Array types must be identical at compile time; no storage or runtime check.
var (
	_ *[Width]byte   = (*[C.LR_FRAME_WIDTH]byte)(nil)
	_ *[Height]byte  = (*[C.LR_FRAME_HEIGHT]byte)(nil)
	_ *[FPS]byte     = (*[C.LR_FPS]byte)(nil)
	_ *[rawSize]byte = (*[C.LR_FRAME_BYTES]byte)(nil)
)

type mediaStatus uint32

func (hr mediaStatus) Error() string { return fmt.Sprintf("HRESULT 0x%08x", uint32(hr)) }

func status(op string, hr C.int32_t) error {
	if hr < 0 {
		return fmt.Errorf("%s (%w)", op, mediaStatus(hr))
	}
	return nil
}
func start() error {
	runtime.LockOSThread()
	if err := status("initialize Windows media", C.lr_start()); err != nil {
		runtime.UnlockOSThread()
		return err
	}
	return nil
}
func stop() {
	C.lr_stop()
	C.lr_retry_desktop_restore()
	runtime.UnlockOSThread()
}

type streamFormat struct {
	codec string
	bgra  bool
}

func (f streamFormat) native() (C.int, C.int) {
	chroma := C.int(C.LR_CHROMA_420)
	if f.bgra {
		chroma = C.LR_CHROMA_444
	}
	switch f.codec {
	case "av1":
		return C.LR_VIDEO_CODEC_AV1, chroma
	case "hevc":
		return C.LR_VIDEO_CODEC_HEVC, chroma
	}
	return C.LR_VIDEO_CODEC_H264, chroma
}

func (f streamFormat) maxFPS(w, h, level int) int {
	if f.codec != "hevc" && f.codec != "av1" {
		return CaptureFPSForLevel(w, h, level)
	}
	if w > 3840 || h > 2160 || FrameBytes(w, h) == 0 {
		return 0
	}
	return MaxFPSCap
}

func (f streamFormat) inputBytes(w, h int) int {
	if f.bgra {
		return w * h * 4
	}
	return FrameBytes(w, h)
}

type transform struct {
	gpu           *C.LRGPUEncoder
	frame         C.LRGPUFrameV1 // dimensions and generation only, no retained texture
	bgra          bool
	Level, FPS    int
	targetBitrate uint32
	p             *C.LRCodec
	nv            *C.LRNVEncoder
	device        unsafe.Pointer // actual D3D11 device, retained by the native encoder
	surfaceMode   bool
	Name          string
	forceErr      error
	bitrateLimit  uint32 // negotiated profile/level ceiling for this encoder
	hwFallback    uint32 // HRESULT of hardware setup when automatic selection fell back
}

func (w *window) surfaceDecoder() (*transform, error) {
	return (streamFormat{codec: "h264"}).openSurfaceDecoder(unsafe.Pointer(C.lr_viewer_video_device(w.p)))
}

func (f streamFormat) openSurfaceDecoder(dev unsafe.Pointer) (*transform, error) {
	if dev == nil {
		return nil, errors.New("hardware video processor unavailable")
	}
	var name [640]C.char
	var p *C.LRCodec
	codec, chroma := f.native()
	if err := status("open shared-device decoder", C.lr_open_surface_decoder_ex((*C.struct_ID3D11Device)(dev), codec, chroma, &p, &name[0], C.int(len(name)))); err != nil {
		return nil, err
	}
	if f.codec == "av1" && C.lr_codec_is_hardware(p) == 0 {
		C.lr_free_codec(p)
		return nil, errors.New("AV1 requires a DXVA decoder")
	}
	return &transform{p: p, Name: C.GoString(&name[0]), surfaceMode: true}, nil
}

type surfaceLease = C.LRDecodedSurface

func releaseSurface(lease *surfaceLease) { C.lr_release_surface(lease) }

func (e *transform) readFrame(b []byte, lease *surfaceLease) (decodedFrame, error) {
	if !e.surfaceMode {
		return e.popFrame(b)
	}
	hr := C.lr_pop_surface(e.p, lease)
	if hr != 0 {
		return decodedFrame{}, status("lease decoded NV12 surface", hr)
	}
	w, h := int(lease.width), int(lease.height)
	return decodedFrame{n: FrameBytes(w, h), w: w, h: h, ts: int64(lease.time_100ns), surface: true}, nil
}

func (e *transform) stagingReads() uint64 {
	var t C.LRDecodeTransfers
	C.lr_decode_transfers(e.p, &t)
	return uint64(t.cpu_readbacks)
}

func codec(enc bool) (*transform, error) { return openCodec(enc, true) }
func openCodec(enc, allowHW bool) (*transform, error) {
	if enc {
		return openEncoder(Width, Height, FPS, TargetBitrate(Width, Height, FPS), allowHW)
	}
	return openTransform(0, 0, 0, 0, 0, allowHW, 0)
}
func openEncoder(w, h, fps int, bitrate uint32, allowHW bool) (*transform, error) {
	return openEncoderLevel(w, h, fps, bitrate, allowHW, MaxH264Level)
}

var errNVENCUnsupported = errors.New("NVENC unavailable on the selected adapter")

func openNVEncoder(w, h, fps int, bitrate uint32, level int, device unsafe.Pointer) (*transform, error) {
	return (streamFormat{}).openNVEncoder(w, h, fps, bitrate, level, device)
}
func (f streamFormat) openNVEncoder(w, h, fps int, bitrate uint32, level int, device unsafe.Pointer) (*transform, error) {
	if f.codec == "av1" {
		if f.bgra {
			return nil, errors.New("AV1 requires NV12 input")
		}
		level = 0 // AV1 selects its own level, independent of MaxH264Level.
	}
	limit := uint32(300 * Mbps)
	maxFPS := f.maxFPS(w, h, encoderLevel(level))
	if (f.codec == "" || f.codec == "h264") && level == 42 && maxFPS > 0 {
		limit = 62_500_000
		blocks := ((w + 15) / 16) * ((h + 15) / 16)
		if blocks > 8704 {
			maxFPS = 0
		} else {
			maxFPS = min(maxFPS, 522240/blocks)
		}
	}
	if fps <= 0 || fps > maxFPS {
		return nil, fmt.Errorf("invalid NVENC dimensions or frame rate %dx%d@%d", w, h, fps)
	}
	target := resolveBitrate(TargetBitrate(w, h, fps), bitrate)
	var p *C.LRNVEncoder
	codec, chroma := f.native()
	hr := C.lr_nvenc_open_ex(device, codec, chroma, C.int(w), C.int(h), C.int(fps), C.uint32_t(min(target, limit)),
		C.uint32_t(min(PeakBitrate(target), limit)), C.int(level), &p)
	if uint32(hr) == 0x887a0004 {
		return nil, errNVENCUnsupported
	}
	if err := status("open NVENC", hr); err != nil {
		return nil, err
	}
	if level == 0 && (f.codec == "" || f.codec == "h264") {
		level = MaxH264Level
	}
	return &transform{bgra: f.bgra, nv: p, device: C.lr_nvenc_device(p), Name: "hardware (NVENC)", Level: level, FPS: fps,
		targetBitrate: target, bitrateLimit: limit}, nil
}

func openEncoderWithDevice(w, h, fps int, bitrate uint32, allowHW bool, level int, device unsafe.Pointer) (*transform, error) {
	return (streamFormat{}).openEncoderWithDevice(w, h, fps, bitrate, allowHW, level, device)
}

func (f streamFormat) openEncoderWithDevice(w, h, fps int, bitrate uint32, allowHW bool, level int, device unsafe.Pointer) (*transform, error) {
	if allowHW {
		if enc, err := f.openNVEncoder(w, h, fps, bitrate, level, device); err == nil || f.bgra || f.codec == "av1" {
			return enc, err
		}
	}
	return f.openMFT(w, h, fps, bitrate, allowHW, level)
}

func (f streamFormat) openMFT(w, h, fps int, bitrate uint32, allowHW bool, level int) (*transform, error) {
	if f.codec == "av1" {
		return nil, errors.New("AV1 encoding requires hardware NVENC")
	}
	if f.bgra {
		return nil, errors.New("HEVC 4:4:4 requires NVENC BGRA input")
	}
	if f.codec != "hevc" {
		return openEncoderLevel(w, h, fps, bitrate, allowHW, level)
	}
	target := resolveBitrate(TargetBitrate(w, h, fps), bitrate)
	return f.openTransform(1, w, h, fps, target, allowHW, 0)
}
func (e *transform) supportsZeroCopy(device unsafe.Pointer) bool {
	return (e.nv != nil || e.gpu != nil) && device != nil && device == e.device
}
func (e *transform) reconfigure(fps int, bitrate uint32) (bool, error) {
	if e.gpu != nil {
		rate := nativeHDRRate(fps, bitrate)
		hr := C.lr_gpu_encoder_reconfigure(e.gpu, &rate)
		if hr != 0 {
			return false, status("reconfigure P010 encoder", hr)
		}
		e.FPS, e.targetBitrate = fps, uint32(rate.target_bps)
		return true, nil
	}
	if e.nv == nil {
		return false, nil
	}
	err := status("reconfigure NVENC", C.lr_nvenc_reconfigure(e.nv, C.int(fps), C.uint32_t(min(bitrate, e.bitrateLimit)),
		C.uint32_t(min(PeakBitrate(bitrate), e.bitrateLimit))))
	if err == nil {
		e.FPS, e.targetBitrate = fps, bitrate
	}
	return err == nil, err
}
func openEncoderLevel(w, h, fps int, bitrate uint32, allowHW bool, level int) (*transform, error) {
	level = encoderLevel(level)
	if limit := CaptureFPSForLevel(w, h, level); fps <= 0 || fps > limit {
		return nil, fmt.Errorf("encoder %dx%d@%d outside capture contract (limit %d fps)", w, h, fps, limit)
	}
	attempt := func(level, fps int) (*transform, error) {
		target := resolveBitrate(TargetBitrate(w, h, fps), bitrate)
		return openTransform(1, w, h, fps, target, allowHW, level)
	}
	enc, err := attempt(level, fps)
	if err != nil && level == MaxH264Level {
		return attempt(FallbackH264Level, min(fps, CaptureFPSForLevel(w, h, FallbackH264Level)))
	}
	return enc, err
}
func openTransform(mode, w, h, fps int, bitrate uint32, allowHW bool, level int) (*transform, error) {
	return (streamFormat{codec: "h264"}).openTransform(mode, w, h, fps, bitrate, allowHW, level)
}

func (f streamFormat) openTransform(mode, w, h, fps int, bitrate uint32, allowHW bool, level int) (*transform, error) {
	var hw int
	if allowHW {
		hw = 1
	}
	var bitrateLimit C.uint32_t
	var hwFallback C.int32_t
	var name [640]C.char
	var p *C.LRCodec
	codec, chroma := f.native()
	err := status("open "+f.codec+" MFT", C.lr_codec_ex(codec, chroma, C.int(mode), C.int(w), C.int(h), C.int(fps),
		C.uint32_t(bitrate), C.uint32_t(PeakBitrate(bitrate)), C.int(level), C.int(hw), &p, &name[0], C.int(len(name)), &hwFallback, &bitrateLimit))
	if err != nil {
		return nil, err
	}
	nameInfo := C.GoString(&name[0])
	if hwFallback != 0 {
		nameInfo += fmt.Sprintf(" (hardware fallback 0x%08x)", uint32(hwFallback))
	}
	return &transform{p: p, Name: nameInfo, Level: level, FPS: fps, targetBitrate: bitrate, hwFallback: uint32(hwFallback), bitrateLimit: uint32(bitrateLimit)}, nil
}
func (e *transform) close() {
	if e.gpu != nil {
		C.lr_gpu_encoder_free(e.gpu)
		e.gpu = nil
	}
	C.lr_nvenc_close(e.nv)
	C.lr_free_codec(e.p)
	e.nv, e.device, e.p = nil, nil, nil
}
func bytesPtr(b []byte) *C.uint8_t { return (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(b))) }
func (e *transform) push(b []byte, ts int64, key bool) (bool, error) {
	return e.pushCounted(b, ts, key, nil)
}
func (e *transform) hasInputCredit() bool {
	if e.gpu != nil {
		return C.lr_gpu_encoder_has_credit(e.gpu) != 0
	}
	return e.nv != nil || C.lr_has_input_credit(e.p) != 0
}
func (e *transform) pushCounted(b []byte, ts int64, key bool, stats *captureStats) (bool, error) {
	if e.gpu != nil {
		return false, errors.New("P010 input requires a GPU surface")
	}
	if len(b) == 0 {
		return false, fmt.Errorf("empty sample")
	}
	var k C.int
	if key {
		k = 1
	}
	if e.nv != nil {
		if e.bgra {
			h := C.lr_nvenc_push_bgra(e.nv, bytesPtr(b), C.size_t(len(b)), C.int64_t(ts), k)
			return h == 0, status("upload and encode BGRA", h)
		}
		h := C.lr_nvenc_push(e.nv, bytesPtr(b), C.size_t(len(b)), C.int64_t(ts), k)
		return h == 0, status("upload and encode NV12", h)
	}
	var forceStatus C.int32_t
	h := C.lr_push(e.p, bytesPtr(b), C.int(len(b)), C.int64_t(ts), k, &forceStatus)
	if stats != nil {
		switch h {
		case C.LR_NO_CREDIT:
			stats.noCredit++
		case C.LR_NOT_ACCEPTING:
			stats.notAccepting++
		}
	}
	e.forceErr = status("encoder ForceKeyFrame", forceStatus)
	return h == 0, status("submit media sample", h)
}
func (e *transform) pushSurface(tex unsafe.Pointer, ts int64, key bool, stats *captureStats) (bool, error) {
	var k C.int
	if key {
		k = 1
	}
	var hr C.int32_t
	if e.gpu != nil {
		frame := e.frame
		frame.texture = tex
		hr = C.lr_gpu_encoder_push(e.gpu, &frame, C.int64_t(ts), C.uint32_t(k))
	} else {
		hr = C.lr_nvenc_push_surface(e.nv, tex, C.int64_t(ts), k)
	}
	if hr == 0 && stats != nil {
		stats.zeroCopy++
	}
	return hr == 0, status("encode D3D11 surface", hr)
}
func (e *transform) pop(b []byte) (int, int64, error) {
	if e.gpu != nil {
		var ts C.int64_t
		var n C.uint32_t
		hr := C.lr_gpu_encoder_pop(e.gpu, bytesPtr(b), C.uint32_t(len(b)), &n, &ts)
		if hr != 0 {
			return 0, 0, status("read P010 bitstream", hr)
		}
		if n == 0 || uint64(n) > uint64(len(b)) {
			return 0, 0, errors.New("invalid GPU bitstream length")
		}
		return int(n), int64(ts), nil
	}
	if e.nv != nil {
		var ts C.int64_t
		var n C.int
		hr := C.lr_nvenc_pop(e.nv, bytesPtr(b), C.int(len(b)), &n, &ts)
		return int(n), int64(ts), status("read NVENC bitstream", hr)
	}
	f, err := e.popFrame(b)
	return f.n, f.ts, err
}

type decodedFrame struct {
	n, w, h   int
	ts        int64
	needSpace bool
	surface   bool
}

func (e *transform) popFrame(b []byte) (decodedFrame, error) {
	var ts C.int64_t
	var n, w, h C.int
	hr := C.lr_pop(e.p, bytesPtr(b), C.int(len(b)), &n, &ts, &w, &h)
	needSpace := uint32(hr) == 0xc00d36b1 && w > 0 && h > 0 && int(n) > len(b) // MF_E_BUFFERTOOSMALL
	f := decodedFrame{n: int(n), w: int(w), h: int(h), ts: int64(ts), needSpace: needSpace, surface: hr == C.LR_DXGI_FRAME}
	if needSpace {
		return f, nil
	}
	return f, status("read media sample", hr)
}
func (e *transform) header() ([]byte, error) {
	b := make([]byte, 4096)
	if e.gpu != nil {
		var n C.uint32_t
		hr := C.lr_gpu_encoder_header(e.gpu, bytesPtr(b), C.uint32_t(len(b)), &n)
		if hr != 0 {
			return nil, status("P010 parameter sets", hr)
		}
		return b[:n], nil
	}
	var n C.int
	var h C.int32_t
	if e.nv != nil {
		h = C.lr_nvenc_header(e.nv, bytesPtr(b), C.int(len(b)), &n)
	} else {
		h = C.lr_header(e.p, bytesPtr(b), C.int(len(b)), &n)
	}
	if err := status("encoder parameter sets", h); err != nil {
		return nil, err
	}
	return b[:n], nil
}

type window struct {
	p          *C.LRWindow
	surfaceTag FrameTag // receipt metadata for the native retained lease
	hasSurface bool
}

func (w *window) stats(reads uint64) ViewerStats {
	var t C.LRViewerTransfers
	C.lr_viewer_transfers(w.p, &t)
	return ViewerStats{uint64(t.surface_presents), reads, uint64(t.cpu_uploads), uint64(t.byte_presents)}
}

func (w *window) presentSurface(lease *surfaceLease, tag FrameTag) (bool, error) {
	hr := C.lr_present_surface(w.p, lease)
	w.hasSurface = hr >= 0
	if !w.hasSurface {
		tag = FrameTag{}
	}
	w.surfaceTag = tag
	return hr == 0, status("present decoder surface", hr)
}

func (w *window) retireSurface() {
	C.lr_retire_surface(w.p)
	w.surfaceTag = FrameTag{}
	w.hasSurface = false
}

func (w *window) needsRepaint() bool { return C.lr_surface_needs_repaint(w.p) != 0 }
func (w *window) recheckSurface() (bool, error) {
	hr := C.lr_recheck_surface(w.p)
	return hr == 0, status("recheck decoder surface", hr)
}
func (w *window) recoverDevice() error {
	return status("recreate viewer device", C.lr_recover_viewer(w.p))
}

const (
	viewerWindow      = C.LR_VIEWER
	sharingWindow     = C.LR_SHARE
	pickerCheckWindow = C.LR_PICKER_CHECK
)

func openWindow(role int) (*window, error) {
	var p *C.LRWindow
	if e := status("open LandRemote window", C.lr_window(&p, C.int(role))); e != nil {
		return nil, e
	}
	return &window{p: p}, nil
}
func openDirectShareWindow(mode ViewerMode) (*window, error) {
	var p *C.LRWindow
	if e := status("open LandRemote window", C.lr_direct_share_window(&p, C.int(mode))); e != nil {
		return nil, e
	}
	return &window{p: p}, nil
}

// WGC still owns a Windows message queue without a standalone host HWND.
func pumpMessages(w *window) bool {
	if w == nil {
		return C.lr_pump(nil) != 0
	}
	return w.alive()
}
func (w *window) alive() bool                 { return C.lr_pump(w.p) != 0 }
func (w *window) reveal() bool                { return C.lr_reveal_viewer(w.p) != 0 }
func (w *window) takeChooseClick() int        { return int(C.lr_take_choose_click(w.p)) }
func (w *window) markSharing(mode ViewerMode) { C.lr_mark_sharing_mode(w.p, C.int(mode)) }
func (w *window) markRevoked()                { C.lr_mark_revoked(w.p) }
func (w *window) takeRevokeClick() bool       { return C.lr_take_revoke_click(w.p) != 0 }
func (w *window) showMark(mark uint64)        { C.lr_show_display_mark(w.p, C.uint64_t(mark)) }
func (w *window) seesMark(c *capture, nv []byte) (bool, error) {
	h := C.lr_display_mark_visible(w.p, c.p, bytesPtr(nv))
	return h == 1, status("cannot verify physical screen coordinates for display mark", C.int32_t(h))
}
func openViewer(mode ViewerMode) (*window, error) {
	switch mode {
	case ViewerReadOnly:
		return openWindow(viewerWindow)
	case ViewerControlSim:
		return openWindow(C.LR_VIEWER_SIM)
	case ViewerControlLive:
		return openWindow(C.LR_VIEWER_LIVE)
	}
	return nil, errors.New("unknown viewer mode")
}

func (w *window) syncAudioMute(muted bool) {
	var state C.int
	if muted {
		state = 1
	}
	C.lr_viewer_audio(w.p, state)
}

// Snapshot the wire scan table before the keyboard hook decides which keys to consume.
func (w *window) configureKeyboard() {
	var keys [768]byte
	for i := range 512 {
		if _, ok := wininput.ScanToHIDUsage(uint8(i), i >= 256, 0); ok {
			keys[i] = 1
		}
	}
	for i := range 256 {
		if _, ok := wininput.ScanToHIDUsage(0, false, uint16(i)); ok {
			keys[512+i] = 1
		}
	}
	C.lr_keyboard_map(w.p, bytesPtr(keys[:]))
}
func (w *window) captureKeyboard(on bool) bool {
	var v C.int
	if on {
		v = 1
	}
	return C.lr_keyboard_active(w.p, v) != 0
}
func (w *window) drain(emit func(ViewerEvent) error) error {
	var r C.LREvent
	for {
		switch C.lr_next_event(w.p, &r) {
		case 0:
			return nil
		case -1:
			return errors.New("viewer input overflow; stopping control")
		}
		var v ViewerEvent
		e := &v.Event
		switch r.kind {
		case C.LR_FOCUS:
			v.Focused = r.down != 0
		case C.LR_LOCKS:
			locks := input.LockKeys(r.code)
			v.LockState = &locks
		case C.LR_TOGGLE_AUDIO_MUTE:
			v.ToggleAudioMute = true
		case C.LR_BITRATE:
			dir := int(r.code)
			v.BitrateStep = &dir
		case C.LR_SAS:
			v.SendSAS = true
		case C.LR_KEY:
			u, ok := wininput.ScanToHIDUsage(uint8(r.code), r.extended != 0, uint16(r.vkey))
			if !ok {
				continue
			}
			e.Kind, e.Code, e.Down = input.Key, u, r.down != 0
		case C.LR_BUTTON:
			e.Kind, e.Code, e.Down = input.Button, uint16(r.code), r.down != 0
		case C.LR_ABSOLUTE:
			e.Kind = input.Absolute
		case C.LR_WHEEL:
			e.Kind = input.Wheel
		default:
			return errors.New("unknown viewer event")
		}
		e.X, e.Y = int32(r.x), int32(r.y)
		if err := emit(v); err != nil {
			return err
		}
	}
}
func (w *window) present(b []byte, width, height int) (bool, error) {
	h := C.lr_present(w.p, bytesPtr(b), C.size_t(len(b)), C.int(width), C.int(height))
	switch uint32(h) {
	case 0x887a0005, 0x887a0007:
		return false, status("D3D11 viewer device removed/reset", h)
	}
	return h == 0, status("D3D11 render/present", h)
}
func (w *window) recheckPresented(b []byte, width, height int) (bool, error) {
	h := C.lr_recheck_presented(w.p, bytesPtr(b), C.size_t(len(b)), C.int(width), C.int(height))
	return h == 0, status("recheck presented picture", h)
}
func (w *window) close() { C.lr_free_window(w.p) }

type captureStats struct {
	frames                                     [6]uint64
	skips, grabs, zeroCopy                     uint64
	grabNs                                     uint64
	path                                       CapturePath
	cursorInVideo                              bool
	dxgiTimeout, dxgiAccum                     uint64
	changed, equal                             uint64
	changedInputs, repeatInputs                inputCounts
	noCredit, notAccepting                     uint64
	wakeLate                                   uint64
	maxWake                                    time.Duration
	dibReason                                  string
	pointerVisible, mouseUpdated, cursorInfoOK bool
	cursorFlags                                uint32
}

func (c *capture) takeStats() captureStats {
	var s C.LRCaptureStats
	C.lr_capture_take_stats(c.p, &s)
	r := captureStats{skips: uint64(s.pointerSkip), grabs: uint64(s.grabs), grabNs: uint64(s.grabNs), path: CapturePath(s.path)}
	r.dxgiTimeout, r.dxgiAccum = uint64(s.dxgiTimeout), uint64(s.dxgiAccum)
	r.cursorInVideo = s.cursorInVideo != 0
	if s.dibReason != nil {
		r.dibReason = C.GoString(s.dibReason)
		r.pointerVisible, r.mouseUpdated, r.cursorInfoOK = s.pointerVisible != 0, s.mouseUpdated != 0, s.cursorInfoOK != 0
		r.cursorFlags = uint32(s.cursorFlags)
	}
	for i, n := range s.frames {
		r.frames[i] = uint64(n)
	}
	return r
}

type capture struct{ p *C.LRCapture }

func (c *capture) latestDamage() FrameDamageInfo {
	d := C.lr_capture_damage(c.p)
	return FrameDamageInfo{
		HasMetadata: d.hasMetadata != 0, MetadataOverflowFallback: d.metadataOverflowFallback != 0,
		Width: int32(d.width), Height: int32(d.height),
		DirtyRectCount: uint32(d.dirtyRectCount), MoveRectCount: uint32(d.moveRectCount),
		DirtyAreaPixels: uint64(d.dirtyAreaPixels), FrameAreaPixels: uint64(d.frameAreaPixels),
		DirtyCoverageMilli: uint32(d.dirtyCoverageMilli),
		BoundingDirtyRect:  DamageRect{int32(d.left), int32(d.top), int32(d.right), int32(d.bottom)},
	}
}

const captureBackendWGC = C.LR_CAPTURE_WGC

func primaryBackend(value string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto":
		return C.LR_CAPTURE_AUTO, nil
	case "dxgi":
		return C.LR_CAPTURE_DXGI, nil
	case "gdi":
		return C.LR_CAPTURE_GDI, nil
	case "wgc":
		return C.LR_CAPTURE_WGC, nil
	default:
		return 0, errors.New("LANDREMOTE_CAPTURE_BACKEND must be auto, dxgi, gdi, or wgc")
	}
}

func canAutoUpgradeWGC() bool {
	backend, err := primaryBackend(os.Getenv("LANDREMOTE_CAPTURE_BACKEND"))
	return err == nil && backend == C.LR_CAPTURE_AUTO
}

func bindCaptureThread() (func(), error) {
	runtime.LockOSThread()
	var p *C.LRCaptureThread
	if err := captureStatus("bind ordinary capture thread", C.lr_bind_capture_thread(&p)); err != nil {
		runtime.UnlockOSThread()
		return nil, err
	}
	return func() {
		C.lr_release_capture_thread(p)
		runtime.UnlockOSThread()
	}, nil
}

type preferredDXGIOpenError struct {
	unsupported bool
	cause       error
}

func (e *preferredDXGIOpenError) Error() string { return e.cause.Error() }
func (e *preferredDXGIOpenError) Unwrap() error { return e.cause }

func capturePrimary(bindDesktop, allowLogin, preferDXGI bool) (*capture, error) {
	backend, err := primaryBackend(os.Getenv("LANDREMOTE_CAPTURE_BACKEND"))
	if err != nil {
		return nil, err
	}
	return capturePrimaryWithBackend(bindDesktop, allowLogin, preferDXGI, C.int(backend))
}

func capturePrimaryWithBackend(bindDesktop, allowLogin, preferDXGI bool, backend C.int) (*capture, error) {
	var p *C.LRCapture
	var bind, login, prefer C.int
	if bindDesktop {
		bind = 1
	}
	if allowLogin {
		login = 1
	}
	if preferDXGI && allowLogin && backend == C.LR_CAPTURE_AUTO {
		prefer = 1
	}
	// Keep the open and diagnostic read on the same native thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr := C.lr_capture_primary(backend, bind, login, prefer, &p)
	if hr < 0 {
		const dxgiUnsupported = 0x887a0004
		var buf [96]C.char
		detailHR := C.lr_capture_last_open_loss(&buf[0], C.int(len(buf)))
		action := "open primary display"
		if detail := C.GoString(&buf[0]); detail != "" {
			action += " (" + detail + ")"
		}
		if hr == C.LR_CAPTURE_PREFERRED_DXGI_FAILED {
			return nil, &preferredDXGIOpenError{
				unsupported: uint32(detailHR) == dxgiUnsupported,
				cause:       captureStatus(action, C.LR_CAPTURE_LOST),
			}
		}
		return nil, captureStatus(action, hr)
	}
	return &capture{p}, nil
}

func (c *capture) backendName() string {
	switch C.lr_capture_backend(c.p) {
	case C.LR_CAPTURE_DXGI:
		return "dxgi desktop duplication (gdi bitblt for cursor fallback)"
	case C.LR_CAPTURE_GDI:
		if hr := C.lr_capture_dxgi_fallback(c.p); hr < 0 {
			return fmt.Sprintf("gdi bitblt (dxgi open 0x%08x)", uint32(hr))
		}
		return "gdi bitblt"
	default:
		return "windows graphics capture"
	}
}

func pick(w *window) (*capture, error) {
	var p *C.LRCapture
	if e := status("Windows Graphics Capture picker unavailable", C.lr_pick(w.p, &p)); e != nil {
		return nil, e
	}
	return &capture{p}, nil
}

const (
	pickPending    = C.LR_PICK_PENDING
	pickCanceled   = C.LR_PICK_CANCELED
	pickAsyncError = C.LR_PICK_ASYNC_ERROR
	pickGetResults = C.LR_PICK_GET_RESULTS
	pickEmpty      = C.LR_PICK_EMPTY
	pickSelected   = C.LR_PICK_SELECTED
)

func (c *capture) selected() (bool, error) {
	var state C.int
	hr := C.lr_poll_pick(c.p, &state)
	return pickerResult(int(state), int32(hr))
}
func (c *capture) physicalPrimary() (input.Rect, bool) {
	var w, h C.int
	if C.lr_capture_item_size(c.p, &w, &h) != 0 || w <= 0 || h <= 0 {
		return input.Rect{}, false
	}
	// The primary monitor's physical desktop origin is (0,0).
	return input.Rect{Width: int32(w), Height: int32(h)}, true
}
func (c *capture) geometry() (input.Rect, bool) {
	var x, y, w, h C.int32_t
	var verified C.int
	C.lr_capture_geometry(c.p, &x, &y, &w, &h, &verified)
	return input.Rect{X: int32(x), Y: int32(y), Width: int32(w), Height: int32(h)}, verified == 1
}
func (c *capture) beginCapture(exclude bool) (input.CursorOwner, error) {
	return c.beginCaptureForFormat(exclude, SourceControl{}, 0)
}
func (c *capture) beginCaptureForFormat(exclude bool, ctl SourceControl, generation uint64) (input.CursorOwner, error) {
	var request, excluded C.int
	if exclude {
		request = 1
	}
	var w, h C.int
	if err := captureStatus("query selected target", C.lr_capture_item_size(c.p, &w, &h)); err != nil {
		return 0, err
	}
	width, height := ctl.captureSize(int(w), int(h))
	if ctl.hdr10() {
		spec := nativeHDRSpec(ctl.VideoCodec, width, height, int(ctl.VideoFormat.MaxFPS))
		if err := captureStatus("configure HDR10 capture", C.lr_capture_configure_color(c.p, &spec, C.LR_CONVERT_HDR10, C.uint64_t(generation))); err != nil {
			return 0, err
		}
	}
	hr := C.lr_begin_capture(c.p, C.int(width), C.int(height), request, &excluded)
	err := c.captureError("start capture of the selected target", hr)
	if excluded != 0 {
		return input.CursorSeparate, err
	}
	return input.CursorInVideo, err
}
func (c *capture) includeCursor() error {
	return c.captureError("restore in-video cursor", C.lr_enable_capture_cursor(c.p))
}
func (c *capture) suspendSelected()      { C.lr_suspend_selected(c.p) }
func (c *capture) selectionClosed() bool { return C.lr_selection_closed(c.p) != 0 }
func (c *capture) frameSize() (int, int) {
	var w, h C.int
	C.lr_capture_size(c.p, &w, &h)
	return int(w), int(h)
}
func (c *capture) lastLoss() string {
	if c == nil || c.p == nil {
		return ""
	}
	var buf [96]C.char
	C.lr_capture_last_loss(c.p, &buf[0], C.int(len(buf)))
	return C.GoString(&buf[0])
}
func (c *capture) takeRecoveries() int {
	if c == nil || c.p == nil {
		return 0
	}
	return int(C.lr_capture_take_recoveries(c.p))
}
func (c *capture) d3dDevice() unsafe.Pointer { return C.lr_capture_d3d_device(c.p) }
func (c *capture) grabColorSurface(timeout int, generation uint64) (bool, unsafe.Pointer, error) {
	var tex unsafe.Pointer
	hr := C.lr_grab_color_surface(c.p, C.int(timeout), &tex, C.uint64_t(generation))
	if hr != 0 {
		return false, nil, c.captureError("capture P010 surface", hr)
	}
	if tex == nil {
		return false, nil, errors.New("missing P010 capture surface")
	}
	return true, tex, nil
}
func (c *capture) grabSurface(b []byte, w, h, timeout int, wantGPU bool) (bool, unsafe.Pointer, error) {
	var tex unsafe.Pointer
	var out *unsafe.Pointer
	if wantGPU {
		out = &tex
	}
	var gpu C.int
	chroma := C.int(C.LR_CHROMA_420)
	if len(b) == w*h*4 {
		chroma = C.LR_CHROMA_444
	}
	hr := C.lr_grab_surface_ex(c.p, chroma, C.int(timeout), out, bytesPtr(b), C.size_t(len(b)), C.int(w), C.int(h), &gpu)
	if gpu == 0 {
		tex = nil
	}
	return hr == 0, tex, c.captureError("capture selected target", hr)
}
func (c *capture) grab(b []byte, width, height int) (bool, error) {
	h := C.lr_grab(c.p, bytesPtr(b), C.size_t(len(b)), C.int(width), C.int(height))
	return h == 0, c.captureError("capture selected target", h)
}
func (c *capture) captureError(action string, hr C.int32_t) error {
	if hr == C.LR_CAPTURE_LOST {
		if detail := c.lastLoss(); detail != "" {
			action += " (" + detail + ")"
		}
	}
	return captureStatus(action, hr)
}
func captureStatus(op string, hr C.int32_t) error {
	if hr == C.LR_CAPTURE_LOST || hr == targetChanged {
		return fmt.Errorf("%s: %w", op, ErrCaptureLost)
	}
	switch uint32(hr) {
	case 0x80070578, 0x80000013:
		return fmt.Errorf("%w: capture target was closed", ErrSelectionRequired)
	case 0x8007139f:
		return fmt.Errorf("%w: capture dimensions changed; explicitly select again", ErrSelectionRequired)
	}
	return status(op, hr)
}
func (c *capture) close() { C.lr_free_capture(c.p) }

func captureSupported() error {
	return status("Windows Graphics Capture capability", C.lr_capture_supported())
}
