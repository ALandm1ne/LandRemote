#pragma once

#include <QSize>
#include <landremote/render/frame_geometry.h>
#ifdef LANDREMOTE_RECOVERY_TEST_METADATA
#include <guiddef.h>
#endif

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
    double zoom = 1;
    // Set only while retaining the same source and display. An absolute
    // pan from a previous resolution cannot be applied to the new frame.
    std::optional<render::FPoint> normalizedCenter;
    quint64 windowGeneration = 0, visibilityEpoch = 0;
    quint64 sourceRevision = 0, displayRevision = 0;
    render::FPoint canvasOriginPx;

    // A proof may outlive a viewport update. Compare the applied view against
    // the current request before publishing the original draw identity.
    bool matches(const render::AppliedViewport &view) const {
        return view.windowGeneration == windowGeneration && view.visibilityEpoch == visibilityEpoch &&
               view.frame.sourceRevision == sourceRevision && view.frame.displayRevision == displayRevision &&
               view.layout.revision == revision &&
               view.canvasOriginPx.x == canvasOriginPx.x && view.canvasOriginPx.y == canvasOriginPx.y &&
               render::sameMapping(view.layout, layoutFor({view.frame.encodedWidth, view.frame.encodedHeight}));
    }

    render::ViewportLayout layoutFor(QSize frame) const {
        const bool same = remote.isEmpty() || remote == frame;
        const auto size = canvas.isEmpty() ? frame : canvas;
        if (same && overrideLayout && overrideLayout->remoteWidthPx == frame.width() &&
            overrideLayout->remoteHeightPx == frame.height() && overrideLayout->revision == revision &&
            overrideLayout->canvasWidthPx == size.width() && overrideLayout->canvasHeightPx == size.height() &&
            overrideLayout->devicePixelRatio == dpr) return *overrideLayout;
        const auto compute = [&](std::optional<render::FPoint> offset) {
            return render::ComputeViewportLayout(frame.width(), frame.height(), size.width(), size.height(),
                                                 dpr, mode, offset, revision, zoom);
        };
        const auto layout = compute(same ? pan : std::nullopt);
        if (same || !normalizedCenter || layout.sourceRectPx.isEmpty()) return layout;
        return compute(render::FPoint{
            normalizedCenter->x * frame.width() - layout.sourceRectPx.width / 2,
            normalizedCenter->y * frame.height() - layout.sourceRectPx.height / 2});
    }
};

#ifdef LANDREMOTE_RECOVERY_TEST_METADATA
// The frozen decoder_recovery_test still inspects the pre-S1 texture format.
// Only that target builds this compatibility probe.
inline constexpr GUID viewportGuid{0x8321e383, 0x1c07, 0x4706, {0x92,0x3d,0xe7,0x63,0xf9,0x29,0x31,0xef}};
struct TextureViewport {
    render::ViewportLayout layout;
    render::FRect sampleRectPx;
};
#endif

} // namespace landremote::decoder
