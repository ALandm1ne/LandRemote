//go:build windows && cgo && landremote_mediatest

package winmedia

/*
#cgo CXXFLAGS: -DLANDREMOTE_OWN_WINDOW_TEST
#define LANDREMOTE_OWN_WINDOW_TEST
#include "color_pipeline.h"
#include "media.h"
int lr_test_padded_nv12(void);
int lr_test_keyboard_route(void);
int lr_test_viewer_audio(void);
int lr_test_viewer_files(uintptr_t);
int32_t lr_test_set_bitrate(LRCodec*,uint32_t,uint32_t,int);
int lr_test_cursor(void);
int lr_test_direct_capture_helpers(void);
int lr_test_selected_lifetime(void);
int lr_test_winlogon_worker(int exitDuringCommand);
int32_t lr_test_cursor_enabled(LRCapture*,int*);
int32_t lr_test_primary_interop_null(void);
int lr_test_hidden_control_primitives(void);
int32_t lr_test_hidden_picker_window(LRWindow**);
int32_t lr_test_hidden_viewer(LRWindow**);
int lr_test_resize_viewer(LRWindow*);
void lr_test_disable_shared_device(LRWindow*);
int32_t lr_test_slice_aperture(LRWindow*);
int lr_test_outstanding_leases(void);
void lr_test_next_system_sample(void);
int32_t lr_test_bind_picker_only(LRWindow*);
void lr_test_hidden_click_notification(LRWindow*);
int32_t lr_test_own_window(LRWindow*,LRCapture**);
void lr_test_close_own_window(LRWindow*);
*/
import "C"
import "syscall"
import "runtime/cgo"
import "unsafe"

func testHDRConversion() uint32  { return uint32(C.lr_test_hdr_conversion()) }
func testHDRTransitions() uint32 { return uint32(C.lr_test_hdr_transitions()) }
func testP010Texture() (device, texture unsafe.Pointer, hr uint32) {
	hr = uint32(C.lr_test_p010_create(Width, Height, &device, &texture))
	return
}
func testP010Free(device, tex unsafe.Pointer) { C.lr_test_p010_free(device, tex) }
func testOpenMF10(device unsafe.Pointer, codec string) (*transform, uint32) {
	spec := nativeHDRSpec(codec, Width, Height, FPS)
	rate := nativeHDRRate(FPS, 8*Mbps)
	var p *C.LRGPUEncoder
	hr := C.lr_mf_open_gpu_encoder_v1(device, &spec, &rate, &p)
	if hr != 0 {
		return nil, uint32(hr)
	}
	return &transform{gpu: p, device: device, frame: C.LRGPUFrameV1{size: C.sizeof_LRGPUFrameV1, version: 1,
		pixel_format: C.LR_PIX_P010, encoding: C.LR_ENCODING_PQ2020, width: Width, height: Height, generation: 1}}, 0
}

const missingCaptureService = syscall.Errno(1060) // ERROR_SERVICE_DOES_NOT_EXIST

func testOwnWindow(w *window) (*capture, error) {
	var p *C.LRCapture
	hr := C.lr_test_own_window(w.p, &p)
	if uint32(hr) == 0x80070424 {
		return nil, missingCaptureService
	}
	if e := status("capture this test's own D3D window", hr); e != nil {
		return nil, e
	}
	return &capture{p}, nil
}
func testCloseWindow(w *window) { C.lr_test_close_own_window(w.p) }

func testPickerOwner() (*window, error) {
	var p *C.LRWindow
	if err := status("create hidden test owner", C.lr_test_hidden_picker_window(&p)); err != nil {
		return nil, err
	}
	return &window{p: p}, nil
}
func testHiddenViewer(ViewerMode) (*window, error) {
	var p *C.LRWindow
	if err := status("create hidden viewer", C.lr_test_hidden_viewer(&p)); err != nil {
		return nil, err
	}
	return &window{p: p}, nil
}
func testResizeViewer(w *window) bool   { return C.lr_test_resize_viewer(w.p) != 0 }
func testDisableSharedDevice(w *window) { C.lr_test_disable_shared_device(w.p) }
func testOutstandingLeases() int        { return int(C.lr_test_outstanding_leases()) }
func testNextSystemSample()             { C.lr_test_next_system_sample() }
func testSliceAperture(w *window) (bool, error) {
	hr := C.lr_test_slice_aperture(w.p)
	return hr == 0, status("array slice and visible aperture", hr)
}
func testBindPickerOnly(w *window) error {
	return status("bind picker to hidden test owner", C.lr_test_bind_picker_only(w.p))
}
func testPrimaryInteropNull() error {
	return status("reject null capture monitor", C.lr_test_primary_interop_null())
}
func testHiddenClick(w *window) { C.lr_test_hidden_click_notification(w.p) }

func testHiddenControlPrimitives() int { return int(C.lr_test_hidden_control_primitives()) }

func testPaddedNV12() bool { return C.lr_test_padded_nv12() != 0 }

func testLiveBitrate(e *transform, target uint32, flush bool) error {
	var f C.int
	if flush {
		f = 1
	}
	return status("live bitrate probe", C.lr_test_set_bitrate(e.p, C.uint32_t(target), C.uint32_t(PeakBitrate(target)), f))
}

func testViewerFiles(fn viewerFilesFunc) int {
	h := cgo.NewHandle(fn)
	defer h.Delete()
	return int(C.lr_test_viewer_files(C.uintptr_t(h)))
}

func testViewerAudio() int { return int(C.lr_test_viewer_audio()) }

func testKeyboardRoute() int { return int(C.lr_test_keyboard_route()) }

func testCursors() int { return int(C.lr_test_cursor()) }

func testDirectCaptureHelpers() int { return int(C.lr_test_direct_capture_helpers()) }

func testWinlogonWorker(exitDuringCommand bool) int {
	var command C.int
	if exitDuringCommand {
		command = 1
	}
	return int(C.lr_test_winlogon_worker(command))
}

func testSelectedLifetime() int { return int(C.lr_test_selected_lifetime()) }

func (c *capture) testCursorEnabled() (bool, error) {
	var on C.int
	err := status("read synthetic session cursor property", C.lr_test_cursor_enabled(c.p, &on))
	return on != 0, err
}
