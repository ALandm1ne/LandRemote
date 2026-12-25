#pragma once
#include "media.h"

#ifdef __cplusplus
extern "C" {
#endif
struct ID3D11Device;
struct ID3D11Texture2D;
struct IMFSample;

// After lr_start(), on the codec owner thread. Borrow the consumer's hardware
// D3D11 device; the codec retains it. H.264 and HEVC 4:2:0 require DXVA.
// Initialize *out to NULL. lr_push/lr_free_codec are shared with the byte path.
// lr_pop remains available for a separately counted CPU-output comparison.
int32_t lr_open_surface_decoder(struct ID3D11Device *device, LRCodec **out, char *name, int capacity);

// HEVC 4:4:4 prefers DXVA AYUV, then software AYUV uploaded as full-range RGBA8.
// The byte-output API remains NV12-only.
int32_t lr_open_surface_decoder_ex(struct ID3D11Device *device, int codec, int chroma,
                                   LRCodec **out, char *name, int capacity);
// For consumers whose video processor cannot take a DXVA AYUV texture.
int32_t lr_open_software_hevc444_decoder(struct ID3D11Device *device, LRCodec **out, char *name, int capacity);
int lr_codec_is_hardware(const LRCodec *codec);

typedef enum LRColorMatrix {
    LR_COLOR_MATRIX_UNKNOWN = 0, LR_COLOR_MATRIX_BT709 = 1,
    LR_COLOR_MATRIX_BT601 = 2, LR_COLOR_MATRIX_BT2020 = 3, LR_COLOR_MATRIX_RGB = 4
} LRColorMatrix;
typedef enum LRColorRange {
    LR_COLOR_RANGE_UNKNOWN = 0, LR_COLOR_RANGE_LIMITED = 1, LR_COLOR_RANGE_FULL = 2
} LRColorRange;

typedef struct LRDecodedSurface {
    struct IMFSample *sample;          // owns a DXVA decoder slot, null for uploads
    struct ID3D11Texture2D *texture;   // owned reference; do not submit an NV12 array to Quick
    uint32_t subresource;              // mip count is verified to be 1, so this is the array slice
    int x, y, width, height;           // visible aperture in allocated texture pixels
    int64_t time_100ns;
    LRColorMatrix matrix;
    LRColorRange range;
    struct LRUploadSlot *upload;       // owns an RGBA upload slot until the blit fence retires
} LRDecodedSurface;

// Pass a zero-initialized (or released) lease. S_OK: exactly one NV12, AYUV or
// RGBA8 texture on the supplied device. S_FALSE: poll again. Any other result:
// stop. Release **after GPU consumption** and before lr_free_codec.
// Do not copy an owning LRDecodedSurface.
int32_t lr_pop_surface(LRCodec *codec, LRDecodedSurface *lease);
void lr_release_surface(LRDecodedSurface *lease);

typedef struct LRDecodeTransfers {
    uint64_t staging_copies;           // full DXGI subresource -> CPU-readable staging
    uint64_t cpu_readbacks;            // successful full staging maps for reading
    uint64_t cpu_frames;               // completed byte outputs (DXGI or system memory)
    uint64_t leased_frames;            // verified, decoder-bound DXGI outputs only
    uint64_t uploaded_frames;          // software AYUV converted to RGBA8
} LRDecodeTransfers;
void lr_decode_transfers(const LRCodec *codec, LRDecodeTransfers *out);

// Borrowed on the window owner thread. Null unless hardware video processing works.
struct ID3D11Device *lr_viewer_video_device(LRWindow *window);
// Consumes the lease on every return. Retains the newest picture for repaint.
int32_t lr_present_surface(LRWindow *window, LRDecodedSurface *lease);
void lr_retire_surface(LRWindow *window);
int lr_surface_needs_repaint(LRWindow *window);
int32_t lr_recheck_surface(LRWindow *window);
// Recreate a removed viewer device/swap chain on the existing HWND for byte presentation.
int32_t lr_recover_viewer(LRWindow *window);
typedef struct LRViewerTransfers {
    uint64_t surface_presents, cpu_uploads, byte_presents;
} LRViewerTransfers;
void lr_viewer_transfers(LRWindow *window, LRViewerTransfers *out);
#ifdef __cplusplus
}

#include <memory>
struct IMFMediaBuffer;
struct ID3D11DeviceContext;

namespace landremote::decoder {
// Validated AYUV aperture, signed byte stride, tightly packed RGBA destination.
void convertAyuvToRgba(const uint8_t *scan0, int pitch, int x, int y, int width, int height,
                       LRColorMatrix matrix, LRColorRange range, uint8_t *rgba);

struct AyuvLayout {
    int codedW, codedH, pitch, apX, apY, width, height;
    LRColorMatrix matrix;
    LRColorRange range;
};

// Single producer on one immediate context. The caller owns the output lease.
class AyuvUploader final {
    LRUploadSlot *pool[6]{}; // four in-flight blits, retained picture, incoming frame
    std::unique_ptr<uint8_t[]> rgba;
    size_t capacity = 0;
public:
    AyuvUploader() = default;
    ~AyuvUploader();
    int32_t upload(ID3D11DeviceContext *context, IMFMediaBuffer *buffer, const AyuvLayout &layout,
                   int64_t time, LRDecodedSurface *out);
};

struct SurfaceLease final {
    LRDecodedSurface frame{};
    SurfaceLease() = default;
    SurfaceLease(const SurfaceLease &) = delete;
    SurfaceLease &operator=(const SurfaceLease &) = delete;
    ~SurfaceLease() { lr_release_surface(&frame); }
};
}
#endif
