#include <landremote/render/viewport_geometry.h>

#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <initializer_list>
#include <limits>
#include <random>
#include <algorithm>

namespace {
using namespace landremote::render;
constexpr auto actual = ScaleMode::Actual1To1;
constexpr auto fill = ScaleMode::Fill;
constexpr auto fit = ScaleMode::Fit;
constexpr double inf = std::numeric_limits<double>::infinity();
constexpr double invalid = std::numeric_limits<double>::quiet_NaN();

// Keep checks active in Release builds.
void check(bool ok, const char *expression, int line)
{
    if (ok) return;
    std::fprintf(stderr, "viewport_geometry_test.cpp:%d: %s\n", line, expression);
    std::exit(EXIT_FAILURE);
}
#define CHECK(expr) check((expr), #expr, __LINE__)

bool near(double a, double b)
{
    return std::abs(a - b) < 1e-8;
}

bool at(FPoint p, double x, double y)
{
    return near(p.x, x) && near(p.y, y);
}

template<class R>
bool matches(R r, double x, double y, double width, double height)
{
    return near(r.x, x) && near(r.y, y) && near(r.width, width) && near(r.height, height);
}

void checkFit()
{
    const auto wide = ComputeViewportLayout(1920, 1080, 1280, 800);
    CHECK(wide.mode == fit && near(wide.effectiveScale, 2. / 3));
    CHECK(matches(wide.sourceRectPx, 0, 0, 1920, 1080));
    CHECK(matches(wide.destRectPx, 0, 40, 1280, 720));
    CHECK(!wide.isPannableX && !wide.isPannableY && !wide.is1To1PixelExact);
    CHECK(!ClientPxToRemoteNormalized(wide, 640, 39).insideVideo);
    CHECK(!ClientPxToRemoteNormalized(wide, 640, 760).insideVideo);
    CHECK(at(EdgeFollowPanStep(wide, 0, 40, 50, 20), 0, 0));
    CHECK(at(DragPanStep(wide, -100, -200), 0, 0));
    const auto tall = ComputeViewportLayout(1920, 1200, 1920, 1080, 1.25, fit, FPoint{100, 200});
    CHECK(matches(tall.destRectPx, 96, 0, 1728, 1080));
    CHECK(at(tall.clampedPanPx, 0, 0) && at(tall.maxPanPx, 0, 0));
    CHECK(!ClientPxToRemotePx(tall, 95, 0).insideVideo);
    CHECK(!ClientPxToRemotePx(tall, 1824, 0).insideVideo);
    CHECK(matches(ComputeViewportLayout(2520, 1080, 2240, 1260).destRectPx, 0, 150, 2240, 960));
    CHECK(matches(ComputeViewportLayout(1280, 720, 1920, 1080).destRectPx, 0, 0, 1920, 1080));
    CHECK(ComputeViewportLayout(1280, 720, 1280, 720).is1To1PixelExact);
    CHECK(ComputeViewportLayout(16, 9, 16, 10).is1To1PixelExact);
    // Odd fractional results match the existing decoder allocation policy.
    CHECK(matches(ComputeViewportLayout(16, 9, 642, 480).destRectPx, 0, 60, 642, 360));
    CHECK(matches(ComputeViewportLayout(16, 9, 641, 361).destRectPx, 0, 0, 641, 360));
}

void checkPhysicalPixels()
{
    for (double dpr : {1., 1.25, 1.5, 2.}) {
        const auto small = ComputeViewportLayout(1279, 719, 1920, 1080, dpr, actual);
        CHECK(small.effectiveScale == 1 && small.is1To1PixelExact);
        CHECK(matches(small.sourceRectPx, 0, 0, 1279, 719));
        CHECK(matches(small.destRectPx, 320, 180, 1279, 719));
        CHECK(!small.isPannableX && !small.isPannableY);
        CHECK(at(LogicalToPhysicalPx(small, {12, 18}), 12 * dpr, 18 * dpr));
        CHECK(at(PhysicalPxToLogical(small, {320, 180}), 320 / dpr, 180 / dpr));

        const auto large = ComputeViewportLayout(2560, 1440, 1920, 1080, dpr, actual, FPoint{123.25, 87.8});
        CHECK(large.effectiveScale == 1 && large.is1To1PixelExact);
        CHECK(large.isPannableX && large.isPannableY);
        CHECK(matches(large.sourceRectPx, 123, 88, 1920, 1080));
        CHECK(matches(large.destRectPx, 0, 0, 1920, 1080));
        CHECK(at(large.maxPanPx, 640, 360) && at(large.clampedPanPx, 123.25, 87.8));
        const auto p = ClientPxToRemotePx(large, 1500, 1000);
        CHECK(p.insideVideo && p.remoteX == 1623 && p.remoteY == 1088);
        const auto n = ClientPxToRemoteNormalized(large, 1500, 1000);
        CHECK(std::round(n.normX * 2559) == 1623 && std::round(n.normY * 1439) == 1088);
        const auto mixed = ComputeViewportLayout(2560, 701, 1920, 1080, dpr, actual, FPoint{850, -50});
        CHECK(matches(mixed.sourceRectPx, 640, 0, 1920, 701));
        CHECK(matches(mixed.destRectPx, 0, 189, 1920, 701));
        CHECK(mixed.isPannableX && !mixed.isPannableY && mixed.is1To1PixelExact);
        CHECK(at(EdgeFollowPanStep(mixed, 0, 188, 20, 10), 640, 0));
    }
}

void checkFill()
{
    const auto wide = ComputeViewportLayout(2560, 1080, 1280, 720, 1.5, fill);
    CHECK(near(wide.effectiveScale, 2. / 3));
    CHECK(matches(wide.sourceRectPx, 320, 0, 1920, 1080));
    CHECK(matches(wide.destRectPx, 0, 0, 1280, 720));
    CHECK(wide.isPannableX && !wide.isPannableY && at(wide.maxPanPx, 640, 0));
    CHECK(at(DragPanStep(wide, 40, -30), 260, 0));
    CHECK(at(EdgeFollowPanStep(wide, 1279, 719, 20, 10), 330, 0));
    const auto left = ComputeViewportLayout(2560, 1080, 1280, 720, 1, fill, FPoint{0, 0});
    const auto right = ComputeViewportLayout(2560, 1080, 1280, 720, 1, fill, FPoint{900, 500});
    CHECK(matches(left.sourceRectPx, 0, 0, 1920, 1080));
    CHECK(matches(right.sourceRectPx, 640, 0, 1920, 1080));
    const auto tall = ComputeViewportLayout(1920, 1200, 1920, 1080, 1, fill);
    CHECK(matches(tall.sourceRectPx, 0, 60, 1920, 1080));
    CHECK(!tall.isPannableX && tall.isPannableY && tall.is1To1PixelExact);
    CHECK(at(DragPanStep(tall, 40, -80), 0, 120));
    const auto odd = ComputeViewportLayout(1920, 1201, 1920, 1080, 1, fill);
    CHECK(!odd.is1To1PixelExact && matches(odd.sourceRectPx, 0, 60.5, 1920, 1080));
    const auto fractional = ComputeViewportLayout(1920, 1080, 711, 563, 1, fill);
    CHECK(near(fractional.sourceRectPx.width * 563, 711 * 1080));
    CHECK(near(2 * fractional.sourceRectPx.x + fractional.sourceRectPx.width, 1920));
    CHECK(fractional.maxPanPx.y == 0);
    const auto exact = ComputeViewportLayout(1920, 1080, 1280, 720, 1, fill);
    CHECK(!exact.isPannableX && !exact.isPannableY);
    CHECK(matches(exact.sourceRectPx, 0, 0, 1920, 1080));
}

void checkBlitSource()
{
    const auto odd = ComputeViewportLayout(2560, 1440, 1920, 1080, 1, actual, FPoint{123, 87});
    const auto rgba = ComputeBlitSource(odd);
    CHECK(rgba && matches(rgba->sourceRectPx, 123, 87, 1920, 1080));
    CHECK(matches(rgba->sampleRectPx, 0, 0, 1920, 1080));
    const auto nv12 = ComputeBlitSource(odd, 2);
    CHECK(nv12 && matches(nv12->sourceRectPx, 122, 86, 1922, 1082));
    CHECK(matches(nv12->sampleRectPx, 1, 1, 1920, 1080));
    const auto cover = ComputeViewportLayout(1920, 1080, 711, 563, 1, fill);
    const auto blit = ComputeBlitSource(cover, 2);
    CHECK(blit && blit->sourceRectPx.x % 2 == 0 && blit->sourceRectPx.width % 2 == 0);
    CHECK(near(blit->sourceRectPx.x + blit->sampleRectPx.x, cover.sourceRectPx.x));
    CHECK(blit->sampleRectPx.width == cover.sourceRectPx.width);
    CHECK(blit->sampleRectPx.x + blit->sampleRectPx.width <= blit->sourceRectPx.width);
    CHECK(!ComputeBlitSource({}, 2) && !ComputeBlitSource(cover, 0));
    CHECK(!ComputeBlitSource(ComputeViewportLayout(1919, 1080, 1920, 1080), 2));
}

void checkRoundTrip(const ViewportLayout &layout)
{
    const auto &d = layout.destRectPx;
    const auto &s = layout.sourceRectPx;
    for (double u : {0., 0.125, 0.5, 0.91, 1.}) {
        for (double v : {0., 0.44, 0.5, 0.75, 1.}) {
            const double x = d.x + u * (d.width - 1), y = d.y + v * (d.height - 1);
            const auto px = ClientPxToRemotePx(layout, x, y);
            CHECK(px.insideVideo && near(px.remoteX, s.x + u * (s.width - 1)));
            CHECK(near(px.remoteY, s.y + v * (s.height - 1)));
            const auto n = ClientPxToRemoteNormalized(layout, x, y);
            CHECK(n.insideVideo && n.normX >= 0 && n.normX <= 1 && n.normY >= 0 && n.normY <= 1);
            const auto back = RemoteNormalizedToClientPx(layout, n.normX, n.normY);
            CHECK(near(back.clientX, x) && near(back.clientY, y));
            CHECK(ClientPxToRemotePx(layout, back.clientX, back.clientY).insideVideo);
        }
    }
    CHECK(!ClientPxToRemoteNormalized(layout, d.x - 1, d.y).insideVideo);
    CHECK(!ClientPxToRemoteNormalized(layout, d.x, d.y - 1).insideVideo);
    CHECK(!ClientPxToRemoteNormalized(layout, d.x + d.width, d.y).insideVideo);
    CHECK(!ClientPxToRemoteNormalized(layout, d.x, d.y + d.height).insideVideo);
}

void checkMapping()
{
    for (auto mode : {fit, actual, fill}) {
        for (auto pan : {FPoint{}, FPoint{99.25, 87.75}, FPoint{4000, 4000}}) {
            checkRoundTrip(ComputeViewportLayout(2560, 1440, 1280, 800, 1.25, mode, pan));
            checkRoundTrip(ComputeViewportLayout(1080, 1920, 977, 503, 1.5, mode, pan));
            checkRoundTrip(ComputeViewportLayout(641, 359, 1281, 1023, 2, mode, pan));
        }
    }
    const auto layout = ComputeViewportLayout(2560, 1440, 1920, 1080, 1, actual);
    CHECK(matches(layout.sourceRectPx, 320, 180, 1920, 1080));
    const auto hidden = RemoteNormalizedToClientPx(layout, 0, 0);
    CHECK(hidden.clientX == -320 && hidden.clientY == -180);
    CHECK(!ClientPxToRemotePx(layout, hidden.clientX, hidden.clientY).insideVideo);
    const auto edge = ClientPxToRemoteNormalized(ComputeViewportLayout(1920, 1080, 1280, 800), 1279, 759);
    CHECK(edge.insideVideo && edge.normX == 1 && edge.normY == 1);
    // (1 / 1919) * 1919 can be just below 1. The inverse must still hit pixel 0.
    checkRoundTrip(ComputeViewportLayout(1920, 1080, 1280, 720, 1, actual, FPoint{1, 1}));
    const auto thin = ComputeViewportLayout(1920, 1080, 1, 720, 1, actual, FPoint{1, 1});
    CHECK(RemoteNormalizedToClientPx(thin, 0, 0.5).clientX == -1);
    CHECK(RemoteNormalizedToClientPx(thin, 1. / 1919, 0.5).clientX == 0);
    CHECK(RemoteNormalizedToClientPx(thin, 1, 0.5).clientX == 1918);
}

void checkPanSteps()
{
    const auto view = ComputeViewportLayout(2560, 1440, 1920, 1080, 1.5, actual);
    CHECK(at(EdgeFollowPanStep(view, 960, 540, 40, 24), 320, 180));
    CHECK(at(EdgeFollowPanStep(view, 40, 40, 40, 24), 320, 180));
    CHECK(at(EdgeFollowPanStep(view, 20, 20, 40, 24), 314, 174));
    CHECK(at(EdgeFollowPanStep(view, 0, 1079, 40, 24), 296, 204));
    CHECK(at(EdgeFollowPanStep(view, -1, 500, 40, 24), 320, 180));
    CHECK(at(EdgeFollowPanStep(view, 0, 0, 0, 24), 320, 180));
    CHECK(at(EdgeFollowPanStep(view, 0, 0, 40, -1), 320, 180));
    double previous = 0;
    for (int distance = 39; distance >= 0; --distance) {
        const auto left = EdgeFollowPanStep(view, distance, 540, 40, 24);
        const auto right = EdgeFollowPanStep(view, 1919 - distance, 540, 40, 24);
        const auto top = EdgeFollowPanStep(view, 960, distance, 40, 24);
        const auto bottom = EdgeFollowPanStep(view, 960, 1079 - distance, 40, 24);
        const double step = 320 - left.x;
        CHECK(step > previous && step <= 24);
        CHECK(at(left, 320 - step, 180) && at(right, 320 + step, 180));
        CHECK(at(top, 320, 180 - step) && at(bottom, 320, 180 + step));
        previous = step;
    }
    CHECK(at(EdgeFollowPanStep(view, 0, 0, 40, 1000), 0, 0));
    CHECK(at(EdgeFollowPanStep(view, 1919, 1079, 40, 1000), 640, 360));
    CHECK(at(DragPanStep(view, 20, -30), 300, 210));
    CHECK(at(DragPanStep(view, -9999, 9999), 640, 0));
    CHECK(at(DragPanStep(view, 9999, -9999), 0, 360));
    // Subpixel steps eventually advance a full physical pixel.
    auto moving = view;
    for (int i = 0; i < 4; ++i) {
        const auto pan = EdgeFollowPanStep(moving, 1899, 500, 40, 1);
        moving = ComputeViewportLayout(2560, 1440, 1920, 1080, 1.5, actual, pan);
        CHECK(moving.is1To1PixelExact);
    }
    CHECK(moving.sourceRectPx.x == 321);
}

void checkInitialWindow()
{
    const Rect area{0, 0, 1920, 1200};
    const auto initial = ComputeInitialWindowRect(area, 1920, 1080, 40, 8, 8, 8, {}, 640, 360);
    CHECK(matches(initial, 192, 148, 1536, 903));
    CHECK((initial.width - 16) * 9 == (initial.height - 48) * 16);
    const auto first = ComputeInitialWindowRect(area, 0, 0, 40, 8, 8, 8);
    CHECK(matches(first, 192, 120, 1536, 960));
    CHECK(first.height > initial.height);
    const auto tiny = ComputeInitialWindowRect({-20, 54, 140, 80}, 1920, 1080, 40, 8, 8, 8, {}, 640, 360);
    CHECK(matches(tiny, -20, 54, 140, 80));
    const auto restored = [&](Rect saved) {
        return ComputeInitialWindowRect(area, 1920, 1080, 40, 8, 8, 8, saved, 640, 360);
    };
    CHECK(matches(restored({440, 200, 1024, 768}), 440, 200, 1024, 768));
    CHECK(matches(restored({-3000, 42, 1024, 768}), 0, 42, 1024, 768));
    CHECK(matches(restored({1800, 1000, 10, 1}), 1280, 840, 640, 360));
    CHECK(matches(restored({400, 300, 3200, 2400}), 0, 0, 1920, 1200));
    CHECK(matches(restored({1, 1, -1, 650}), 192, 148, 1536, 903));
    const Rect secondary{-1920, -120, 1600, 900};
    const auto negative = ComputeInitialWindowRect(secondary, 1080, 1920, 40, 0, 0, 0, {}, 480, 300);
    CHECK(matches(negative, -1360, -117, 480, 893));
    const int high = std::numeric_limits<int>::max();
    const int low = std::numeric_limits<int>::min();
    const auto dpi = ComputeInitialWindowRect(secondary, 3840, 2160, 80, 16, 16, 16,
                                              Rect{high, low, 1400, 800}, 1280, 720);
    CHECK(matches(dpi, -1720, -120, 1400, 800));
    CHECK(matches(ComputeInitialWindowRect(area, 1, high, high, high, high, high), 0, 0, 1920, 1200));
    CHECK(ComputeInitialWindowRect({0, 0, -20, 32}, 1920, 1080, 40, 0, 0, 0).isEmpty());
}

void checkPrefsAndRevision()
{
    const auto defaults = ResolveViewportPrefs({});
    CHECK(defaults.scaleMode == fit && defaults.defaultWindowed);
    const ViewportPrefs global{fill, false, true, false};
    const auto inherited = ResolveViewportPrefs(global);
    CHECK(inherited.scaleMode == fill && !inherited.defaultWindowed);
    CHECK(inherited.edgePanEnabled && !inherited.rememberWindowBounds);
    const auto peer = ResolveViewportPrefs(global, {actual, {}, 0, 1});
    CHECK(peer.scaleMode == actual && !peer.defaultWindowed && !peer.edgePanEnabled && peer.rememberWindowBounds);
    constexpr auto badMode = static_cast<ScaleMode>(99);
    for (auto p : {ResolveViewportPrefs({badMode, false, true, true}),
                   ResolveViewportPrefs(global, {badMode, 0, 1, 1}),
                   ResolveViewportPrefs(global, {actual, 2, 1, 1}),
                   ResolveViewportPrefs(global, {actual, 0, -1, 1}),
                   ResolveViewportPrefs(global, {actual, 0, 0, 3})}) {
        CHECK(p.scaleMode == fit && p.defaultWindowed);
    }
    constexpr std::uint64_t revision = (std::uint64_t{1} << 48) + 10;
    const auto view = ComputeViewportLayout(1920, 1080, 1280, 800, 1, badMode, {}, revision);
    CHECK(view.mode == fit && matches(view.destRectPx, 0, 40, 1280, 720));
    CHECK(view.revision == revision && ValidateDropGeometryRevision(view.revision, revision));
    CHECK(!ValidateDropGeometryRevision(view.revision, revision - 1));
    CHECK(!ValidateDropGeometryRevision(view.revision, revision + 1));
    CHECK(!ValidateDropGeometryRevision(view.revision, 10));
}

void stressLayouts()
{
    CHECK(matches(fitViewportPixels(100, 100, 100, 99), 0, 0, 100, 99));
    const auto strip = ComputeViewportLayout(99, 1, 100, 100, 1.5, actual);
    CHECK(ClientPxToRemotePx(strip, 98.99, 49.9).remoteX == 98);
    CHECK(!ClientPxToRemotePx(strip, 99, 49).insideVideo);
    CHECK(!ClientPxToRemotePx(strip, 1, 50).insideVideo);
    std::mt19937 rng(0x0251401);
    auto extent = [&] { return rng() % 31 == 0 ? 1 : int(rng() % 8192 + 1); };
    auto unit = [&] { return double(rng()) / rng.max(); };
    double worst = 0;
    for (int i = 0; i != 100000; ++i) {
        const int w = extent(), h = extent(), cw = extent(), ch = extent();
        const auto mode = ScaleMode(i % 4);
        const auto layout = ComputeViewportLayout(w, h, cw, ch, 1 + unit(), mode,
            FPoint{w * (2 * unit() - .5), h * (2 * unit() - .5)}, i, .25 + 3.75 * unit());
        const auto &s = layout.sourceRectPx, &d = layout.destRectPx;
        CHECK(!s.isEmpty() && s.x >= 0 && s.y >= 0 && s.x + s.width <= w + 1e-9 && s.y + s.height <= h + 1e-9);
        CHECK(!d.isEmpty() && d.x >= 0 && d.y >= 0 && d.x + d.width <= cw && d.y + d.height <= ch);
        CHECK(layout.clampedPanPx.x >= 0 && layout.clampedPanPx.x <= layout.maxPanPx.x);
        CHECK(layout.clampedPanPx.y >= 0 && layout.clampedPanPx.y <= layout.maxPanPx.y);
        const double x = d.x + unit() * (d.width - 1), y = d.y + unit() * (d.height - 1);
        const auto n = ClientPxToRemoteNormalized(layout, x, y);
        CHECK(n.insideVideo);
        const auto back = RemoteNormalizedToClientPx(layout, n.normX, n.normY);
        if (d.width > 1 && s.width > 1) worst = std::max(worst, std::abs(back.clientX - x));
        if (d.height > 1 && s.height > 1) worst = std::max(worst, std::abs(back.clientY - y));
        CHECK(worst <= 1e-6);
        CHECK(ClientPxToRemotePx(layout, d.x + d.width - .25, d.y + d.height - .25).insideVideo);
        CHECK(!ClientPxToRemotePx(layout, d.x + d.width, d.y).insideVideo);
        CHECK(!ClientPxToRemotePx(layout, d.x, d.y + d.height).insideVideo);
    }
    std::printf("100000 layouts, maximum continuous error %.12g px\n", worst);
}

void checkDegenerate()
{
    for (auto mode : {fit, actual, fill}) {
        for (int bad : {0, -1}) {
            for (auto view : {ComputeViewportLayout(bad, 2, 3, 4, 0, mode, {}, 42),
                              ComputeViewportLayout(1, bad, 3, 4, -1, mode, {}, 42),
                              ComputeViewportLayout(1, 2, bad, 4, invalid, mode, {}, 42),
                              ComputeViewportLayout(1, 2, 3, bad, inf, mode, {}, 42)}) {
                CHECK(view.sourceRectPx.isEmpty() && view.destRectPx.isEmpty());
                CHECK(view.devicePixelRatio == 1 && view.effectiveScale == 0 && view.revision == 42);
                CHECK(!view.is1To1PixelExact && !view.isPannableX && !view.isPannableY);
                CHECK(at(EdgeFollowPanStep(view, 0, 0, 20, 1), 0, 0));
                CHECK(at(DragPanStep(view, -100, 200), 0, 0));
                const auto n = ClientPxToRemoteNormalized(view, 0, 0);
                CHECK(!n.insideVideo && n.normX == 0 && n.normY == 0);
                const auto c = RemoteNormalizedToClientPx(view, 1, 1);
                CHECK(c.clientX == 0 && c.clientY == 0);
            }
        }
        const auto single = ComputeViewportLayout(1, 1, 1, 1, 0, mode);
        CHECK(single.is1To1PixelExact && single.devicePixelRatio == 1);
        const auto n = ClientPxToRemoteNormalized(single, 0, 0);
        CHECK(n.insideVideo && n.normX == 0 && n.normY == 0);
        const auto c = RemoteNormalizedToClientPx(single, n.normX, n.normY);
        CHECK(c.clientX == 0 && c.clientY == 0);
        const auto odd = ComputeViewportLayout(4096, 1, 1, 4096, invalid, mode, FPoint{invalid, inf});
        CHECK(std::isfinite(odd.effectiveScale) && odd.devicePixelRatio == 1);
        CHECK(at(odd.clampedPanPx, 0, 0) && !odd.destRectPx.isEmpty());
        CHECK(!ClientPxToRemotePx(odd, invalid, 0).insideVideo);
        CHECK(!ClientPxToRemoteNormalized(odd, 0, inf).insideVideo);
        CHECK(at(EdgeFollowPanStep(odd, 0, 0, invalid, 5), 0, 0));
        CHECK(at(DragPanStep(odd, inf, 0), 0, 0));
    }
}

} // namespace

int main()
{
    checkFit();
    checkPhysicalPixels();
    checkFill();
    checkBlitSource();
    checkMapping();
    checkPanSteps();
    checkInitialWindow();
    checkPrefsAndRevision();
    checkDegenerate();
    stressLayouts();
    std::puts("PASS: viewport geometry, mapping, panning, window bounds, preferences and revisions");
}
