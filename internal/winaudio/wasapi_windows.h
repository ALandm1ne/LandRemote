//go:build windows && cgo

#pragma once
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
enum {
    LR_AUDIO_OK, LR_AUDIO_AGAIN, LR_AUDIO_DEVICE_INVALIDATED, LR_AUDIO_ERR,
    LR_AUDIO_TIMEOUT, LR_AUDIO_UNSUPPORTED, LR_AUDIO_ACCESS_DENIED,
    LR_AUDIO_PENDING, LR_AUDIO_BAD_STATE, LR_AUDIO_LIMIT
};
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

typedef struct {
    uint32_t stage, hr, flags;
} lr_capture_error;
typedef struct {
    uint32_t frames, flags;
    uint64_t device_position, qpc_100ns;
} lr_capture_packet;
int lr_audio_capture_prepare(lr_audio_capture **out, lr_capture_error *error);
int lr_audio_capture_start(lr_audio_capture *h, lr_capture_error *error);
int lr_audio_capture_read_ex(lr_audio_capture *h, float *dst, uint32_t capacity_frames,
                             lr_capture_packet *packet, lr_capture_error *error);
uint64_t lr_audio_capture_qpc_100ns(void);

// Zero-initialize these structs and supply size before each v2 call.
typedef struct {
    uint32_t size, version, rate, channels, buffer_frames;
    uint32_t container_bits, valid_bits, channel_mask, flags;
} lr_audio_format_v2;
typedef struct {
    uint32_t size, flags;
    uint64_t device_position, qpc_100ns;
} lr_audio_capture_info_v2;
enum {
    LR_FORMAT_FLOAT = 1, LR_FORMAT_EXTENSIBLE = 2, LR_FORMAT_AUTOCONVERT = 4,
    LR_FORMAT_CLOSEST = 8, LR_FORMAT_LAYOUT_KNOWN = 16
};
enum {
    LR_CAPTURE_DISCONTINUITY = 1, LR_CAPTURE_SILENT = 2, LR_CAPTURE_TIMESTAMP_ERROR = 4
};
int lr_audio_capture_read_v2(lr_audio_capture *h, float *dst, uint32_t capacity_frames,
                             uint32_t *frames, lr_audio_capture_info_v2 *info);
int lr_audio_capture_get_format_v2(lr_audio_capture *h, lr_audio_format_v2 *out);
int lr_audio_render_get_format_v2(lr_audio_render *h, lr_audio_format_v2 *out);
int lr_audio_render_get_mix_format_v2(lr_audio_render *h, lr_audio_format_v2 *out);
int lr_audio_render_stop_reset(lr_audio_render *h);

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
// The control block is the only handle accessible outside the render owner.
// Publishing a revision never enters COM or waits for an outstanding write.
typedef struct lr_audio_control_v1 lr_audio_control_v1;
typedef struct lr_audio_watch lr_audio_watch;
typedef struct {
    uint32_t stage, hr, detail, reserved;
} lr_audio_error_v1;
typedef struct {
    uint64_t submitted_frames, position, frequency, qpc_100ns;
    uint32_t padding_frames, capacity_frames, flags, clock_hr;
} lr_audio_progress_v1;
typedef struct {
    uint64_t sequence;
    uint32_t dirty_mask, flags, counts[8];
} lr_audio_watch_sample_v1;
typedef struct {
    uint64_t call_seq;
    uint32_t stage, flags;
} lr_audio_heartbeat_v1;

enum {
    LR_NO_ROOM = 1, LR_INVALID_PADDING, LR_BUFFER_TOO_LARGE, LR_BUFFER_ERROR,
    LR_WRITE_REJECTED, LR_TARGET_INACTIVE, LR_WRONG_DATAFLOW, LR_CLOCK_UNAVAILABLE,
    LR_CLOCK_UNRELIABLE, LR_AUTH_REVOKED, LR_NOTIFY_UNAVAILABLE, LR_APARTMENT_CONFLICT,
    LR_UNREGISTER_FAILED
};
enum {
    LR_PADDING_VALID = 1, LR_CLOCK_PRESENT = 2, LR_CLOCK_VALID = 4, LR_CLOCK_FALSE = 8,
    LR_STARTED = 16, LR_PADDING_INVALID = 32, LR_CLOCK_DEGRADED = 64
};
enum {
    LR_RELEASED = 1, LR_SILENT = 2, LR_REVOKED = 4, LR_REAL_PCM = 8
};

// Loopback follows only the console render mix. Render observation records
// all render roles, including a changed endpoint with no replacement ID.
static inline int lr_audio_capture_default(uint32_t flow, uint32_t role) {
    return flow == 0 && role == 0;
}
static inline int lr_audio_render_default_bit(uint32_t flow, uint32_t role) {
    return flow != 0 ? -1 : role <= 2 ? (int)role : 7;
}

const char *lr_audio_stage_name_v1(uint32_t stage);
int lr_audio_control_create_v1(lr_audio_control_v1 **out);
void lr_audio_control_publish_v1(lr_audio_control_v1 *control, uint64_t revision, uint32_t closing);
int lr_audio_control_allows_v1(lr_audio_control_v1 *control, uint64_t expected_revision);
void lr_audio_control_heartbeat_v1(lr_audio_control_v1 *control, lr_audio_heartbeat_v1 *out);
void lr_audio_control_destroy_v1(lr_audio_control_v1 *control);

int lr_audio_watch_open_v1(lr_audio_control_v1 *control, lr_audio_watch **out, lr_audio_error_v1 *error);
int lr_audio_watch_poll_v1(lr_audio_watch *watch, lr_audio_watch_sample_v1 *sample, lr_audio_error_v1 *error);
// resolved_id is borrowed until the next resolve or close. Only resolve accepts
// a null requested_id to select the specified default role.
int lr_audio_watch_resolve_v1(lr_audio_watch *watch, uint32_t role, const uint16_t *requested_id,
                              const uint16_t **resolved_id, uint32_t *state, lr_audio_error_v1 *error);
int lr_audio_watch_close_v1(lr_audio_watch *watch, lr_audio_error_v1 *error);

int lr_audio_render_prepare_v1(lr_audio_control_v1 *control, lr_audio_render **out,
                               const uint16_t *resolved_id, lr_audio_trace *trace, lr_audio_error_v1 *error);
const uint16_t *lr_audio_render_id(lr_audio_render *h);
lr_audio_format lr_audio_render_format(lr_audio_render *h);
int lr_audio_render_prime_v1(lr_audio_render *render, uint32_t frames, lr_audio_error_v1 *error);
int lr_audio_render_start_v1(lr_audio_render *render, lr_audio_error_v1 *error);
int lr_audio_render_probe_v1(lr_audio_render *render, uint32_t query_clock,
                             lr_audio_progress_v1 *progress, lr_audio_error_v1 *error);
int lr_audio_render_write_v1(lr_audio_render *render, const float *pcm, uint32_t frames, uint32_t silent,
                             uint64_t expected_revision, uint32_t *result_flags, lr_audio_error_v1 *error);
int lr_audio_render_close_v1(lr_audio_render *render, uint32_t discard, lr_audio_error_v1 *error);
#ifdef __cplusplus
}
#endif
