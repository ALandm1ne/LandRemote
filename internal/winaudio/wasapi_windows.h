//go:build windows && cgo

#pragma once
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
enum { LR_AUDIO_OK, LR_AUDIO_AGAIN, LR_AUDIO_DEVICE_INVALIDATED, LR_AUDIO_ERR };
typedef struct lr_audio_capture lr_audio_capture;
typedef struct lr_audio_render lr_audio_render;
typedef struct lr_audio_outputs lr_audio_outputs;
typedef struct {
    const uint16_t *id, *name;
    int is_default;
} lr_audio_output;
typedef struct {
    uint32_t rate, channels, buffer_frames;
} lr_audio_format;

int lr_audio_outputs_open(lr_audio_outputs **out, uint32_t *count);
// Strings are borrowed until the next item or close on the same COM thread.
int lr_audio_outputs_at(lr_audio_outputs *h, uint32_t index, lr_audio_output *info);
void lr_audio_outputs_close(lr_audio_outputs *h);

int lr_audio_capture_open(lr_audio_capture **out);
lr_audio_format lr_audio_capture_format(lr_audio_capture *h);
int lr_audio_capture_read(lr_audio_capture *h, float *dst, uint32_t capacity_frames, uint32_t *frames,
                          int *silent);
int lr_audio_capture_device_changed(lr_audio_capture *h);
void lr_audio_capture_close(lr_audio_capture *h);

// Fixed stage literals only. Preserve failed attempts even after a successful retry.
typedef struct {
    const char *stage;
    uint32_t hr;
} lr_audio_failure;
typedef struct {
    lr_audio_failure failures[4];
    unsigned count;
} lr_audio_trace;
int lr_audio_render_open(lr_audio_render **out, const uint16_t *id, lr_audio_trace *trace);
const uint16_t *lr_audio_render_id(lr_audio_render *h);
lr_audio_format lr_audio_render_format(lr_audio_render *h);
int lr_audio_render_write(lr_audio_render *h, const float *src, uint32_t frames, int silent);
int lr_audio_render_padding(lr_audio_render *h, uint32_t *frames);
int lr_audio_render_device_changed(lr_audio_render *h);
void lr_audio_render_close(lr_audio_render *h);
#ifdef __cplusplus
}
#endif
