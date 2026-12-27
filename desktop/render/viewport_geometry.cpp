#include <landremote/render/viewport_geometry.h>

#include "../../internal/winmedia/viewport_math.hpp"
#include <algorithm>
#include <cmath>
#include <limits>

namespace landremote::render {
namespace {

bool validMode(ScaleMode mode)
{
    return mode == ScaleMode::Fit || mode == ScaleMode::Actual1To1 || mode == ScaleMode::Fill;
}

double finiteOrZero(double value)
{
    return std::isfinite(value) ? value : 0;
}

FPoint clampPan(FPoint pan, FPoint limit)
{
    return {std::clamp(finiteOrZero(pan.x), 0., limit.x),
            std::clamp(finiteOrZero(pan.y), 0., limit.y)};
}

bool containsPixel(const FRect &rect, double x, double y)
{
    return x >= rect.x && x < rect.x + rect.width && y >= rect.y && y < rect.y + rect.height;
}

// The pipe reconstructs an integer coordinate with round(norm * (extent - 1)).
// Keep intermediate coordinates continuous, including fractional DPI input.
using viewport::mapPixel;

double normalized(double pixel, int extent)
{
    return extent <= 1 ? 0 : std::clamp(pixel / (extent - 1), 0., 1.);
}

double project(double norm, int frame, double source, double sourceSize, double dest, double destSize)
{
    // Compare in normalized space so a divide/multiply round trip cannot
    // place the first or last visible sample just outside the hit region.
    norm = std::clamp(norm, 0., 1.);
    const double first = normalized(source, frame);
    if (norm == first) return dest;
    if (norm == normalized(source + (sourceSize - 1), frame)) return dest + destSize - 1;
    if (sourceSize != destSize && (sourceSize <= 1 || destSize <= 1))
        return norm < first ? dest - 1 : dest + destSize;
    return dest + mapPixel(norm * (frame - 1) - source, sourceSize, destSize);
}

double edgeVelocity(double offset, double extent, double band, double speed)
{
    const double last = extent - 1;
    if (last <= 0) return 0;
    band = std::min(band, last / 2);
    const double distance = std::min(offset, last - offset);
    const double t = 1 - std::clamp(distance / band, 0., 1.);
    return (offset < last / 2 ? -speed : speed) * t * t;
}

} // namespace

PhysicalRect fitViewportPixels(int cw, int ch, int fw, int fh)
{
    const auto r = viewport::fitViewportPixels(cw, ch, fw, fh);
    return {r.x, r.y, r.width, r.height};
}

ViewportLayout ComputeViewportLayout(int remoteWidthPx, int remoteHeightPx,
                                     int clientWidthPx, int clientHeightPx,
                                     double devicePixelRatio, ScaleMode mode,
                                     std::optional<FPoint> panOffsetPx, std::uint64_t geometryRevision, double zoom)
{
    ViewportLayout layout;
    layout.revision = geometryRevision;
    layout.mode = validMode(mode) || mode == ScaleMode::Manual ? mode : ScaleMode::Fit;
    if (std::isfinite(devicePixelRatio) && devicePixelRatio > 0)
        layout.devicePixelRatio = devicePixelRatio;
    if (remoteWidthPx <= 0 || remoteHeightPx <= 0 || clientWidthPx <= 0 || clientHeightPx <= 0)
        return layout;

    layout.remoteWidthPx = remoteWidthPx;
    layout.remoteHeightPx = remoteHeightPx;
    layout.canvasWidthPx = clientWidthPx;
    layout.canvasHeightPx = clientHeightPx;
    const double rw = remoteWidthPx, rh = remoteHeightPx;
    const double cw = clientWidthPx, ch = clientHeightPx;
    auto &src = layout.sourceRectPx;
    auto &dst = layout.destRectPx;
    src = {0, 0, rw, rh};
    dst = {0, 0, cw, ch};
    switch (layout.mode) {
    case ScaleMode::Fit: {
        layout.effectiveScale = std::min(cw / rw, ch / rh);
        const auto fit = fitViewportPixels(clientWidthPx, clientHeightPx, remoteWidthPx, remoteHeightPx);
        dst = {double(fit.x), double(fit.y), double(fit.width), double(fit.height)};
        break;
    }
    case ScaleMode::Actual1To1:
        layout.effectiveScale = 1;
        src.width = dst.width = std::min(rw, cw);
        src.height = dst.height = std::min(rh, ch);
        dst.x = std::floor((cw - dst.width) / 2);
        dst.y = std::floor((ch - dst.height) / 2);
        break;
    case ScaleMode::Manual: {
        layout.effectiveScale = std::clamp(std::isfinite(zoom) ? zoom : 1., .25, 4.);
        const auto gridW = std::max(1., std::round(rw * layout.effectiveScale));
        const auto gridH = std::max(1., std::round(rh * layout.effectiveScale));
        dst.width = std::min(cw, gridW);
        dst.height = std::min(ch, gridH);
        dst.x = std::floor((cw - dst.width) / 2);
        dst.y = std::floor((ch - dst.height) / 2);
        src.width = dst.width * rw / gridW;
        src.height = dst.height * rh / gridH;
        break;
    }
    case ScaleMode::Fill:
        layout.effectiveScale = std::max(cw / rw, ch / rh);
        // Only the overflow axis is cropped. Leave the other extent exact.
        if (std::int64_t(clientWidthPx) * remoteHeightPx < std::int64_t(clientHeightPx) * remoteWidthPx)
            src.width = std::min(rw, cw * rh / ch);
        else
            src.height = std::min(rh, ch * rw / cw);
        break;
    }

    layout.maxPanPx = {rw - src.width, rh - src.height};
    layout.isPannableX = layout.maxPanPx.x > 0;
    layout.isPannableY = layout.maxPanPx.y > 0;
    const FPoint center{layout.maxPanPx.x / 2, layout.maxPanPx.y / 2};
    layout.clampedPanPx = clampPan(panOffsetPx.value_or(center), layout.maxPanPx);
    const bool snap = layout.mode == ScaleMode::Actual1To1;
    src.x = snap ? std::round(layout.clampedPanPx.x) : layout.clampedPanPx.x;
    src.y = snap ? std::round(layout.clampedPanPx.y) : layout.clampedPanPx.y;
    // Destination edges are integral in all modes.
    layout.is1To1PixelExact = layout.effectiveScale == 1 && src.width == dst.width && src.height == dst.height
        && src.x == std::floor(src.x) && src.y == std::floor(src.y);
    return layout;
}

std::optional<BlitSource> ComputeBlitSource(const ViewportLayout &layout, int alignmentPx)
{
    const auto &s = layout.sourceRectPx;
    if (alignmentPx <= 0 || s.isEmpty()) return std::nullopt;
    const double left = std::floor(s.x / alignmentPx) * alignmentPx;
    const double top = std::floor(s.y / alignmentPx) * alignmentPx;
    const double right = std::ceil((s.x + s.width) / alignmentPx) * alignmentPx;
    const double bottom = std::ceil((s.y + s.height) / alignmentPx) * alignmentPx;
    if (!(left >= 0 && top >= 0 && right <= layout.remoteWidthPx && bottom <= layout.remoteHeightPx))
        return std::nullopt;
    return BlitSource{{int(left), int(top), int(right - left), int(bottom - top)},
                      {s.x - left, s.y - top, s.width, s.height}};
}

FPoint LogicalToPhysicalPx(const ViewportLayout &layout, FPoint logical)
{
    return {finiteOrZero(logical.x * layout.devicePixelRatio), finiteOrZero(logical.y * layout.devicePixelRatio)};
}

FPoint PhysicalPxToLogical(const ViewportLayout &layout, FPoint physical)
{
    return {finiteOrZero(physical.x / layout.devicePixelRatio), finiteOrZero(physical.y / layout.devicePixelRatio)};
}

RemotePointPx ClientPxToRemotePx(const ViewportLayout &layout, double clientX, double clientY)
{
    const auto &dst = layout.destRectPx;
    const auto &src = layout.sourceRectPx;
    if (!std::isfinite(clientX) || !std::isfinite(clientY) || dst.isEmpty() || src.isEmpty()) return {};
    auto snap = [](double v) { return std::abs(v - std::round(v)) < 1e-9 ? std::round(v) : v; };
    clientX = snap(clientX);
    clientY = snap(clientY);
    if (!containsPixel(dst, clientX, clientY)) return {};
    clientX = std::min(clientX, dst.x + dst.width - 1);
    clientY = std::min(clientY, dst.y + dst.height - 1);
    return {src.x + mapPixel(clientX - dst.x, dst.width, src.width),
            src.y + mapPixel(clientY - dst.y, dst.height, src.height), true};
}

RemoteNormalized ClientPxToRemoteNormalized(const ViewportLayout &layout, double clientX, double clientY)
{
    const auto p = ClientPxToRemotePx(layout, clientX, clientY);
    return {normalized(p.remoteX, layout.remoteWidthPx), normalized(p.remoteY, layout.remoteHeightPx), p.insideVideo};
}

ClientPointPx RemoteNormalizedToClientPx(const ViewportLayout &layout, double normX, double normY)
{
    const auto &dst = layout.destRectPx;
    const auto &src = layout.sourceRectPx;
    if (dst.isEmpty() || !std::isfinite(normX) || !std::isfinite(normY)) return {};
    return {project(normX, layout.remoteWidthPx, src.x, src.width, dst.x, dst.width),
            project(normY, layout.remoteHeightPx, src.y, src.height, dst.y, dst.height)};
}

FPoint EdgeFollowPanStep(const ViewportLayout &layout, double clientX, double clientY,
                         double edgeBandPx, double maxSpeedPxPerStep)
{
    const auto &dst = layout.destRectPx;
    auto pan = layout.clampedPanPx;
    if (!containsPixel(dst, clientX, clientY) || !std::isfinite(edgeBandPx) || edgeBandPx <= 0
        || !std::isfinite(maxSpeedPxPerStep) || maxSpeedPxPerStep <= 0) return pan;
    edgeBandPx = std::min(edgeBandPx, std::min(dst.width, dst.height) / 3);
    pan.x += edgeVelocity(clientX - dst.x, dst.width, edgeBandPx, maxSpeedPxPerStep);
    pan.y += edgeVelocity(clientY - dst.y, dst.height, edgeBandPx, maxSpeedPxPerStep);
    return clampPan(pan, layout.maxPanPx);
}

FPoint DragPanStep(const ViewportLayout &layout, double deltaClientX, double deltaClientY)
{
    auto pan = layout.clampedPanPx;
    if (layout.effectiveScale <= 0 || !std::isfinite(deltaClientX) || !std::isfinite(deltaClientY)) return pan;
    pan.x -= deltaClientX / layout.effectiveScale;
    pan.y -= deltaClientY / layout.effectiveScale;
    return clampPan(pan, layout.maxPanPx);
}

Rect ComputeInitialWindowRect(Rect workAreaPx, int remoteWidthPx, int remoteHeightPx,
                              int chromeInsetTopPx, int chromeInsetBottomPx,
                              int chromeInsetLeftPx, int chromeInsetRightPx,
                              std::optional<Rect> savedWindowRectPx, int minWidthPx, int minHeightPx)
{
    if (workAreaPx.isEmpty()) return {};
    // Leave at least one pixel for content, even with corrupt insets.
    auto chrome = [](int first, int second, int extent) {
        const auto total = std::int64_t(std::max(0, first)) + std::max(0, second);
        return int(std::min<std::int64_t>(total, extent - 1));
    };
    const int w = workAreaPx.width, h = workAreaPx.height;
    const int insetW = chrome(chromeInsetLeftPx, chromeInsetRightPx, w);
    const int insetH = chrome(chromeInsetTopPx, chromeInsetBottomPx, h);
    minWidthPx = std::clamp(minWidthPx, insetW + 1, w);
    minHeightPx = std::clamp(minHeightPx, insetH + 1, h);

    // Clamp the position after resizing. Work-area origins may be negative.
    auto position = [](int origin, int space, std::int64_t offset) {
        const auto value = origin + std::clamp<std::int64_t>(offset, 0, space);
        return int(std::min<std::int64_t>(value, std::numeric_limits<int>::max()));
    };
    if (savedWindowRectPx && !savedWindowRectPx->isEmpty()) {
        auto rect = *savedWindowRectPx;
        rect.width = std::clamp(rect.width, minWidthPx, w);
        rect.height = std::clamp(rect.height, minHeightPx, h);
        rect.x = position(workAreaPx.x, w - rect.width, std::int64_t(rect.x) - workAreaPx.x);
        rect.y = position(workAreaPx.y, h - rect.height, std::int64_t(rect.y) - workAreaPx.y);
        return rect;
    }

    int width = std::max(minWidthPx, int(std::int64_t(w) * 4 / 5));
    int height = std::max(minHeightPx, int(std::int64_t(h) * 4 / 5));
    if (remoteWidthPx > 0 && remoteHeightPx > 0) {
        const double rw = remoteWidthPx, rh = remoteHeightPx;
        // Grow past the margin only when a minimum size requires it. If the
        // aspect cannot fit, the work area wins and the video can letterbox.
        const double target = std::min((width - insetW) / rw, (height - insetH) / rh);
        const double minimum = std::max((minWidthPx - insetW) / rw, (minHeightPx - insetH) / rh);
        const double maximum = std::min((w - insetW) / rw, (h - insetH) / rh);
        const double scale = std::min(maximum, std::max(minimum, target));
        width = std::clamp(int(std::round(rw * scale)) + insetW, minWidthPx, w);
        height = std::clamp(int(std::round(rh * scale)) + insetH, minHeightPx, h);
    }
    return {position(workAreaPx.x, w - width, (w - width) / 2),
            position(workAreaPx.y, h - height, (h - height) / 2), width, height};
}

ViewportPrefs ResolveViewportPrefs(const ViewportPrefs &global, const ViewportPrefsOverride &peer)
{
    auto flag = [](std::optional<int> value) { return !value || *value == 0 || *value == 1; };
    const auto mode = peer.scaleMode.value_or(global.scaleMode);
    if (!validMode(global.scaleMode) || !validMode(mode) || !flag(peer.defaultWindowed)
        || !flag(peer.edgePanEnabled) || !flag(peer.rememberWindowBounds)) return {};
    return {mode, peer.defaultWindowed.value_or(global.defaultWindowed) != 0,
            peer.edgePanEnabled.value_or(global.edgePanEnabled) != 0,
            peer.rememberWindowBounds.value_or(global.rememberWindowBounds) != 0};
}

} // namespace landremote::render
