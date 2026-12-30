#pragma once
#include "media.h"
#include "color_pipeline.h"
#include "ayuv_contract.h"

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

// Only for verified 10-bit 4:2:0 PQ/BT.2020 streams. A successful open
// configures DXVA, but the first real picture must still prove P010.
// Pass an empty lease and a zeroed color with size/version initialized.
int32_t lr_open_surface_decoder_v2(struct ID3D11Device *device, const LRVideoSpecV1 *spec,
                                    LRCodec **out, char *name, int32_t capacity);
int32_t lr_pop_surface_v2(LRCodec *codec, LRDecodedSurface *lease, LRDecodedColorV1 *color);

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

#include <atomic>
#include <memory>
#include <utility>
struct IMFMediaBuffer;
struct ID3D11DeviceContext;

namespace landremote::decoder {
// Validated AYUV aperture, signed byte stride, tightly packed RGBA destination.
void convertAyuvToRgba(const uint8_t *scan0, int pitch, int x, int y, int width, int height,
                       LRColorMatrix matrix, LRColorRange range, uint8_t *rgba);

// Shared by the codec, upload and presentation pools. Charges follow the
// storage through retirement, including leases that outlive a codec.
class PixelBudget final {
    friend class PixelReservation;
    std::atomic<uint64_t> used{0};
public:
    static constexpr uint64_t limit = 512ull << 20;
    uint64_t bytes() const { return used.load(std::memory_order_relaxed); }
};

class PixelReservation final {
    std::shared_ptr<PixelBudget> budget;
    uint64_t bytes = 0;
public:
    PixelReservation() = default;
    PixelReservation(const PixelReservation &) = delete;
    PixelReservation &operator=(const PixelReservation &) = delete;
    PixelReservation(PixelReservation &&other) noexcept { *this = std::move(other); }
    PixelReservation &operator=(PixelReservation &&other) noexcept {
        if (this != &other) {
            reset();
            budget = std::move(other.budget);
            bytes = std::exchange(other.bytes, 0);
        }
        return *this;
    }
    ~PixelReservation() { reset(); }
    bool reserve(const std::shared_ptr<PixelBudget> &owner, uint64_t size) {
        if (budget || !owner || !size) return false;
        uint64_t current = owner->bytes();
        do {
            if (size > PixelBudget::limit - current) return false;
        } while (!owner->used.compare_exchange_weak(current, current + size, std::memory_order_relaxed));
        budget = owner;
        bytes = size;
        return true;
    }
    void reset() {
        if (budget) budget->used.fetch_sub(bytes, std::memory_order_relaxed);
        budget.reset();
        bytes = 0;
    }
};

struct DecoderTuningV1 {
    uint32_t size = sizeof(DecoderTuningV1), version = 1;
    int32_t workerThreads = 0;
    uint32_t lowLatency = 1, diagnostics = 0, reserved = 0;
    bool valid() const {
        return size == sizeof(*this) && version == 1 && !reserved && lowLatency <= 1 &&
               (workerThreads == 0 || workerThreads == 1 || workerThreads == 2 ||
                workerThreads == 4 || workerThreads == 6 || workerThreads == 8);
    }
};

enum class PumpResult : uint8_t {
    Picture, NeedInput, NeedOutputCredit, EventOnly, FormatChanged,
    StreamEnded, UnsupportedOutput, Failed
};
struct PumpStatus {
    PumpResult result;
    int32_t hr;
    bool incomplete = false;
    bool consumedCredit = false;
};

enum class SoftOutputStorage : uint8_t { None, MftProvided, CallerProvided, OwnedContiguous };
struct AyuvSlot;
struct SoftPicture {
    std::shared_ptr<PixelBudget> budget;
    std::shared_ptr<AyuvSlot> slot;
    PixelReservation reservation;
    // Type-erased Release keeps MF headers and link dependencies out of
    // consumers that only move, retain or discard a picture.
    std::unique_ptr<IMFSample, void (*)(IMFSample *)> sample{nullptr, nullptr};
    std::unique_ptr<IMFMediaBuffer, void (*)(IMFMediaBuffer *)> buffer{nullptr, nullptr};
    AyuvLayout layout{};
    int64_t pts100ns = 0;
    SoftOutputStorage storage = SoftOutputStorage::None;
    mutable bool invalidated = false;
    mutable uint64_t convertUs = 0, uploadCpuUs = 0, cpuRowCopyBytes = 0;
    SoftPicture() = default;
    SoftPicture(const SoftPicture &) = delete;
    SoftPicture &operator=(const SoftPicture &) = delete;
    SoftPicture(SoftPicture &&) noexcept = default;
    SoftPicture &operator=(SoftPicture &&other) noexcept {
        if (this != &other) {
            // Release COM owners before returning their storage and budget.
            buffer = std::move(other.buffer);
            sample = std::move(other.sample);
            slot = std::move(other.slot);
            reservation = std::move(other.reservation);
            budget = std::move(other.budget);
            layout = other.layout;
            pts100ns = other.pts100ns;
            storage = other.storage;
            invalidated = other.invalidated;
            convertUs = other.convertUs;
            uploadCpuUs = other.uploadCpuUs;
            cpuRowCopyBytes = other.cpuRowCopyBytes;
        }
        return *this;
    }
};

std::shared_ptr<PixelBudget> pixelBudget(LRCodec *codec);
int32_t setDecodeLimits(LRCodec *codec, uint32_t maxWidth, uint32_t maxHeight, uint32_t maxAU,
                        const std::shared_ptr<PixelBudget> &budget = {});
// Private output consumer. Never alternate with lr_pop_surface on one codec.
PumpStatus popSoftwarePicture(LRCodec *codec, SoftPicture &out);
// The view is valid only for the synchronous duration of the callback.
int32_t withLockedAyuv(const SoftPicture &picture, AyuvReadFn read, void *opaque);
int32_t uploadSoftwarePicture(LRCodec *codec, const SoftPicture &picture, LRDecodedSurface *out,
                              AyuvConvertFn convert = nullptr);

// Single producer on one immediate context. The caller owns the output lease.
class AyuvUploader final {
    LRUploadSlot *pool[6]{}; // four in-flight blits, retained picture, incoming frame
    std::shared_ptr<PixelBudget> budget;
    PixelReservation scratch;
    std::unique_ptr<uint8_t[]> rgba;
    size_t capacity = 0;
public:
    AyuvUploader() = default;
    ~AyuvUploader();
    int32_t upload(ID3D11DeviceContext *context, IMFMediaBuffer *buffer, const AyuvLayout &layout,
                   int64_t time, LRDecodedSurface *out, AyuvConvertFn convert = nullptr,
                   const SoftPicture *picture = nullptr);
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
