#include <landremote/render/d3d11_surface_item.h>

#include <QGuiApplication>
#include <QImage>
#include <QQuickGraphicsConfiguration>
#include <QQuickGraphicsDevice>
#include <QQuickRenderControl>
#include <QQuickRenderTarget>
#include <QQuickWindow>
#include <QSGRendererInterface>

#include <dxgi1_2.h>
#include <array>
#include <cstdio>
#include <cstring>
#include <stdexcept>
#include <string>
#include <thread>

namespace {
using namespace landremote::render;
using Microsoft::WRL::ComPtr;

constexpr int width = 32, height = 24;
using Pixel = std::array<std::uint8_t, 4>;
constexpr Pixel red{255, 0, 0, 255}, blue{0, 0, 255, 255}, black{0, 0, 0, 255};

void check(bool ok, const char *message)
{
    if (!ok)
        throw std::runtime_error(message);
}

void checkHr(HRESULT hr, const char *operation)
{
    if (FAILED(hr)) {
        std::fprintf(stderr, "%s HRESULT=0x%08lx\n", operation, static_cast<unsigned long>(hr));
        throw std::runtime_error(operation);
    }
}

struct Device {
    ComPtr<ID3D11Device> gpu;
    ComPtr<ID3D11DeviceContext> context;

    HRESULT open(D3D_DRIVER_TYPE driver)
    {
        return D3D11CreateDevice(nullptr, driver, nullptr, D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                                 nullptr, 0, D3D11_SDK_VERSION, gpu.GetAddressOf(), nullptr,
                                 context.GetAddressOf());
    }

    Texture2D make(const D3D11_TEXTURE2D_DESC &d) const
    {
        Texture2D texture;
        checkHr(gpu->CreateTexture2D(&d, nullptr, texture.GetAddressOf()), "CreateTexture2D");
        return texture;
    }
};

D3D11_TEXTURE2D_DESC desc(UINT w = 8, UINT h = 4)
{
    D3D11_TEXTURE2D_DESC d{};
    d.Width = w;
    d.Height = h;
    d.MipLevels = d.ArraySize = d.SampleDesc.Count = 1;
    d.Format = DXGI_FORMAT_R8G8B8A8_UNORM;
    d.BindFlags = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
    return d;
}

Texture2D solid(const Device &d, const std::array<float, 4> &color)
{
    Texture2D t = d.make(desc());
    ComPtr<ID3D11RenderTargetView> view;
    checkHr(d.gpu->CreateRenderTargetView(t.Get(), nullptr, view.GetAddressOf()), "CreateRenderTargetView");
    d.context->ClearRenderTargetView(view.Get(), color.data());
    return t;
}

// Only the fixture has a staging resource. Read the *scene output*, never the input.
struct Pixels {
    std::array<std::array<Pixel, width>, height> rows;
    void expect(int x, int y, Pixel want) const
    {
        const auto &p = rows.at(y).at(x);
        if (p != want) {
            std::fprintf(stderr, "(%d,%d) rgba=%u,%u,%u,%u expected %u,%u,%u,%u\n", x, y,
                         p[0], p[1], p[2], p[3], want[0], want[1], want[2], want[3]);
            throw std::runtime_error("unexpected offscreen scene pixel");
        }
    }
};

class Scene {
public:
    explicit Scene(Device &device) : d(device), output(d.make(desc(width, height))), window(&control)
    {
        auto read = desc(width, height);
        read.Usage = D3D11_USAGE_STAGING;
        read.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        read.BindFlags = 0;
        staging = d.make(read);
        window.setGeometry(0, 0, width, height);
        window.setColor(Qt::black);
        QQuickGraphicsConfiguration config;
        config.setAutomaticPipelineCache(false);
        window.setGraphicsConfiguration(config);
        window.setGraphicsDevice(QQuickGraphicsDevice::fromDeviceAndContext(d.gpu.Get(), d.context.Get()));
        check(control.initialize(), "QQuickRenderControl::initialize failed with an available D3D11 device");
        check(window.rendererInterface()->graphicsApi() == QSGRendererInterface::Direct3D11, "not D3D11");
        window.setRenderTarget(QQuickRenderTarget::fromD3D11Texture(output.Get(), DXGI_FORMAT_R8G8B8A8_UNORM, QSize(width, height)));
    }

    Pixels frame()
    {
        QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
        control.polishItems();
        control.beginFrame();
        control.sync(); // false can simply mean unchanged, e.g. a second rejected frame
        control.render();
        control.endFrame();
        check(!window.isVisible(), "selftest window must remain hidden");

        d.context->CopyResource(staging.Get(), output.Get());
        D3D11_MAPPED_SUBRESOURCE map{};
        checkHr(d.context->Map(staging.Get(), 0, D3D11_MAP_READ, 0, &map), "Map test output");
        Pixels pixels;
        for (int y = 0; y < height; ++y)
            std::memcpy(pixels.rows[y].data(), static_cast<const BYTE *>(map.pData) + y * map.RowPitch,
                        width * sizeof(Pixel));
        d.context->Unmap(staging.Get(), 0);
        return pixels;
    }

    Device &d;
    Texture2D output, staging; // outlive Qt's borrowed output target
    QQuickRenderControl control;
    QQuickWindow window;
};

void checkViewportFit()
{
    auto expect = [](PhysicalRect got, int x, int y, int w, int h) {
        check(got.x == x && got.y == y && got.width == w && got.height == h, "physical viewport fit");
    };
    expect(fitViewportPixels(1920, 1080, 16, 10), 96, 0, 1728, 1080);
    expect(fitViewportPixels(642, 480, 16, 9), 0, 60, 642, 360);
    expect(fitViewportPixels(641, 361, 16, 9), 0, 0, 641, 360);
    expect(fitViewportPixels(800, 602, 4, 5), 160, 0, 480, 602);
    expect(fitViewportPixels(2, 8, 100, 1), 0, 3, 2, 1);
    check(fitViewportPixels(0, 1, 1, 1).isEmpty() && fitViewportPixels(1, 1, 1, -1).isEmpty(), "invalid fit");
    double x = 123, y = 456;
    expect(computeViewportPixels(641, 361, 16, 9, false, 4, x, y), 0, 0, 641, 360);
    expect(computeViewportPixels(32, 24, 7, 5, true, 1, x, y), 12, 9, 7, 5);
    x = 200; y = -4;
    expect(computeViewportPixels(32, 24, 64, 48, true, 1, x, y), -32, 0, 64, 48);
    check(x == 32 && y == 0, "clamp stored pan on both axes");
    D3D11SurfaceItem item;
    item.setSize({32,24});
    item.framePresented({0,0,1,false,64,48});
    item.setActualSize(true);
    check(item.viewportRect() == QRectF(-16,-12,64,48), "center on entry");
    item.zoomAt(2, {8,6});
    check(item.viewportRect() == QRectF(-40,-30,128,96), "anchor remains at (8,6)");
    item.panByLogical(4,-2);
    check(item.panX() == 36 && item.panY() == 32, "hand pan direction");
    item.setScrollPosition(1,-1);
    check(item.hScrollPosition() == .75 && item.vScrollPosition() == 0, "normalized scroll endpoints");
}

void exerciseD3D11(Device &d, D3D_DRIVER_TYPE driver)
{
    Scene scene(d);
    if (driver == D3D_DRIVER_TYPE_WARP) {
        D3D11SurfaceItem strict(scene.window.contentItem());
        strict.setSize(QSizeF(width, height));
        check(strict.feed()->submit(solid(d, {1, 0, 0, 1})) == SubmitResult::Queued, "queue default WARP case");
        scene.frame().expect(3, 3, black);
        check(strict.feed()->stats().lastSync == SyncResult::SoftwareAdapter, "must opt in to synthetic WARP");
        std::puts("default WARP policy: rejected");
    }
    const auto policy = driver == D3D_DRIVER_TYPE_WARP ? AdapterPolicy::AllowSoftwareForTest : AdapterPolicy::HardwareOnly;
    auto item = std::make_unique<D3D11SurfaceItem>(scene.window.contentItem(), policy);
    item->setSize(QSizeF(width, height));
    auto feed = item->feed();
    auto plain = solid(d, {1, 0, 0, 1});
    auto pattern = solid(d, {0, 0, 1, 1});
    const D3D11_BOX topLeft{0, 0, 0, 4, 2, 1};
    d.context->CopySubresourceRegion(pattern.Get(), 0, 0, 0, 0, plain.Get(), 0, &topLeft);

    check(feed->submit(Texture2D{}) == SubmitResult::EmptyTexture, "null is not a clear or frame");
    SubmitResult first{}, second{};
    std::thread producer([&, frame = std::move(pattern)]() mutable {
        first = feed->submit(plain);
        second = feed->submit(std::move(frame)); // producer retains no reference to the pattern
    });
    producer.join();
    check(first == SubmitResult::Queued && second == first, "producer submission");
    auto picture = scene.frame();
    picture.expect(3, 3, black);
    picture.expect(3, 6, red);
    picture.expect(28, 6, blue);
    picture.expect(3, 17, blue);
    auto stats = feed->stats();
    check(stats.submitted == 2 && stats.superseded == 1 && stats.wrapped == 1 && stats.rejected == 0,
          "latest frame / wrapped count");

    scene.frame().expect(28, 6, blue); // no new input or layout; keep the same frame
    item->setActualSize(true);
    picture = scene.frame();
    picture.expect(12, 10, red);
    picture.expect(11, 10, black);
    check(feed->stats().lastNearest, "original-size frame must use nearest filtering");
    // RenderControl has no visible swap notification. Supply the frame size
    // so the GUI can pan the retained 8x4 texture by an odd number of pixels.
    item->framePresented({0, 0, 1, false, 8, 4});
    item->setSize({4, 2});
    item->setPanX(3);
    item->setPanY(1);
    picture = scene.frame();
    picture.expect(0, 0, red);  // (3,1) is the final red texel.
    picture.expect(1, 0, blue);
    picture.expect(0, 1, blue);
    picture.expect(4, 0, black);
    check(feed->stats().lastNearest, "panning must preserve 1:1 filtering");
    item->setSize({width, height});
    item->setActualSize(false);
    item->setWidth(width / 2);
    picture = scene.frame();
    picture.expect(2, 3, black);
    picture.expect(2, 9, red);
    picture.expect(13, 9, blue);
    picture.expect(28, 3, black);
    check(feed->stats().wrapped == 1, "geometry change must reuse native image node");
    check(feed->submit(plain) == SubmitResult::Queued, "replacement submit");
    scene.frame().expect(13, 14, red);
    check(feed->stats().wrapped == 2, "replacement must wrap once");

    auto reject = [&](Texture2D invalid, SyncResult why) {
        const auto before = feed->stats();
        check(feed->submit(std::move(invalid)) == SubmitResult::Queued, "queue rejected case");
        scene.frame().expect(3, 3, black); // even if the previous frame was valid
        const auto after = feed->stats();
        check(after.lastSync == why && after.rejected == before.rejected + 1 && after.wrapped == before.wrapped,
              "unexpected rejection reason or counts");
    };
    auto bad = desc();
    bad.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
    reject(d.make(bad), SyncResult::UnsupportedFormat);
    bad = desc();
    bad.ArraySize = 2;
    reject(d.make(bad), SyncResult::UnsupportedLayout);
    bad = desc();
    bad.BindFlags = D3D11_BIND_RENDER_TARGET;
    reject(d.make(bad), SyncResult::UnsupportedLayout);
    Device other;
    checkHr(other.open(driver), "create distinct D3D11 device");
    reject(other.make(desc()), SyncResult::ForeignDevice);

    UINT formats = 0;
    if (SUCCEEDED(d.gpu->CheckFormatSupport(DXGI_FORMAT_NV12, &formats)) && (formats & D3D11_FORMAT_SUPPORT_TEXTURE2D)) {
        bad = desc();
        bad.Format = DXGI_FORMAT_NV12;
        bad.BindFlags = 0;
        reject(d.make(bad), SyncResult::UnsupportedFormat);
        std::puts("NV12 rejection: checked");
    } else {
        std::puts("NV12 rejection: texture fixture unavailable on this device");
    }

    check(feed->submit(plain) == SubmitResult::Queued, "restore a valid frame");
    scene.frame().expect(3, 10, red);
    check(feed->clear() == SubmitResult::Queued, "clear request");
    scene.frame().expect(3, 3, black);
    check(feed->stats().lastSync == SyncResult::Cleared, "clear is not a rejected frame");

    check(feed->submit(plain) == SubmitResult::Queued, "submit before invalidation");
    scene.frame().expect(3, 10, red);
    const auto previous = feed->stats().wrapped;
    scene.control.invalidate();
    check(scene.control.initialize(), "reinitialize scene graph");
    scene.frame().expect(3, 3, black);
    check(feed->stats().wrapped == previous, "must not replay old node after invalidation");
    check(feed->submit(plain) == SubmitResult::Queued, "resubmit after invalidation");
    scene.frame().expect(3, 10, red);

    item->setSize({width, height});
    FrameMeta source;
    source.width = 64;
    source.height = 32;
    auto scaled = d.make(desc(32, 16));
    std::array<Pixel, 32 * 16> strokes;
    constexpr Pixel white{255, 255, 255, 255};
    for (size_t i = 0; i < strokes.size(); ++i) strokes[i] = i % 2 ? black : white;
    d.context->UpdateSubresource(scaled.Get(), 0, nullptr, strokes.data(), 32 * sizeof(Pixel), 0);
    check(feed->submit(std::move(scaled), source) == SubmitResult::Queued, "submit scaled texture");
    picture = scene.frame();
    for (int x = 0; x < 32; ++x) picture.expect(x, 4, strokes[x]);
    stats = feed->stats();
    check(stats.lastSourceSize == QSize(64, 32) && stats.lastTextureWidth == 32 && stats.lastTextureHeight == 16,
          "import must preserve the decoded source dimensions");
    check(stats.lastNearest, "one texture pixel per viewport pixel must use nearest");
    item->setWidth(width / 2);
    scene.frame();
    check(!feed->stats().lastNearest && feed->stats().wrapped == stats.wrapped, "resize must refilter the retained node");

    // QQuickRenderControl takes its effective DPR from the offscreen render target.
    for (const auto dpr : {1.25, 1.5}) {
        auto target = scene.window.renderTarget();
        target.setDevicePixelRatio(dpr);
        scene.window.setRenderTarget(target);
        const bool at125 = dpr == 1.25;
        item->setSize({at125 ? 20.8 : 21.0, 17});
        const auto canvas = item->physicalSize();
        check(canvas == (at125 ? QSize(26, 21) : QSize(32, 26)), "round logical size at fractional DPR");
        const auto fit = fitViewportPixels(canvas.width(), canvas.height(), source.width, source.height);
        check(fit.x == 0 && fit.y == (at125 ? 4 : 5) && fit.width == canvas.width()
              && fit.height == (at125 ? 13 : 16), "fractional DPR viewport");
        scene.frame();
        check(feed->stats().lastNearest == !at125, "filter must use physical pixels at fractional DPR");
    }

    // RenderControl has no system swap. Simulate only that signal and inspect
    // the commit directly, without authorizing the hidden window for input.
    item->setSize({width, height});
    check(feed->submit(plain, {0, 5, 42, true, 8, 4, 2, 1}) == SubmitResult::Queued, "pre-invalidation frame");
    scene.frame();
    scene.window.frameSwapped();
    const auto shown = item->shownCommit();
    check(shown && shown->meta.seq == 42, "swap must publish the submitted metadata");
    auto lease = std::make_shared<int>(1);
    check(feed->submit(plain, {}, lease) == SubmitResult::Queued, "queued before invalidation");
    item->invalidatePresentation();
    check(!item->shownCommit(true) && !item->frameWidth() && lease.use_count() == 1 &&
          item->canvasIdentity().visibilityEpoch > shown->viewport.visibilityEpoch, "retire queued and shown");
    scene.frame().expect(12, 12, black);
    scene.window.frameSwapped();
    check(!item->shownCommit(), "late swap cannot resurrect an uncropped texture");

    check(feed->submit(plain) == SubmitResult::Queued, "pending notification at destruction");
    item.reset();
    QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
    std::thread lateProducer([&] { first = feed->submit(plain); second = feed->clear(); });
    lateProducer.join();
    check(first == SubmitResult::Closed && second == first, "producer handle after item destruction");
    stats = feed->stats();
    check(stats.discardedOnClose == 1 && stats.submitted == stats.superseded + stats.discardedOnClose
          + stats.wrapped + stats.rejected, "closed feed accounting");
    std::printf("submitted=%llu superseded=%llu wrapped=%llu rejected=%llu discardedOnClose=1\n",
                static_cast<unsigned long long>(stats.submitted), static_cast<unsigned long long>(stats.superseded),
                static_cast<unsigned long long>(stats.wrapped), static_cast<unsigned long long>(stats.rejected));
}

void exerciseUnsupportedBackend(Device &d)
{
    QImage target(width, height, QImage::Format_ARGB32_Premultiplied);
    QQuickRenderControl control;
    QQuickWindow window(&control);
    check(window.rendererInterface()->graphicsApi() == QSGRendererInterface::Software, "expected software backend");
    window.setGeometry(0, 0, width, height);
    window.setColor(Qt::black);
    window.setRenderTarget(QQuickRenderTarget::fromPaintDevice(&target));
    D3D11SurfaceItem item(window.contentItem());
    item.setSize(QSizeF(width, height));
    auto feed = item.feed();
    check(feed->submit(solid(d, {1, 0, 0, 1})) == SubmitResult::Queued, "queue frame on wrong backend");
    QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
    control.polishItems(); // no initialize/beginFrame/endFrame for the Qt software backend
    control.sync();
    control.render();
    const auto stats = feed->stats();
    check(stats.lastSync == SyncResult::UnsupportedBackend && stats.rejected == 1 && stats.wrapped == 0,
          "raster backend must reject, never upload");
    check(target.pixelColor(3, 3) == Qt::black, "unsupported input must stay blank");
    std::puts("unsupported-backend=1 wrapped=0; no CPU fallback");
}
} // namespace

int main(int argc, char **argv)
{
    const std::string mode = argc == 2 ? argv[1] : "";
    if (mode != "warp" && mode != "hardware" && mode != "reject-software") {
        std::fprintf(stderr, "usage: landremote_surface_selftest warp|hardware|reject-software\n");
        return 2;
    }
    qputenv("QT_QPA_PLATFORM", "offscreen");
    const bool raster = mode == "reject-software";
    qputenv("QT_QUICK_BACKEND", raster ? "software" : "rhi"); // offscreen QPA defaults to raster
    QGuiApplication app(argc, argv);
    QQuickWindow::setGraphicsApi(raster ? QSGRendererInterface::Software : QSGRendererInterface::Direct3D11);
    const auto driver = mode == "hardware" ? D3D_DRIVER_TYPE_HARDWARE : D3D_DRIVER_TYPE_WARP;
    std::printf("Qt %s, mode=%s, D3D11 driver=%s, offscreen synthetic only\n", qVersion(), mode.c_str(),
                driver == D3D_DRIVER_TYPE_HARDWARE ? "HARDWARE" : "WARP");
    try {
        checkViewportFit();
        Device d;
        const HRESULT hr = d.open(driver);
        if (hr == DXGI_ERROR_UNSUPPORTED || hr == DXGI_ERROR_NOT_FOUND || hr == DXGI_ERROR_NOT_CURRENTLY_AVAILABLE) {
            std::printf("SKIP: requested D3D11 device unavailable, HRESULT=0x%08lx\n", static_cast<unsigned long>(hr));
            return 77;
        }
        checkHr(hr, "D3D11CreateDevice");
        // A virtual/remote driver is not evidence of a physical adapter or a hardware decoder.
        ComPtr<IDXGIDevice> dxgi;
        ComPtr<IDXGIAdapter> adapter;
        ComPtr<IDXGIAdapter1> adapter1;
        DXGI_ADAPTER_DESC1 info{};
        checkHr(d.gpu.As(&dxgi), "IDXGIDevice");
        checkHr(dxgi->GetAdapter(adapter.GetAddressOf()), "GetAdapter");
        checkHr(adapter.As(&adapter1), "IDXGIAdapter1");
        checkHr(adapter1->GetDesc1(&info), "GetDesc1");
        if (mode == "hardware" && (info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE)) {
            std::puts("SKIP: hardware request returned a software adapter");
            return 77;
        }
        if (raster)
            exerciseUnsupportedBackend(d);
        else
            exerciseD3D11(d, driver);
    } catch (const std::exception &e) {
        std::fprintf(stderr, "FAIL: %s\n", e.what());
        return 1;
    }
    std::puts("PASS");
    return 0;
}
