#pragma once

#include <landremote/render/frame_geometry.h>
#include <d3d11.h>
#include <wrl/client.h>

namespace landremote::render {

struct PresentedFrame {
    FrameMeta meta;
    ViewportLayout layout;
    std::uint64_t outputGeneration{}, visibilityGeneration{}, layoutRevision{};
    FPoint canvasOriginPx{};
};

struct HdrTicket {
    std::uint64_t epoch{}, decoderGeneration{}, outputGeneration{}, visibilityGeneration{}, layoutRevision{};
    std::uint32_t configId{};
};

// A validated, timestamp-matched Main10 AU copied to a single P010 texture.
// Freeze the ticket before dispatch to the decoder. Never retag late output.
struct HdrFrame {
    HdrTicket ticket;
    FrameMeta meta;
    Rect aperture;
    Microsoft::WRL::ComPtr<ID3D11Texture2D> p010;
};

// The producer retains the input textures/leases until this event signals,
// even after a failed Present. A non-null event always means work was submitted.
using SamplingDone = Microsoft::WRL::ComPtr<ID3D11Query>;

// GUI thread only. The HWND is dedicated to this swap chain. Serialize device
// submissions with the decoder and call after Quick's offscreen endFrame().
// On S_FALSE pause and reconfigure when exposed. A preflight E_INVALIDARG
// rejects just that submission. On output failure hide the window and request
// SDR recovery. Never present PQ through an SDR Quick window.
class HdrPresenter final {
public:
    HdrPresenter(ID3D11Device *device, HWND window);
    ~HdrPresenter();
    HdrPresenter(const HdrPresenter &) = delete;
    HdrPresenter &operator=(const HdrPresenter &) = delete;

    // Call on configuration, display, DPI, size, fullscreen or exposure change.
    // Re-probes the real target. Call acknowledge only after the current
    // configuration succeeds on both sides of the local pipe.
    HRESULT configure(std::uint64_t epoch, std::uint32_t configId, std::uint64_t decoderGeneration);
    HdrTicket ticket() const;
    bool acknowledge(const HdrTicket &current);
    HRESULT setLayout(const ViewportLayout &layout, FPoint canvasOriginPx = {});
    // Poll even on a static desktop. On S_OK redraw with the current Quick UI
    // if the local SDR white level changed since the last presentation.
    HRESULT refreshOutput(bool &needsRedraw);
    // Call immediately on focus/exposure loss, decoder reset or shutdown.
    void invalidate();

    // ui is optional, full client size, premultiplied sRGB in RGBA8 UNORM.
    // Supply an empty completion handle for each submission. Redraw uses only
    // the current linear video image and cannot advance the video sequence.
    HRESULT present(const HdrFrame &frame, ID3D11Texture2D *ui, SamplingDone &done);
    HRESULT redraw(ID3D11Texture2D *ui, SamplingDone &done);
    std::optional<PresentedFrame> presented();

private:
    struct Impl;
    std::unique_ptr<Impl> d;
};

} // namespace landremote::render
