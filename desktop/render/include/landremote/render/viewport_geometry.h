#pragma once

#include <cstdint>
#include <optional>

namespace landremote::render {

// Physical pixels, top-left origin. Rectangles have exclusive right/bottom edges.
struct Rect {
    int x = 0, y = 0, width = 0, height = 0;
    bool isEmpty() const { return width <= 0 || height <= 0; }
};

struct FRect {
    double x = 0, y = 0, width = 0, height = 0;
    bool isEmpty() const { return width <= 0 || height <= 0; }
};

struct FPoint {
    double x = 0, y = 0;
};

enum class ScaleMode { Fit = 0, Actual1To1 = 1, Fill = 2, Manual = 3 };

struct ViewportLayout {
    FRect sourceRectPx; // Relative to the visible remote frame, excluding decoder padding.
    FRect destRectPx;   // Relative to the video canvas, excluding window chrome.
    FPoint clampedPanPx, maxPanPx;
    double effectiveScale = 0;
    bool isPannableX = false, isPannableY = false;
    bool is1To1PixelExact = false;
    std::uint64_t revision = 0;
    int remoteWidthPx = 0, remoteHeightPx = 0;
    double devicePixelRatio = 1;
    ScaleMode mode = ScaleMode::Fit;
    int canvasWidthPx = 0, canvasHeightPx = 0;
};

// Omit pan for a centered crop. An explicit FPoint{0, 0} selects the top left.
// Pan is absolute in remote pixels. Keep subpixel motion in clampedPanPx across
// steps, but always draw and hit-test the snapped crop in Actual1To1.
ViewportLayout ComputeViewportLayout(int remoteWidthPx, int remoteHeightPx,
                                     int clientWidthPx, int clientHeightPx,
                                     double devicePixelRatio = 1, ScaleMode mode = ScaleMode::Fit,
                                     std::optional<FPoint> panOffsetPx = std::nullopt,
                                     std::uint64_t geometryRevision = 0, double zoom = 1);

// Integer-only blitters may require a larger, aligned source. For a partial
// crop, blit that region at 1:1 and sample only sampleRectPx in the result.
struct BlitSource {
    Rect sourceRectPx;
    FRect sampleRectPx;
};

// Use alignment 2 for an even-origin NV12 frame. Never sample decoder padding.
std::optional<BlitSource> ComputeBlitSource(const ViewportLayout &layout, int alignmentPx = 1);

// The only conversions that use the device pixel ratio.
FPoint LogicalToPhysicalPx(const ViewportLayout &layout, FPoint logical);
FPoint PhysicalPxToLogical(const ViewportLayout &layout, FPoint physical);

struct RemotePointPx {
    double remoteX = 0, remoteY = 0;
    bool insideVideo = false;
};

struct RemoteNormalized {
    double normX = 0, normY = 0;
    bool insideVideo = false;
};

struct ClientPointPx {
    double clientX = 0, clientY = 0;
};

// Pixel indices span [0, extent - 1], including both endpoints. Reject hits
// with !insideVideo. An off-crop remote point projects outside the destination.
RemotePointPx ClientPxToRemotePx(const ViewportLayout &layout, double clientX, double clientY);
RemoteNormalized ClientPxToRemoteNormalized(const ViewportLayout &layout, double clientX, double clientY);
ClientPointPx RemoteNormalizedToClientPx(const ViewportLayout &layout, double normX, double normY);

// Edge band and grab deltas are physical client pixels. Speed is remote pixels
// per step. Feed the result back into ComputeViewportLayout.
FPoint EdgeFollowPanStep(const ViewportLayout &layout, double clientX, double clientY,
                         double edgeBandPx, double maxSpeedPxPerStep);
FPoint DragPanStep(const ViewportLayout &layout, double deltaClientX, double deltaClientY);

constexpr bool ValidateDropGeometryRevision(std::uint64_t currentRevision, std::uint64_t eventRevision)
{
    return currentRevision == eventRevision;
}

// Outer window bounds in monitor work-area coordinates (possibly negative).
// Defaults match the 100% viewer minimum. Supply physical minima at other DPIs.
Rect ComputeInitialWindowRect(Rect workAreaPx, int remoteWidthPx, int remoteHeightPx,
                              int chromeInsetTopPx, int chromeInsetBottomPx,
                              int chromeInsetLeftPx, int chromeInsetRightPx,
                              std::optional<Rect> savedWindowRectPx = std::nullopt,
                              int minWidthPx = 400, int minHeightPx = 300);

struct ViewportPrefs {
    ScaleMode scaleMode = ScaleMode::Fit;
    bool defaultWindowed = true;
    bool edgePanEnabled = false;
    bool rememberWindowBounds = true;
};

// Missing fields inherit. Keep persisted flags as integers until validated so
// that corrupt values cannot silently request fullscreen or enable a feature.
struct ViewportPrefsOverride {
    std::optional<ScaleMode> scaleMode;
    std::optional<int> defaultWindowed, edgePanEnabled, rememberWindowBounds;
};

ViewportPrefs ResolveViewportPrefs(const ViewportPrefs &global,
                                   const ViewportPrefsOverride &peer = {});

// Integer Fit used by the decoder's RGBA allocation and the Quick surface.
using PhysicalRect = Rect;
PhysicalRect fitViewportPixels(int canvasW, int canvasH, int frameW, int frameH);

} // namespace landremote::render
