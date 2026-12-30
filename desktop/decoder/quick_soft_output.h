#pragma once
#include "decode_backend.h"
#include "decode_surface.h"
#include "p010_presenter.h"

namespace landremote::decoder {
class Nv12Presenter;
struct PackedAyuvInput;

struct QuickSoftPicture : SoftPicture {
    uint64_t decoderGeneration = 0;
    uint32_t recoveryId = 0;
};

// Packed bytes never enter LRDecodedSurface. Only the final RGBA texture can
// be handed to Quick. The two input lease types have different recycle fences.
struct QuickSurface {
    SurfaceEncoding encoding = SurfaceEncoding::Nv12;
    std::shared_ptr<SurfaceLease> surface;
    std::shared_ptr<PackedAyuvInput> packed;
    P010Presenter::Frame p010;

    QuickSurface() = default;
    QuickSurface(const QuickSurface &) = delete;
    QuickSurface &operator=(const QuickSurface &) = delete;
    QuickSurface(QuickSurface &&) = default;
    QuickSurface &operator=(QuickSurface &&) = default;
    explicit operator bool() const { return surface || packed || p010; }
};

struct DecodeLimits {
    uint32_t maxWidth = 3840, maxHeight = 2160, maxAU = 4u << 20;
    // Local extension only. The legacy Hello, Config and probes stay 8-bit.
    std::optional<LRVideoSpecV1> hdr;
};

// Opening a decoder selects one output contract for its entire lifetime.
// Surface-only decoders never need to expose private MFT entry points.
struct QuickOutput {
    DecodePath path = DecodePath::Unsupported;
    PumpStatus (*pop)(LRCodec *, QuickSoftPicture &) = nullptr;
    HRESULT (*materialize)(LRCodec *, const QuickSoftPicture &, DecodePath, Nv12Presenter &, QuickSurface &) = nullptr;
    // Pop through the real MF bridge only. Frozen recovery tests supply a
    // surface-only implementation, with no MF or 10-bit symbols linked in.
    int32_t (*popP010)(LRCodec *, LRDecodedSurface *, LRDecodedColorV1 *) = nullptr;
};

using OpenQuickDecoder = HRESULT (*)(ID3D11Device *, int, int, const DecodeLimits &,
                                     const std::shared_ptr<PixelBudget> &, bool, LRCodec **, QuickOutput &);
HRESULT openQuickDecoder(ID3D11Device *, int codec, int chroma, const DecodeLimits &,
                         const std::shared_ptr<PixelBudget> &, bool softwareOnly, LRCodec **, QuickOutput &);
PumpStatus popQuickSoftwarePicture(LRCodec *, QuickSoftPicture &);
HRESULT materializeQuickPicture(LRCodec *, const QuickSoftPicture &, DecodePath, Nv12Presenter &, QuickSurface &);

} // namespace landremote::decoder
