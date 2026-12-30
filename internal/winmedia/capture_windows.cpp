//go:build windows && cgo

#include "common.hpp"
#include "video_processor.hpp"
#include "desktop_capture.hpp"
#include "color_converter.hpp"
#include "output_color.hpp"
#include "wgc_abi.hpp"
#include <algorithm>
#include <cstdio>
#include <chrono>
#include <utility>
using namespace wgc;
// Distinguish observations about the selected item from failures returned by
// its transient frame pool or capture session.
static constexpr HRESULT selectedItemClosed = HRESULT(0x8004a002u);
static constexpr HRESULT selectedItemResized = HRESULT(0x8004a003u);
struct ClosedEvent final : IUnknown {
    LONG refs = 1, closed = 0;
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **dest) override {
        if (!dest)
            return E_POINTER;
        *dest = nullptr;
        if (id != IID_IUnknown && id != IID_IAgileObject && id != closedHandler)
            return E_NOINTERFACE;
        *dest = this;
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&refs); }
    ULONG STDMETHODCALLTYPE Release() override {
        auto n = InterlockedDecrement(&refs);
        if (!n)
            delete this;
        return n;
    }
    virtual HRESULT STDMETHODCALLTYPE Invoke(IInspectable *, IInspectable *) {
        InterlockedExchange(&closed, 1);
        return S_OK;
    }
};
struct LRCapture;
struct WinlogonWorker;
static void destroyWinlogonWorker(WinlogonWorker *w);

struct CaptureLoss {
    const char *stage = nullptr;
    HRESULT hr = S_OK;
    void format(char *buf, int capacity, bool includeStatus = false) const {
        if (!buf || capacity <= 0) return;
        buf[0] = '\0';
        if (!stage) return;
        if (includeStatus || (hr != LR_CAPTURE_LOST && hr != S_OK))
            snprintf(buf, size_t(capacity), "%s (0x%08x)", stage, uint32_t(hr));
        else
            snprintf(buf, size_t(capacity), "%s", stage);
    }
};
static thread_local CaptureLoss lastOpenLoss;

static HRESULT findMonitorAdapter(HMONITOR monitor, Ptr<IDXGIAdapter1> &out) {
    out.reset();
    Ptr<IDXGIFactory1> factory;
    CHECK(CreateDXGIFactory1(__uuidof(IDXGIFactory1), factory.out()));
    for (UINT i = 0;; ++i) {
        Ptr<IDXGIAdapter1> adapter;
        CHECK(factory->EnumAdapters1(i, adapter.put()));
        for (UINT j = 0;; ++j) {
            Ptr<IDXGIOutput> output;
            HRESULT hr = adapter->EnumOutputs(j, output.put());
            if (hr == DXGI_ERROR_NOT_FOUND) break;
            CHECK(hr);
            DXGI_OUTPUT_DESC desc{};
            CHECK(output->GetDesc(&desc));
            if (desc.Monitor == monitor && desc.AttachedToDesktop) {
                std::swap(out.p, adapter.p);
                return S_OK;
            }
        }
    }
}

// One immutable format per direct capture. A topology/encoding change requires
// a new capture. Only a white-level change may reuse the committed raw image.
struct CaptureColor {
    LROutputColor target{};
    LROutputWatcher watcher;
    uint64_t generation = 0;
    ULONGLONG checkedAt = 0;
    uint32_t width = 0, height = 0;
    bool hdr = false, rawValid = false, whiteChanged = false, targetChanged = false;
    lrcolor::Converter converter;

    bool precise() const { return (target.info.flags & LR_COLOR_HDR_ACTIVE) != 0; }
    bool allowPQ() const { return precise() && target.colorSpace == DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020; }
    bool verifiedHDR() const {
        constexpr UINT required = LR_COLOR_ENCODING_VERIFIED | LR_COLOR_TARGET_UNAMBIGUOUS;
        return precise() && target.adapterLuid && (target.info.flags & required) == required &&
               target.info.encoding == LR_ENCODING_PQ2020 &&
               (target.rotation == DXGI_MODE_ROTATION_IDENTITY || target.rotation == DXGI_MODE_ROTATION_UNSPECIFIED);
    }

    HRESULT observe(HMONITOR monitor) {
        checkedAt = GetTickCount64();
        HRESULT hr = lrQueryOutputColor(monitor, target, &watcher);
        if (hr == LR_E_TARGET_CHANGED) return hr;
        if (hr != S_OK) {
            target = {}; // Downlevel systems can still use the original SDR path.
            return S_OK;
        }
        if (precise() && !verifiedHDR()) return LR_E_COLOR_INVALID;
        return S_OK;
    }
    HRESULT refresh(HMONITOR monitor, bool force = false) {
        if (targetChanged) return LR_E_TARGET_CHANGED;
        if (!target.info.version) return S_OK;
        if (!force && !watcher.stale() && GetTickCount64() - checkedAt < 250) return S_OK;
        LROutputColor next{};
        checkedAt = GetTickCount64();
        if (!force && !precise() && watcher.unchanged(monitor, target)) return S_OK;
        HRESULT hr = lrQueryOutputColor(monitor, next, &watcher);
        return update(hr, next);
    }
    HRESULT update(HRESULT hr, const LROutputColor &next) {
        if (targetChanged) return LR_E_TARGET_CHANGED;
        constexpr UINT identity = LR_COLOR_ENCODING_VERIFIED | LR_COLOR_TARGET_UNAMBIGUOUS | LR_COLOR_HDR_ACTIVE;
        if (hr != S_OK || next.adapterLuid != target.adapterLuid || next.targetId != target.targetId ||
            next.sourceId != target.sourceId || next.rotation != target.rotation ||
            next.colorSpace != target.colorSpace || ((next.info.flags ^ target.info.flags) & identity)) {
            rawValid = false;
            targetChanged = true;
            return LR_E_TARGET_CHANGED;
        }
        if (!hdr && precise() && next.info.sdr_white_nits != target.info.sdr_white_nits)
            whiteChanged = true;
        target = next;
        return S_OK;
    }
    HRESULT initialize(ID3D11Device *device, bool pqInput, Size source, int w, int h, RECT dest) {
        Ptr<IDXGIDevice> dx;
        Ptr<IDXGIAdapter> adapter;
        DXGI_ADAPTER_DESC desc{};
        CHECK(device->QueryInterface(__uuidof(IDXGIDevice), dx.out()));
        CHECK(dx->GetAdapter(adapter.put()));
        CHECK(adapter->GetDesc(&desc));
        const uint64_t luid = (uint64_t(uint32_t(desc.AdapterLuid.HighPart)) << 32) | desc.AdapterLuid.LowPart;
        if (luid != target.adapterLuid || (pqInput && !allowPQ())) return LR_E_TARGET_CHANGED;
        return converter.open(device, source.w, source.h, w, h, dest, pqInput, hdr);
    }
};

// Wire values used by winmedia.CapturePath and LRMS.
enum CapturePath : uint8_t { DxgiVP = 1, DxgiCPU, GdiDIB, WgcVP, WgcCPU };
struct LRCapture {
    LRCaptureStats stats{};
    LRFrameDamage pendingDamage{}, latestDamage{};
    uint8_t lastPath = 0;
    void delivered(CapturePath path) {
        stats.path = path;
        lastPath = path;
        ++stats.frames[path];
    }
    DesktopDuplication duplication;
    CaptureColor color;
    DesktopDIB dib;
    int backend = LR_CAPTURE_WGC;
    bool refreshCursor = false;
    bool deliveredInitial = false;
    bool loginDesktop = false;
    WinlogonWorker *loginWorker = nullptr;
    int consecutiveRecoveries = 0;
    int inPlaceRecoveries = 0;
    CaptureLoss loss, initialDIBLoss;
    HRESULT dxgiFallbackHR = S_OK;
    void recordLoss(const char *stage, HRESULT hr) {
        if (!loss.stage) loss = {stage, hr};
    }
    HRESULT failWithLoss(const char *stage, HRESULT hr, HRESULT status) {
        recordLoss(stage, hr);
        return status;
    }
    Ptr<Picker> chooser;
    Ptr<Operation> op;
    Ptr<IAsyncInfo> info;
    Ptr<Item> item;
    Ptr<ClosedEvent> notify;
    int64_t token = 0;
    bool subscribed = false;
    bool directPrimary = false;
    bool autoPrecision = false;
    HMONITOR monitor = nullptr;
    DEVMODEW openedMode{};
    Ptr<ID3D11Device> dev;
    Ptr<ID3D11DeviceContext> ctx;
    Ptr<IInspectable> rtdev;
    Ptr<Pool> pool;
    Ptr<Session> session;
    Ptr<ID3D11Texture2D> stage;
    Ptr<ID3D11Texture2D> nv12, bgraSurface, bgraStage;
    bool bgra = false;
    bool nv12BaselineValid = false;
    bool partialVPDisabled = false;
    VideoProcessor video;
    Ptr<ID3D11VideoProcessorOutputView> output;
    Size size{}, source{};
    RECT dest{};
    int width = 0, height = 0;
    ~LRCapture() {
        if (loginWorker) {
            destroyWinlogonWorker(loginWorker);
            loginWorker = nullptr;
        }
        AsyncStatus state;
        if (info.p && (FAILED(info->get_Status(&state)) || state == Started))
            info->Cancel();
        if (subscribed)
            item->RemoveClosed(token);
        wgc::close(session.p);
        wgc::close(pool.p);
    }
    HRESULT bindPicker(HWND hwnd) {
        Str name;
        CHECK(name.set(L"Windows.Graphics.Capture.GraphicsCapturePicker"));
        Ptr<IInspectable> instance;
        CHECK(RoActivateInstance(name.s, instance.put()));
        Ptr<Owner> parent;
        CHECK(instance->QueryInterface(owner, parent.out()));
        CHECK(parent->Initialize(hwnd));
        return instance->QueryInterface(picker, chooser.out());
    }
    HRESULT begin(HWND hwnd) {
        CHECK(bindPicker(hwnd));
        CHECK(chooser->Pick(op.put()));
        return op->QueryInterface(__uuidof(IAsyncInfo), info.out());
    }
    HRESULT observeClosure() {
        if (subscribed) return S_OK;
        if (!item.p) return E_UNEXPECTED;
        notify.reset();
        notify.p = new (std::nothrow) ClosedEvent;
        if (!notify.p) return E_OUTOFMEMORY;
        CHECK(item->Closed(notify.p, &token));
        subscribed = true;
        return S_OK;
    }
    HRESULT pollSelection(int *result) {
        *result = LR_PICK_PENDING;
        if (!info.p || !op.p) return E_UNEXPECTED;
        AsyncStatus state;
        CHECK(info->get_Status(&state));
        switch (state) {
        case Started:
            return S_OK;
        case Canceled:
            *result = LR_PICK_CANCELED;
            return S_OK;
        case Error: {
            *result = LR_PICK_ASYNC_ERROR;
            HRESULT hr;
            CHECK(info->get_ErrorCode(&hr));
            return FAILED(hr) ? hr : E_UNEXPECTED;
        }
        case Completed:
            *result = LR_PICK_GET_RESULTS;
            CHECK(op->Results(item.put()));
            if (item.p) CHECK(observeClosure());
            *result = item.p ? LR_PICK_SELECTED : LR_PICK_EMPTY;
            info.reset();
            op.reset();
            chooser.reset();
            return S_OK;
        default:
            return E_UNEXPECTED;
        }
    }
    bool cursorExcluded = false;
    bool itemClosed() const {
        return notify.p && InterlockedCompareExchange(&notify->closed, 0, 0);
    }
    HRESULT selectedSize() {
        if (!item.p || session.p) return E_UNEXPECTED;
        if (itemClosed()) return selectedItemClosed;
        Size current{};
        HRESULT hr = item->GetSize(&current);
        if (uint32_t(hr) == 0x80000013u || hr == HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE))
            return selectedItemClosed;
        CHECK(hr);
        // Retain the original source pixels, including odd/fitted dimensions.
        // The previous primary-display challenge applies only to that selection.
        if (!directPrimary && size.w && (size.w != current.w || size.h != current.h))
            return selectedItemResized;
        size = current;
        return S_OK;
    }
    HRESULT suspendSelected() {
        nv12BaselineValid = false;
        HRESULT sessionStatus = wgc::close(session.p);
        session.reset();
        HRESULT poolStatus = wgc::close(pool.p);
        pool.reset();
        output.reset();
        stage.reset();
        nv12.reset();
        bgraSurface.reset();
        bgraStage.reset();
        video.processor.reset();
        video.formats.reset();
        video.context.reset();
        video.device.reset();
        rtdev.reset();
        ctx.reset();
        dev.reset();
        cursorExcluded = false;
        return FAILED(sessionStatus) ? sessionStatus : poolStatus;
    }
    HRESULT enableCursor() {
        if (!cursorExcluded) return S_OK;
        color.rawValid = false;
        if (color.precise() && backend == LR_CAPTURE_DXGI) return LR_E_FORMAT_LOST;
        nv12BaselineValid = false;
        if (backend != LR_CAPTURE_WGC) {
            cursorExcluded = false;
            refreshCursor = true;
            return S_OK;
        }
        Ptr<Session2> options;
        CHECK(session->QueryInterface(session2IID, options.out()));
        CHECK(options->put_IsCursorCaptureEnabled(1));
        unsigned char enabled = 0;
        CHECK(options->get_IsCursorCaptureEnabled(&enabled));
        if (!enabled) return E_FAIL;
        cursorExcluded = false;
        return S_OK;
    }
    HRESULT setGeometry(int w, int h) {
        if (!frameBytes(w, h) || w > 3840 || h > 2160 || w > size.w || h > size.h)
            return E_INVALIDARG;
        nv12BaselineValid = false;
        width = w; height = h;
        const auto fit = fitCapture(size.w, size.h, w, h);
        source = color.precise() ? size : Size{fit.sourceW, fit.sourceH};
        dest = fit.dest;
        return S_OK;
    }
    bool canRefreshNV12() const {
        return backend == LR_CAPTURE_DXGI && !loginDesktop && cursorExcluded &&
               !bgra && output.p && !partialVPDisabled &&
               source.w == width && source.h == height &&
               !dest.left && !dest.top && dest.right == width && dest.bottom == height;
    }
    HRESULT startSelectedItem(int w, int h, bool exclude) {
        if (!item.p || session.p) return E_UNEXPECTED;
        Size current{};
        CHECK(item->GetSize(&current));
        if (current.w != size.w || current.h != size.h)
            return selectedItemResized;
        CHECK(setGeometry(w, h));
        CHECK(observeClosure());
        if (itemClosed()) return selectedItemClosed;
        Ptr<IDXGIAdapter1> adapter;
        if (directPrimary && monitor) {
            HRESULT hr = findMonitorAdapter(monitor, adapter);
            if (color.precise()) CHECK(hr);
        }
        CHECK(captureDevice(adapter.p, dev, ctx));
        // Defer high-precision conversion until WGC has accepted FP16.
        // AUTO can still try duplication on this same validated monitor.
        if (!color.precise()) CHECK(initVideo());
        Ptr<IDXGIDevice> dx;
        CHECK(dev->QueryInterface(__uuidof(IDXGIDevice), dx.out()));
        CHECK(CreateDirect3D11DeviceFromDXGIDevice(dx.p, rtdev.put()));
        Str name;
        CHECK(name.set(L"Windows.Graphics.Capture.Direct3D11CaptureFramePool"));
        Ptr<PoolFactory> f;
        CHECK(RoGetActivationFactory(name.s, poolFactory, f.out()));
        const auto format = color.precise() ? DXGI_FORMAT_R16G16B16A16_FLOAT : DXGI_FORMAT_B8G8R8A8_UNORM;
        CHECK(f->FreeThreaded(rtdev.p, format, 2, size, pool.put()));
        CHECK(pool->CreateSession(item.p, session.put()));
        wgc::disableBorder(session.p);
        if (exclude) {
            Ptr<Session2> options;
            auto result = SUCCEEDED(session->QueryInterface(session2IID, options.out()))
                ? excludeCursor(options.p) : CursorProbe::InVideo;
            cursorExcluded = result == CursorProbe::Separate;
            if (result == CursorProbe::FreshSession) {
                options.reset();
                wgc::close(session.p);
                CHECK(pool->CreateSession(item.p, session.put()));
                wgc::disableBorder(session.p);
            }
        }
        return session->Start();
    }
    HRESULT initVideo() {
        nv12BaselineValid = false;
        partialVPDisabled = false;
        if (color.precise())
            return color.initialize(dev.p, duplication.acquiredFormat == DXGI_FORMAT_R10G10B10A2_UNORM,
                                    size, width, height, dest);
        HRESULT hr = video.open(dev.p, ctx.p, size.w, size.h, width, height, true);
        if (hr != S_OK)
            return hr;
        auto desc = videoTexture(width, height, DXGI_FORMAT_NV12);
        desc.BindFlags = D3D11_BIND_RENDER_TARGET;
        hr = dev->CreateTexture2D(&desc, nullptr, nv12.put());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        hr = video.outputView(nv12.p, output);
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        desc.BindFlags = 0;
        desc.Usage = D3D11_USAGE_STAGING;
        desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        hr = dev->CreateTexture2D(&desc, nullptr, stage.put());
        if (videoProcessingUnsupported(hr)) {
            output.reset();
            return S_FALSE;
        }
        return hr;
    }
    HRESULT processorFailure(HRESULT hr) {
        nv12BaselineValid = false;
        if (backend == LR_CAPTURE_DXGI) {
            CHECK(directProcessorFailure(hr, dev->GetDeviceRemovedReason()));
        } else if (!videoProcessingUnsupported(hr)) {
            return hr;
        }
        output.reset();
        stage.reset();
        nv12.reset();
        return S_FALSE;
    }
};
extern "C" int32_t lr_capture_supported() {
    Str n;
    CHECK(n.set(L"Windows.Graphics.Capture.GraphicsCaptureSession"));
    Ptr<SessionStatics> s;
    CHECK(RoGetActivationFactory(n.s, sessionStatics, s.out()));
    unsigned char ok = 0;
    CHECK(s->Supported(&ok));
    return ok ? S_OK : HRESULT_FROM_WIN32(ERROR_NOT_SUPPORTED);
}
static HRESULT itemFactory(Ptr<ItemInterop> &factory) {
    Str name;
    CHECK(name.set(L"Windows.Graphics.Capture.GraphicsCaptureItem"));
    return RoGetActivationFactory(name.s, itemInterop, factory.out());
}
static bool primaryMode(HMONITOR mon, DEVMODEW &dm) {
    MONITORINFOEXW mi{};
    mi.cbSize = sizeof(mi);
    dm.dmSize = sizeof(dm);
    return mon && GetMonitorInfoW(mon, &mi) && (mi.dwFlags & MONITORINFOF_PRIMARY) &&
           EnumDisplaySettingsW(mi.szDevice, ENUM_CURRENT_SETTINGS, &dm) && dm.dmPelsWidth && dm.dmPelsHeight;
}
static bool unchangedPrimary(const LRCapture &c) {
    auto monitor = MonitorFromPoint(POINT{0, 0}, MONITOR_DEFAULTTOPRIMARY);
    DEVMODEW current{};
    return monitor == c.monitor && primaryMode(monitor, current) && sameDisplayMode(c.openedMode, current) &&
           c.size.w == int(current.dmPelsWidth) && c.size.h == int(current.dmPelsHeight);
}
static HRESULT directResult(HRESULT hr) {
    switch (uint32_t(hr)) {
    case uint32_t(selectedItemClosed):
    case uint32_t(selectedItemResized):
    case uint32_t(DXGI_ERROR_ACCESS_LOST):
    case uint32_t(DXGI_ERROR_SESSION_DISCONNECTED):
    case uint32_t(DXGI_ERROR_DEVICE_REMOVED):
    case uint32_t(DXGI_ERROR_DEVICE_RESET):
    case uint32_t(DXGI_ERROR_DEVICE_HUNG):
    case uint32_t(DXGI_ERROR_DRIVER_INTERNAL_ERROR):
    case uint32_t(DXGI_ERROR_NOT_CURRENTLY_AVAILABLE):
    case uint32_t(DXGI_ERROR_UNSUPPORTED):
    case uint32_t(E_ACCESSDENIED):
    case 0x80000013u: // RO_E_CLOSED
    case uint32_t(HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE)):
    case uint32_t(HRESULT_FROM_WIN32(ERROR_INVALID_STATE)):
        return LR_CAPTURE_LOST;
    default:
        return hr;
    }
}
static HRESULT wgcResult(LRCapture *c, HRESULT hr) {
    if (c->directPrimary) return directResult(hr);
    if (c->itemClosed() || hr == selectedItemClosed) return HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE);
    if (hr == selectedItemResized) return HRESULT_FROM_WIN32(ERROR_INVALID_STATE);
    // The Item has its own lifetime. RO_E_CLOSED from a frame, pool or
    // session can instead be recovered by restarting capture on that Item.
    if (c->item.p && (uint32_t(hr) == 0x80000013u || hr == HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE) ||
                      hr == HRESULT_FROM_WIN32(ERROR_INVALID_STATE))) {
        Size current{};
        HRESULT queried = c->item->GetSize(&current);
        if (uint32_t(queried) == 0x80000013u || queried == HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE))
            return HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE);
        if (SUCCEEDED(queried) && c->size.w && (current.w != c->size.w || current.h != c->size.h))
            return HRESULT_FROM_WIN32(ERROR_INVALID_STATE);
    }
    return directResult(hr);
}
struct LRCaptureThread : CaptureThreadDesktop {};

extern "C" int32_t lr_bind_capture_thread(LRCaptureThread **out) {
    if (!out) return E_POINTER;
    *out = nullptr;
    std::unique_ptr<LRCaptureThread> desktop(new (std::nothrow) LRCaptureThread);
    if (!desktop) return E_OUTOFMEMORY;
    CHECK(desktop->bind());
    *out = desktop.release();
    return S_OK;
}
extern "C" void lr_release_capture_thread(LRCaptureThread *desktop) { delete desktop; }

static HRESULT openDirectPrimaryOnCurrentThread(LRCapture *c, int backend, bool allowLogin, bool preferDXGI = false) {
    if (allowLogin) {
        if (!isWinlogonDesktop(GetThreadDesktop(GetCurrentThreadId())) || !winlogonInputDesktopActive())
            return c->failWithLoss("winlogon-not-active", HRESULT_FROM_WIN32(ERROR_INVALID_STATE), LR_CAPTURE_LOST);
        if (backend == LR_CAPTURE_WGC)
            return c->failWithLoss("winlogon-wgc", DXGI_ERROR_UNSUPPORTED, LR_CAPTURE_LOST);
    }
    c->monitor = MonitorFromPoint(POINT{0, 0}, MONITOR_DEFAULTTOPRIMARY);
    DEVMODEW dm{};
    SetLastError(ERROR_SUCCESS);
    if (!primaryMode(c->monitor, dm)) {
        DWORD error = GetLastError();
        return c->failWithLoss("primary-mode", HRESULT_FROM_WIN32(error ? error : ERROR_INVALID_STATE), LR_CAPTURE_LOST);
    }
    c->openedMode = dm;
    c->directPrimary = true;
    c->loginDesktop = allowLogin;
    c->size = {int(dm.dmPelsWidth), int(dm.dmPelsHeight)};
    if (!allowLogin && backend != LR_CAPTURE_GDI)
        CHECK(c->color.observe(c->monitor));
    c->autoPrecision = backend == LR_CAPTURE_AUTO && c->color.precise();
    if (backend == LR_CAPTURE_WGC || c->autoPrecision) {
        c->backend = LR_CAPTURE_WGC;
        HRESULT hr = lr_capture_supported();
        Ptr<ItemInterop> factory;
        const char *stage = "wgc-support";
        if (hr == S_OK) {
            stage = "wgc-factory";
            hr = itemFactory(factory);
        }
        if (hr == S_OK) {
            stage = "wgc-open";
            hr = factory->CreateForMonitor(c->monitor, itemIID, c->item.out());
        }
        if (hr == S_OK) return S_OK;
        if (backend == LR_CAPTURE_WGC || hr == E_OUTOFMEMORY || hr == E_ACCESSDENIED)
            return c->failWithLoss(stage, hr, directResult(hr));
        c->item.reset();
    }
    c->backend = LR_CAPTURE_GDI;
    if (backend != LR_CAPTURE_GDI) {
        HRESULT hr = c->duplication.open(c->monitor, c->size.w, c->size.h, c->dev, c->ctx,
                                         c->color.precise(), c->color.allowPQ());
        if (SUCCEEDED(hr)) {
            c->backend = LR_CAPTURE_DXGI;
        } else {
            if (c->color.precise() || backend == LR_CAPTURE_DXGI || preferDXGI || hr == E_OUTOFMEMORY) {
                HRESULT result = preferDXGI && hr != E_OUTOFMEMORY ? LR_CAPTURE_PREFERRED_DXGI_FAILED : directResult(hr);
                return c->failWithLoss("dxgi-open", hr, result);
            }
            c->dxgiFallbackHR = hr;
            c->duplication.output.reset();
            c->ctx.reset();
            c->dev.reset();
        }
    }
    if (c->backend == LR_CAPTURE_GDI) {
        SetLastError(ERROR_SUCCESS);
        HRESULT hr = c->dib.open(c->size.w, c->size.h);
        if (FAILED(hr)) {
            DWORD error = GetLastError();
            return c->failWithLoss("dib-open", error ? HRESULT_FROM_WIN32(error) : hr, hr);
        }
    }
    return S_OK;
}

static HRESULT beginCaptureOnCurrentThread(LRCapture *c, int width, int height, int exclude, int *excluded) {
    *excluded = 0;
    if (c->loginDesktop && !winlogonInputDesktopActive())
        return c->failWithLoss("winlogon-not-active", HRESULT_FROM_WIN32(ERROR_INVALID_STATE), LR_CAPTURE_LOST);
    if (c->color.generation && (c->color.width != UINT(width) || c->color.height != UINT(height)))
        return E_INVALIDARG;
    if (c->color.precise()) {
        CHECK(c->color.refresh(c->monitor, true));
        if (c->backend == LR_CAPTURE_DXGI && !exclude) return DXGI_ERROR_UNSUPPORTED;
    }
    if (c->backend == LR_CAPTURE_WGC) {
        HRESULT hr = c->startSelectedItem(width, height, exclude != 0);
        if (c->autoPrecision && exclude && !c->itemClosed() &&
            (videoProcessingUnsupported(hr) || hr == HRESULT_FROM_WIN32(ERROR_NOT_SUPPORTED))) {
            // No picker target ever enters this branch. Do not retry a closed
            // item, an authorization failure, or a failed shader conversion.
            if (!unchangedPrimary(*c) || !defaultInputDesktopActive()) return LR_CAPTURE_LOST;
            if (c->subscribed) {
                CHECK(c->item->RemoveClosed(c->token));
                c->subscribed = false;
            }
            CHECK(c->suspendSelected());
            c->item.reset();
            c->notify.reset();
            CHECK(c->color.refresh(c->monitor, true));
            CHECK(c->duplication.open(c->monitor, c->size.w, c->size.h, c->dev, c->ctx,
                                      true, c->color.allowPQ()));
            c->backend = LR_CAPTURE_DXGI;
        } else {
            CHECK(wgcResult(c, hr));
            if (c->color.precise()) CHECK(c->initVideo());
        }
    }
    if (c->backend != LR_CAPTURE_WGC) {
        CHECK(c->setGeometry(width, height));
        if (c->backend == LR_CAPTURE_DXGI) {
            HRESULT hr = c->initVideo();
            if (c->color.precise()) CHECK(hr);
            else if (FAILED(hr)) CHECK(directResult(c->processorFailure(hr)));
        }
        c->cursorExcluded = directCursorExclusion(c->backend, c->loginDesktop, exclude != 0);
    }
    *excluded = c->cursorExcluded;
    return S_OK;
}

static HRESULT grabDirectOnCurrentThread(LRCapture *c, uint8_t *nv, int timeout, void **surface);

// Dedicated OS thread for authorized Winlogon capture. It never calls
// RoInitialize or creates windows, so SetThreadDesktop(Winlogon) and restore
// cannot collide with WinRT STA hidden windows on the main media thread.
struct WinlogonWorker {
    enum class Op { None, Open, Begin, Grab, EnableCursor, Geometry, Stop };
    LRCapture *owner = nullptr;
    HANDLE thread = nullptr;
    HANDLE reqEvent = nullptr;
    HANDLE doneEvent = nullptr;
    HDESK attachedDesktop = nullptr;
    bool running = false;
    Op op = Op::None;
    int argBackend = LR_CAPTURE_AUTO;
    bool argPreferDXGI = false;
    int argW = 0, argH = 0, argExclude = 0;
    uint8_t *argNV = nullptr;
    int argTimeout = 0;
    void **argSurface = nullptr;
    int outExcluded = 0;
    int32_t outX = 0, outY = 0, outDW = 0, outDH = 0;
    int outVerified = 0;
    HRESULT result = E_FAIL;
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    enum class Fault { None, Startup, Command };
    Fault fault = Fault::None;
#endif

    void join() {
        if (!thread) return;
        WaitForSingleObject(thread, INFINITE);
        CloseHandle(thread);
        thread = nullptr;
        if (attachedDesktop) {
            CloseDesktop(attachedDesktop);
            attachedDesktop = nullptr;
        }
    }

    HRESULT start(LRCapture *c) {
        owner = c;
        reqEvent = CreateEventW(nullptr, FALSE, FALSE, nullptr);
        if (reqEvent) doneEvent = CreateEventW(nullptr, FALSE, FALSE, nullptr);
        if (doneEvent) thread = CreateThread(nullptr, 0, threadMain, this, 0, nullptr);
        if (!thread) {
            owner->recordLoss(doneEvent ? "winlogon-create-thread" : "winlogon-create-event",
                              HRESULT_FROM_WIN32(GetLastError()));
            stop();
            return LR_CAPTURE_LOST;
        }
        HANDLE handles[] = {thread, doneEvent};
        DWORD waited = WaitForMultipleObjects(2, handles, FALSE, INFINITE);
        if (waited == WAIT_OBJECT_0 + 1 && SUCCEEDED(result) &&
            WaitForSingleObject(thread, 0) == WAIT_TIMEOUT) {
            running = true;
            return S_OK;
        }
        stop();
        owner->recordLoss("winlogon-worker-exited", LR_CAPTURE_LOST);
        return FAILED(result) ? result : LR_CAPTURE_LOST;
    }
    HRESULT call(Op next) {
        if (!running || !thread) {
            owner->recordLoss("winlogon-worker-exited", LR_CAPTURE_LOST);
            return LR_CAPTURE_LOST;
        }
        op = next;
        SetEvent(reqEvent);
        HANDLE handles[] = {doneEvent, thread};
        if (WaitForMultipleObjects(2, handles, FALSE, INFINITE) == WAIT_OBJECT_0)
            return result;
        running = false;
        join();
        owner->recordLoss("winlogon-worker-exited", LR_CAPTURE_LOST);
        return LR_CAPTURE_LOST;
    }
    void stop() {
        if (running && thread) call(Op::Stop);
        running = false;
        join();
        if (reqEvent) { CloseHandle(reqEvent); reqEvent = nullptr; }
        if (doneEvent) { CloseHandle(doneEvent); doneEvent = nullptr; }
    }
    ~WinlogonWorker() { stop(); }

    static DWORD WINAPI threadMain(void *arg) {
        auto *w = static_cast<WinlogonWorker *>(arg);
        HDESK prev = nullptr, desk = nullptr;
        auto failStartup = [&](const char *stage, DWORD error) {
            w->owner->recordLoss(stage, HRESULT_FROM_WIN32(error ? error : ERROR_INVALID_STATE));
            w->result = LR_CAPTURE_LOST;
            if (desk) CloseDesktop(desk);
            SetEvent(w->doneEvent);
            return DWORD(0);
        };
#ifdef LANDREMOTE_OWN_WINDOW_TEST
        if (w->fault == Fault::Startup) return failStartup("winlogon-open-desktop", ERROR_ACCESS_DENIED);
        if (w->fault != Fault::Command)
#endif
        {
            prev = GetThreadDesktop(GetCurrentThreadId());
            if (!prev) return failStartup("winlogon-prev-desktop", GetLastError());
            desk = OpenInputDesktop(0, FALSE, DESKTOP_READOBJECTS | DESKTOP_WRITEOBJECTS | DESKTOP_CREATEWINDOW | GENERIC_READ);
            if (!desk) return failStartup("winlogon-open-desktop", GetLastError());
            SetLastError(ERROR_SUCCESS);
            if (!isWinlogonDesktop(desk)) return failStartup("winlogon-not-active", GetLastError());
            if (!SetThreadDesktop(desk)) return failStartup("winlogon-set-desktop", GetLastError());
            w->attachedDesktop = desk;
        }
        w->result = S_OK;
        SetEvent(w->doneEvent);
        bool stopping = false;
        while (WaitForSingleObject(w->reqEvent, INFINITE) == WAIT_OBJECT_0) {
            if (w->op == Op::Stop) {
                stopping = true;
                break;
            }
#ifdef LANDREMOTE_OWN_WINDOW_TEST
            if (w->fault == Fault::Command) break;
#endif
            switch (w->op) {
            case Op::Open:
                w->result = openDirectPrimaryOnCurrentThread(w->owner, w->argBackend, true, w->argPreferDXGI);
                break;
            case Op::Begin:
                w->result = beginCaptureOnCurrentThread(w->owner, w->argW, w->argH, w->argExclude, &w->outExcluded);
                break;
            case Op::Grab:
                w->result = grabDirectOnCurrentThread(w->owner, w->argNV, w->argTimeout, w->argSurface);
                break;
            case Op::EnableCursor:
                w->result = wgcResult(w->owner, w->owner->enableCursor());
                break;
            case Op::Geometry: {
                RECT r = w->owner->dest;
                w->outX = r.left; w->outY = r.top;
                w->outDW = r.right - r.left; w->outDH = r.bottom - r.top;
                w->outVerified = winlogonInputDesktopActive() && unchangedPrimary(*w->owner) ? 1 : 0;
                w->result = S_OK;
                break;
            }
            default:
                w->result = E_UNEXPECTED;
                break;
            }
            SetEvent(w->doneEvent);
        }
        w->owner->duplication.resetOutputState();
        w->owner->dib.reset();
        w->owner->output.reset();
        w->owner->stage.reset();
        w->owner->nv12.reset();
        w->owner->bgraSurface.reset();
        w->owner->bgraStage.reset();
        w->owner->video.processor.reset();
        w->owner->video.formats.reset();
        w->owner->video.context.reset();
        w->owner->video.device.reset();
        w->owner->ctx.reset();
        w->owner->dev.reset();
        if (desk && SetThreadDesktop(prev) && CloseDesktop(desk)) w->attachedDesktop = nullptr;
        if (stopping) {
            w->result = S_OK;
            SetEvent(w->doneEvent);
        }
        return 0;
    }
};

static void destroyWinlogonWorker(WinlogonWorker *w) { delete w; }

extern "C" int32_t lr_capture_primary(int backend, int headless, int allow_login, int prefer_dxgi, LRCapture **out) {
    lastOpenLoss = {};
    auto fail = [](const char *stage, HRESULT hr) { lastOpenLoss = {stage, hr}; return hr; };
    if (!out) return fail("capture-output", E_POINTER);
    *out = nullptr;
    if (backend < LR_CAPTURE_AUTO || backend > LR_CAPTURE_WGC) return fail("capture-backend", E_INVALIDARG);
    std::unique_ptr<LRCapture> c(new (std::nothrow) LRCapture);
    if (!c) return fail("capture-allocation", E_OUTOFMEMORY);
    HRESULT hr;
    if (allow_login) {
        std::unique_ptr<WinlogonWorker> worker(new (std::nothrow) WinlogonWorker);
        if (!worker) return fail("winlogon-worker-allocation", E_OUTOFMEMORY);
        hr = worker->start(c.get());
        if (SUCCEEDED(hr)) {
            c->loginWorker = worker.release();
            c->loginWorker->argBackend = backend;
            c->loginWorker->argPreferDXGI = backend == LR_CAPTURE_AUTO && prefer_dxgi;
            hr = c->loginWorker->call(WinlogonWorker::Op::Open);
        }
    } else {
        if (headless && (!isDefaultDesktop(GetThreadDesktop(GetCurrentThreadId())) || !defaultInputDesktopActive()))
            return fail("default-desktop-not-active", LR_CAPTURE_LOST);
        hr = openDirectPrimaryOnCurrentThread(c.get(), backend, false);
    }
    if (FAILED(hr)) {
        lastOpenLoss = c->loss;
        return hr;
    }
    *out = c.release();
    return S_OK;
}
extern "C" int32_t lr_capture_last_open_loss(char *buf, int capacity) {
    lastOpenLoss.format(buf, capacity, true);
    return lastOpenLoss.hr;
}
extern "C" int lr_capture_backend(LRCapture *c) { return c->backend; }
extern "C" int32_t lr_capture_dxgi_fallback(LRCapture *c) { return c->dxgiFallbackHR; }

extern "C" int32_t lr_capture_color_info(LRCapture *c, LRColorInfoV1 *out) {
    if (!out) return E_POINTER;
    if (out->size < sizeof(*out) || out->version != 1) return E_INVALIDARG;
    *out = {};
    out->size = sizeof(*out);
    out->version = 1;
    if (!c) return E_POINTER;
    if (!c->color.target.info.version) return DXGI_ERROR_UNSUPPORTED;
    CHECK(c->color.refresh(c->monitor, true));
    *out = c->color.target.info;
    out->generation = c->color.generation;
    if (c->color.precise()) {
        bool pq = c->duplication.acquiredFormat == DXGI_FORMAT_R10G10B10A2_UNORM;
        out->pixel_format = pq ? LR_PIX_RGB10A2 : LR_PIX_RGBA16F;
        out->encoding = pq ? LR_ENCODING_PQ2020 : LR_ENCODING_SCRGB709;
    } else {
        out->pixel_format = LR_PIX_BGRA8;
    }
    return S_OK;
}

extern "C" int32_t lr_capture_configure_color(LRCapture *c, const LRVideoSpecV1 *s,
                                               uint32_t mode, uint64_t generation) {
    if (!c || !s) return E_POINTER;
    if (s->size < sizeof(*s) || s->version != 1 || s->flags || !generation ||
        s->codec < LR_VIDEO_CODEC_H264 || s->codec > LR_VIDEO_CODEC_AV1 || s->chroma != LR_CHROMA_420 ||
        s->width > 3840 || s->height > 2160 || !frameBytes(int(s->width), int(s->height)) ||
        s->fps < 15 || s->fps > 60 || mode < LR_CONVERT_SDR || mode > LR_CONVERT_HDR10)
        return E_INVALIDARG;
    if (mode == LR_CONVERT_HDR10) {
        if (s->codec == LR_VIDEO_CODEC_H264 || s->level != 51 || s->bit_depth != 10 ||
            s->pixel_format != LR_PIX_P010 || s->color_encoding != LR_ENCODING_PQ2020)
            return E_INVALIDARG;
    } else if (s->bit_depth != 8 || s->pixel_format != LR_PIX_NV12 ||
               s->color_encoding != LR_ENCODING_SDR709) {
        return E_INVALIDARG;
    }
    if (!c->directPrimary || c->loginDesktop || c->backend == LR_CAPTURE_GDI) return DXGI_ERROR_UNSUPPORTED;
    if (c->width || c->session.p || c->color.generation) return E_UNEXPECTED;
    if (c->color.targetChanged) return LR_E_TARGET_CHANGED;
    if (mode == LR_CONVERT_SDR ? c->color.precise() : !c->color.verifiedHDR()) return LR_E_COLOR_INVALID;
    c->color.hdr = mode == LR_CONVERT_HDR10;
    c->color.generation = generation;
    c->color.width = s->width;
    c->color.height = s->height;
    return S_OK;
}

extern "C" int32_t lr_pick(LRWindow *parent, LRCapture **out) {
    CHECK(lr_capture_supported());
    auto c = new (std::nothrow) LRCapture;
    if (!c)
        return E_OUTOFMEMORY;
    auto hr = c->begin(lr_hwnd(parent));
    if (FAILED(hr))
        delete c;
    else
        *out = c;
    return hr;
}
extern "C" int32_t lr_poll_pick(LRCapture *c, int *state) { return c->pollSelection(state); }
extern "C" int32_t lr_capture_item_size(LRCapture *c, int *width, int *height) {
    if (c->backend == LR_CAPTURE_WGC) {
        CHECK(wgcResult(c, c->selectedSize()));
    }
    *width = c->size.w; *height = c->size.h;
    return S_OK;
}
extern "C" int32_t lr_enable_capture_cursor(LRCapture *c) {
    c->loss = {};
    if (c->loginWorker) return c->loginWorker->call(WinlogonWorker::Op::EnableCursor);
    HRESULT hr = c->enableCursor();
    return wgcResult(c, hr);
}
extern "C" void lr_suspend_selected(LRCapture *c) {
    if (c && !c->directPrimary && c->item.p) c->suspendSelected();
}
extern "C" int lr_selection_closed(LRCapture *c) {
    return c && !c->directPrimary && c->itemClosed();
}
extern "C" int32_t lr_begin_capture(LRCapture *c, int width, int height, int exclude, int *excluded) {
    *excluded = 0;
    c->loss = {};
    if (c->loginWorker) {
        c->loginWorker->argW = width;
        c->loginWorker->argH = height;
        c->loginWorker->argExclude = exclude;
        HRESULT hr = c->loginWorker->call(WinlogonWorker::Op::Begin);
        if (SUCCEEDED(hr)) *excluded = c->loginWorker->outExcluded;
        return hr;
    }
    return beginCaptureOnCurrentThread(c, width, height, exclude, excluded);
}
extern "C" void lr_capture_size(LRCapture *c, int *width, int *height) {
    *width = c->width; *height = c->height;
}
extern "C" void lr_capture_geometry(LRCapture *c, int32_t *ox, int32_t *oy, int32_t *dw, int32_t *dh, int *verified_primary) {
    if (c->loginWorker) {
        c->loss = {};
        if (FAILED(c->loginWorker->call(WinlogonWorker::Op::Geometry))) {
            *ox = *oy = *dw = *dh = 0;
            *verified_primary = 0;
            return;
        }
        *ox = c->loginWorker->outX; *oy = c->loginWorker->outY;
        *dw = c->loginWorker->outDW; *dh = c->loginWorker->outDH;
        *verified_primary = c->loginWorker->outVerified;
        return;
    }
    RECT r = c->dest;
    *ox = r.left; *oy = r.top; *dw = r.right - r.left; *dh = r.bottom - r.top; *verified_primary = 0;
    if (c->directPrimary) {
        *verified_primary = unchangedPrimary(*c);
        return;
    }
    UINT32 paths, modes;
    MONITORINFOEXW mi{}; mi.cbSize = sizeof(mi);
    DEVMODEW dm{}; dm.dmSize = sizeof(dm);
    if (GetDisplayConfigBufferSizes(QDC_ONLY_ACTIVE_PATHS, &paths, &modes) == ERROR_SUCCESS && paths == 1 &&
        GetMonitorInfoW(MonitorFromPoint(POINT{0,0}, MONITOR_DEFAULTTOPRIMARY), &mi) &&
        EnumDisplaySettingsW(mi.szDevice, ENUM_CURRENT_SETTINGS, &dm) &&
        c->size.w == int32_t(dm.dmPelsWidth) && c->size.h == int32_t(dm.dmPelsHeight)) *verified_primary = 1;
}
extern "C" int lr_display_mark_visible(LRWindow *w, LRCapture *c, const uint8_t *nv12) {
    return lr_check_mark(w, nv12, c->dest, c->width, c->height, c->source.w, c->source.h);
}
struct RGB { int r, g, b; };
static RGB sampleBGRA(const D3D11_MAPPED_SUBRESOURCE &m, Size src, int dw, int dh, int x, int y) {
    auto data = static_cast<const uint8_t *>(m.pData);
    if (src.w == dw && src.h == dh) {
        auto p = data + size_t(y) * m.RowPitch + x * 4;
        return {p[2], p[1], p[0]};
    }
    // Fixed-point bilinear sampling at the centers of the destination pixels.
    auto coord = [](int p, int from, int to) {
        return int(std::clamp((2LL * p + 1) * from * 128 / to - 128, 0LL, (from - 1LL) * 256));
    };
    int fx = coord(x, src.w, dw), fy = coord(y, src.h, dh);
    int x0 = fx / 256, x1 = std::min(x0 + 1, int(src.w) - 1);
    int y0 = fy / 256, y1 = std::min(y0 + 1, int(src.h) - 1);
    auto a = data + size_t(y0) * m.RowPitch;
    auto b = data + size_t(y1) * m.RowPitch;
    int u = fx % 256, v = fy % 256;
    auto channel = [&](int i) {
        int top = a[x0 * 4 + i] * (256 - u) + a[x1 * 4 + i] * u;
        int bottom = b[x0 * 4 + i] * (256 - u) + b[x1 * 4 + i] * u;
        return (top * (256 - v) + bottom * v + 32768) >> 16;
    };
    return {channel(2), channel(1), channel(0)};
}
static void convert(const LRCapture &c, const D3D11_MAPPED_SUBRESOURCE &m, uint8_t *dst) {
    int dw = c.dest.right - c.dest.left, dh = c.dest.bottom - c.dest.top;
    if (c.bgra) {
        if (dw != c.width || dh != c.height) memset(dst, 0, size_t(c.width) * c.height * 4);
        for (int y = 0; y < dh; ++y) {
            auto row = dst + (size_t(y + c.dest.top) * c.width + c.dest.left) * 4;
            if (c.source.w == dw && c.source.h == dh) {
                memcpy(row, static_cast<const BYTE *>(m.pData) + size_t(y) * m.RowPitch, size_t(dw) * 4);
                continue;
            }
            for (int x = 0; x < dw; ++x) {
                auto [r, g, b] = sampleBGRA(m, c.source, dw, dh, x, y);
                row[4*x] = BYTE(b);
                row[4*x+1] = BYTE(g);
                row[4*x+2] = BYTE(r);
                row[4*x+3] = 255;
            }
        }
        return;
    }
    auto uv = dst + size_t(c.width) * c.height;
    if (dw != c.width || dh != c.height) {
        memset(dst, 16, uv - dst);
        memset(uv, 128, (uv - dst) / 2);
    }
    const bool direct = c.source.w == dw && c.source.h == dh && !c.dest.left && !c.dest.top &&
                        dw == c.width && dh == c.height;
    for (int y = 0; y < dh; y += 2) {
        auto luma = dst + size_t(y + c.dest.top) * c.width + c.dest.left;
        auto chroma = uv + size_t((y + c.dest.top) / 2) * c.width + c.dest.left;
        auto convertRows = [&](auto pixel) {
            for (int x = 0; x < dw; x += 2) {
                RGB sum{};
                for (int dy = 0; dy < 2; dy++) {
                    for (int dx = 0; dx < 2; dx++) {
                        auto [r, g, b] = pixel(x + dx, dy);
                        luma[dy * c.width + x + dx] = clip(((47 * r + 157 * g + 16 * b + 128) >> 8) + 16);
                        sum.r += r; sum.g += g; sum.b += b;
                    }
                }
                chroma[x] = clip(((-26 * sum.r - 86 * sum.g + 112 * sum.b + 512) >> 10) + 128);
                chroma[x + 1] = clip(((112 * sum.r - 102 * sum.g - 10 * sum.b + 512) >> 10) + 128);
            }
        };
        if (direct) {
            const auto first = static_cast<const uint8_t *>(m.pData) + size_t(y) * m.RowPitch;
            const uint8_t *rows[] = {first, first + m.RowPitch};
            convertRows([&](int x, int dy) -> RGB {
                const auto p = rows[dy] + x * 4;
                return {p[2], p[1], p[0]};
            });
        } else {
            convertRows([&](int x, int dy) { return sampleBGRA(m, c.source, dw, dh, x, y + dy); });
        }
    }
}
static HRESULT convertTexture(LRCapture *c, ID3D11Texture2D *texture, uint8_t *nv, void **surface);
static HRESULT grabWGC(LRCapture *c, uint8_t *nv, void **surface) {
    if (!c->session.p) return E_UNEXPECTED;
    if (c->itemClosed())
        return selectedItemClosed;
    Ptr<Frame> frame;
    HRESULT hr = wgc::drainFrames(c->pool.p, frame);
    if (hr != S_OK) return hr;
    struct CloseFrame {
        Frame *f;
        ~CloseFrame() { wgc::close(f); }
    } release{frame.p};
    Size sz;
    CHECK(frame->ContentSize(&sz));
    if (sz.w != c->size.w || sz.h != c->size.h)
        return selectedItemResized;
    Ptr<IInspectable> surf;
    CHECK(frame->Surface(surf.put()));
    Ptr<Access> a;
    CHECK(surf->QueryInterface(access, a.out()));
    Ptr<ID3D11Texture2D> tex;
    CHECK(a->Interface(__uuidof(ID3D11Texture2D), tex.out()));
    D3D11_TEXTURE2D_DESC desc{};
    tex->GetDesc(&desc);
    if (sz.w <= 0 || sz.h <= 0 || (unsigned)sz.w > desc.Width || (unsigned)sz.h > desc.Height)
        return E_INVALIDARG;
    if (c->color.precise()) {
        CHECK(c->color.converter.snapshot(tex.p));
        release.f = nullptr;
        CHECK(wgc::close(frame.p));
        return c->itemClosed() ? selectedItemClosed : S_OK;
    }
    if (desc.Format != DXGI_FORMAT_B8G8R8A8_UNORM) return E_INVALIDARG;
    return convertTexture(c, tex.p, nv, surface);
}
static HRESULT convertTexture(LRCapture *c, ID3D11Texture2D *texture, uint8_t *nv, void **surface) {
    int width = c->width, height = c->height;
    // Once the output can be overwritten, only a successful delivery and
    // ReleaseFrame may validate it again, including on the staging path.
    const bool hadBaseline = std::exchange(c->nv12BaselineValid, false);
    // WGC and duplication own the acquired image only until frame release.
    // Retain an encoder-sized GPU copy for retries and static keepalives.
    if (c->bgra && surface && c->source.w == width && c->source.h == height) {
        if (!c->bgraSurface.p) {
            auto desc = videoTexture(width, height, DXGI_FORMAT_B8G8R8A8_UNORM);
            CHECK(c->dev->CreateTexture2D(&desc, nullptr, c->bgraSurface.put()));
        }
        D3D11_BOX region{0, 0, 0, UINT(width), UINT(height), 1};
        c->ctx->CopySubresourceRegion(c->bgraSurface.p, 0, 0, 0, 0, texture, 0, &region);
        *surface = c->bgraSurface.p;
        c->delivered(c->backend == LR_CAPTURE_DXGI ? DxgiVP : WgcVP);
        return S_OK;
    }
    if (!c->bgra && c->output.p) {
        Ptr<ID3D11VideoProcessorInputView> input;
        HRESULT hr = c->video.inputView(texture, 0, input);
        if (SUCCEEDED(hr)) {
            const RECT source{0, 0, c->source.w, c->source.h};
            RefreshPlan plan;
            if (hadBaseline && c->canRefreshNV12() && c->pendingDamage.hasMetadata)
                plan = c->duplication.damage.planRefresh(width, height);
            if (plan.partial) {
                hr = c->video.blitPartial(input.p, c->output.p, source, c->dest, plan);
                // An earlier target may already have changed the texture.
                // Retry the entire image on a healthy device and keep full VP.
                if (FAILED(hr)) {
                    c->partialVPDisabled = true;
                    CHECK(directProcessorFailure(hr, c->dev->GetDeviceRemovedReason()));
                }
            }
            if (!plan.partial || FAILED(hr))
                hr = c->video.blit(input.p, c->output.p, source, c->dest, {0, 0, width, height});
        }
        if (SUCCEEDED(hr)) {
            if (surface) {
                *surface = c->nv12.p;
                c->delivered(c->backend == LR_CAPTURE_DXGI ? DxgiVP : WgcVP);
                return S_OK;
            }
            c->ctx->CopyResource(c->stage.p, c->nv12.p);
            D3D11_MAPPED_SUBRESOURCE m{};
            CHECK(c->ctx->Map(c->stage.p, 0, D3D11_MAP_READ, 0, &m));
            auto src = static_cast<const uint8_t *>(m.pData);
            // Y then UV, with the same staging row pitch for both planes.
            for (int row = 0; row < height + height / 2; ++row)
                memcpy(nv + size_t(row) * width, src + size_t(row) * m.RowPitch, width);
            c->ctx->Unmap(c->stage.p, 0);
            c->delivered(c->backend == LR_CAPTURE_DXGI ? DxgiVP : WgcVP);
            return S_OK;
        }
        CHECK(c->processorFailure(hr));
    }
    auto &readback = c->bgra ? c->bgraStage : c->stage;
    if (!readback.p) {
        auto stage = videoTexture(c->source.w, c->source.h, DXGI_FORMAT_B8G8R8A8_UNORM);
        stage.Usage = D3D11_USAGE_STAGING;
        stage.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        CHECK(c->dev->CreateTexture2D(&stage, nullptr, readback.put()));
    }
    D3D11_BOX region{0, 0, 0, UINT(c->source.w), UINT(c->source.h), 1};
    c->ctx->CopySubresourceRegion(readback.p, 0, 0, 0, 0, texture, 0, &region);
    D3D11_MAPPED_SUBRESOURCE m{};
    CHECK(c->ctx->Map(readback.p, 0, D3D11_MAP_READ, 0, &m));
    convert(*c, m, nv);
    c->delivered(c->backend == LR_CAPTURE_DXGI ? DxgiCPU : WgcCPU);
    c->ctx->Unmap(readback.p, 0);
    return S_OK;
}
static HRESULT grabDIB(LRCapture *c, uint8_t *nv, const char *reason, bool mouseUpdated = false,
                       const DesktopCursorObservation *observed = nullptr) {
    c->nv12BaselineValid = false;
    const char *stage = "dib-grab";
    HRESULT detail = LR_CAPTURE_LOST;
    HRESULT hr = c->dib.grab(c->size.w, c->size.h, c->cursorExcluded, &stage, &detail);
    if (FAILED(hr)) {
        c->recordLoss(stage, detail);
        return hr;
    }
    D3D11_MAPPED_SUBRESOURCE pixels{};
    pixels.pData = c->dib.pixels;
    pixels.RowPitch = UINT(c->size.w) * 4;
    convert(*c, pixels, nv);
    if (c->lastPath != GdiDIB) {
        DesktopCursorObservation current;
        if (!observed) {
            current.read();
            observed = &current;
        }
        c->stats.dibReason = reason;
        c->stats.pointerVisible = c->duplication.pointerVisible;
        c->stats.mouseUpdated = mouseUpdated;
        c->stats.cursorInfoOK = observed->ok;
        c->stats.cursorFlags = observed->ci.flags;
    }
    c->delivered(GdiDIB);
    return S_OK;
}
static HRESULT grabInitialWinlogonDIB(LRCapture *c, uint8_t *nv, const char *reason,
                                      bool mouseUpdated = false, const DesktopCursorObservation *observed = nullptr) {
    ULONGLONG elapsed = GetTickCount64() - c->duplication.openedTick;
    if (elapsed < 150) return S_FALSE;
    if (!c->initialDIBLoss.stage) {
        HRESULT hr = grabDIB(c, nv, reason, mouseUpdated, observed);
        if (SUCCEEDED(hr)) return hr;
        c->initialDIBLoss = c->loss;
        c->loss = {};
    }
    if (elapsed < 3000) return S_FALSE;
    c->loss = c->initialDIBLoss;
    return LR_CAPTURE_LOST;
}
static HRESULT processDuplicate(LRCapture *c, IDXGIResource *resource,
                                const DXGI_OUTDUPL_FRAME_INFO &info, uint8_t *nv, void **surface) {
    auto &dup = c->duplication;
    HRESULT phr = dup.updatePointer(info, !c->cursorExcluded);
    if (FAILED(phr)) {
        c->recordLoss("dxgi-pointer", phr);
        return phr;
    }
    bool desktopUpdated = info.LastPresentTime.QuadPart != 0;
    // DXGI deltas are relative to the previous desktop on this duplication.
    // Opening/reopening, switching away from a DIB, or changing cursor
    // ownership needs a new baseline, even if the driver reports a small delta.
    bool resetDamage = !dup.hasDesktop || c->lastPath == GdiDIB || c->refreshCursor;
    bool wasExcluded = c->cursorExcluded;
    DesktopCursorObservation cursor;
    bool checkedCursor = desktopUpdated && c->cursorExcluded && !dup.pointerVisible;
    if (checkedCursor) cursor.read();
    auto action = dup.frameAction(desktopUpdated, c->cursorExcluded, cursor, c->deliveredInitial,
                                  GetTickCount64() - dup.openedTick >= 150);
    if (!c->cursorExcluded || info.ProtectedContentMaskedOut) c->nv12BaselineValid = false;
    Ptr<ID3D11Texture2D> texture;
    if (desktopUpdated) {
        CHECK(resource->QueryInterface(__uuidof(ID3D11Texture2D), texture.out()));
        if (action == DupFrameAction::Texture || action == DupFrameAction::Composite) {
            const bool cursorChanged = wasExcluded != c->cursorExcluded ||
                (!c->cursorExcluded && (info.LastMouseUpdateTime.QuadPart || info.PointerShapeBufferSize));
            const bool reset = resetDamage || cursorChanged || info.ProtectedContentMaskedOut ||
                               (c->canRefreshNV12() && !c->nv12BaselineValid);
            HRESULT metadataStatus;
            c->pendingDamage = dup.damage.read(dup.output.p, info.TotalMetadataBufferSize, c->size.w,
                                               c->size.h, reset, &metadataStatus);
            if (duplicationMetadataFatal(metadataStatus)) return metadataStatus;
        }
        dup.hasDesktop = true;
        c->refreshCursor = false;
        if (!c->cursorExcluded)
            CHECK(dup.cacheDesktop(c->dev.p, c->ctx.p, texture.p, c->size.w, c->size.h));
    }
    switch (action) {
    case DupFrameAction::Skip:
        if (!desktopUpdated && c->cursorExcluded) ++c->stats.pointerSkip;
        return S_FALSE;
    case DupFrameAction::InitialDib:
    case DupFrameAction::Dib: {
        c->refreshCursor = false;
        // A later GetCursorInfo result cannot identify a baked pointer in this frame.
        const char *reason = action == DupFrameAction::InitialDib ? "no-desktop-presentation" :
                             c->cursorExcluded ? "separate-cursor-unconfirmed" : "pointer-shape-unavailable";
        bool mouseUpdated = info.LastMouseUpdateTime.QuadPart != 0;
        auto observed = checkedCursor ? &cursor : nullptr;
        if (c->loginDesktop && !c->deliveredInitial) return grabInitialWinlogonDIB(c, nv, reason, mouseUpdated, observed);
        return grabDIB(c, nv, reason, mouseUpdated, observed);
    }
    case DupFrameAction::Composite: {
        ID3D11Texture2D *base = desktopUpdated ? texture.p : dup.desktop.p;
        ID3D11Texture2D *image = base;
        HRESULT whr = dup.withPointer(c->dev.p, c->ctx.p, base, c->size.w, c->size.h, &image);
        if (FAILED(whr)) {
            c->recordLoss("dxgi-composite", whr);
            return whr;
        }
        return convertTexture(c, image, nv, surface);
    }
    case DupFrameAction::Texture: {
        ID3D11Texture2D *image = desktopUpdated ? texture.p : dup.desktop.p;
        return convertTexture(c, image, nv, surface);
    }
    }
    return S_FALSE;
}
static HRESULT recoverDuplicationAccessLost(LRCapture *c, const char *stage, HRESULT hr) {
    c->nv12BaselineValid = false;
    HRESULT devStatus = c->dev.p ? c->dev->GetDeviceRemovedReason() : E_FAIL;
    if (!canRecoverDuplicationAccessLost(hr, unchangedPrimary(*c), c->loginDesktop,
                                         !c->loginDesktop && defaultInputDesktopActive(),
                                         c->loginDesktop && winlogonInputDesktopActive(),
                                         devStatus, c->consecutiveRecoveries)) {
        c->recordLoss(stage, hr);
        return hr;
    }
    c->consecutiveRecoveries++;
    HRESULT rhr = c->duplication.reopenOutput(c->monitor, c->size.w, c->size.h, c->dev.p);
    if (SUCCEEDED(rhr) && unchangedPrimary(*c) &&
        (c->loginDesktop ? winlogonInputDesktopActive() : defaultInputDesktopActive())) {
        c->inPlaceRecoveries++;
        if (c->loginDesktop) {
            c->deliveredInitial = false;
            c->initialDIBLoss = {};
        }
        return S_FALSE;
    }
    c->recordLoss("dxgi-reopen", FAILED(rhr) ? rhr : LR_CAPTURE_LOST);
    return LR_CAPTURE_LOST;
}
static HRESULT grabDuplication(LRCapture *c, uint8_t *nv, int timeout, void **surface) {
    const bool initialWinlogon = c->loginDesktop && !c->deliveredInitial;
    const int budgetMs = initialWinlogon ? 16 : std::max(0, timeout);
    const auto start = std::chrono::steady_clock::now();
    for (int attempt = 0; ; ++attempt) {
        const auto elapsed = attempt == 0 ? std::chrono::milliseconds::zero() :
            std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::steady_clock::now() - start);
        const auto wait = duplicationWait(budgetMs, attempt, elapsed);
        auto skips = c->stats.pointerSkip;
        DXGI_OUTDUPL_FRAME_INFO info{};
        Ptr<IDXGIResource> resource;
        HRESULT hr = c->duplication.output->AcquireNextFrame(wait.timeoutMs, &info, resource.put());
        if (hr == DXGI_ERROR_WAIT_TIMEOUT) {
            ++c->stats.dxgiTimeout;
            // A static desktop still needs an initial picture or a cursor-inclusive
            // refresh after control revocation.
            if (initialWinlogon) {
                hr = grabInitialWinlogonDIB(c, nv, "winlogon-initial-timeout");
            } else if (c->refreshCursor) {
                c->refreshCursor = false;
                hr = grabDIB(c, nv, "cursor-refresh-timeout");
            } else if (!c->deliveredInitial && GetTickCount64() - c->duplication.openedTick >= 150) {
                hr = grabDIB(c, nv, "initial-frame-timeout");
            } else {
                return S_FALSE;
            }
            recordDuplicationFrame(hr, c->deliveredInitial, c->consecutiveRecoveries);
            return hr;
        }
        if (FAILED(hr)) {
            return recoverDuplicationAccessLost(c, "dxgi-acquire", hr);
        }
        c->stats.dxgiAccum += info.AccumulatedFrames;
        hr = processDuplicate(c, resource.p, info, nv, surface);
        resource.reset();
        HRESULT released = c->duplication.output->ReleaseFrame();
        if (FAILED(released)) {
            return recoverDuplicationAccessLost(c, "dxgi-release", released);
        }
        if (hr == DXGI_ERROR_ACCESS_LOST)
            return recoverDuplicationAccessLost(c, "dxgi-process", hr);
        // Timeout and pointer-only skips leave the last desktop untouched.
        // A CPU fallback or BGRA delivery cannot initialize the NV12 surface.
        if (hr == S_OK)
            c->nv12BaselineValid = c->lastPath == DxgiVP && c->canRefreshNV12() &&
                                   !info.ProtectedContentMaskedOut;
        else if (FAILED(hr) || info.LastPresentTime.QuadPart)
            c->nv12BaselineValid = false;
        recordDuplicationFrame(hr, c->deliveredInitial, c->consecutiveRecoveries);
        if (c->stats.pointerSkip == skips) return hr;
        if (!wait.retryAfterSkip) return S_FALSE;
    }
}
// Keep the BGRA cursor patch, initial DIB and same-duplication recovery out of
// the high-precision path. Loss retires this capture and its snapshot together.
static HRESULT grabPrecisionDXGI(LRCapture *c, int timeout) {
    auto &dup = c->duplication;
    if (!c->cursorExcluded || !dup.output.p) return LR_E_FORMAT_LOST;
    DXGI_OUTDUPL_FRAME_INFO info{};
    Ptr<IDXGIResource> resource;
    HRESULT hr = dup.output->AcquireNextFrame(UINT(timeout), &info, resource.put());
    if (hr == DXGI_ERROR_WAIT_TIMEOUT) {
        ++c->stats.dxgiTimeout;
        return S_FALSE;
    }
    if (hr != S_OK) return hr;
    c->stats.dxgiAccum += info.AccumulatedFrames;
    hr = dup.updatePointer(info, false);
    if (hr == S_OK && !info.LastPresentTime.QuadPart) {
        ++c->stats.pointerSkip;
        hr = S_FALSE;
    }
    if (hr == S_OK && !dup.pointerVisible) {
        DesktopCursorObservation cursor;
        cursor.read();
        if (!cursor.hidden()) hr = LR_E_FORMAT_LOST;
    }
    if (hr == S_OK) {
        Ptr<ID3D11Texture2D> texture;
        hr = resource->QueryInterface(__uuidof(ID3D11Texture2D), texture.out());
        if (hr == S_OK) hr = c->color.converter.snapshot(texture.p);
    }
    resource.reset();
    HRESULT released = dup.output->ReleaseFrame();
    return FAILED(released) ? released : hr;
}

static HRESULT grabPrecision(LRCapture *c, uint8_t *nv, int timeout, void **surface) {
    auto &color = c->color;
    if (!defaultInputDesktopActive()) return LR_CAPTURE_LOST;
    HRESULT hr = c->backend == LR_CAPTURE_WGC ? grabWGC(c, nullptr, nullptr) : grabPrecisionDXGI(c, timeout);
    // A white revision may re-render the last authorized raw snapshot, never
    // the previous converted NV12. Do not reuse a failed candidate.
    if (hr != S_OK && !(hr == S_FALSE && color.rawValid && color.whiteChanged)) return hr;
    color.rawValid = false;
    if (!defaultInputDesktopActive() || c->itemClosed()) return LR_CAPTURE_LOST;
    if (!unchangedPrimary(*c)) return LR_E_TARGET_CHANGED;
    CHECK(color.refresh(c->monitor));
    CHECK(color.converter.dispatch(color.target.info.sdr_white_nits));
    if (surface) *surface = color.converter.texture();
    else CHECK(color.converter.readback(nv, frameBytes(c->width, c->height)));
    if (!defaultInputDesktopActive() || c->itemClosed()) return LR_CAPTURE_LOST;
    color.rawValid = true;
    color.whiteChanged = false;
    c->delivered(c->backend == LR_CAPTURE_DXGI ? DxgiVP : WgcVP);
    return S_OK;
}

static HRESULT grabDirectOnCurrentThread(LRCapture *c, uint8_t *nv, int timeout, void **surface) {
    if (c->loginDesktop && !winlogonInputDesktopActive()) {
        c->recordLoss("winlogon-before", LR_CAPTURE_LOST);
        return LR_CAPTURE_LOST;
    }
    if (!unchangedPrimary(*c)) {
        c->color.rawValid = false;
        c->recordLoss("primary-changed-before", LR_CAPTURE_LOST);
        return c->color.precise() ? LR_E_TARGET_CHANGED : LR_CAPTURE_LOST;
    }
    CHECK(c->color.refresh(c->monitor));
    if (c->color.precise()) {
        HRESULT result = grabPrecision(c, nv, timeout, surface);
        if (FAILED(result)) {
            c->color.rawValid = false;
            c->recordLoss("color-grab", result);
        }
        return directResult(result);
    }
    HRESULT hr;
    switch (c->backend) {
    case LR_CAPTURE_GDI: hr = grabDIB(c, nv, FAILED(c->dxgiFallbackHR) ? "dxgi-open-failed" : "gdi-backend"); break;
    case LR_CAPTURE_DXGI: hr = grabDuplication(c, nv, timeout, surface); break;
    default: hr = grabWGC(c, nv, surface); break;
    }
    if (hr == S_OK && c->loginDesktop && !winlogonInputDesktopActive()) {
        c->recordLoss("winlogon-after", LR_CAPTURE_LOST);
        return LR_CAPTURE_LOST;
    }
    if (hr == S_OK && !unchangedPrimary(*c)) {
        c->recordLoss("primary-changed-after", LR_CAPTURE_LOST);
        return LR_CAPTURE_LOST;
    }
    HRESULT mapped = directResult(hr);
    if (mapped == LR_CAPTURE_LOST) c->recordLoss("direct-grab", hr);
    return mapped;
}

// S_OK denotes frame delivery. The pacer compares against the last encoded pixels.
extern "C" int32_t lr_grab(LRCapture *c, uint8_t *nv, size_t length, int width, int height) {
    return lr_grab_surface(c, 0, nullptr, nv, length, width, height, nullptr);
}
extern "C" void *lr_capture_d3d_device(LRCapture *c) { return c ? c->dev.p : nullptr; }

extern "C" int32_t lr_grab_surface(LRCapture *c, int timeout, void **out, uint8_t *nv, size_t length,
                                   int width, int height, int *used_gpu) {
    return lr_grab_surface_ex(c, LR_CHROMA_420, timeout, out, nv, length, width, height, used_gpu);
}
static HRESULT grabSurface(LRCapture *c, int timeout, void **out, uint8_t *nv, int *used_gpu);

extern "C" int32_t lr_grab_color_surface(LRCapture *c, int timeout, void **out, uint64_t generation) {
    if (!out) return E_POINTER;
    *out = nullptr;
    if (!c) return E_POINTER;
    if (!generation || generation != c->color.generation) return LR_E_GENERATION_STALE;
    if (!c->color.hdr || !c->color.precise() || !c->color.converter.texture()) return LR_E_COLOR_INVALID;
    return grabSurface(c, timeout, out, nullptr, nullptr);
}

extern "C" int32_t lr_grab_surface_ex(LRCapture *c, int chroma, int timeout, void **out, uint8_t *nv,
                                      size_t length, int width, int height, int *used_gpu) {
    if (out) *out = nullptr;
    if (used_gpu) *used_gpu = 0;
    if (chroma != LR_CHROMA_420 && chroma != LR_CHROMA_444) return E_INVALIDARG;
    const bool bgra = chroma == LR_CHROMA_444;
    const size_t nvBytes = frameBytes(width, height);
    if (!nv || !nvBytes || length != (bgra ? size_t(width) * height * 4 : nvBytes)) return E_INVALIDARG;
    if (!c) return E_POINTER;
    if (width != c->width || height != c->height) return E_INVALIDARG;
    if (c->color.hdr || (c->color.precise() && bgra)) return LR_E_COLOR_INVALID;
    if (bgra) c->nv12BaselineValid = false;
    c->bgra = bgra;
    return grabSurface(c, timeout, out, nv, used_gpu);
}

static HRESULT grabSurface(LRCapture *c, int timeout, void **out, uint8_t *nv, int *used_gpu) {
    struct GrabTimer {
        LRCaptureStats &stats;
        std::chrono::steady_clock::time_point start = std::chrono::steady_clock::now();
        ~GrabTimer() {
            ++stats.grabs;
            stats.grabNs += std::chrono::duration_cast<std::chrono::nanoseconds>(
                std::chrono::steady_clock::now() - start).count();
        }
    } timer{c->stats};
    c->loss = {};
    // WGC, DIB, and cached pointer-only deliveries have no DXGI delta.
    c->pendingDamage = fullDamage(c->size.w, c->size.h);
    void *texture = nullptr;
    void **surface = out ? &texture : nullptr;
    timeout = std::max(0, timeout);
    HRESULT hr;
    if (!c->directPrimary) {
        hr = wgcResult(c, grabWGC(c, nv, surface));
    } else if (c->loginWorker) {
        c->loginWorker->argNV = nv;
        c->loginWorker->argTimeout = timeout;
        c->loginWorker->argSurface = surface;
        hr = c->loginWorker->call(WinlogonWorker::Op::Grab);
        c->loginWorker->argNV = nullptr;
        c->loginWorker->argSurface = nullptr;
    } else {
        hr = grabDirectOnCurrentThread(c, nv, timeout, surface);
    }
    // Publish only after ReleaseFrame and the desktop/geometry checks.
    if (hr == S_OK) c->latestDamage = c->pendingDamage;
    if (FAILED(hr)) c->nv12BaselineValid = false;
    if (hr == S_OK && out) {
        *out = texture;
        if (used_gpu) *used_gpu = texture != nullptr;
    }
    return hr;
}
extern "C" LRFrameDamage lr_capture_damage(const LRCapture *c) {
    return c ? c->latestDamage : LRFrameDamage{};
}
extern "C" void lr_capture_take_stats(LRCapture *c, LRCaptureStats *out) {
    *out = c->stats;
    out->cursorInVideo = !c->cursorExcluded;
    c->stats = {};
}
extern "C" void lr_capture_last_loss(LRCapture *c, char *buf, int capacity) {
    (c ? c->loss : CaptureLoss{}).format(buf, capacity);
}
extern "C" int lr_capture_take_recoveries(LRCapture *c) {
    if (!c) return 0;
    int n = c->inPlaceRecoveries;
    c->inPlaceRecoveries = 0;
    return n;
}
extern "C" void lr_free_capture(LRCapture *c) { delete c; }
extern "C" void lr_retry_desktop_restore(void) { CaptureThreadDesktop::retry(); }

#ifdef LANDREMOTE_OWN_WINDOW_TEST
#include "hdr_test_pattern.hpp"

// Exercise the production configuration and output transition rules without
// opening a monitor, a capture session, or a GPU device.
extern "C" int32_t lr_test_hdr_transitions() {
    LRCapture capture;
    auto &color = capture.color;
    LROutputColor active{};
    active.info.size = sizeof(active.info);
    active.info.version = 1;
    active.info.flags = LR_COLOR_ENCODING_VERIFIED | LR_COLOR_HDR_ACTIVE | LR_COLOR_TARGET_UNAMBIGUOUS;
    active.info.encoding = LR_ENCODING_PQ2020;
    active.info.sdr_white_nits = 80;
    active.adapterLuid = 7;
    active.colorSpace = DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020;
    color.target = active;
    LRVideoSpecV1 spec{sizeof(spec), 1, LR_VIDEO_CODEC_HEVC, LR_CHROMA_420, 10, LR_PIX_P010,
                       LR_ENCODING_PQ2020, 1920, 1080, 60, 51, 0};
    auto configure = [&]() { return lr_capture_configure_color(&capture, &spec, LR_CONVERT_HDR10, 17); };
    if (configure() != DXGI_ERROR_UNSUPPORTED) return E_FAIL; // picker
    capture.directPrimary = true;
    capture.loginDesktop = true;
    if (configure() != DXGI_ERROR_UNSUPPORTED) return E_FAIL;
    capture.loginDesktop = false;
    color.target.info.flags &= ~LR_COLOR_TARGET_UNAMBIGUOUS;
    if (configure() != LR_E_COLOR_INVALID) return E_FAIL;
    color.target = active;
    spec.chroma = LR_CHROMA_444;
    if (configure() != E_INVALIDARG) return E_FAIL;
    spec.chroma = LR_CHROMA_420;
    spec.codec = LR_VIDEO_CODEC_H264;
    if (configure() != E_INVALIDARG) return E_FAIL;
    spec.codec = LR_VIDEO_CODEC_HEVC;
    if (configure() != S_OK || !color.hdr || color.generation != 17 || configure() != E_UNEXPECTED)
        return E_FAIL;
    void *out = &capture;
    if (lr_grab_color_surface(&capture, 0, &out, 16) != LR_E_GENERATION_STALE || out) return E_FAIL;
    color.rawValid = true;
    auto changed = active;
    changed.info.sdr_white_nits = 203;
    if (color.update(S_OK, changed) != S_OK || color.whiteChanged) return E_FAIL;
    changed.info.flags &= ~LR_COLOR_HDR_ACTIVE;
    if (color.update(S_OK, changed) != LR_E_TARGET_CHANGED || color.rawValid ||
        color.update(S_OK, active) != LR_E_TARGET_CHANGED) return E_FAIL;

    LRCapture mapped;
    mapped.directPrimary = true;
    mapped.color.target = active;
    spec.bit_depth = 8;
    spec.pixel_format = LR_PIX_NV12;
    spec.color_encoding = LR_ENCODING_SDR709;
    if (lr_capture_configure_color(&mapped, &spec, LR_CONVERT_TONEMAP, 18) != S_OK ||
        mapped.color.hdr || !mapped.color.precise()) return E_FAIL;
    mapped.color.rawValid = true;
    changed = active;
    changed.info.sdr_white_nits = 160;
    if (mapped.color.update(S_OK, changed) != S_OK || !mapped.color.whiteChanged || !mapped.color.rawValid)
        return E_FAIL;
    changed.targetId++;
    if (mapped.color.update(S_OK, changed) != LR_E_TARGET_CHANGED || mapped.color.rawValid) return E_FAIL;
    return S_OK;
}

extern "C" int32_t lr_test_hdr_conversion() {
    Ptr<ID3D11Device> device;
    Ptr<ID3D11DeviceContext> context;
    if (FAILED(captureDevice(nullptr, device, context))) return DXGI_ERROR_UNSUPPORTED;
    for (bool pq : {false, true})
        for (bool hdr : {false, true})
            CHECK(lrcolor::test::checkPlanes(device.p, pq, hdr));
    CHECK(lrcolor::test::checkFit(device.p));
    return lrcolor::test::checkPQScale(device.p);
}

// A synthetic Item lets the selected-target lifetime tests run even on hosts
// without a WGC service. No monitor, HWND, frame pool or picker is opened.
struct SyntheticItem final : Item {
    ULONG refs = 1;
    Size size{2000, 1001};
    HRESULT sizeStatus = S_OK;
    int subscriptions = 0;
    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override { return --refs; }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID, void **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetIids(ULONG *, IID **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetRuntimeClassName(HSTRING *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetTrustLevel(TrustLevel *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE Name(HSTRING *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetSize(Size *out) override { *out = size; return sizeStatus; }
    HRESULT STDMETHODCALLTYPE Closed(IUnknown *, int64_t *token) override { *token = ++subscriptions; return S_OK; }
    HRESULT STDMETHODCALLTYPE RemoveClosed(int64_t) override { return S_OK; }
};
extern "C" int lr_test_winlogon_worker(int exitDuringCommand) {
    LRCapture capture;
    WinlogonWorker worker;
    worker.fault = exitDuringCommand ? WinlogonWorker::Fault::Command : WinlogonWorker::Fault::Startup;
    HRESULT started = worker.start(&capture);
    if (exitDuringCommand) {
        if (started != S_OK || !worker.running || !worker.thread) return 1;
        if (worker.call(WinlogonWorker::Op::Open) != LR_CAPTURE_LOST ||
            worker.running || worker.thread || !capture.loss.stage ||
            strcmp(capture.loss.stage, "winlogon-worker-exited")) return 2;
    } else if (started != LR_CAPTURE_LOST || worker.running || worker.thread ||
               worker.reqEvent || worker.doneEvent || !capture.loss.stage ||
               strcmp(capture.loss.stage, "winlogon-open-desktop") || capture.loss.hr != E_ACCESSDENIED) {
        return 3;
    }
    return 0;
}

extern "C" int lr_test_selected_lifetime() {
    SyntheticItem item;
    LRCapture cap;
    cap.item.p = &item;
    if (cap.observeClosure() != S_OK || cap.observeClosure() != S_OK || item.subscriptions != 1) return 1;
    int w = 0, h = 0;
    if (lr_capture_item_size(&cap, &w, &h) != S_OK || w != 2000 || h != 1001) return 2;
    auto closed = cap.notify.p;
    lr_suspend_selected(&cap);
    if (cap.item.p != &item || cap.notify.p != closed || !cap.subscribed || lr_selection_closed(&cap)) return 3;
    constexpr HRESULT roClosed = HRESULT(0x80000013u);
    if (wgcResult(&cap, roClosed) != LR_CAPTURE_LOST ||
        wgcResult(&cap, HRESULT_FROM_WIN32(ERROR_INVALID_STATE)) != LR_CAPTURE_LOST ||
        wgcResult(&cap, DXGI_ERROR_DEVICE_REMOVED) != LR_CAPTURE_LOST) return 4;
    item.size.h--; // identical fitted height, different original selection geometry
    if (lr_capture_item_size(&cap, &w, &h) != HRESULT_FROM_WIN32(ERROR_INVALID_STATE)) return 5;
    item.size.h++;
    item.sizeStatus = roClosed;
    if (wgcResult(&cap, roClosed) != HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE)) return 6;
    item.sizeStatus = S_OK;
    if (lr_capture_item_size(&cap, &w, &h) != S_OK) return 7;
    closed->Invoke(nullptr, nullptr);
    if (!lr_selection_closed(&cap) || wgcResult(&cap, S_FALSE) != HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE) ||
        lr_capture_item_size(&cap, &w, &h) != HRESULT_FROM_WIN32(ERROR_INVALID_WINDOW_HANDLE)) return 8;
    return 0;
}
// Exercise the real picker activation and HWND association without showing a
// window, calling PickSingleItemAsync, obtaining a target, or capturing frames.
extern "C" int32_t lr_test_bind_picker_only(LRWindow *w) {
    HWND hwnd = lr_hwnd(w);
    if (!IsWindow(hwnd) || IsWindowVisible(hwnd)) return E_INVALIDARG;
    LRCapture c;
    return c.bindPicker(hwnd);
}
// Opt-in test build only. This can target only the window object created by
// our own renderer in this process; it takes no user-supplied HWND or monitor.
extern "C" int32_t lr_test_own_window(LRWindow *window, LRCapture **out) {
    HWND hwnd = lr_hwnd(window);
    DWORD owner = 0;
    GetWindowThreadProcessId(hwnd, &owner);
    if (!IsWindow(hwnd) || owner != GetCurrentProcessId()) return E_ACCESSDENIED;
    Ptr<ItemInterop> factory;
    CHECK(itemFactory(factory));
    auto c = new (std::nothrow) LRCapture;
    if (!c) return E_OUTOFMEMORY;
    // Return an item only. The test exercises the same explicit capture start as stream.
    HRESULT hr = factory->CreateForWindow(hwnd, itemIID, c->item.out());
    if (FAILED(hr))
        delete c;
    else
        *out = c;
    return hr;
}
extern "C" int32_t lr_test_cursor_enabled(LRCapture *c,int *enabled) {
    Ptr<Session2> options;
    CHECK(c->session->QueryInterface(session2IID,options.out()));
    unsigned char value=0;
    CHECK(options->get_IsCursorCaptureEnabled(&value));
    *enabled=value;
    return S_OK;
}
extern "C" int32_t lr_test_primary_interop_null(void) {
    DEVMODEW dm{};
    HMONITOR bogus = reinterpret_cast<HMONITOR>(uintptr_t(1));
    if (primaryMode(nullptr, dm) || primaryMode(bogus, dm))
        return E_UNEXPECTED;
    Ptr<ItemInterop> factory;
    CHECK(itemFactory(factory));
    Ptr<Item> item;
    // Windows 11 may treat HMONITOR(0) as an aggregate desktop; pass a bogus
    // non-null handle so the CreateForMonitor vtable slot is verified to fail
    // closed without ever constructing a real desktop capture item.
    HRESULT hr = factory->CreateForMonitor(bogus, itemIID, item.out());
    return FAILED(hr) && !item.p ? S_OK : E_UNEXPECTED;
}
extern "C" void lr_test_close_own_window(LRWindow *w){PostMessageW(lr_hwnd(w),WM_CLOSE,0,0);}
#endif
