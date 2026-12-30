#pragma once
#include <stdint.h>
#include "media.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef struct LRFrameLease LRFrameLease;
typedef struct LRGPUEncoder LRGPUEncoder;

enum LRPixelFormat {
    LR_PIX_UNKNOWN = 0,
    LR_PIX_NV12 = 1,
    LR_PIX_BGRA8 = 2,
    LR_PIX_P010 = 3,
    LR_PIX_RGBA16F = 4,
    LR_PIX_RGB10A2 = 5
};

enum LRColorEncoding {
    LR_ENCODING_UNSET = 0,
    LR_ENCODING_SDR709 = 1,
    LR_ENCODING_SCRGB709 = 2,
    LR_ENCODING_PQ2020 = 3
};

enum LRConvertMode {
    LR_CONVERT_SDR = 1,
    LR_CONVERT_TONEMAP = 2,
    LR_CONVERT_HDR10 = 3
};

typedef struct LRVideoSpecV1 {
    uint32_t size;
    uint32_t version;
    uint32_t codec;
    uint32_t chroma;
    uint32_t bit_depth;
    uint32_t pixel_format;
    uint32_t color_encoding;
    uint32_t width;
    uint32_t height;
    uint32_t fps;
    uint32_t level;
    uint32_t flags;
} LRVideoSpecV1;

typedef struct LRColorInfoV1 {
    uint32_t size;
    uint32_t version;
    uint32_t pixel_format;
    uint32_t encoding;
    uint32_t bits_per_color;
    uint32_t flags;
    float sdr_white_nits;
    float min_nits;
    float max_nits;
    float max_full_frame_nits;
    uint64_t generation;
} LRColorInfoV1;

typedef struct LRGPUFrameV1 {
    uint32_t size;
    uint32_t version;
    uint32_t pixel_format;
    uint32_t encoding;
    uint32_t width;
    uint32_t height;
    uint32_t subresource;
    uint32_t flags;
    uint64_t generation;
    void *texture;
    LRFrameLease *lease;
} LRGPUFrameV1;

typedef struct LRRateSpecV1 {
    uint32_t size;
    uint32_t version;
    uint32_t target_bps;
    uint32_t peak_bps;
    uint32_t vbv_bits;
    uint32_t initial_delay_bits;
    uint32_t fps;
    uint32_t flags;
} LRRateSpecV1;

typedef struct LRDecodedColorV1 {
    uint32_t size;
    uint32_t version;
    uint32_t pixel_format;
    uint32_t bit_depth;
    uint32_t primaries;
    uint32_t transfer;
    uint32_t matrix;
    uint32_t range;
    uint64_t generation;
} LRDecodedColorV1;

enum LRColorFlags {
    LR_COLOR_HDR_CAPABLE = 1, LR_COLOR_HDR_ACTIVE = 2, LR_COLOR_WHITE_KNOWN = 4,
    LR_COLOR_ENCODING_VERIFIED = 8, LR_COLOR_TARGET_UNAMBIGUOUS = 16
};
#define LR_E_COLOR_INVALID    ((int32_t)0x8004a701)
#define LR_E_GENERATION_STALE ((int32_t)0x8004a702)
#define LR_E_FORMAT_LOST      ((int32_t)0x8004a703)
#define LR_E_TARGET_CHANGED   ((int32_t)0x8004a704)

// Output facts are local to a physical display. Unlike a capture snapshot,
// info.encoding describes the output signal, never the source texture.
typedef struct LROutputColor {
    LRColorInfoV1 info;
    uint64_t adapterLuid;
    uint32_t targetId, sourceId, colorSpace, rotation;
    uint32_t hdrCapabilityKnown, wideColor;
} LROutputColor;
int32_t lr_query_output_color(uintptr_t monitor, LROutputColor *out);
const char *lr_output_space_name(uint32_t colorSpace);
int32_t lr_capture_color_info(
    LRCapture *capture,
    LRColorInfoV1 *out);

int32_t lr_capture_configure_color(
    LRCapture *capture,
    const LRVideoSpecV1 *spec,
    uint32_t convert_mode,
    uint64_t generation);

// Owner thread only. The P010 texture remains borrowed until the next
// successful grab or capture teardown. Encoder push retains no borrowed data.
int32_t lr_grab_color_surface(LRCapture *capture, int timeout_ms, void **texture, uint64_t generation);

int32_t lr_nvenc_open_v2(
    void *device,
    const LRVideoSpecV1 *spec,
    const LRRateSpecV1 *rate,
    LRGPUEncoder **out);

int32_t lr_mf_open_gpu_encoder_v1(
    void *device,
    const LRVideoSpecV1 *spec,
    const LRRateSpecV1 *rate,
    LRGPUEncoder **out);

int32_t lr_gpu_encoder_push(
    LRGPUEncoder *encoder,
    const LRGPUFrameV1 *frame,
    int64_t timestamp_100ns,
    uint32_t force_idr);

int32_t lr_gpu_encoder_pop(
    LRGPUEncoder *encoder,
    uint8_t *dst,
    uint32_t capacity,
    uint32_t *written,
    int64_t *timestamp_100ns);

int32_t lr_gpu_encoder_reconfigure(
    LRGPUEncoder *encoder,
    const LRRateSpecV1 *rate);

int32_t lr_gpu_encoder_stop(
    LRGPUEncoder *encoder,
    uint32_t timeout_ms);

void lr_gpu_encoder_free(
    LRGPUEncoder *encoder);

int lr_gpu_encoder_has_credit(LRGPUEncoder *encoder);
int32_t lr_gpu_encoder_header(LRGPUEncoder *encoder, uint8_t *dst, uint32_t capacity, uint32_t *written);

#ifdef LANDREMOTE_OWN_WINDOW_TEST
int32_t lr_test_hdr_conversion(void);
int32_t lr_test_hdr_transitions(void);
int32_t lr_test_p010_create(uint32_t w, uint32_t h, void **device, void **texture);
void lr_test_p010_free(void *device, void *texture);
#endif

#ifdef __cplusplus
}
#ifdef _WIN64
static_assert(sizeof(LRVideoSpecV1) == 48 && alignof(LRVideoSpecV1) == 4 &&
              offsetof(LRVideoSpecV1, codec) == 8 && offsetof(LRVideoSpecV1, width) == 28 &&
              offsetof(LRVideoSpecV1, flags) == 44);
static_assert(sizeof(LRColorInfoV1) == 48 && alignof(LRColorInfoV1) == 8 &&
              offsetof(LRColorInfoV1, flags) == 20 && offsetof(LRColorInfoV1, sdr_white_nits) == 24 &&
              offsetof(LRColorInfoV1, generation) == 40);
static_assert(sizeof(LRGPUFrameV1) == 56 && alignof(LRGPUFrameV1) == 8 &&
              offsetof(LRGPUFrameV1, generation) == 32 && offsetof(LRGPUFrameV1, texture) == 40 &&
              offsetof(LRGPUFrameV1, lease) == 48);
static_assert(sizeof(LRRateSpecV1) == 32 && alignof(LRRateSpecV1) == 4 &&
              offsetof(LRRateSpecV1, target_bps) == 8 && offsetof(LRRateSpecV1, fps) == 24 &&
              offsetof(LRRateSpecV1, flags) == 28);
static_assert(sizeof(LRDecodedColorV1) == 40 && alignof(LRDecodedColorV1) == 8 &&
              offsetof(LRDecodedColorV1, primaries) == 16 && offsetof(LRDecodedColorV1, generation) == 32);
#endif
#endif
