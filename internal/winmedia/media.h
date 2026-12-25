// Narrow, synchronous ABI. All handles are owned by one locked OS thread.
#pragma once
#include <stddef.h>
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
// Default synthetic pattern dimensions.
enum { LR_FRAME_WIDTH = 1280, LR_FRAME_HEIGHT = 720, LR_FPS = 60,
       LR_FRAME_BYTES = LR_FRAME_WIDTH * LR_FRAME_HEIGHT * 3 / 2 };
int32_t lr_start(void);
void lr_stop(void);
void lr_retry_desktop_restore(void);
enum LRVideoCodec { LR_VIDEO_CODEC_H264 = 1, LR_VIDEO_CODEC_HEVC = 2, LR_VIDEO_CODEC_AV1 = 3 };
enum LRChromaFormat { LR_CHROMA_420 = 1, LR_CHROMA_444 = 2 };
typedef struct LRNVEncoder LRNVEncoder;
int32_t lr_nvenc_open_ex(void *device, int codec, int chroma, int w, int h, int fps,
                         uint32_t rate, uint32_t peak, int level, LRNVEncoder **out);
typedef struct LRCodec LRCodec;
int32_t lr_codec(int encode, int width, int height, int fps, uint32_t bitrate_bps, uint32_t peak_bps,
                 int level, int allow_hw, LRCodec **out, char *name, int capacity, int32_t *hw_fallback, uint32_t *bitrate_limit);
int32_t lr_codec_ex(int codec, int chroma, int encode, int width, int height, int fps,
                    uint32_t bitrate_bps, uint32_t peak_bps, int level, int allow_hw,
                    LRCodec **out, char *name, int capacity, int32_t *hw_fallback, uint32_t *bitrate_limit);
void lr_free_codec(LRCodec *c);
// Positive push results distinguish async credit starvation from ProcessInput refusal.
enum { LR_NO_CREDIT = 1, LR_NOT_ACCEPTING = 2 };
int lr_has_input_credit(LRCodec *c);
int32_t lr_push(LRCodec *c, const uint8_t *bytes, int length, int64_t timestamp, int force_idr, int32_t *force_status);
// A decoded frame stays queued on MF_E_BUFFERTOOSMALL. Length and visible dimensions
// describe the frame to be copied by the next call.
enum { LR_DXGI_FRAME = 2 }; // Decoded pixels copied from an actual DXGI surface.
int32_t lr_pop(LRCodec *c, uint8_t *bytes, int capacity, int *length, int64_t *sample_time,
               int *width, int *height);
int32_t lr_header(LRCodec *c, uint8_t *bytes, int capacity, int *length);
typedef struct LRWindow LRWindow;
void lr_primary_pixels(int32_t *w,int32_t *h);
void lr_file_actions(LRWindow *w, uintptr_t handle);
enum {LR_CURSOR_IN_VIDEO=1, LR_CURSOR_SEPARATE=2};
enum {LR_CURSOR_HIDDEN, LR_CURSOR_SYSTEM, LR_CURSOR_RGBA};
int lr_cursor_info(uintptr_t *handle,int *visible);
int lr_cursor_system(uintptr_t handle);
int lr_cursor_pixels(uintptr_t handle,uint8_t *rgba,size_t capacity,int *w,int *h,int *x,int *y);
void lr_window_cursor(LRWindow *w,int owner,int kind,int system,int width,int height,int x,int y,const uint8_t *rgba,size_t n);
void lr_refresh_cursor(LRWindow *w);
enum LRWindowRole { LR_VIEWER, LR_SHARE, LR_PICKER_CHECK, LR_VIEWER_SIM, LR_VIEWER_LIVE };
int32_t lr_window(LRWindow **out, int role);
int32_t lr_direct_share_window(LRWindow **out, int control_mode);
// 1: foreground click; 0: none; -1: discarded because the owner lost focus.
int lr_take_choose_click(LRWindow *w);
enum LRMode { LR_READ_ONLY, LR_SIM, LR_DESKTOP };
enum LREventKind { LR_FOCUS, LR_KEY, LR_BUTTON, LR_ABSOLUTE, LR_WHEEL, LR_LOCKS, LR_BITRATE, LR_SAS, LR_TOGGLE_AUDIO_MUTE };
typedef struct { int kind, code, down, extended, vkey; int32_t x, y; } LREvent;
// 1: event; 0: empty; -1: overflow (stop input, never continue with lost edges).
void lr_keyboard_map(LRWindow *w, const uint8_t map[768]);
void lr_viewer_audio(LRWindow *w, int muted);
int lr_keyboard_active(LRWindow *w,int active);
int lr_next_event(LRWindow *w, LREvent *event);
void lr_mark_sharing_mode(LRWindow *w, int control_mode);
int lr_take_revoke_click(LRWindow *w);
void lr_mark_revoked(LRWindow *w);
int lr_pump(LRWindow *w);
// User-initiated only; called on the owning viewer thread, never for a share window.
int lr_reveal_viewer(LRWindow *w);
int32_t lr_present(LRWindow *w, const uint8_t *nv12, size_t length, int width, int height);
// Recheck the last presented picture on the window thread; repaint it after resize.
int32_t lr_recheck_presented(LRWindow *w, const uint8_t *nv12, size_t length, int width, int height);
void lr_free_window(LRWindow *w);
typedef struct LRCapture LRCapture;
// Indices match winmedia.CapturePath (0 is unknown).
typedef struct {
    uint64_t frames[6], pointerSkip, grabs, grabNs, dxgiTimeout, dxgiAccum;
    uint8_t path, pointerVisible, mouseUpdated, cursorInfoOK;
    uint32_t cursorFlags;
    uint8_t cursorInVideo; // effective ownership, including a DXGI fallback
    const char *dibReason; // static string on transition into DIB
} LRCaptureStats;
void lr_capture_take_stats(LRCapture *capture, LRCaptureStats *out);
// Latest successful delivery, in source pixels. Independent of take_stats
// so the original ABI and its reset-on-read behavior stay unchanged.
enum { LR_DAMAGE_MAX_BYTES = 65536 };
typedef struct {
    uint64_t dirtyAreaPixels, frameAreaPixels;
    uint32_t dirtyRectCount, moveRectCount, dirtyCoverageMilli;
    int32_t left, top, right, bottom;
    int32_t width, height;
    uint8_t hasMetadata, metadataOverflowFallback;
} LRFrameDamage;
LRFrameDamage lr_capture_damage(const LRCapture *capture);
int32_t lr_capture_supported(void);
enum LRCaptureBackend { LR_CAPTURE_AUTO, LR_CAPTURE_DXGI, LR_CAPTURE_GDI, LR_CAPTURE_WGC };
#define LR_CAPTURE_LOST ((int32_t)0x8004a001)
#define LR_CAPTURE_PREFERRED_DXGI_FAILED ((int32_t)0x8004a004)
typedef struct LRCaptureThread LRCaptureThread;
int32_t lr_bind_capture_thread(LRCaptureThread **out);
void lr_release_capture_thread(LRCaptureThread *thread);
int32_t lr_capture_primary(int backend, int headless, int allow_login, int prefer_dxgi, LRCapture **out);
// Read the stage and original HRESULT on the thread that called lr_capture_primary.
int32_t lr_capture_last_open_loss(char *buf, int capacity);
int lr_capture_backend(LRCapture *c);
int32_t lr_capture_dxgi_fallback(LRCapture *c);
int32_t lr_pick(LRWindow *parent, LRCapture **out);
// Selection alone never starts a frame pool or a capture session.
enum LRPickState { LR_PICK_PENDING, LR_PICK_CANCELED, LR_PICK_ASYNC_ERROR,
                   LR_PICK_GET_RESULTS, LR_PICK_EMPTY, LR_PICK_SELECTED };
int32_t lr_poll_pick(LRCapture *c, int *state);
int32_t lr_capture_item_size(LRCapture *c, int *width, int *height);
int32_t lr_begin_capture(LRCapture *c, int width, int height, int exclude, int *excluded);
// Stop the WGC session but retain the exact selected item and its Closed subscription.
void lr_suspend_selected(LRCapture *c);
int lr_selection_closed(LRCapture *c);
int32_t lr_enable_capture_cursor(LRCapture *c);
void lr_capture_size(LRCapture *c, int *width, int *height);
void lr_capture_geometry(LRCapture *c, int32_t *ox, int32_t *oy, int32_t *dw, int32_t *dh, int *verified_primary);
// The picker exposes a size, not a monitor handle. A fresh mark on our own
// sharing window distinguishes the monitor image from a monitor-sized window.
void lr_show_display_mark(LRWindow *w, uint64_t mark);
// 1: match, 0: no match; a negative HRESULT means physical coordinates could not be verified.
int lr_display_mark_visible(LRWindow *w, LRCapture *c, const uint8_t *nv12);
// Borrowed until capture close/suspension. The texture is reused on the next GPU delivery.
void *lr_capture_d3d_device(LRCapture *c);
// LR_CHROMA_444 returns full-resolution BGRA8 on both GPU and CPU paths.
int32_t lr_grab_surface_ex(LRCapture *c, int chroma, int timeout, void **texture, uint8_t *pixels,
                           size_t length, int width, int height, int *used_gpu);
int32_t lr_grab_surface(LRCapture *c, int timeout, void **texture, uint8_t *nv, size_t length,
                        int width, int height, int *used_gpu);
int32_t lr_grab(LRCapture *c, uint8_t *nv12, size_t length, int width, int height);
void lr_capture_last_loss(LRCapture *c, char *buf, int capacity);
int lr_capture_take_recoveries(LRCapture *c);
void lr_free_capture(LRCapture *c);
#ifdef __cplusplus
}
#endif
