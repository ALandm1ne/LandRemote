//go:build windows && cgo && !landremote_no_process_loopback

#pragma once
#include "wasapi_windows.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef struct lr_process_activation lr_process_activation;
typedef struct lr_process_capture lr_process_capture;
enum { LR_PROCESS_PCM16 = 1, LR_PROCESS_FLOAT32 = 2 };
#define LR_PROCESS_UNSUPPORTED_FORMAT 0x88890008u
enum {
    LR_PROCESS_VERSION = 100, LR_PROCESS_LOADER, LR_PROCESS_HANDLER, LR_PROCESS_FTM,
    LR_PROCESS_SUBMIT, LR_PROCESS_POLL, LR_PROCESS_RESULT, LR_PROCESS_ACTIVATE,
    LR_PROCESS_QUERY, LR_PROCESS_INITIALIZE, LR_PROCESS_BUFFER_SIZE, LR_PROCESS_SERVICE,
    LR_PROCESS_EVENT, LR_PROCESS_SET_EVENT, LR_PROCESS_START, LR_PROCESS_WAIT,
    LR_PROCESS_NEXT_PACKET, LR_PROCESS_GET_BUFFER, LR_PROCESS_RELEASE_BUFFER
};

// All calls belong to one MTA owner. Poll does not consume the result.
// Close each successful begin exactly once, even after a successful finish.
int lr_process_begin(lr_process_activation **out, lr_capture_error *error);
int lr_process_poll(lr_process_activation *activation, uint32_t timeout_ms, lr_capture_error *error);
int lr_process_finish(lr_process_activation *activation, uint32_t format_kind,
                      lr_process_capture **out, lr_capture_error *error);
void lr_process_activation_close(lr_process_activation *activation);

// A successful finish transfers a prepared (stopped) client to the caller.
int lr_process_start(lr_process_capture *capture, lr_capture_error *error);
lr_audio_format lr_process_format(lr_process_capture *capture);
int lr_process_wait(lr_process_capture *capture, uint32_t timeout_ms, lr_capture_error *error);
int lr_process_read(lr_process_capture *capture, float *dst, uint32_t capacity_frames,
                    lr_capture_packet *packet, lr_capture_error *error);
void lr_process_close(lr_process_capture *capture);

#ifdef LR_AUDIO_MEDIATEST
// Only installed on a locked mediatest thread. No driver retains Go memory.
typedef struct {
    uint32_t fault_stage, fault_hr, pending, capacity;
    uint32_t next_frames, frames, packet_flags, null_data;
    uint32_t submits, results, formats, starts, stops, reads, releases, released_frames, clients;
} lr_process_fixture;
lr_process_fixture *lr_process_test_install(void);
uint32_t lr_process_test_complete(void);
uint32_t lr_process_test_uninstall(void);
#endif

#ifdef __cplusplus
}
#endif
