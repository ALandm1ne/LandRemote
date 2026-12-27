#pragma once

#include <algorithm>
#include <cstdint>

namespace landremote::viewport {
struct Pixels { int x, y, width, height; };

inline Pixels fitViewportPixels(int canvasW, int canvasH, int frameW, int frameH)
{
    if (canvasW <= 0 || canvasH <= 0 || frameW <= 0 || frameH <= 0) return {};
    // Preserve the presenter's even-axis centering rule for scaled frames.
    // When the frame already fits at 1:1, keep odd source extents intact.
    int vw = canvasW, vh = canvasH;
    if (std::int64_t(canvasW) * frameH <= std::int64_t(canvasH) * frameW) {
        vh = std::max(1, int(std::int64_t(canvasW) * frameH / frameW));
        if (canvasW != frameW && canvasH % 2 == 0 && vh > 1) vh &= ~1;
    } else {
        vw = std::max(1, int(std::int64_t(canvasH) * frameW / frameH));
        if (canvasH != frameH && canvasW % 2 == 0 && vw > 1) vw &= ~1;
    }
    return {(canvasW - vw) / 2, (canvasH - vh) / 2, vw, vh};
}

inline double mapPixel(double offset, double fromExtent, double toExtent)
{
    if (fromExtent == toExtent) return offset;
    if (fromExtent <= 1 || toExtent <= 1) return 0;
    return offset * (toExtent - 1) / (fromExtent - 1);
}

// Exact rounding for integer HWND coordinates, including large monitors.
inline std::int32_t mapPixelIndex(std::int32_t offset, int from, int to)
{
    if (from <= 1 || to <= 1) return 0;
    const std::int64_t a = from - 1, b = to - 1;
    return std::int32_t((offset * b + a / 2) / a);
}
} // namespace landremote::viewport
