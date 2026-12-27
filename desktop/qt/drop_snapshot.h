#pragma once

#include <landremote/render/frame_geometry.h>

namespace viewer {

// Immutable drag target. The live pointer and file paths arrive only at drop.
// A newer video frame may keep the same geometry and presentation authority.
struct DropSnapshot {
    landremote::render::AppliedViewport target;
    quint64 sessionGeneration{}, focusGeneration{};

    bool matches(const DropSnapshot &now) const
    {
        const auto &v = now.target;
        return sessionGeneration == now.sessionGeneration && focusGeneration == now.focusGeneration &&
            target.frame.mediaEpoch == v.frame.mediaEpoch && target.frame.configId == v.frame.configId &&
            target.frame.sourceRevision == v.frame.sourceRevision && target.frame.displayRevision == v.frame.displayRevision &&
            target.windowGeneration == v.windowGeneration && target.visibilityEpoch == v.visibilityEpoch &&
            target.canvasOriginPx.x == v.canvasOriginPx.x && target.canvasOriginPx.y == v.canvasOriginPx.y &&
            target.layout.revision == v.layout.revision && landremote::render::sameMapping(target.layout, v.layout);
    }
};
} // namespace viewer
