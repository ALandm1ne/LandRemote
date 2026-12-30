#include <landremote/render/hdr_presenter.h>

#include "hdr_compositor.hpp"
#include <dxgi1_6.h>
#include <QScopedValueRollback>
#include <vector>

namespace landremote::render {
namespace {

using Microsoft::WRL::ComPtr;
constexpr auto pq = DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020;
constexpr auto rgb10 = DXGI_FORMAT_R10G10B10A2_UNORM;

bool sameDevice(LUID a, LUID b)
{
    return a.LowPart == b.LowPart && a.HighPart == b.HighPart;
}

struct Output {
    HMONITOR monitor{};
    UINT width{}, height{}, dpi{};
    LUID adapter{};
    UINT target{};
    float whiteNits{};
};

HRESULT windowOutput(HWND window, Output &out)
{
    if (!window || GetWindowThreadProcessId(window, nullptr) != GetCurrentThreadId())
        return E_INVALIDARG;
    if (!IsWindowVisible(window) || IsIconic(window)) return S_FALSE;
    RECT client{};
    if (!GetClientRect(window, &client) || !client.right || !client.bottom) return S_FALSE;
    out.width = client.right;
    out.height = client.bottom;
    out.dpi = GetDpiForWindow(window);
    if (!out.dpi || !AreDpiAwarenessContextsEqual(GetWindowDpiAwarenessContext(window),
                                                 DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2))
        return DXGI_ERROR_UNSUPPORTED;
    POINT origin{};
    if (!ClientToScreen(window, &origin)) return S_FALSE;
    OffsetRect(&client, origin.x, origin.y);
    out.monitor = MonitorFromRect(&client, MONITOR_DEFAULTTONULL);
    MONITORINFO info{};
    info.cbSize = sizeof(info);
    RECT intersection{};
    if (!out.monitor || !GetMonitorInfoW(out.monitor, &info) ||
        !IntersectRect(&intersection, &info.rcMonitor, &client) || !EqualRect(&intersection, &client))
        return S_FALSE; // offscreen or straddling outputs
    return S_OK;
}

// Match the active display path, not the primary display or a monitor's peak
// luminance. Clones and ambiguous paths cannot provide one calibrated white.
HRESULT readWhite(const DXGI_OUTPUT_DESC1 &desc, Output &out)
{
    for (int attempt = 0; attempt < 3; ++attempt) {
        UINT paths = 0, modes = 0;
        LONG err = GetDisplayConfigBufferSizes(QDC_ONLY_ACTIVE_PATHS, &paths, &modes);
        if (err != ERROR_SUCCESS) return HRESULT_FROM_WIN32(err);
        if (!paths || paths > 1024 || !modes || modes > 4096) return DXGI_ERROR_UNSUPPORTED;
        std::vector<DISPLAYCONFIG_PATH_INFO> active(paths);
        std::vector<DISPLAYCONFIG_MODE_INFO> modeInfo(modes);
        err = QueryDisplayConfig(QDC_ONLY_ACTIVE_PATHS, &paths, active.data(), &modes, modeInfo.data(), nullptr);
        if (err == ERROR_INSUFFICIENT_BUFFER) continue;
        if (err != ERROR_SUCCESS) return HRESULT_FROM_WIN32(err);
        const DISPLAYCONFIG_PATH_TARGET_INFO *target = nullptr;
        for (UINT i = 0; i < paths; ++i) {
            const auto &path = active[i];
            DISPLAYCONFIG_SOURCE_DEVICE_NAME name{};
            name.header = {DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME, sizeof(name),
                           path.sourceInfo.adapterId, path.sourceInfo.id};
            err = DisplayConfigGetDeviceInfo(&name.header);
            if (err != ERROR_SUCCESS) return HRESULT_FROM_WIN32(err);
            if (lstrcmpiW(name.viewGdiDeviceName, desc.DeviceName)) continue;
            if (target || !sameDevice(out.adapter, path.targetInfo.adapterId) ||
                !sameDevice(out.adapter, path.sourceInfo.adapterId)) return DXGI_ERROR_UNSUPPORTED;
            target = &path.targetInfo;
        }
        if (!target) return DXGI_ERROR_UNSUPPORTED;
        DISPLAYCONFIG_SDR_WHITE_LEVEL white{};
        white.header = {DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL, sizeof(white), out.adapter, target->id};
        err = DisplayConfigGetDeviceInfo(&white.header);
        if (err != ERROR_SUCCESS) return HRESULT_FROM_WIN32(err);
        out.target = target->id;
        out.whiteNits = 80.f * float(white.SDRWhiteLevel) / 1000.f;
        return out.whiteNits >= 40 && out.whiteNits <= 1000 ? S_OK : DXGI_ERROR_UNSUPPORTED;
    }
    return DXGI_ERROR_NOT_CURRENTLY_AVAILABLE;
}

HRESULT calibrate(IDXGIOutput6 *output, Output &out)
{
    DXGI_OUTPUT_DESC1 desc{};
    HRESULT hr = output->GetDesc1(&desc);
    if (FAILED(hr)) return hr;
    if (desc.Monitor != out.monitor || !desc.AttachedToDesktop || desc.ColorSpace != pq)
        return DXGI_ERROR_UNSUPPORTED;
    return readWhite(desc, out);
}

HRESULT findOutput(ID3D11Device *device, IDXGIFactory2 *factory, Output &out, ComPtr<IDXGIOutput6> &output)
{
    ComPtr<IDXGIDevice> dxgi;
    HRESULT hr = device->QueryInterface(IID_PPV_ARGS(&dxgi));
    if (FAILED(hr)) return hr;
    ComPtr<IDXGIAdapter> owner;
    hr = dxgi->GetAdapter(&owner);
    if (FAILED(hr)) return hr;
    DXGI_ADAPTER_DESC desc{};
    hr = owner->GetDesc(&desc);
    if (FAILED(hr)) return hr;
    out.adapter = desc.AdapterLuid;
    // The device's original factory may be stale after a display change.
    for (UINT i = 0; ; ++i) {
        ComPtr<IDXGIAdapter1> adapter;
        hr = factory->EnumAdapters1(i, &adapter);
        if (FAILED(hr)) return hr;
        DXGI_ADAPTER_DESC1 info{};
        hr = adapter->GetDesc1(&info);
        if (FAILED(hr)) return hr;
        if (!sameDevice(info.AdapterLuid, out.adapter)) continue;
        if (info.Flags & (DXGI_ADAPTER_FLAG_SOFTWARE | DXGI_ADAPTER_FLAG_REMOTE)) return DXGI_ERROR_UNSUPPORTED;
        for (UINT j = 0; ; ++j) {
            ComPtr<IDXGIOutput> candidate;
            hr = adapter->EnumOutputs(j, &candidate);
            if (FAILED(hr)) return hr;
            DXGI_OUTPUT_DESC base{};
            hr = candidate->GetDesc(&base);
            if (FAILED(hr)) return hr;
            if (base.Monitor != out.monitor) continue;
            hr = candidate.As(&output);
            if (FAILED(hr)) return hr;
            return calibrate(output.Get(), out);
        }
    }
}

} // namespace

struct HdrPresenter::Impl {
    HWND window{};
    ComPtr<ID3D11Device> device;
    ComPtr<ID3D11DeviceContext> context;
    ComPtr<IDXGIFactory2> factory;
    ComPtr<IDXGIOutput6> monitor;
    ComPtr<IDXGISwapChain3> chain;
    hdr::Compositor compositor;
    bool initialized{}, busy{};
    float presentedWhite{};
    Output output;
    ULONGLONG calibratedAt{};
    hdr::Presentation receipts;

    void releaseOutput()
    {
        compositor.discard();
        monitor.Reset();
        factory.Reset();
        if (chain) {
            chain.Reset();
            context->Flush(); // finish deferred destruction before reusing this HWND
        }
    }

    // DXGI may synchronously dispatch a window message. Logical invalidation
    // takes effect immediately. Keep the COM objects alive until the outer
    // call returns, and never let that call publish into a replacement layout.
    template<class Operation>
    HRESULT withOutput(Operation operation)
    {
        QScopedValueRollback<bool> guard(busy, true);
        const auto token = receipts.current;
        HRESULT hr = operation();
        if (receipts.current.epoch && !receipts.matches(token)) {
            hr = S_FALSE;
        } else if (!receipts.current.epoch && hr == S_OK) {
            hr = S_FALSE;
        } else if (hr != S_OK) {
            receipts.retire();
        }
        if (!receipts.current.epoch) releaseOutput();
        return hr;
    }

    HRESULT open()
    {
        Output next;
        HRESULT hr = windowOutput(window, next);
        if (hr != S_OK) return hr;
        if (!factory || !factory->IsCurrent() || next.monitor != output.monitor) {
            releaseOutput();
            hr = CreateDXGIFactory1(IID_PPV_ARGS(&factory));
            if (FAILED(hr)) return hr;
        }
        hr = findOutput(device.Get(), factory.Get(), next, monitor);
        if (FAILED(hr)) return hr;
        if (!initialized) {
            hr = compositor.initialize(device.Get());
            if (FAILED(hr)) return hr;
            initialized = true;
        }
        if (!chain) {
            DXGI_SWAP_CHAIN_DESC1 sc{};
            sc.Width = next.width;
            sc.Height = next.height;
            sc.Format = rgb10;
            sc.SampleDesc.Count = 1;
            sc.BufferUsage = DXGI_USAGE_RENDER_TARGET_OUTPUT;
            sc.BufferCount = 2;
            sc.SwapEffect = DXGI_SWAP_EFFECT_FLIP_DISCARD;
            sc.AlphaMode = DXGI_ALPHA_MODE_IGNORE;
            ComPtr<IDXGISwapChain1> created;
            hr = factory->CreateSwapChainForHwnd(device.Get(), window, &sc, nullptr, nullptr, &created);
            if (FAILED(hr)) return hr;
            hr = created.As(&chain);
            if (FAILED(hr)) return hr;
            hr = factory->MakeWindowAssociation(window, DXGI_MWA_NO_ALT_ENTER);
            if (FAILED(hr)) return hr;
        } else if (output.width != next.width || output.height != next.height) {
            // No backbuffer/RTV survives a draw or remains bound to Quick.
            hr = chain->ResizeBuffers(2, next.width, next.height, rgb10, 0);
            if (FAILED(hr)) return hr;
        }
        UINT support = 0;
        hr = chain->CheckColorSpaceSupport(pq, &support);
        if (FAILED(hr)) return hr;
        if (!(support & DXGI_SWAP_CHAIN_COLOR_SPACE_SUPPORT_FLAG_PRESENT)) return DXGI_ERROR_UNSUPPORTED;
        hr = chain->SetColorSpace1(pq);
        if (FAILED(hr)) return hr;
        output = next;
        hr = checkOutput(true);
        if (hr != S_OK || !receipts.current.epoch) return hr;
        // A replacement configuration can reuse the HWND and chain. Do not
        // leave the previous desktop visible while waiting for its first AU.
        ComPtr<ID3D11Texture2D> buffer;
        hr = chain->GetBuffer(0, IID_PPV_ARGS(&buffer));
        if (FAILED(hr)) return hr;
        ComPtr<ID3D11RenderTargetView> view;
        hr = device->CreateRenderTargetView(buffer.Get(), nullptr, &view);
        if (FAILED(hr)) return hr;
        const float black[]{0, 0, 0, 1};
        context->ClearRenderTargetView(view.Get(), black);
        hr = chain->Present(0, 0);
        if (hr != S_OK) return FAILED(hr) ? hr : S_FALSE;
        return checkOutput();
    }

    HRESULT checkOutput(bool force = false)
    {
        Output now;
        HRESULT hr = windowOutput(window, now);
        if (hr != S_OK) return hr;
        if (!factory->IsCurrent() || output.monitor != now.monitor || output.dpi != now.dpi ||
            output.width != now.width || output.height != now.height) return S_FALSE;
        const auto ticks = GetTickCount64();
        if (force || ticks - calibratedAt >= 250) {
            now.adapter = output.adapter;
            hr = calibrate(monitor.Get(), now);
            if (FAILED(hr)) return hr;
            if (now.target != output.target) return S_FALSE;
            output.whiteNits = now.whiteNits;
            calibratedAt = ticks;
        }
        return device->GetDeviceRemovedReason();
    }

    HRESULT submit(const HdrFrame *frame, ID3D11Texture2D *ui, SamplingDone &done)
    {
        if (busy || done || !receipts.stage(frame)) return E_INVALIDARG;
        const auto token = receipts.current;
        return withOutput([&]() -> HRESULT {
            HRESULT hr = checkOutput();
            if (hr != S_OK || !receipts.matches(token)) return hr;
            ComPtr<ID3D11Texture2D> buffer;
            hr = chain->GetBuffer(0, IID_PPV_ARGS(&buffer));
            if (FAILED(hr)) return hr;
            const auto white = output.whiteNits;
            hr = compositor.draw(buffer.Get(), receipts.layout, receipts.origin, white, frame, ui, done);
            buffer.Reset();
            if (hr != S_OK || !receipts.matches(token)) return hr;
            hr = chain->Present(1, 0);
            if (hr == S_OK && receipts.matches(token)) hr = checkOutput();
            hr = receipts.complete(token, hr);
            if (hr == S_OK) presentedWhite = white;
            return hr;
        });
    }
};

HdrPresenter::HdrPresenter(ID3D11Device *device, HWND window) : d(std::make_unique<Impl>())
{
    d->window = window;
    d->device = device;
    if (device) device->GetImmediateContext(&d->context);
}

HdrPresenter::~HdrPresenter()
{
    invalidate();
}

void HdrPresenter::invalidate()
{
    d->receipts.retire();
    if (!d->busy) {
        QScopedValueRollback<bool> guard(d->busy, true);
        d->releaseOutput();
    }
}

HRESULT HdrPresenter::configure(std::uint64_t epoch, std::uint32_t configId, std::uint64_t decoderGeneration)
{
    if (d->busy) {
        invalidate();
        return S_FALSE;
    }
    d->compositor.discard();
    if (!d->receipts.activate(epoch, configId, decoderGeneration) || !d->device) {
        invalidate();
        return E_INVALIDARG;
    }
    return d->withOutput([&] { return d->open(); });
}

HdrTicket HdrPresenter::ticket() const { return d->receipts.current; }

bool HdrPresenter::acknowledge(const HdrTicket &token)
{
    return !d->busy && d->receipts.acknowledge(token);
}

HRESULT HdrPresenter::setLayout(const ViewportLayout &l, FPoint origin)
{
    if (d->busy && !d->receipts.acknowledged) return E_UNEXPECTED;
    const auto &out = d->output;
    return d->receipts.setLayout(l, origin, out.width, out.height, out.dpi) ? S_OK : E_INVALIDARG;
}

HRESULT HdrPresenter::present(const HdrFrame &frame, ID3D11Texture2D *ui, SamplingDone &done)
{
    return d->submit(&frame, ui, done);
}

HRESULT HdrPresenter::redraw(ID3D11Texture2D *ui, SamplingDone &done)
{
    return d->submit(nullptr, ui, done);
}

HRESULT HdrPresenter::refreshOutput(bool &needsRedraw)
{
    needsRedraw = false;
    if (d->busy || !d->receipts.current.epoch) return S_FALSE;
    const HRESULT hr = d->withOutput([&] { return d->checkOutput(); });
    if (hr == S_OK && d->receipts.shown) needsRedraw = d->presentedWhite != d->output.whiteNits;
    return hr;
}

std::optional<PresentedFrame> HdrPresenter::presented()
{
    bool needsRedraw;
    if (!d->receipts.shown || refreshOutput(needsRedraw) != S_OK) return std::nullopt;
    return d->receipts.shown;
}

} // namespace landremote::render
