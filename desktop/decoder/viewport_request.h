#pragma once

#include <QSize>
#include <guiddef.h>
#include <landremote/render/viewport_geometry.h>

namespace landremote::decoder {

// Snapshot copied to the codec thread. Never apply pan or a manual zoom crop
// calculated for an old resolution to the first frame of a new resolution.
struct ViewportRequest {
    QSize canvas;
    double dpr = 1;
    render::ScaleMode mode = render::ScaleMode::Fit;
    std::optional<render::FPoint> pan;
    quint64 revision = 0;
    QSize remote;
    std::optional<render::ViewportLayout> overrideLayout;

    render::ViewportLayout layoutFor(QSize frame) const {
        const bool same = remote.isEmpty() || remote == frame;
        if (same && overrideLayout && overrideLayout->remoteWidthPx == frame.width() &&
            overrideLayout->remoteHeightPx == frame.height()) return *overrideLayout;
        const auto size = canvas.isEmpty() ? frame : canvas;
        return render::ComputeViewportLayout(frame.width(), frame.height(), size.width(), size.height(),
                                             dpr, mode, same ? pan : std::nullopt, revision);
    }
};

// Texture-local metadata follows the same lifetime as the pooled RGBA pixels,
// including when the feed replaces a pending frame before Quick imports it.
inline constexpr GUID viewportGuid{0x8321e383, 0x1c07, 0x4706, {0x92,0x3d,0xe7,0x63,0xf9,0x29,0x31,0xef}};
struct TextureViewport {
    render::ViewportLayout layout;
    render::FRect sampleRectPx;
};

} // namespace landremote::decoder
