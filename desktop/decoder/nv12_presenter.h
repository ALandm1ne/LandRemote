#pragma once
#include "decode_surface.h"
#include "p010_presenter.h"
#include "viewport_request.h"
#include <dxgicommon.h>
#include <landremote/render/d3d11_surface_item.h>

namespace landremote::decoder {

struct QuickSurface;

DXGI_COLOR_SPACE_TYPE resolveSourceColorSpace(int matrix, int range);

// Only software HEVC 4:4:4 is converted and cropped before upload.
constexpr DXGI_FORMAT decodedSurfaceFormat(int chroma, bool hardware)
{
    if (chroma == LR_CHROMA_444) return hardware ? DXGI_FORMAT_AYUV : DXGI_FORMAT_R8G8B8A8_UNORM;
    return DXGI_FORMAT_NV12;
}

// Aperture-relative source, plus the corresponding sampling region in RGBA.
struct Nv12Blit {
    render::Rect sourceRectPx;
    QSize output;
    render::AppliedViewport viewport;
    bool budgetLimited = false;

    // Called after validating the aperture against the parent texture.
    RECT inputRect(RECT aperture) const;
    void useFullAperture();
};
std::optional<Nv12Blit> planSurfaceBlit(const ViewportRequest &, QSize frame, DXGI_FORMAT);
std::optional<Nv12Blit> planNv12Blit(const ViewportRequest &request, QSize frame,
                                      DXGI_FORMAT format = DXGI_FORMAT_NV12);

// NV12, AYUV, packed VUYA or uploaded RGBA in, four pooled RGBA outputs. The codec
// thread retains input leases through the blit fence on the shared context.
// The device must be the one passed to lr_open_surface_decoder and Quick.
class Nv12Presenter final {
public:
    explicit Nv12Presenter(ID3D11Device *device, std::shared_ptr<PixelBudget> budget = {});
    ~Nv12Presenter();
    HRESULT checkConversion(DXGI_FORMAT format);
    P010Presenter &p010();
    HRESULT prepareSDR(const P010Presenter::Frame &, float whiteNits, render::SurfaceFrame &);
    void setTargetBounds(UINT width, UINT height);
    void setViewport(const ViewportRequest &request) { viewport_ = request; }
    void setFrameRate(UINT fps) { frameRate_ = fps; }

    // Upload synchronously inside withLockedAyuv. S_FALSE from prepareQuick
    // means a draw was submitted. Poll until S_OK before publishing its identity.
    HRESULT uploadPacked(const AyuvReadView &, QuickSurface &);
    HRESULT prepareQuick(const QuickSurface &, render::FrameMeta, render::SurfaceFrame &);
    HRESULT pollProof(render::SurfaceFrame &);
    bool hasPendingBlits() const;

    // Allow the worker to discard a superseded blit before publication.
    HRESULT prepare(std::shared_ptr<SurfaceLease> source, render::FrameMeta meta, render::SurfaceFrame &out);
    HRESULT present(std::unique_ptr<SurfaceLease> source, render::D3D11SurfaceFeed &feed, render::FrameMeta meta);

    // S_FALSE = no decoder output yet. S_OK = converted and queued.
    // Decode or conversion errors clear the feed.
    HRESULT queueNext(LRCodec *codec, render::D3D11SurfaceFeed &feed, int64_t &time100ns, render::FrameMeta meta);

    // GPU conversion only; not evidence that the input is a decoder output.
    // Kept separate so a byte-path comparator can share the exact same blit.
    HRESULT convert(ID3D11Texture2D *texture, UINT slice, RECT visible, render::Texture2D &rgba);
    HRESULT retireCompletedBlits();
    bool lastBlitBudgetLimited() const { return budgetLimited_; }
    uint64_t blits() const { return blits_; }
    uint64_t nonzeroDecoderSlices() const { return nonzeroSlices_; }

private:
    HRESULT blit(ID3D11Texture2D *, UINT, RECT, DXGI_COLOR_SPACE_TYPE,
                 std::shared_ptr<SurfaceLease>, render::SurfaceFrame &);
    HRESULT blitOnce(ID3D11Texture2D *, const D3D11_TEXTURE2D_DESC &, UINT, RECT, DXGI_COLOR_SPACE_TYPE,
                     const Nv12Blit &, std::shared_ptr<SurfaceLease>, render::SurfaceFrame &);
    struct State;
    std::unique_ptr<State> state_;
    ViewportRequest viewport_;
    UINT frameRate_ = LR_FPS;
    bool budgetLimited_ = false;
    uint64_t blits_ = 0, nonzeroSlices_ = 0;
};

} // namespace landremote::decoder
