#pragma once

#include <landremote/render/viewport_geometry.h>
#include <QtGlobal>
#include <memory>
#include <mutex>

namespace landremote::render {

struct FrameGeometry {
    std::uint64_t mediaEpoch{}, sourceRevision{}, displayRevision{};
    std::uint32_t configId{};
    std::int32_t sourceWidth{}, sourceHeight{}, encodedWidth{}, encodedHeight{};
    Rect videoRectPx{};
    bool verifiedSource{}, fullSource{};
};

struct AppliedViewport {
    FrameGeometry frame;
    ViewportLayout layout;
    FRect sampleRectPx;
    FPoint canvasOriginPx;
    std::uint64_t windowGeneration{}, visibilityEpoch{};
    bool nearest{}, pixelExact{}, sourcePixelExact{};
};

struct FrameMeta {
    qint64 captureNs = 0, receivedNs = 0;
    quint64 seq = 0;
    bool tagged = false;
    int width = 0, height = 0;
    quint32 configId = 0;
    quint64 epoch = 0;
};

struct PresentationCommit {
    FrameMeta meta;
    AppliedViewport viewport;
};

using Commit = std::shared_ptr<const PresentationCommit>;

inline bool sameMapping(const ViewportLayout &a, const ViewportLayout &b)
{
    auto equal = [](FRect x, FRect y) {
        return x.x == y.x && x.y == y.y && x.width == y.width && x.height == y.height;
    };
    return a.remoteWidthPx == b.remoteWidthPx && a.remoteHeightPx == b.remoteHeightPx
        && a.canvasWidthPx == b.canvasWidthPx && a.canvasHeightPx == b.canvasHeightPx
        && a.devicePixelRatio == b.devicePixelRatio && a.mode == b.mode
        && equal(a.sourceRectPx, b.sourceRectPx) && equal(a.destRectPx, b.destRectPx);
}

// Shared by one window attachment only. No Quick, controller or GPU ownership.
struct PresentationState {
    mutable std::mutex mutex;
    Commit drawing, shown;
    std::uint64_t windowGeneration{}, visibilityEpoch{};

    bool current(const AppliedViewport &v) const
    {
        return v.windowGeneration == windowGeneration && v.visibilityEpoch == visibilityEpoch;
    }
    std::uint64_t clear(bool revoke = true)
    {
        std::lock_guard lock(mutex);
        if (revoke) ++visibilityEpoch;
        drawing.reset();
        shown.reset();
        return visibilityEpoch;
    }
    bool vacant(std::uint64_t epoch) const
    {
        std::lock_guard lock(mutex);
        return visibilityEpoch == epoch && !drawing && !shown;
    }
    void stage(Commit next)
    {
        std::lock_guard lock(mutex);
        drawing = current(next->viewport) ? std::move(next) : nullptr;
    }
    void swap()
    {
        std::lock_guard lock(mutex);
        if (drawing && current(drawing->viewport)) shown = std::move(drawing);
    }
    Commit snapshot(bool forInput) const
    {
        std::lock_guard lock(mutex);
        if (!shown || !current(shown->viewport)) return {};
        if (forInput && drawing) {
            const auto &a = drawing->viewport, &b = shown->viewport;
            if (a.frame.mediaEpoch != b.frame.mediaEpoch || a.frame.configId != b.frame.configId ||
                a.frame.sourceRevision != b.frame.sourceRevision || a.frame.displayRevision != b.frame.displayRevision ||
                a.canvasOriginPx.x != b.canvasOriginPx.x || a.canvasOriginPx.y != b.canvasOriginPx.y ||
                !sameMapping(a.layout, b.layout)) return {};
        }
        return shown;
    }
};
} // namespace landremote::render
