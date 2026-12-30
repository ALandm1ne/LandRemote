#include "../hdr_compositor.hpp"

#include <QGuiApplication>
#include <QQuickGraphicsConfiguration>
#include <QQuickGraphicsDevice>
#include <QQuickItem>
#include <QQuickRenderControl>
#include <QQuickRenderTarget>
#include <QQuickWindow>
#include <QSGSimpleRectNode>
#include <dxgi1_6.h>
#include <algorithm>
#include <array>
#include <cstdio>
#include <cstring>
#include <stdexcept>
#include <string>
#include <vector>

namespace {
using namespace landremote::render;
using Microsoft::WRL::ComPtr;
using Texture = ComPtr<ID3D11Texture2D>;

void require(bool ok, const char *operation)
{
    if (!ok) throw std::runtime_error(operation);
}

void success(HRESULT hr, const char *operation)
{
    if (hr != S_OK) {
        std::fprintf(stderr, "%s HRESULT=0x%08lx\n", operation, static_cast<unsigned long>(hr));
        throw std::runtime_error(operation);
    }
}

struct Fixture {
    ComPtr<ID3D11Device> device;
    ComPtr<ID3D11DeviceContext> context;

    Texture make(DXGI_FORMAT format, UINT w, UINT h, UINT bind, const void *data = nullptr, UINT pitch = 0)
    {
        D3D11_TEXTURE2D_DESC desc{};
        desc.Format = format;
        desc.Width = w;
        desc.Height = h;
        desc.ArraySize = desc.MipLevels = desc.SampleDesc.Count = 1;
        desc.BindFlags = bind;
        if (bind == 0) {
            desc.Usage = D3D11_USAGE_STAGING;
            desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        }
        D3D11_SUBRESOURCE_DATA initial{data, pitch, 0};
        Texture texture;
        success(device->CreateTexture2D(&desc, data ? &initial : nullptr, &texture), "create texture");
        return texture;
    }

    void wait(SamplingDone &done)
    {
        require(done.Get(), "missing final sampling query");
        context->Flush();
        const auto deadline = GetTickCount64() + 1500;
        HRESULT hr;
        while ((hr = context->GetData(done.Get(), nullptr, 0, D3D11_ASYNC_GETDATA_DONOTFLUSH)) == S_FALSE &&
               GetTickCount64() < deadline) Sleep(1);
        success(hr, "final sampling query");
        done.Reset();
    }

    // Padding is deliberately bright and chromatic. The visible image has
    // nonzero aperture, a neutral ramp and two rows of changing chroma.
    HdrFrame pattern()
    {
        constexpr int w = 12, h = 8;
        std::array<UINT16, w * h * 3 / 2> data;
        data.fill(940 << 6);
        for (int y = 0; y < 4; ++y)
            for (int x = 0; x < 8; ++x)
                data[(2 + y) * w + x + 2] = codes[x] << 6;
        for (int y = 0; y < 2; ++y)
            for (int x = 0; x < 4; ++x) {
                const int offset = (h + y + 1) * w + 2 + 2 * x;
                data[offset] = (512 + x * y * 32) << 6;
                data[offset + 1] = (512 - x * y * 16) << 6;
            }
        HdrFrame frame;
        frame.p010 = make(DXGI_FORMAT_P010, w, h, D3D11_BIND_SHADER_RESOURCE, data.data(), 2 * w);
        frame.meta = {0, 123456789, 101, true, 8, 4, 7, 3};
        frame.aperture = {2, 2, 8, 4};
        return frame;
    }
    static constexpr int codes[]{64, 490, 509, 551, 573, 636, 723, 940};
};

// Double precision ST 2084 reference, independent of the compiled shader.
double pq(double nits)
{
    const double p = std::pow(nits / 10000., 0.1593017578125);
    return std::pow((0.8359375 + 18.8515625 * p) / (1 + 18.6875 * p), 78.84375);
}

double nits(int y)
{
    double p = std::pow((y - 64.) / 876., 1 / 78.84375);
    return 10000 * std::pow(std::max(0., p - .8359375) / (18.8515625 - 18.6875 * p), 1 / .1593017578125);
}

void expect(UINT pixel, double r, double g, double b)
{
    require((pixel >> 30) == 3, "opaque output");
    for (double value : {r, g, b}) {
        const int expected = int(std::lround(std::clamp(value, 0., 1.) * 1023));
        if (std::abs(int(pixel & 1023) - expected) > 1) {
            std::fprintf(stderr, "got %u, expected %d\n", pixel & 1023, expected);
            throw std::runtime_error("RGB10 mismatch");
        }
        pixel >>= 10;
    }
}

// Use the same public offscreen Quick APIs as the window owner. Verify the
// actual encoded premultiplication order and that hiding an item clears it.
class OverlayPatch : public QQuickItem {
public:
    explicit OverlayPatch(QQuickItem *parent) : QQuickItem(parent)
    {
        setSize({2, 2});
        setFlag(ItemHasContents);
    }
    QSGNode *updatePaintNode(QSGNode *old, UpdatePaintNodeData *) override
    {
        return old ? old : new QSGSimpleRectNode(boundingRect(), QColor(128, 0, 0, 128));
    }
};

void checkComposition(Fixture &f)
{
    hdr::Compositor compositor;
    std::string diagnostic;
    const auto hr = compositor.initialize(f.device.Get(), &diagnostic);
    if (!diagnostic.empty()) std::fprintf(stderr, "%s\n", diagnostic.c_str());
    success(hr, "compile built-in HLSL");
    HdrFrame frame = f.pattern();
    constexpr UINT w = 12, h = 8;
    auto out = f.make(DXGI_FORMAT_R10G10B10A2_UNORM, w, h, D3D11_BIND_RENDER_TARGET);
    auto staging = f.make(DXGI_FORMAT_R10G10B10A2_UNORM, w, h, 0);
    auto layout = ComputeViewportLayout(8, 4, 8, 4, 1, ScaleMode::Actual1To1, {}, 1);
    FPoint origin{2, 2};
    SamplingDone done;
    auto render = [&](const HdrFrame *video, ID3D11Texture2D *ui, float white) {
        success(compositor.draw(out.Get(), layout, origin, white, video, ui, done), "compose");
        f.wait(done);
        f.context->CopyResource(staging.Get(), out.Get());
        D3D11_MAPPED_SUBRESOURCE mapped{};
        success(f.context->Map(staging.Get(), 0, D3D11_MAP_READ, 0, &mapped), "read test output");
        std::array<std::array<UINT, w>, h> image;
        for (UINT y = 0; y < h; ++y)
            std::memcpy(image[y].data(), static_cast<BYTE *>(mapped.pData) + mapped.RowPitch * y, w * 4);
        f.context->Unmap(staging.Get(), 0);
        return image;
    };
    const auto plain = render(&frame, nullptr, 80);
    expect(plain[0][0], 0, 0, 0);
    for (int x = 0; x < 8; ++x) {
        const double y = (Fixture::codes[x] - 64.) / 876.;
        expect(plain[2][x + 2], y, y, y);
    }
    // Position (3,2) is 1.5 chroma samples across, 0.75 rows down.
    const double y = (Fixture::codes[3] - 64.) / 876.;
    const double r = y - 1.4746 * 18 / 896., b = y + 1.8814 * 36 / 896.;
    expect(plain[4][5], r, (y - .2627 * r - .0593 * b) / .678, b);

    std::array<UINT, w * h> pixels{};
    auto overlay = [&] {
        return f.make(DXGI_FORMAT_R8G8B8A8_UNORM, w, h, D3D11_BIND_SHADER_RESOURCE, pixels.data(), 4 * w);
    };
    require(render(nullptr, overlay().Get(), 80) == plain, "transparent redraw changed video");
    pixels[0] = 0xffffffff;
    pixels[2 * w + 4] = 0x80000040; // half-alpha premultiplied sRGB red
    const auto blended = render(nullptr, overlay().Get(), 200);
    expect(blended[0][0], pq(200), pq(200), pq(200));
    const double video = nits(509) * 127. / 255.;
    const double red = 200 * (128. / 255.) * std::pow((.5 + .055) / 1.055, 2.4);
    expect(blended[2][4], pq(video + .627404 * red), pq(video + .069097 * red), pq(video + .016391 * red));
    require(render(nullptr, nullptr, 80) == plain, "removed UI left stale pixels");

    {
        auto ui = f.make(DXGI_FORMAT_R8G8B8A8_UNORM, w, h, D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE);
        QQuickRenderControl control;
        QQuickWindow window(&control);
        window.setGeometry(0, 0, w, h);
        window.setColor(Qt::transparent);
        QQuickGraphicsConfiguration config;
        config.setAutomaticPipelineCache(false);
        window.setGraphicsConfiguration(config);
        window.setGraphicsDevice(QQuickGraphicsDevice::fromDeviceAndContext(f.device.Get(), f.context.Get()));
        require(control.initialize(), "offscreen Quick initialization");
        window.setRenderTarget(QQuickRenderTarget::fromD3D11Texture(ui.Get(), DXGI_FORMAT_R8G8B8A8_UNORM, QSize(w, h)));
        OverlayPatch patch(window.contentItem());
        auto paint = [&] {
            control.polishItems();
            control.beginFrame();
            control.sync();
            control.render();
            control.endFrame();
            return render(nullptr, ui.Get(), 200);
        };
        auto image = paint();
        expect(image[0][0], pq(.627404 * red), pq(.069097 * red), pq(.016391 * red));
        patch.setVisible(false);
        require(paint() == plain, "Quick transparent clear left stale UI");
        control.invalidate();
    }

    layout = ComputeViewportLayout(8, 4, 12, 6, 1, ScaleMode::Fit, {}, 2);
    origin = {0, 1};
    const auto scaled = render(nullptr, nullptr, 80);
    const double grey = pq(nits(490) * 7. / 11.);
    expect(scaled[1][1], grey, grey, grey);

    auto reject = [&](ID3D11Texture2D *ui, float white = 80) {
        require(FAILED(compositor.draw(out.Get(), layout, origin, white, &frame, ui, done)) && !done,
                "invalid frame or calibration submitted GPU work");
    };
    reject(nullptr, 0);
    reject(nullptr, NAN);
    reject(out.Get());
    frame.aperture.x = 1;
    reject(nullptr);
    frame.aperture.x = 6;
    reject(nullptr);
    frame.aperture.x = 2;
    frame.p010 = overlay();
    reject(nullptr);
    compositor.discard();
    require(FAILED(compositor.draw(out.Get(), layout, origin, 80, nullptr, nullptr, done)), "retired redraw");
}

void checkReceipts()
{
    hdr::Presentation p;
    HdrFrame frame;
    frame.meta = {0, 123456789, 101, true, 8, 4, 7, 3};
    auto layout = ComputeViewportLayout(8, 4, 80, 40, 1.25, ScaleMode::Fit, {}, 1);
    auto configure = [&] {
        require(p.activate(3, 7, 4), "configure");
        require(!p.setLayout(layout, {}, 80, 40, 96), "wrong DPI");
        require(!p.setLayout(layout, {1, 0}, 80, 40, 120), "canvas out of bounds");
        require(p.setLayout(layout, {}, 80, 40, 120), "stage layout");
        frame.ticket = p.current;
        require(!p.stage(&frame), "submission before ACK");
        require(p.acknowledge(frame.ticket) && !p.acknowledge(frame.ticket), "ACK once");
        require(!p.stage(nullptr) && !p.shown, "redraw cannot establish a receipt");
    };
    configure();
    for (auto member : {&HdrTicket::epoch, &HdrTicket::decoderGeneration, &HdrTicket::outputGeneration,
                        &HdrTicket::visibilityGeneration, &HdrTicket::layoutRevision}) {
        auto stale = frame;
        ++(stale.ticket.*member);
        require(!p.stage(&stale), "stale frame submitted");
    }
    auto stale = frame;
    ++stale.meta.configId;
    require(!p.stage(&stale), "mismatched AU");
    stale = frame;
    stale.meta.captureNs = 1;
    require(!p.stage(&stale), "invalid VideoAU2 timestamp");
    require(p.stage(&frame) && !p.shown, "submission alone made a receipt");
    success(p.complete(frame.ticket, S_OK), "commit receipt");
    require(!p.stage(&frame) && p.shown && p.shown->meta.receivedNs == 123456789, "duplicate sequence");
    require(p.stage(nullptr), "redraw before layout change");
    ++layout.revision;
    require(p.setLayout(layout, {}, 80, 40, 120) && !p.shown, "layout change");
    require(p.complete(frame.ticket, S_OK) == S_FALSE && !p.shown, "late completion under old layout");
    require(p.stage(nullptr), "redraw retained image");
    success(p.complete(p.current, S_OK), "commit redraw");
    require(p.shown && p.shown->meta.seq == 101 && p.shown->layoutRevision == 2, "redraw receipt");
    require(p.stage(nullptr), "stage prior to invalidation");
    const auto old = p.current;
    p.retire();
    require(!p.shown && !p.stage(nullptr), "invalidate retained video");
    configure();
    require(p.stage(&frame) && p.complete(old, S_OK) != S_OK && !p.shown, "late swap");
    require(p.complete(frame.ticket, DXGI_STATUS_OCCLUDED) != S_OK && !p.shown, "non-S_OK status");
    configure();
    require(p.stage(&frame) && FAILED(p.complete(frame.ticket, DXGI_ERROR_DEVICE_REMOVED)) &&
            !p.shown && !p.stage(nullptr), "device loss");
    p.current.outputGeneration = UINT64_MAX;
    require(!p.activate(3, 7, 4) && !p.current.epoch, "output generation wrapped");
}

int checkPresent(Fixture &f)
{
    ComPtr<IDXGIDevice> dxgi;
    ComPtr<IDXGIAdapter> adapter;
    success(f.device.As(&dxgi), "DXGI device");
    success(dxgi->GetAdapter(&adapter), "device adapter");
    POINT location{50, 50};
    bool active = false;
    for (UINT i = 0; ; ++i) {
        ComPtr<IDXGIOutput> output;
        HRESULT hr = adapter->EnumOutputs(i, &output);
        if (hr == DXGI_ERROR_NOT_FOUND) break;
        success(hr, "enumerate hardware outputs");
        ComPtr<IDXGIOutput6> output6;
        if (FAILED(output.As(&output6))) continue;
        DXGI_OUTPUT_DESC1 desc{};
        success(output6->GetDesc1(&desc), "active color space");
        if (desc.AttachedToDesktop && desc.ColorSpace == DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020) {
            location = {desc.DesktopCoordinates.left + 50, desc.DesktopCoordinates.top + 50};
            active = true;
            break;
        }
    }
    struct Window {
        HWND hwnd;
        ~Window() { if (hwnd) DestroyWindow(hwnd); }
    } win{CreateWindowExW(WS_EX_NOACTIVATE | WS_EX_TOOLWINDOW, L"STATIC", L"LandRemote HDR test",
                          WS_POPUP, location.x, location.y, 128, 64, nullptr, nullptr, GetModuleHandleW(nullptr), nullptr)};
    require(win.hwnd, "native window");
    HdrPresenter presenter(f.device.Get(), win.hwnd);
    require(presenter.configure(3, 7, 1) == S_FALSE && !presenter.presented(), "hidden window");
    ShowWindow(win.hwnd, SW_SHOWNOACTIVATE);
    const auto hr = presenter.configure(3, 7, 1);
    if (!active) {
        require(hr != S_OK && !presenter.presented() && !presenter.ticket().epoch, "unexpected PQ on SDR");
        std::puts("UNSUPPORTED: no active PQ/BT.2020 output on adapter, fallback verified");
        return 77;
    }
    success(hr, "create RGB10A2 PQ flip chain on active HDR output");
    const double dpr = GetDpiForWindow(win.hwnd) / 96.;
    auto layout = ComputeViewportLayout(8, 4, 128, 64, dpr, ScaleMode::Fit, {}, 1);
    require(presenter.acknowledge(presenter.ticket()) && !presenter.presented(), "ACK is not a receipt");
    success(presenter.setLayout(layout), "initial layout");
    SamplingDone done;
    auto frame = f.pattern();
    frame.ticket = presenter.ticket();
    success(presenter.present(frame, nullptr, done), "native PQ presentation");
    f.wait(done);
    auto shown = presenter.presented();
    require(shown && shown->meta.receivedNs == frame.meta.receivedNs &&
            shown->meta.seq == frame.meta.seq && shown->layoutRevision == 1, "receipt after Present");
    layout.revision++;
    success(presenter.setLayout(layout), "new layout");
    require(!presenter.presented(), "layout revoked old receipt");
    success(presenter.redraw(nullptr, done), "static video redraw");
    f.wait(done);
    shown = presenter.presented();
    require(shown && shown->meta.seq == frame.meta.seq && shown->layoutRevision == 2, "redraw advanced video");
    require(SetWindowPos(win.hwnd, nullptr, 0, 0, 160, 80, SWP_NOACTIVATE | SWP_NOMOVE | SWP_NOZORDER), "resize");
    require(!presenter.presented(), "stale receipt after resize");
    success(presenter.configure(3, 7, 1), "resize and revalidate color");
    require(presenter.ticket().outputGeneration > frame.ticket.outputGeneration &&
            !presenter.acknowledge(frame.ticket) && FAILED(presenter.present(frame, nullptr, done)) &&
            !presenter.presented(), "late viewport or decoder generation");
    presenter.invalidate();
    require(!presenter.presented() && FAILED(presenter.redraw(nullptr, done)), "revoked presentation");
    return 0;
}
} // namespace

int main(int argc, char **argv)
{
    const std::string mode = argc == 2 ? argv[1] : "";
    if (mode != "warp" && mode != "hardware" && mode != "present" && mode != "receipts") return 2;
    try {
        if (mode == "receipts") {
            checkReceipts();
            return 0;
        }
        SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
        Fixture f;
        const auto driver = mode == "warp" ? D3D_DRIVER_TYPE_WARP : D3D_DRIVER_TYPE_HARDWARE;
        const auto hr = D3D11CreateDevice(nullptr, driver, nullptr, D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                                         nullptr, 0, D3D11_SDK_VERSION, &f.device, nullptr, &f.context);
        if (hr == DXGI_ERROR_UNSUPPORTED || hr == DXGI_ERROR_NOT_FOUND || hr == DXGI_ERROR_NOT_CURRENTLY_AVAILABLE) {
            std::puts("UNSUPPORTED: D3D11 device unavailable");
            return 77;
        }
        success(hr, "create D3D11 device");
        UINT formats = 0;
        if (FAILED(f.device->CheckFormatSupport(DXGI_FORMAT_P010, &formats)) ||
            !(formats & D3D11_FORMAT_SUPPORT_TEXTURE2D)) {
            std::puts("UNSUPPORTED: P010 texture unavailable");
            return 77;
        }
        if (mode == "present") {
            if (checkPresent(f) == 77) return 77;
        } else {
            qputenv("QT_QPA_PLATFORM", "windows");
            qputenv("QT_QUICK_BACKEND", "rhi");
            QGuiApplication app(argc, argv);
            QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
            checkComposition(f);
        }
        std::printf("PASS hdr.surface.%s\n", mode.c_str());
        return 0;
    } catch (const std::exception &e) {
        std::fprintf(stderr, "FAIL hdr.surface.%s: %s\n", mode.c_str(), e.what());
        return 1;
    }
}
