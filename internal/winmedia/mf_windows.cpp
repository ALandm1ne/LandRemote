//go:build windows && cgo

#include "common.hpp"
#include "decode_surface.h"
#include "gpu_encoder.hpp"
#include <dxgi1_2.h>
#include <d3d10.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mferror.h>
#include <mftransform.h>
// Older Qt MinGW headers already define ICodecAPI in strmif.h; including
// icodecapi.h again redefines CodecAPIEventData. Zig's headers need the include.
#ifdef __ICodecAPI_INTERFACE_DEFINED__
#define LR_CODEC_API_IID IID_ICodecAPI
#else
#include <icodecapi.h>
#define LR_CODEC_API_IID __uuidof(ICodecAPI)
#endif
#include <codecapi.h>
#include <roapi.h>
#include <stdio.h>
#include <algorithm>
#include <atomic>
#include <chrono>
#include <memory>

namespace decode = landremote::decoder;
using decode::PumpResult;
using decode::PumpStatus;
using decode::SoftPicture;
using decode::SoftOutputStorage;

// IMFTrackedSample from evr.h. Including evr.h pulls in strmif.h and
// conflicts with Zig's ICodecAPI headers. MFCreateTrackedSample returns
// this interface directly, so this path does not need a new IID library.
struct LRTrackedSample : IUnknown {
    virtual HRESULT STDMETHODCALLTYPE SetAllocator(IMFAsyncCallback *, IUnknown *) = 0;
};

// Resolve optional Media Foundation only when P1 starts. A Windows N machine
// can still launch the program and run P0; never install a feature on its behalf.
struct MFPlatform {
    HMODULE dll = LoadLibraryExW(L"mfplat.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
    template <class T> T get(const char *n) {
        return dll ? reinterpret_cast<T>(GetProcAddress(dll, n)) : nullptr;
    }
    decltype(&::MFStartup) startup = get<decltype(startup)>("MFStartup");
    decltype(&::MFShutdown) shutdown = get<decltype(shutdown)>("MFShutdown");
    decltype(&::MFCreateMediaType) mediaType = get<decltype(mediaType)>("MFCreateMediaType");
    decltype(&::MFCreateSample) sample = get<decltype(sample)>("MFCreateSample");
    decltype(&::MFCreateMemoryBuffer) buffer = get<decltype(buffer)>("MFCreateMemoryBuffer");
    decltype(&::MFCreateAlignedMemoryBuffer) aligned =
        get<decltype(aligned)>("MFCreateAlignedMemoryBuffer");
    decltype(&::MFTEnumEx) enumerate = get<decltype(enumerate)>("MFTEnumEx");
    using CreateManager = HRESULT (WINAPI *)(UINT *, IMFDXGIDeviceManager **);
    CreateManager deviceManager = get<CreateManager>("MFCreateDXGIDeviceManager");
    using CreateTracked = HRESULT (WINAPI *)(LRTrackedSample **);
    CreateTracked tracked = get<CreateTracked>("MFCreateTrackedSample");
    decltype(&::MFCreateDXGISurfaceBuffer) surface = get<decltype(surface)>("MFCreateDXGISurfaceBuffer");
    decltype(&::MFAllocateSerialWorkQueue) serialQueue = get<decltype(serialQueue)>("MFAllocateSerialWorkQueue");
    decltype(&::MFUnlockWorkQueue) unlockQueue = get<decltype(unlockQueue)>("MFUnlockWorkQueue");
    decltype(&::MFCreateAsyncResult) result = get<decltype(result)>("MFCreateAsyncResult");
    decltype(&::MFPutWaitingWorkItem) waitItem = get<decltype(waitItem)>("MFPutWaitingWorkItem");
    bool ready() const {
        return startup && shutdown && mediaType && sample && buffer && aligned && enumerate;
    }
};
static MFPlatform &mf() {
    static MFPlatform platform;
    return platform;
}
static HRESULT ensureMFStarted() {
    static SRWLOCK lock = SRWLOCK_INIT;
    static bool initialized = false;
    AcquireSRWLockExclusive(&lock);
    HRESULT hr = S_OK;
    if (!initialized) {
        hr = mf().startup(MF_VERSION, MFSTARTUP_FULL);
        if (SUCCEEDED(hr))
            initialized = true;
    }
    ReleaseSRWLockExclusive(&lock);
    return hr;
}
extern "C" int32_t lr_start() {
    static const bool dpiRequested = [] {
        using SetDpiContext = BOOL (WINAPI *)(HANDLE);
        auto setContext = reinterpret_cast<SetDpiContext>(
            GetProcAddress(GetModuleHandleW(L"user32.dll"), "SetProcessDpiAwarenessContext"));
        return (setContext && setContext(reinterpret_cast<HANDLE>(INT_PTR(-4)))) ||
               SetProcessDPIAware();
    }();
    (void)dpiRequested; // Not proof of awareness: lr_check_mark verifies the actual HWND.
    if (!mf().ready())
        return HRESULT_FROM_WIN32(ERROR_MOD_NOT_FOUND);
    CHECK(RoInitialize(RO_INIT_SINGLETHREADED));
    // MFStartup/MFShutdown are process-wide; repeatedly cycling MFShutdown to 0
    // races with async hardware MFT / DXVA work-queue teardown on background threads.
    HRESULT hr = ensureMFStarted();
    if (FAILED(hr))
        RoUninitialize();
    return hr;
}
extern "C" void lr_stop() {
    RoUninitialize();
}

// The pinned MinGW headers omit IMFRealTimeClientEx. This is the mfidl.h
// interface (its IID is a Windows API constant, not a device identifier).
struct LRRealTimeClientEx : IUnknown {
    virtual HRESULT STDMETHODCALLTYPE RegisterThreadsEx(DWORD *, LPCWSTR, LONG) = 0;
    virtual HRESULT STDMETHODCALLTYPE UnregisterThreads() = 0;
    virtual HRESULT STDMETHODCALLTYPE SetWorkQueueEx(DWORD, LONG) = 0;
};
static constexpr GUID realtimeClientEx = {0x03910848, 0xab16, 0x4611, {0xb1,0x00,0x17,0xb8,0x8a,0xe2,0xf2,0x48}};

// Register the fence BEFORE streaming: teardown need not allocate or post to
// a shutting-down transform. The callback touches only its own event handles.
struct QueueFence final : IMFAsyncCallback {
    LONG refs = 1;
    const DWORD queue;
    HANDLE trigger = CreateEventW(nullptr, FALSE, FALSE, nullptr);
    HANDLE passed = CreateEventW(nullptr, FALSE, FALSE, nullptr);
    bool armed = false;
    explicit QueueFence(DWORD q) : queue(q) {}
    ~QueueFence() { if (trigger) CloseHandle(trigger); if (passed) CloseHandle(passed); }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid, void **out) override {
        if (!out) return E_POINTER;
        *out = nullptr;
        if (iid != IID_IUnknown && iid != __uuidof(IMFAsyncCallback)) return E_NOINTERFACE;
        *out = static_cast<IMFAsyncCallback *>(this);
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&refs); }
    ULONG STDMETHODCALLTYPE Release() override {
        auto n = InterlockedDecrement(&refs);
        if (!n) delete this;
        return n;
    }
    HRESULT STDMETHODCALLTYPE GetParameters(DWORD *flags, DWORD *id) override {
        *flags = 0; *id = queue;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Invoke(IMFAsyncResult *) override { SetEvent(passed); return S_OK; }
    HRESULT arm() {
        if (!trigger || !passed) return E_OUTOFMEMORY;
        Ptr<IMFAsyncResult> r;
        CHECK(mf().result(nullptr, this, nullptr, r.put()));
        CHECK(mf().waitItem(trigger, 0, r.p, nullptr));
        armed = true;
        return S_OK;
    }
    bool join(DWORD timeout) {
        return !armed || (SetEvent(trigger) && WaitForSingleObject(passed, timeout) == WAIT_OBJECT_0);
    }
};

// Only referenced by the codec and any picture which still owns this buffer.
// The shared ownership count is checked on the codec's single producer thread.
struct decode::AyuvSlot {
    decode::PixelReservation reservation;
    Ptr<IMFMediaBuffer> buffer;
    DWORD bytes = 0, alignment = 0;
    bool invalidated = false;
};

// One producer owns the pool. A lease holds the second reference until the
// last presenter blit / retained redraw releases it, even across codec teardown.
struct LRUploadSlot {
    decode::PixelReservation reservation;
    Ptr<ID3D11Texture2D> texture;
    std::atomic<unsigned> refs{1};
    void Release() {
        if (refs.fetch_sub(1, std::memory_order_acq_rel) == 1) delete this;
    }
};

static GUID codedType(int codec) {
    if (codec == LR_VIDEO_CODEC_AV1) return MFVideoFormat_AV1;
    if (codec == LR_VIDEO_CODEC_HEVC) return MFVideoFormat_HEVC;
    return MFVideoFormat_H264;
}

// A wedged asynchronous queue may still hold borrowed transform references.
// Never destroy those owners or keep opening replacements on that queue.
static std::atomic<unsigned> stalledQueues{0};
struct LRCodec {
    int level = 52;
    int codec = LR_VIDEO_CODEC_H264;
    bool ayuv = false;
    bool p010 = false, outputP010 = false;
    uint64_t outputGeneration = 0;
    DXGI_FORMAT surfaceFormat() const {
        return p010 ? DXGI_FORMAT_P010 : ayuv ? DXGI_FORMAT_AYUV : DXGI_FORMAT_NV12;
    }
    GUID rawType() const {
        return p010 ? MFVideoFormat_P010 : ayuv ? MFVideoFormat_AYUV : MFVideoFormat_NV12;
    }
    Ptr<ID3D11Device> device;
    Ptr<ID3D11DeviceContext> context;
    Ptr<IMFDXGIDeviceManager> manager;
    Ptr<ID3D11Texture2D> staging;
    landremote::decoder::AyuvUploader uploader;
    DWORD callbackQueue = 0;
    Ptr<QueueFence> fence;
    Ptr<IMFActivate> activation;
    Ptr<IMFTransform> m;
    Ptr<IMFMediaEventGenerator> events;
    Ptr<ICodecAPI> api;
    Ptr<IMFSample> decoded;
    std::shared_ptr<decode::PixelBudget> budget;
    std::shared_ptr<decode::AyuvSlot> ayuvPool[2];
    uint32_t maxWidth = 3840, maxHeight = 2160, maxAU = 4u << 20;
    enum class Consumer { None, Ordinary, Private } consumer = Consumer::None;
    unsigned formatChanges = 0;
    bool inputAccepted = false;
    struct {
        HRESULT latencyAttribute = E_NOTIMPL, latencyOption = E_NOTIMPL, siting = E_NOTIMPL;
        HRESULT supported = E_NOTIMPL, modifiable = E_NOTIMPL, set = E_NOTIMPL, get = E_NOTIMPL;
        LONG actualWorkers = 0;
    } tuningResult;
    std::unique_ptr<BYTE[]> scratch;
    DWORD scratchSize = 0;
    DWORD in = 0, out = 0;
    int needs = 0, has = 0;
    int width = 0, height = 0, fps = LR_FPS;
    int codedW = 0, codedH = 0, pitch = 0, apX = 0, apY = 0;
    UINT32 bitrate = 0, bitrateLimit = 0;
    bool enc = false, started = false, dxva = false, surfaceMode = false;
    bool hardware = false, outputAYUV = false;
    bool software444() const { return surfaceMode && codec == LR_VIDEO_CODEC_HEVC && ayuv && !dxva; }
    bool mixedInterlace = false;
    bool supportsExplicitColor = false;
    LRColorMatrix matrix = LR_COLOR_MATRIX_UNKNOWN;
    LRColorRange range = LR_COLOR_RANGE_UNKNOWN;
    LRDecodeTransfers transfers{};
    unsigned queueClass() const { return 1u << (2 * codec + int(enc)); }
    bool shutdown(DWORD timeout = 2000) {
        decoded.reset();
        if (started && m.p) {
            m->ProcessMessage(MFT_MESSAGE_COMMAND_FLUSH, 0);
            m->ProcessMessage(MFT_MESSAGE_NOTIFY_END_STREAMING, 0);
        }
        if (dxva && m.p)
            m->ProcessMessage(MFT_MESSAGE_SET_D3D_MANAGER, 0);
        if (activation.p)
            activation->ShutdownObject();
        // ShutdownObject invalidates the callback's owner, but cannot recall
        // an Invoke that already borrowed it. Keep the final COM references
        // (including the owner's critical section) alive past that queue turn.
        if (fence.p && !fence->join(timeout)) {
            stalledQueues.fetch_or(queueClass());
            return false;
        }
        api.reset();
        events.reset();
        m.reset();
        activation.reset();
        staging.reset();
        manager.reset();
        context.reset();
        device.reset();
        if (callbackQueue) mf().unlockQueue(callbackQueue);
        return true;
    }
    HRESULT bindCallbackQueue() {
        Ptr<LRRealTimeClientEx> rt;
        HRESULT hr = m->QueryInterface(realtimeClientEx, rt.out());
        if (hr == E_NOINTERFACE) return S_OK; // transform owns its shutdown synchronization
        CHECK(hr);
        if (!mf().serialQueue || !mf().unlockQueue || !mf().result || !mf().waitItem) return E_NOTIMPL;
        CHECK(mf().serialQueue(MFASYNC_CALLBACK_QUEUE_MULTITHREADED, &callbackQueue));
        fence.p = new (std::nothrow) QueueFence(callbackQueue);
        if (!fence.p) return E_OUTOFMEMORY;
        CHECK(fence->arm());
        return rt->SetWorkQueueEx(callbackQueue, 0);
    }
    HRESULT poll() {
        if (!events.p)
            return S_OK;
        for (int i = 0; i < 64; ++i) {
            Ptr<IMFMediaEvent> ev;
            HRESULT hr = events->GetEvent(MF_EVENT_FLAG_NO_WAIT, ev.put());
            if (hr == MF_E_NO_EVENTS_AVAILABLE)
                return S_OK;
            CHECK(hr);
            HRESULT status;
            CHECK(ev->GetStatus(&status));
            CHECK(status);
            MediaEventType type;
            CHECK(ev->GetType(&type));
            if (type == METransformNeedInput) {
                if (needs == INT_MAX) return E_UNEXPECTED;
                ++needs;
            }
            if (type == METransformHaveOutput) {
                if (has == INT_MAX) return E_UNEXPECTED;
                ++has;
            }
            if (type == MEError)
                return E_FAIL;
        }
        return S_OK; // Bound a single poll even if new events arrive continuously.
    }
    HRESULT option(const GUID &key, ULONG val, bool boolean = false) {
        if (!api.p) return E_NOINTERFACE;
        VARIANT v{};
        v.vt = boolean ? VT_BOOL : VT_UI4;
        if (boolean)
            v.boolVal = val ? VARIANT_TRUE : VARIANT_FALSE;
        else
            v.ulVal = val;
        return api->SetValue(&key, &v); // Optional on vendor MFTs.
    }
    void requestWorkers(LONG count) {
        if (!api.p || !count) return;
        const auto &key = CODECAPI_AVDecNumWorkerThreads;
        tuningResult.supported = api->IsSupported(&key);
        tuningResult.modifiable = api->IsModifiable(&key);
        VARIANT value{};
        value.vt = VT_I4;
        value.lVal = count;
        tuningResult.set = api->SetValue(&key, &value);
        VARIANT active{};
        tuningResult.get = api->GetValue(&key, &active);
        if (SUCCEEDED(tuningResult.get) && active.vt == VT_I4)
            tuningResult.actualWorkers = active.lVal;
        VariantClear(&active);
    }
    void useDevice(ID3D11Device *shared) {
        shared->AddRef();
        device.p = shared;
        device->GetImmediateContext(context.put());
    }
    HRESULT protectContext(bool shared) {
        Ptr<ID3D10Multithread> mt;
        CHECK(device->QueryInterface(__uuidof(ID3D10Multithread), mt.out()));
        mt->SetMultithreadProtected(TRUE);
        return shared && !mt->GetMultithreadProtected() ? E_FAIL : S_OK;
    }
    HRESULT enableDXVA(ID3D11Device *shared) {
        if (!mf().deviceManager) return E_NOTIMPL;
        if (shared) {
            useDevice(shared);
        } else {
            auto createDevice = reinterpret_cast<decltype(&D3D11CreateDevice)>(
                GetProcAddress(GetModuleHandleW(L"d3d11.dll"), "D3D11CreateDevice"));
            if (!createDevice) return E_NOTIMPL;
            HRESULT hr = createDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                      nullptr, 0, D3D11_SDK_VERSION, device.put(), nullptr, context.put());
            if (hr == DXGI_ERROR_UNSUPPORTED) return MF_E_TOPO_CODEC_NOT_FOUND;
            CHECK(hr);
        }
        Ptr<ID3D11VideoDevice> video;
        HRESULT hr = device->QueryInterface(__uuidof(ID3D11VideoDevice), video.out());
        if (hr == E_NOINTERFACE) return MF_E_TOPO_CODEC_NOT_FOUND;
        CHECK(hr);
        // HEVC Main, HEVC Main 4:4:4 and DXVA_ModeAV1_VLD_Profile0. The
        // Qt MinGW UUID library does not export all DXVA profile GUIDs.
        constexpr GUID main420{0x5b11d51b,0x2f4c,0x4452,{0xbc,0xc3,0x09,0xf2,0xa1,0x16,0x0c,0xc0}};
        constexpr GUID main10{0x107af0e0,0xef1a,0x4d19,{0xab,0xa8,0x67,0xa1,0x63,0x07,0x3d,0x13}};
        constexpr GUID main444{0x4008018f,0xf537,0x4b36,{0x98,0xcf,0x61,0xaf,0x8a,0x2c,0x1a,0x33}};
        constexpr GUID av1Main{0xb8be4ccb,0xcf53,0x46ba,{0x8d,0x59,0xd6,0xb8,0xa6,0xda,0x5d,0x2a}};
        bool matched = false;
        for (UINT i = 0; i < video->GetVideoDecoderProfileCount(); ++i) {
            GUID profile{};
            CHECK(video->GetVideoDecoderProfile(i, &profile));
            if ((codec == LR_VIDEO_CODEC_AV1 && profile == av1Main) ||
                (codec == LR_VIDEO_CODEC_HEVC && profile == (p010 ? main10 : ayuv ? main444 : main420)) ||
                (codec == LR_VIDEO_CODEC_H264 && (profile == D3D11_DECODER_PROFILE_H264_VLD_NOFGT ||
                                                 profile == D3D11_DECODER_PROFILE_H264_VLD_FGT))) {
                BOOL supported = FALSE;
                CHECK(video->CheckVideoDecoderFormat(&profile, surfaceFormat(), &supported));
                if (supported) {
                    matched = true;
                    break;
                }
            }
        }
        if (!matched) return MF_E_TOPO_CODEC_NOT_FOUND;
        CHECK(protectContext(shared != nullptr));
        UINT resetToken;
        CHECK(mf().deviceManager(&resetToken, manager.put()));
        CHECK(manager->ResetDevice(device.p, resetToken));
        CHECK(m->ProcessMessage(MFT_MESSAGE_SET_D3D_MANAGER, reinterpret_cast<ULONG_PTR>(manager.p)));
        if (codec == LR_VIDEO_CODEC_H264) option(CODECAPI_AVDecVideoAcceleration_H264, 1, true);
        dxva = true;
        return S_OK;
    }
    HRESULT readDecodedLayout(IMFMediaType *mt, bool isAYUV, bool isP010 = false) {
        GUID actual{};
        CHECK(mt->GetGUID(MF_MT_SUBTYPE, &actual));
        if (actual != (isP010 ? MFVideoFormat_P010 : isAYUV ? MFVideoFormat_AYUV : MFVideoFormat_NV12))
            return MF_E_INVALIDMEDIATYPE;
        UINT64 size = 0;
        HRESULT sizeHr = mt->GetUINT64(MF_MT_FRAME_SIZE, &size);
        if (sizeHr == MF_E_ATTRIBUTENOTFOUND) {
            // The Microsoft decoder advertises a provisional NV12 type before the SPS.
            if (!started) return S_OK;
            return MF_E_INVALIDMEDIATYPE;
        }
        CHECK(sizeHr);
        if (surfaceMode) {
            UINT32 interlace = MFVideoInterlace_Unknown;
            HRESULT hr = mt->GetUINT32(MF_MT_INTERLACE_MODE, &interlace);
            if (hr != MF_E_ATTRIBUTENOTFOUND && FAILED(hr)) return hr;
            mixedInterlace = interlace == MFVideoInterlace_MixedInterlaceOrProgressive;
            if (!mixedInterlace && interlace != MFVideoInterlace_Progressive && interlace != MFVideoInterlace_Unknown)
                return MF_E_INVALIDMEDIATYPE;
            auto attribute = [mt](const GUID &key, UINT32 &value) -> HRESULT {
                value = 0;
                const HRESULT hr = mt->GetUINT32(key, &value);
                return hr == MF_E_ATTRIBUTENOTFOUND ? S_OK : hr;
            };
            UINT32 m, r, primaries, transfer;
            CHECK(attribute(MF_MT_YUV_MATRIX, m));
            CHECK(attribute(MF_MT_VIDEO_NOMINAL_RANGE, r));
            CHECK(attribute(MF_MT_VIDEO_PRIMARIES, primaries));
            CHECK(attribute(MF_MT_TRANSFER_FUNCTION, transfer));
            if (isP010) {
                // The verified stream supplies omitted fields. An explicit
                // conflict must never silently select the SDR VP path.
                if ((m && m != MFVideoTransferMatrix_BT2020_10) ||
                    (r && r != MFNominalRange_16_235) ||
                    (primaries && primaries != MFVideoPrimaries_BT2020) ||
                    (transfer && transfer != MFVideoTransFunc_2084)) return LR_E_COLOR_INVALID;
                m = MFVideoTransferMatrix_BT2020_10;
                r = MFNominalRange_16_235;
            }
            // The native window still consumes only studio-range BT.709.
            if (!supportsExplicitColor && ((m && m != MFVideoTransferMatrix_BT709) ||
                (r && r != MFNominalRange_16_235) || (primaries && primaries != MFVideoPrimaries_BT709) ||
                (transfer && transfer != MFVideoTransFunc_709))) return MF_E_INVALIDMEDIATYPE;
            if (!isP010 && transfer && transfer != MFVideoTransFunc_709 && transfer != MFVideoTransFunc_22 &&
                transfer != MFVideoTransFunc_2020) return MF_E_INVALIDMEDIATYPE;
            switch (m) {
            case MFVideoTransferMatrix_Unknown: matrix = LR_COLOR_MATRIX_UNKNOWN; break;
            case MFVideoTransferMatrix_BT709: matrix = LR_COLOR_MATRIX_BT709; break;
            case MFVideoTransferMatrix_BT601: matrix = LR_COLOR_MATRIX_BT601; break;
            case MFVideoTransferMatrix_BT2020_10:
            case MFVideoTransferMatrix_BT2020_12: matrix = LR_COLOR_MATRIX_BT2020; break;
            default: return MF_E_INVALIDMEDIATYPE;
            }
            switch (r) {
            case MFNominalRange_Unknown: range = LR_COLOR_RANGE_UNKNOWN; break;
            case MFNominalRange_16_235: range = LR_COLOR_RANGE_LIMITED; break;
            case MFNominalRange_0_255: range = LR_COLOR_RANGE_FULL; break;
            default:
                return MF_E_INVALIDMEDIATYPE;
            }
        }
        int w = int(size >> 32), h = int(UINT32(size));
        if (w <= 0 || h <= 0 || w > 16384 || h > 16384 || (!isAYUV && ((w | h) & 1)))
            return MF_E_INVALIDMEDIATYPE;
        MFVideoArea aperture{};
        UINT32 n = 0;
        HRESULT hr = mt->GetBlob(MF_MT_MINIMUM_DISPLAY_APERTURE,
                                reinterpret_cast<BYTE *>(&aperture), sizeof(aperture), &n);
        if (hr == MF_E_ATTRIBUTENOTFOUND)
            hr = mt->GetBlob(MF_MT_GEOMETRIC_APERTURE, reinterpret_cast<BYTE *>(&aperture),
                             sizeof(aperture), &n);
        if (hr == MF_E_ATTRIBUTENOTFOUND)
            aperture = {{0, 0}, {0, 0}, {w, h}};
        else if (FAILED(hr) || n != sizeof(aperture))
            return MF_E_INVALIDMEDIATYPE;
        int x = aperture.OffsetX.value, y = aperture.OffsetY.value;
        int visibleW = aperture.Area.cx, visibleH = aperture.Area.cy;
        if (!surfaceMode) { visibleW &= ~1; visibleH &= ~1; }
        if (aperture.OffsetX.fract || aperture.OffsetY.fract || x < 0 || y < 0 ||
            (!isAYUV && ((x | y | visibleW | visibleH) & 1)) ||
            visibleW <= 0 || visibleH <= 0 || visibleW > w - x || visibleH > h - y)
            return MF_E_INVALIDMEDIATYPE;
        UINT32 stride;
        // Microsoft.HEVCVideoExtension sets MF_MT_DEFAULT_STRIDE to coded width (w)
        // instead of packed byte stride (4 * w) on AYUV types both before and after
        // stream change. Normalize that quirk to 4 * w; withLockedAyuv validates
        // actual buffer/2D-pitch bounds before reading pixels.
        hr = mt->GetUINT32(MF_MT_DEFAULT_STRIDE, &stride);
        if (hr != MF_E_ATTRIBUTENOTFOUND) CHECK(hr);
        if (hr == MF_E_ATTRIBUTENOTFOUND || ((isAYUV || isP010) && stride == UINT32(w)))
            stride = isAYUV ? 4 * w : isP010 ? 2 * w : w;
        if (isAYUV) {
            const decode::AyuvLayout layout{w, h, int32_t(stride), x, y, visibleW, visibleH, matrix, range};
            if (!decode::validAyuvLayout(layout, maxWidth, maxHeight))
                return MF_E_INVALIDMEDIATYPE;
        } else if (stride < UINT32(isP010 ? 2 * w : w) || stride > INT_MAX ||
                   uint64_t(stride) * (h + h / 2) > UINT32_MAX) {
            return MF_E_INVALIDMEDIATYPE;
        }
        codedW = w; codedH = h; pitch = int(stride);
        apX = x; apY = y; width = visibleW; height = visibleH;
        return S_OK;
    }
    HRESULT setDecodedType() {
        // Invalidate the old layout before negotiation. A failed change can
        // never leave a usable AYUV flag or dimensions from the prior type.
        outputAYUV = outputP010 = false;
        codedW = codedH = width = height = pitch = apX = apY = 0;
        for (auto &slot : ayuvPool)
            if (slot.use_count() == 1) slot.reset();
        auto trySubtype = [&](GUID wanted) -> HRESULT {
            const bool isAYUV = wanted == MFVideoFormat_AYUV;
            for (DWORD i = 0; i < 128; ++i) {
                Ptr<IMFMediaType> mt;
                HRESULT hr = m->GetOutputAvailableType(out, i, mt.put());
                if (FAILED(hr)) return hr;
                GUID subtype{};
                if (FAILED(mt->GetGUID(MF_MT_SUBTYPE, &subtype)) || subtype != wanted)
                    continue;
                hr = m->SetOutputType(out, mt.p, 0);
                if (SUCCEEDED(hr)) {
                    if (supportsExplicitColor) CHECK(m->GetOutputCurrentType(out, mt.put()));
                    const bool isP010 = wanted == MFVideoFormat_P010;
                    // A provisional type can also carry provisional (SDR)
                    // colorimetry. Read the actual type on first output.
                    if (!p010 || started) CHECK(readDecodedLayout(mt.p, isAYUV, isP010));
                    outputAYUV = isAYUV;
                    outputP010 = isP010;
                    if (isP010) ++outputGeneration;
                    return S_OK;
                }
            }
            return MF_E_INVALIDMEDIATYPE;
        };
        HRESULT hr = trySubtype(rawType());
        // Before sequence headers an extension may advertise only NV12.
        // Never accept an actual NV12 picture or stream change for these modes.
        if (hr == MF_E_NO_MORE_TYPES && (ayuv || p010) && !started)
            return trySubtype(MFVideoFormat_NV12);
        return hr;
    }
};
static HRESULT type(IMFMediaType **dst, const LRCodec &c, bool coded) {
    CHECK(mf().mediaType(dst));
    auto t = *dst;
    CHECK(t->SetGUID(MF_MT_MAJOR_TYPE, MFMediaType_Video));
    CHECK(t->SetGUID(MF_MT_SUBTYPE, coded ? codedType(c.codec) : c.rawType()));
    CHECK(t->SetUINT32(MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive));
    if (!c.enc && (!coded || c.codec == LR_VIDEO_CODEC_H264)) return S_OK;
    // HEVC and AV1 require an initial size before the in-band sequence header.
    const UINT32 w = c.width > 0 ? UINT32(c.width) : 1280u;
    const UINT32 h = c.height > 0 ? UINT32(c.height) : 720u;
    CHECK(t->SetUINT64(MF_MT_FRAME_SIZE, (UINT64(w) << 32) | h));
    if (c.p010) {
        // eAVEncH265VProfile_Main_420_10. AV1 profile 0 also covers 10-bit 420.
        if (coded) CHECK(t->SetUINT32(MF_MT_MPEG2_PROFILE, c.codec == LR_VIDEO_CODEC_HEVC ? 2u : 0u));
        if (c.enc) {
            CHECK(t->SetUINT64(MF_MT_FRAME_RATE, (UINT64(c.fps) << 32) | 1));
            CHECK(t->SetUINT64(MF_MT_PIXEL_ASPECT_RATIO, (UINT64(1) << 32) | 1));
            CHECK(t->SetUINT32(MF_MT_VIDEO_CHROMA_SITING, MFVideoChromaSubsampling_MPEG2));
            if (coded) {
                CHECK(t->SetUINT32(MF_MT_MPEG2_LEVEL, c.codec == LR_VIDEO_CODEC_HEVC ? 153 : 13));
                CHECK(t->SetUINT32(MF_MT_AVG_BITRATE, c.bitrate));
            } else {
                CHECK(t->SetUINT32(MF_MT_DEFAULT_STRIDE, w * 2));
                CHECK(t->SetUINT32(MF_MT_SAMPLE_SIZE, w * h * 3));
            }
        }
        CHECK(t->SetUINT32(MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT2020_10));
        CHECK(t->SetUINT32(MF_MT_VIDEO_PRIMARIES, MFVideoPrimaries_BT2020));
        CHECK(t->SetUINT32(MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_2084));
        return t->SetUINT32(MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235);
    }
    if (!c.enc && c.codec == LR_VIDEO_CODEC_HEVC) return S_OK;
    CHECK(t->SetUINT64(MF_MT_FRAME_RATE, (UINT64(c.fps) << 32) | 1));
    CHECK(t->SetUINT64(MF_MT_PIXEL_ASPECT_RATIO, (UINT64(1) << 32) | 1));
    CHECK(t->SetUINT32(MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT709));
    CHECK(t->SetUINT32(MF_MT_VIDEO_PRIMARIES, MFVideoPrimaries_BT709));
    CHECK(t->SetUINT32(MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_709));
    CHECK(t->SetUINT32(MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235));
    return coded ? S_OK : t->SetUINT32(MF_MT_DEFAULT_STRIDE, c.width);
}
static HRESULT setP010EncoderOutput(LRCodec &c, IMFMediaType *requested) {
    CHECK(c.m->SetOutputType(c.out, requested, 0));
    Ptr<IMFMediaType> actual;
    CHECK(c.m->GetOutputCurrentType(c.out, actual.put()));
    GUID subtype{};
    CHECK(actual->GetGUID(MF_MT_SUBTYPE, &subtype));
    if (subtype != codedType(c.codec)) return MF_E_INVALIDMEDIATYPE;
    for (auto key : {MF_MT_MPEG2_PROFILE, MF_MT_MPEG2_LEVEL, MF_MT_VIDEO_PRIMARIES,
                     MF_MT_TRANSFER_FUNCTION, MF_MT_YUV_MATRIX, MF_MT_VIDEO_NOMINAL_RANGE}) {
        UINT32 value = 0, expected = 0;
        CHECK(requested->GetUINT32(key, &expected));
        CHECK(actual->GetUINT32(key, &value));
        if (value != expected) return LR_E_COLOR_INVALID;
    }
    return S_OK;
}
static HRESULT setup(LRCodec *c, IMFActivate *act, bool tryDXVA, bool requireDXVA, ID3D11Device *shared,
                     UINT32 target, UINT32 peak, const decode::DecoderTuningV1 &tuning,
                     const LRRateSpecV1 *gpuRate = nullptr) {
    // Before enableDXVA(), !dxva is true even for hardware candidates.
    const bool softwareCandidate = !tryDXVA && !c->enc && shared && c->codec == LR_VIDEO_CODEC_HEVC && c->ayuv;
    const UINT32 lowLatency = softwareCandidate ? tuning.lowLatency : TRUE;
    CHECK(act->ActivateObject(__uuidof(IMFTransform), c->m.out()));
    act->AddRef();
    c->activation.p=act;
    Ptr<IMFAttributes> attrs;
    if (SUCCEEDED(c->m->GetAttributes(attrs.put()))) {
        UINT32 async = 0;
        attrs->GetUINT32(MF_TRANSFORM_ASYNC, &async);
        if (async) {
            if (stalledQueues.load() & c->queueClass()) return HRESULT_FROM_WIN32(ERROR_TIMEOUT);
            CHECK(attrs->SetUINT32(MF_TRANSFORM_ASYNC_UNLOCK, TRUE));
            CHECK(c->m->QueryInterface(__uuidof(IMFMediaEventGenerator), c->events.out()));
            CHECK(c->bindCallbackQueue());
        }
        c->tuningResult.latencyAttribute = attrs->SetUINT32(MF_LOW_LATENCY, lowLatency);
    }
    HRESULT ids = c->m->GetStreamIDs(1, &c->in, 1, &c->out);
    if (ids != E_NOTIMPL)
        CHECK(ids);
    c->m->QueryInterface(LR_CODEC_API_IID, c->api.out());
    c->tuningResult.latencyOption = c->option(CODECAPI_AVLowLatencyMode, lowLatency, true);
    if (softwareCandidate) c->requestWorkers(tuning.workerThreads);
    Ptr<IMFMediaType> compressed, raw;
    if (gpuRate) {
        UINT32 aware = 0;
        if (!attrs.p || !c->events.p || FAILED(attrs->GetUINT32(MF_SA_D3D11_AWARE, &aware)) || !aware)
            return DXGI_ERROR_UNSUPPORTED;
        c->useDevice(shared);
        CHECK(c->protectContext(true));
        UINT resetToken = 0;
        CHECK(mf().deviceManager(&resetToken, c->manager.put()));
        CHECK(c->manager->ResetDevice(shared, resetToken));
        CHECK(c->m->ProcessMessage(MFT_MESSAGE_SET_D3D_MANAGER, reinterpret_cast<ULONG_PTR>(c->manager.p)));
        c->dxva = true;
        c->bitrate = target;
    }
    CHECK(type(compressed.put(), *c, true));
    if (gpuRate) {
        CHECK(type(raw.put(), *c, false));
        c->option(CODECAPI_AVEncMPVGOPSize, c->fps * 10);
        c->option(CODECAPI_AVEncMPVDefaultBPictureCount, 0);
        c->option(CODECAPI_AVEncCommonRateControlMode, eAVEncCommonRateControlMode_PeakConstrainedVBR);
        c->option(CODECAPI_AVEncCommonMeanBitRate, target);
        c->option(CODECAPI_AVEncCommonMaxBitRate, peak);
        c->option(CODECAPI_AVEncCommonBufferSize, gpuRate->vbv_bits);
        CHECK(setP010EncoderOutput(*c, compressed.p));
        CHECK(c->m->SetInputType(c->in, raw.p, 0));
        CHECK(c->m->GetInputCurrentType(c->in, raw.put()));
        GUID input{};
        CHECK(raw->GetGUID(MF_MT_SUBTYPE, &input));
        if (input != MFVideoFormat_P010) return MF_E_INVALIDMEDIATYPE;
    } else if (c->enc) {
        const bool hevc = c->codec == LR_VIDEO_CODEC_HEVC;
        if (!hevc) CHECK(compressed->SetUINT32(MF_MT_MPEG2_LEVEL, c->level));
        CHECK(type(raw.put(), *c, false));
        c->option(CODECAPI_AVEncMPVGOPSize, c->fps * 10);
        c->option(CODECAPI_AVEncMPVDefaultBPictureCount, 0);
        c->option(CODECAPI_AVEncCommonRateControlMode, eAVEncCommonRateControlMode_PeakConstrainedVBR);
        HRESULT hr = MF_E_INVALIDMEDIATYPE;
        const std::initializer_list<UINT32> hevcProfiles{1u}; // HEVC Main
        const std::initializer_list<UINT32> avcProfiles{100u, 77u, 66u};
        for (UINT32 profile : hevc ? hevcProfiles : avcProfiles) {
            // SDP and the SPS validator admit at most High 5.2. Annex A gives
            // MaxBR=240000, times 1250 for High VCL or 1000 for Main/Baseline.
            // Without a level, a 500M request produces a 6.1 SPS on NVENC.
            c->bitrateLimit = (hevc || profile == 100) ? 300000000u : 240000000u;
            c->bitrate = std::min(target, c->bitrateLimit);
            CHECK(compressed->SetUINT32(MF_MT_AVG_BITRATE, c->bitrate));
            c->option(CODECAPI_AVEncCommonMeanBitRate, c->bitrate);
            c->option(CODECAPI_AVEncCommonMaxBitRate, std::min(peak, c->bitrateLimit));
            CHECK(compressed->SetUINT32(MF_MT_MPEG2_PROFILE, profile));
            hr = c->m->SetOutputType(c->out, compressed.p, 0);
            if (FAILED(hr)) continue;
            hr = c->m->SetInputType(c->in, raw.p, 0);
            if (SUCCEEDED(hr)) break;
            CHECK(c->m->SetOutputType(c->out, nullptr, 0));
        }
        CHECK(hr);
    } else {
        UINT32 aware = 0;
        if (tryDXVA) {
            HRESULT hr = MF_E_TOPO_CODEC_NOT_FOUND;
            if (attrs.p && SUCCEEDED(attrs->GetUINT32(MF_SA_D3D11_AWARE, &aware)) && aware)
                hr = c->enableDXVA(shared);
            if (requireDXVA) {
                CHECK(hr);
            }
        } else if (softwareCandidate) {
            // Only the uploader uses D3D11. Never install a manager on this MFT.
            c->useDevice(shared);
            CHECK(c->protectContext(true));
            c->budget = std::make_shared<decode::PixelBudget>();
            c->tuningResult.siting = compressed->SetUINT32(MF_MT_VIDEO_CHROMA_SITING,
                                                           MFVideoChromaSubsampling_Cosited);
        }
        if (c->codec == LR_VIDEO_CODEC_H264 && !c->dxva)
            c->option(CODECAPI_AVDecVideoAcceleration_H264, 0, true);
        HRESULT hr = c->m->SetInputType(c->in, compressed.p, 0);
        if (FAILED(hr) && SUCCEEDED(c->tuningResult.siting)) {
            // A decoder may reject this optional input hint on a provisional type.
            CHECK(compressed->DeleteItem(MF_MT_VIDEO_CHROMA_SITING));
            c->tuningResult.siting = hr;
            hr = c->m->SetInputType(c->in, compressed.p, 0);
        }
        CHECK(hr);
        CHECK(c->setDecodedType());
    }
    CHECK(c->m->ProcessMessage(MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0));
    c->started = true;
    return c->m->ProcessMessage(MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0);
}
#ifdef LANDREMOTE_OWN_WINDOW_TEST
// Driver diagnostic only: a successful SetValue is not proof of a rate change.
extern "C" int32_t lr_test_set_bitrate(LRCodec *c, uint32_t target, uint32_t peak, int flush) {
    if (flush) {
        CHECK(c->m->ProcessMessage(MFT_MESSAGE_COMMAND_FLUSH, 0));
        CHECK(c->poll());
        c->needs = c->has = 0; // discard credits for the flushed stream
    }
    if (target > c->bitrate) CHECK(c->option(CODECAPI_AVEncCommonMaxBitRate, peak));
    CHECK(c->option(CODECAPI_AVEncCommonMeanBitRate, target));
    if (target <= c->bitrate) CHECK(c->option(CODECAPI_AVEncCommonMaxBitRate, peak));
    c->bitrate = target;
    return flush ? c->m->ProcessMessage(MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0) : S_OK;
}
#endif
static HRESULT openCodec(int encode, int width, int height, int fps, uint32_t bitrate, uint32_t peak, int level, int allow_hw,
                         LRCodec **out, char *name, int cap, int32_t *hw_fallback, uint32_t *bitrate_limit,
                         ID3D11Device *shared, bool supportsExplicitColor = false,
                         int codec = LR_VIDEO_CODEC_H264, int chroma = LR_CHROMA_420,
                         const decode::DecoderTuningV1 &tuning = {}, bool p010 = false) {
    const bool hevc = codec == LR_VIDEO_CODEC_HEVC;
    const bool av1 = codec == LR_VIDEO_CODEC_AV1;
    const bool ayuv = chroma == LR_CHROMA_444;
    if (!out || !name || cap < 1 || !hw_fallback || !bitrate_limit || !tuning.valid() ||
        (p010 && (encode || !shared || !allow_hw || ayuv || !(hevc || av1))) ||
        (!hevc && !av1 && codec != LR_VIDEO_CODEC_H264) || (av1 && encode) ||
        (chroma != LR_CHROMA_420 && !(hevc && ayuv && shared && !encode))) return E_INVALIDARG;
    *out = nullptr;
    *hw_fallback = S_OK;
    *bitrate_limit = 0;
    if (encode && (!frameBytes(width, height) || width > 16384 || height > 16384 ||
                   fps <= 0 || fps > INT_MAX / 10 || !bitrate || bitrate > 500000000u || peak < bitrate))
        return E_INVALIDARG;
    const GUID coded = codedType(codec);
    MFT_REGISTER_TYPE_INFO in{MFMediaType_Video, encode ? MFVideoFormat_NV12 : coded},
        dest{MFMediaType_Video, encode ? coded : MFVideoFormat_NV12};
    HRESULT last = MF_E_TOPO_CODEC_NOT_FOUND;
    HRESULT hardwareError = S_OK;
    // First dedicated hardware MFTs, then synchronous decoders using a
    // DXVA device manager, and only then a fresh pure software transform.
    enum Path { Dedicated, DXVA, Software };
    // HEVC and AV1 extensions may use synchronous or asynchronous DXVA and
    // need not register every output subtype. SetOutputType is decisive.
    const bool extensionDecoder = (hevc || av1) && !encode;
    const bool probeDXVA = av1 || (hevc && shared);
    // Validation above admits AYUV only for a shared-device HEVC decoder.
    // AV1 always requires a D3D11-aware MFT and DXVA, even for byte-output tests.
    const Path firstPath = !allow_hw ? Software : probeDXVA ? DXVA : Dedicated;
    const Path lastPath = av1 || (shared && !ayuv) ? DXVA : Software;
    for (int path = firstPath; path <= lastPath; ++path) {
        if (encode && path == DXVA) continue;
        bool hw = path == Dedicated;
        IMFActivate **a = nullptr;
        UINT32 n = 0;
        UINT32 f = hw ? MFT_ENUM_FLAG_HARDWARE : MFT_ENUM_FLAG_SYNCMFT;
        if (extensionDecoder && !hw) f |= MFT_ENUM_FLAG_ASYNCMFT | MFT_ENUM_FLAG_LOCALMFT;
        if (probeDXVA && path == DXVA) f |= MFT_ENUM_FLAG_HARDWARE;
        if (!probeDXVA) f |= MFT_ENUM_FLAG_SORTANDFILTER;
        HRESULT hr = mf().enumerate(encode ? MFT_CATEGORY_VIDEO_ENCODER : MFT_CATEGORY_VIDEO_DECODER,
                                    f, &in, extensionDecoder ? nullptr : &dest, &a, &n);
        if (FAILED(hr)) {
            last = hr;
            if (path != Software && hr != MF_E_TOPO_CODEC_NOT_FOUND) hardwareError = hr;
            continue;
        }
        for (UINT32 i = 0; i < n && !*out; i++) {
            auto c = new (std::nothrow) LRCodec();
            if (!c) {
                last = E_OUTOFMEMORY;
                break;
            }
            c->codec = codec;
            c->ayuv = ayuv;
            c->p010 = p010;
            c->enc = encode;
            c->surfaceMode = shared != nullptr;
            c->supportsExplicitColor = supportsExplicitColor || (ayuv && path == Software);
            if (encode || av1 || p010) {
                c->width = width;
                c->height = height;
                if (fps > 0) c->fps = fps;
            }
            if (encode) c->level = level;
            const bool tryDXVA = !encode && path != Software;
            last = setup(c, a[i], tryDXVA, tryDXVA && (shared || path == DXVA), shared, bitrate, peak, tuning);
            if (path != Software && FAILED(last) && last != MF_E_TOPO_CODEC_NOT_FOUND)
                hardwareError = last;
            if (SUCCEEDED(last)) {
                c->hardware = hw || c->dxva;
                wchar_t friendly[180]{};
                a[i]->GetString(MFT_FRIENDLY_NAME_Attribute, friendly, 180, nullptr);
                char text[600]{};
                WideCharToMultiByte(CP_UTF8, 0, friendly, -1, text, sizeof(text), nullptr, nullptr);
                const char *kind = hw ? "hardware" : "software";
                if (c->dxva) kind = "hardware DXVA";
                snprintf(name, cap, "%s MFT: %s", kind, text);
                if (allow_hw && path == Software)
                    *hw_fallback = FAILED(hardwareError) ? hardwareError : MF_E_TOPO_CODEC_NOT_FOUND;
                *bitrate_limit = c->bitrateLimit;
                *out = c;
                break;
            }
            lr_free_codec(c);
        }
        for (UINT32 i = 0; i < n; i++)
            a[i]->Release();
        CoTaskMemFree(a);
        if (*out)
            return S_OK;
    }
    return last;
}
extern "C" int32_t lr_codec(int encode, int width, int height, int fps, uint32_t bitrate, uint32_t peak, int level, int allow_hw,
                            LRCodec **out, char *name, int cap, int32_t *hw_fallback, uint32_t *bitrate_limit) {
    return lr_codec_ex(LR_VIDEO_CODEC_H264, LR_CHROMA_420, encode, width, height, fps, bitrate, peak,
                       level, allow_hw, out, name, cap, hw_fallback, bitrate_limit);
}
extern "C" int32_t lr_codec_ex(int codec, int chroma, int encode, int width, int height, int fps,
                               uint32_t bitrate, uint32_t peak, int level, int allow_hw, LRCodec **out,
                               char *name, int cap, int32_t *hw_fallback, uint32_t *bitrate_limit) {
    return openCodec(encode, width, height, fps, bitrate, peak, level, allow_hw, out, name, cap,
                     hw_fallback, bitrate_limit, nullptr, false, codec, chroma);
}
extern "C" int32_t lr_open_surface_decoder(ID3D11Device *device, LRCodec **out, char *name, int cap) {
    return lr_open_surface_decoder_ex(device, LR_VIDEO_CODEC_H264, LR_CHROMA_420, out, name, cap);
}
static HRESULT checkSurfaceDevice(ID3D11Device *device) {
    if (!mf().ready()) return HRESULT_FROM_WIN32(ERROR_MOD_NOT_FOUND);
    if (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED) return DXGI_ERROR_UNSUPPORTED;
    Ptr<IDXGIDevice> dxgi;
    Ptr<IDXGIAdapter> adapter;
    Ptr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    CHECK(device->QueryInterface(__uuidof(IDXGIDevice), dxgi.out()));
    CHECK(dxgi->GetAdapter(adapter.put()));
    CHECK(adapter->QueryInterface(__uuidof(IDXGIAdapter1), adapter1.out()));
    CHECK(adapter1->GetDesc1(&info));
    if (info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) return DXGI_ERROR_UNSUPPORTED;
    return device->GetDeviceRemovedReason();
}
extern "C" int32_t lr_open_surface_decoder_ex(ID3D11Device *device, int codec, int chroma,
                                              LRCodec **out, char *name, int cap) {
    if (!device || !out || *out || !name || cap < 1) return E_INVALIDARG;
    if (!(device->GetCreationFlags() & D3D11_CREATE_DEVICE_VIDEO_SUPPORT)) return DXGI_ERROR_UNSUPPORTED;
    CHECK(checkSurfaceDevice(device));
    int32_t fallback;
    uint32_t limit;
    return openCodec(0, 0, 0, LR_FPS, 0, 0, 0, 1, out, name, cap, &fallback, &limit, device, false, codec, chroma);
}
extern "C" int32_t lr_open_surface_decoder_v2(ID3D11Device *device, const LRVideoSpecV1 *s,
                                              LRCodec **out, char *name, int32_t cap) {
    if (!device || !s || !out || !name) return E_POINTER;
    if (*out || cap < 1 || s->size < sizeof(*s) || s->version != 1 || s->flags ||
        s->chroma != LR_CHROMA_420 || s->bit_depth != 10 || s->pixel_format != LR_PIX_P010 ||
        s->color_encoding != LR_ENCODING_PQ2020 || s->fps < 15 || s->fps > 60 ||
        (s->codec != LR_VIDEO_CODEC_HEVC && s->codec != LR_VIDEO_CODEC_AV1) ||
        s->level != 51 ||
        !s->width || !s->height || ((s->width | s->height) & 1) ||
        s->width > 3840 || s->height > 2160) return E_INVALIDARG;
    CHECK(checkSurfaceDevice(device));
    int32_t fallback;
    uint32_t limit;
    return openCodec(0, s->width, s->height, s->fps, 0, 0, s->level, 1, out, name, cap,
                     &fallback, &limit, device, true, s->codec, s->chroma, {}, true);
}
extern "C" int32_t lr_open_software_hevc444_decoder(ID3D11Device *device, LRCodec **out, char *name, int cap) {
    if (!device || !out || *out || !name || cap < 1) return E_INVALIDARG;
    if (!mf().ready()) return HRESULT_FROM_WIN32(ERROR_MOD_NOT_FOUND);
    if (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED) return DXGI_ERROR_UNSUPPORTED;
    int32_t fallback;
    uint32_t limit;
    return openCodec(0, 0, 0, LR_FPS, 0, 0, 0, 0, out, name, cap, &fallback, &limit,
                     device, true, LR_VIDEO_CODEC_HEVC, LR_CHROMA_444);
}
extern "C" int lr_codec_is_hardware(const LRCodec *c) { return c && c->hardware; }
extern "C" void lr_free_codec(LRCodec *c) {
    // A timed-out queue is quarantined until process exit. Its callback and
    // every COM object it could still reference remain owned together.
    if (c && c->shutdown()) delete c;
}
std::shared_ptr<decode::PixelBudget> decode::pixelBudget(LRCodec *c) {
    if (!c) return {};
    if (!c->budget) c->budget = std::make_shared<PixelBudget>();
    return c->budget;
}
int32_t decode::setDecodeLimits(LRCodec *c, uint32_t maxWidth, uint32_t maxHeight, uint32_t maxAU,
                                const std::shared_ptr<PixelBudget> &budget) {
    if (!c || c->enc || !maxWidth || !maxHeight || !maxAU) return E_INVALIDARG;
    if (c->inputAccepted || c->consumer != LRCodec::Consumer::None) return MF_E_INVALIDREQUEST;
    c->maxWidth = std::min(maxWidth, 3840u);
    c->maxHeight = std::min(maxHeight, 2160u);
    c->maxAU = std::min(maxAU, 4u << 20);
    if (budget) c->budget = budget;
    return S_OK;
}
// nextSample polls NeedInput events even when no output is ready.
extern "C" int lr_has_input_credit(LRCodec *c) { return !c->events.p || c->needs > 0; }
extern "C" int32_t lr_push(LRCodec *c, const uint8_t *data, int len, int64_t ts, int key,
                           int32_t *force_status) {
    *force_status = S_OK;
    if (!data || len <= 0 || (c->enc && size_t(len) != frameBytes(c->width, c->height)) ||
        (!c->enc && uint32_t(len) > c->maxAU))
        return E_INVALIDARG;
    CHECK(c->poll());
    if (c->events.p && !c->needs)
        return LR_NO_CREDIT;
    Ptr<IMFSample> s;
    Ptr<IMFMediaBuffer> b;
    CHECK(mf().sample(s.put()));
    CHECK(mf().buffer(len, b.put()));
    BYTE *p;
    CHECK(b->Lock(&p, nullptr, nullptr));
    memcpy(p, data, len);
    CHECK(b->Unlock());
    CHECK(b->SetCurrentLength(len));
    CHECK(s->AddBuffer(b.p));
    CHECK(s->SetSampleTime(ts));
    CHECK(s->SetSampleDuration(10000000 / c->fps));
    if (key && c->enc) *force_status = c->option(CODECAPI_AVEncVideoForceKeyFrame, 1);
    if (key && !c->enc)
        s->SetUINT32(MFSampleExtension_CleanPoint, TRUE);
    HRESULT hr = c->m->ProcessInput(c->in, s.p, 0);
    if (hr == MF_E_NOTACCEPTING)
        return LR_NOT_ACCEPTING;
    CHECK(hr);
    if (hr != S_OK) return E_UNEXPECTED;
    c->inputAccepted = true;
    if (c->events.p)
        --c->needs;
    return S_OK;
}
static HRESULT copyNV12(const LRCodec &c, const BYTE *src, int pitch, int surfaceH, BYTE *dst) {
    if (!src || pitch < c.codedW || surfaceH < c.codedH)
        return MF_E_INVALIDMEDIATYPE;
    const auto y = src + size_t(c.apY) * pitch + c.apX;
    const auto uv = src + (size_t(surfaceH) + c.apY / 2) * pitch + c.apX;
    for (int row = 0; row < c.height; ++row)
        memcpy(dst + size_t(row) * c.width, y + size_t(row) * pitch, c.width);
    dst += size_t(c.width) * c.height;
    for (int row = 0; row < c.height / 2; ++row)
        memcpy(dst + size_t(row) * c.width, uv + size_t(row) * pitch, c.width);
    return S_OK;
}

static HRESULT decodedTexture(const LRCodec &c, IMFDXGIBuffer *surface, Ptr<ID3D11Texture2D> &tex,
                              UINT &subresource, D3D11_TEXTURE2D_DESC &desc) {
    CHECK(surface->GetResource(__uuidof(ID3D11Texture2D), tex.out()));
    CHECK(surface->GetSubresourceIndex(&subresource));
    tex->GetDesc(&desc);
    Ptr<ID3D11Device> owner;
    tex->GetDevice(owner.put());
    if (owner.p != c.device.p || desc.Format != c.surfaceFormat() ||
        desc.MipLevels != 1 || subresource >= desc.ArraySize || desc.SampleDesc.Count != 1 ||
        desc.Width < UINT(c.codedW) || desc.Height < UINT(c.codedH))
        return MF_E_INVALIDMEDIATYPE;
    if (c.p010 && (((desc.Width | desc.Height) & 1) || desc.SampleDesc.Quality ||
                   desc.Width > 4096 || desc.Height > 2304)) return MF_E_INVALIDMEDIATYPE;
    // DXGI wrapping alone does not guarantee a hardware decoder target.
    if ((c.surfaceMode || c.codec == LR_VIDEO_CODEC_AV1) &&
        (!(desc.BindFlags & D3D11_BIND_DECODER) || desc.Usage != D3D11_USAGE_DEFAULT || desc.CPUAccessFlags))
        return MF_E_INVALIDMEDIATYPE;
    return S_OK;
}
static HRESULT copySurface(LRCodec &c, IMFDXGIBuffer *surface, BYTE *dst) {
    if (!c.context.p) return MF_E_INVALIDMEDIATYPE;
    Ptr<ID3D11Texture2D> tex;
    UINT subresource;
    D3D11_TEXTURE2D_DESC desc{};
    CHECK(decodedTexture(c, surface, tex, subresource, desc));
    D3D11_TEXTURE2D_DESC old{};
    if (c.staging.p)
        c.staging->GetDesc(&old);
    if (old.Width != desc.Width || old.Height != desc.Height) {
        desc.ArraySize = 1;
        desc.Usage = D3D11_USAGE_STAGING;
        desc.BindFlags = 0;
        desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        desc.MiscFlags = 0;
        CHECK(c.device->CreateTexture2D(&desc, nullptr, c.staging.put()));
    }
    c.context->CopySubresourceRegion(c.staging.p, 0, 0, 0, 0, tex.p, subresource, nullptr);
    ++c.transfers.staging_copies;
    D3D11_MAPPED_SUBRESOURCE map{};
    CHECK(c.context->Map(c.staging.p, 0, D3D11_MAP_READ, 0, &map));
    ++c.transfers.cpu_readbacks;
    // DXVA can allocate a surface taller than the coded picture. Its UV plane
    // starts after the allocated height, while the aperture is in coded pixels.
    HRESULT hr = copyNV12(c, static_cast<const BYTE *>(map.pData), map.RowPitch, desc.Height, dst);
    c.context->Unmap(c.staging.p, 0);
    return hr;
}

// IMF2DBuffer and IMF2DBuffer2 expose the same canonical copy contract.
template <class Buffer> static HRESULT copy2D(LRCodec &c, Buffer *twod, BYTE *dst) {
    // Only the buffer knows its allocated plane heights and alignment.
    DWORD size;
    CHECK(twod->GetContiguousLength(&size));
    if (size != frameBytes(c.codedW, c.codedH)) return MF_E_INVALIDMEDIATYPE;
    if (size > c.scratchSize) {
        c.scratch.reset(new (std::nothrow) BYTE[size]);
        if (!c.scratch) return E_OUTOFMEMORY;
        c.scratchSize = size;
    }
    CHECK(twod->ContiguousCopyTo(c.scratch.get(), size));
    return copyNV12(c, c.scratch.get(), c.codedW, c.codedH, dst);
}
#ifdef LANDREMOTE_OWN_WINDOW_TEST
extern "C" int lr_test_padded_nv12() {
    // 8x8 coded, 16-byte stride, 12 allocated luma rows; visible 4x4 at (2,2).
    struct Buffer {
        BYTE data[16 * 18];
        HRESULT GetContiguousLength(DWORD *n) {
            *n = 8 * 12;
            return S_OK;
        }
        HRESULT ContiguousCopyTo(BYTE *dst, DWORD n) {
            if (n != 8 * 12) return E_INVALIDARG;
            for (int row = 0; row < 12; ++row)
                memcpy(dst + 8 * row, data + 16 * (row < 8 ? row : row + 4), 8);
            return S_OK;
        }
    } buffer{};
    for (int row = 0; row < 18; ++row)
        for (int x = 0; x < 16; ++x)
            buffer.data[16 * row + x] = BYTE(11 * row + x);
    LRCodec c;
    c.codedW = c.codedH = 8;
    c.width = c.height = 4;
    c.apX = c.apY = 2;
    BYTE dst[24], surface[24];
    if (FAILED(copy2D(c, &buffer, dst)) || FAILED(copyNV12(c, buffer.data, 16, 12, surface))) return 0;
    for (int y = 0; y < 6; ++y)
        for (int x = 0; x < 4; ++x) {
            BYTE want = 11 * (y < 4 ? y + 2 : 13 + y - 4) + 2 + x;
            if (dst[4 * y + x] != want || surface[4 * y + x] != want) return 0;
        }
    return 1;
}
#endif
// Check the aggregate before any MF operation that may allocate a contiguous
// copy. A DXVA surface never enters this path.
static HRESULT sampleBounds(IMFSample *sample, DWORD count, Ptr<IMFMediaBuffer> &buffer,
                            uint64_t &bytes, DWORD &capacity) {
    if (!count || count > 8) return MF_E_INVALIDMEDIATYPE;
    bytes = 0;
    for (DWORD i = 0; i < count; ++i) {
        CHECK(sample->GetBufferByIndex(i, buffer.put()));
        DWORD current = 0;
        CHECK(buffer->GetCurrentLength(&current));
        CHECK(buffer->GetMaxLength(&capacity));
        if (!current || current > capacity || capacity > decode::kMaxAyuvBytes ||
            (bytes += current) > decode::kMaxAyuvBytes)
            return MF_E_INVALIDMEDIATYPE;
    }
    return S_OK;
}

static HRESULT boundedContiguous(IMFSample *sample, DWORD count, Ptr<IMFMediaBuffer> &buffer) {
    if (count == 1) return sample->GetBufferByIndex(0, buffer.put());
    uint64_t bytes;
    DWORD capacity, actual;
    CHECK(sampleBounds(sample, count, buffer, bytes, capacity));
    CHECK(mf().buffer(DWORD(bytes), buffer.put()));
    CHECK(sample->CopyToBuffer(buffer.p));
    CHECK(buffer->GetCurrentLength(&actual));
    return actual == bytes ? S_OK : MF_E_INVALIDMEDIATYPE;
}

static HRESULT copyDecoded(LRCodec &c, BYTE *dst, int cap, int *len, int64_t *sample_time,
                           int *width, int *height) {
    if (!c.codedW)
        return MF_E_INVALIDMEDIATYPE;
    *width = c.width; *height = c.height;
    *len = int(frameBytes(c.width, c.height));
    CHECK(c.decoded->GetSampleTime(sample_time));
    if (cap < *len)
        return MF_E_BUFFERTOOSMALL;
    Ptr<IMFMediaBuffer> bytes;
    DWORD count;
    CHECK(c.decoded->GetBufferCount(&count));
    if ((c.dxva || c.codec == LR_VIDEO_CODEC_AV1) && count != 1) return MF_E_INVALIDMEDIATYPE;
    CHECK(boundedContiguous(c.decoded.p, count, bytes));
    Ptr<IMFDXGIBuffer> surface;
    HRESULT query = bytes->QueryInterface(__uuidof(IMFDXGIBuffer), surface.out());
    if (SUCCEEDED(query)) {
        CHECK(copySurface(c, surface.p, dst));
        return LR_DXGI_FRAME;
    }
    if (query != E_NOINTERFACE || c.codec == LR_VIDEO_CODEC_AV1) return query;
    Ptr<IMF2DBuffer> twod;
    query = bytes->QueryInterface(__uuidof(IMF2DBuffer), twod.out());
    if (SUCCEEDED(query)) return copy2D(c, twod.p, dst);
    if (query != E_NOINTERFACE) return query;
    Ptr<IMF2DBuffer2> twod2;
    query = bytes->QueryInterface(__uuidof(IMF2DBuffer2), twod2.out());
    if (SUCCEEDED(query)) return copy2D(c, twod2.p, dst);
    if (query != E_NOINTERFACE) return query;
    BYTE *p;
    DWORD n;
    CHECK(bytes->Lock(&p, nullptr, &n));
    HRESULT hr = MF_E_INVALIDMEDIATYPE;
    if (n == frameBytes(c.codedW, c.codedH))
        hr = copyNV12(c, p, c.codedW, c.codedH, dst);
    else if (n == size_t(c.pitch) * (c.codedH + c.codedH / 2))
        hr = copyNV12(c, p, c.pitch, c.codedH, dst);
    CHECK(bytes->Unlock());
    return hr;
}

static HRESULT readPending(LRCodec &c, BYTE *dst, int cap, int *len, int64_t *sample_time,
                           int *width, int *height) {
    HRESULT hr = copyDecoded(c, dst, cap, len, sample_time, width, height);
    if (SUCCEEDED(hr)) ++c.transfers.cpu_frames;
    if (hr != MF_E_BUFFERTOOSMALL || cap >= *len)
        c.decoded.reset();
    return hr;
}

static HRESULT prepareOutput(LRCodec &c, const MFT_OUTPUT_STREAM_INFO &info, Ptr<IMFSample> &supplied,
                             std::shared_ptr<decode::AyuvSlot> &lease) {
    if (info.dwFlags & (MFT_OUTPUT_STREAM_PROVIDES_SAMPLES | MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES))
        return S_OK;
    const bool upload = c.software444();
    if ((c.surfaceMode && !upload) || (!c.enc && c.codec == LR_VIDEO_CODEC_AV1)) return MF_E_INVALIDMEDIATYPE;
    // StreamInfo specifies alignment in bytes. MFCreateAlignedMemoryBuffer takes a mask.
    if (info.cbAlignment > 8192 || (info.cbAlignment & (info.cbAlignment - 1)))
        return MF_E_INVALIDMEDIATYPE;
    const DWORD mask = info.cbAlignment ? info.cbAlignment - 1 : 0;
    uint64_t bytes = info.cbSize;
    Ptr<IMFMediaBuffer> buffer;
    if (upload) {
        // Before the first SPS the extension can still be configured for NV12.
        // The temporary destination must be large enough for packed output too.
        const uint64_t pitch = c.pitch < 0 ? -int64_t(c.pitch) : c.pitch;
        bytes = std::max(bytes, std::max(pitch, uint64_t(c.codedW) * 4) * c.codedH);
        if (!bytes) bytes = 4 * W * H;
        if (bytes > decode::kMaxAyuvBytes) return MF_E_INVALIDMEDIATYPE;
        for (auto &slot : c.ayuvPool) {
            if (slot.use_count() > 1) continue;
            if (!slot || slot->invalidated || slot->bytes != bytes || slot->alignment != mask) {
                slot.reset();
                auto fresh = std::make_shared<decode::AyuvSlot>();
                if (!fresh->reservation.reserve(c.budget, bytes + mask)) return E_OUTOFMEMORY;
                CHECK(mf().aligned(DWORD(bytes), mask, fresh->buffer.put()));
                fresh->bytes = DWORD(bytes);
                fresh->alignment = mask;
                slot = std::move(fresh);
            }
            lease = slot;
            break;
        }
        if (!lease) return DXGI_ERROR_WAS_STILL_DRAWING;
        CHECK(lease->buffer->SetCurrentLength(0));
    } else {
        if (!bytes) bytes = c.enc ? frameBytes(c.width, c.height)
                                  : uint64_t(c.pitch) * (c.codedH + c.codedH / 2);
        if (bytes > (16u << 20)) return E_INVALIDARG;
        CHECK(mf().aligned(bytes ? DWORD(bytes) : RAW, mask, buffer.put()));
    }
    CHECK(mf().sample(supplied.put()));
    return supplied->AddBuffer(upload ? lease->buffer.p : buffer.p);
}

// The 0x300 field is an enum. In particular NO_SAMPLE overlaps both FORMAT_CHANGE
// and STREAM_END. The pSample originally supplied by us is not output evidence.
static PumpStatus outputStatus(HRESULT hr, DWORD flags, DWORD status, bool sample, bool separate,
                               bool events, bool async) {
    const auto result = [=](PumpResult r, HRESULT code) -> PumpStatus {
        return {r, code, (flags & MFT_OUTPUT_DATA_BUFFER_INCOMPLETE) != 0, async};
    };
    if (status || (flags & ~(0x300u | MFT_OUTPUT_DATA_BUFFER_INCOMPLETE)))
        return result(PumpResult::Failed, E_UNEXPECTED);
    const DWORD state = flags & 0x300;
    if (hr == MF_E_TRANSFORM_STREAM_CHANGE)
        return result(PumpResult::FormatChanged, S_FALSE);
    if (hr == MF_E_TRANSFORM_NEED_MORE_INPUT)
        return result(PumpResult::NeedInput, S_FALSE);
    if (hr != S_OK) return result(PumpResult::Failed, FAILED(hr) ? hr : E_UNEXPECTED);
    if (state && separate) return result(PumpResult::Failed, E_UNEXPECTED);
    switch (state) {
    case MFT_OUTPUT_DATA_BUFFER_FORMAT_CHANGE:
        return result(PumpResult::FormatChanged, S_FALSE);
    case MFT_OUTPUT_DATA_BUFFER_STREAM_END:
        return result(PumpResult::StreamEnded, MF_E_END_OF_STREAM);
    case MFT_OUTPUT_DATA_BUFFER_NO_SAMPLE:
        return result(PumpResult::EventOnly, S_FALSE);
    }
    if (sample) return result(PumpResult::Picture, S_OK);
    if (events) return result(PumpResult::EventOnly, S_FALSE);
    return result(PumpResult::Failed, E_UNEXPECTED);
}

// One call consumes exactly one real asynchronous credit, including a stream
// change, a skipped sample or an error. INCOMPLETE never grants another credit.
static PumpStatus pumpOutput(LRCodec &c, Ptr<IMFSample> &sample, std::shared_ptr<decode::AyuvSlot> &lease) {
    HRESULT hr = c.poll();
    if (FAILED(hr)) return {PumpResult::Failed, hr};
    if (c.events.p && !c.has) return {PumpResult::NeedOutputCredit, S_FALSE};

    MFT_OUTPUT_STREAM_INFO info{};
    hr = c.m->GetOutputStreamInfo(c.out, &info);
    if (FAILED(hr)) return {PumpResult::Failed, hr};
    Ptr<IMFSample> supplied, provided;
    hr = prepareOutput(c, info, supplied, lease);
    if (FAILED(hr)) return {PumpResult::Failed, hr};
    MFT_OUTPUT_DATA_BUFFER o{};
    o.dwStreamID = c.out;
    o.pSample = supplied.p;
    DWORD status = 0;
    hr = c.m->ProcessOutput(0, 1, &o, &status);
    if (c.events.p) --c.has;
    const bool events = o.pEvents != nullptr;
    if (o.pEvents) o.pEvents->Release();
    // A different sample may still wrap our buffer. Retain the slot until
    // preparePicture can inspect the actual buffer and establish ownership.
    if (o.pSample != supplied.p) provided.p = o.pSample;
    // The Microsoft H.264 MFT reports NEW_STREAMS even on a size change
    // of stream zero. Accept that only after proving the topology unchanged.
    if (status == MFT_PROCESS_OUTPUT_STATUS_NEW_STREAMS &&
        (hr == MF_E_TRANSFORM_STREAM_CHANGE || (o.dwStatus & 0x300) == MFT_OUTPUT_DATA_BUFFER_FORMAT_CHANGE)) {
        DWORD inputs = 0, outputs = 0;
        if (SUCCEEDED(c.m->GetStreamCount(&inputs, &outputs)) && inputs == 1 && outputs == 1) {
            DWORD in = 0, out = 0;
            const HRESULT ids = c.m->GetStreamIDs(1, &in, 1, &out);
            if ((ids == E_NOTIMPL || SUCCEEDED(ids)) && in == c.in && out == c.out)
                status = 0;
        }
    }
    auto result = outputStatus(hr, o.dwStatus, status, o.pSample, provided.p, events, c.events.p);
    if (o.dwStreamID != c.out)
        return {PumpResult::Failed, E_UNEXPECTED, result.incomplete, result.consumedCredit};
    if (result.result == PumpResult::FormatChanged) {
        // Release the old sample before the MFT is asked to change its pool.
        supplied.reset();
        provided.reset();
        lease.reset();
        if ((c.enc && !c.p010) || ++c.formatChanges > 4)
            return {PumpResult::Failed, MF_E_INVALIDMEDIATYPE, result.incomplete, result.consumedCredit};
        if (c.enc) {
            Ptr<IMFMediaType> compressed;
            hr = type(compressed.put(), c, true);
            if (SUCCEEDED(hr)) hr = setP010EncoderOutput(c, compressed.p);
        } else {
            hr = c.setDecodedType();
        }
        if (FAILED(hr)) {
            const auto reason = hr == MF_E_NO_MORE_TYPES || hr == MF_E_INVALIDMEDIATYPE
                ? PumpResult::UnsupportedOutput : PumpResult::Failed;
            return {reason, hr, result.incomplete, result.consumedCredit};
        }
    } else if (result.result == PumpResult::Picture) {
        auto &owner = provided.p ? provided : supplied;
        std::swap(sample.p, owner.p);
        c.formatChanges = 0;
    }
    return result;
}

static HRESULT nextSample(LRCodec *c, Ptr<IMFSample> &sample) {
    if (c->consumer == LRCodec::Consumer::Private) return MF_E_INVALIDREQUEST;
    c->consumer = LRCodec::Consumer::Ordinary;
    if (sample.p) return S_OK; // byte API size probe kept its output
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::milliseconds(2);
    for (int calls = 0; calls < 4; ++calls) {
        std::shared_ptr<decode::AyuvSlot> lease;
        const auto s = pumpOutput(*c, sample, lease);
        if (s.result != PumpResult::FormatChanged || c->events.p ||
            std::chrono::steady_clock::now() >= deadline)
            return s.hr;
    }
    return S_FALSE;
}
extern "C" int32_t lr_pop(LRCodec *c, uint8_t *dst, int cap, int *len, int64_t *sample_time,
                          int *width, int *height) {
    *len = *width = *height = 0;
    if (c->ayuv || (c->p010 && !c->enc)) return MF_E_INVALIDREQUEST;
    Ptr<IMFSample> encoded;
    HRESULT hr = nextSample(c, c->enc ? encoded : c->decoded);
    if (hr != S_OK) return hr;
    if (!c->enc) return readPending(*c, dst, cap, len, sample_time, width, height);
    CHECK(encoded->GetSampleTime(sample_time));
    Ptr<IMFMediaBuffer> bytes;
    DWORD count;
    CHECK(encoded->GetBufferCount(&count));
    CHECK(boundedContiguous(encoded.p, count, bytes));
    BYTE *p;
    DWORD n;
    CHECK(bytes->Lock(&p, nullptr, &n));
    bool ok = n > 0 && n <= (DWORD)cap;
    if (ok) memcpy(dst, p, n);
    bytes->Unlock();
    if (!ok) return MF_E_BUFFERTOOSMALL;
    *len = n;
    return S_OK;
}

void decode::convertAyuvToRgba(const uint8_t *scan0, int pitch, int x, int y, int width, int height,
                               LRColorMatrix matrix, LRColorRange range, uint8_t *rgba) {
    if (!rgba || width <= 0 || height <= 0 || x < 0 || y < 0 ||
        x > 4096 - width || y > 2304 - height) return;
    const AyuvReadView view{scan0, pitch, uint32_t(x + width), uint32_t(y + height),
                            uint32_t(x), uint32_t(y), uint32_t(width), uint32_t(height), matrix, range};
    if (validAyuvView(view)) convertAyuvScalar(view, rgba);
}

static HRESULT surfaceMetadata(const LRCodec &c, IMFSample *sample, DWORD &count, int64_t &time) {
    if (!c.codedW || c.outputAYUV != c.ayuv || uint32_t(c.width) > c.maxWidth ||
        uint32_t(c.height) > c.maxHeight || uint32_t(c.codedW) > c.maxWidth + 256 ||
        uint32_t(c.codedH) > std::min(c.maxHeight + 256, 2304u))
        return MF_E_INVALIDMEDIATYPE;
    CHECK(sample->GetBufferCount(&count));
    if (!count || count > 8 || (c.dxva && count != 1)) return MF_E_INVALIDMEDIATYPE;
    UINT32 interlaced = 0;
    const HRESULT hr = sample->GetUINT32(MFSampleExtension_Interlaced, &interlaced);
    if ((FAILED(hr) && (hr != MF_E_ATTRIBUTENOTFOUND || c.mixedInterlace)) || interlaced)
        return MF_E_INVALIDMEDIATYPE;
    return sample->GetSampleTime(&time);
}

static HRESULT preparePicture(LRCodec &c, Ptr<IMFSample> &sample, SoftPicture &picture) {
    DWORD count;
    CHECK(surfaceMetadata(c, sample.p, count, picture.pts100ns));
    auto &layout = picture.layout;
    layout = {c.codedW, c.codedH, c.pitch, c.apX, c.apY, c.width, c.height, c.matrix, c.range};
    if (!c.outputAYUV || !decode::validAyuvLayout(layout, c.maxWidth, c.maxHeight))
        return MF_E_INVALIDMEDIATYPE;
    const uint64_t tight = uint64_t(c.codedW) * c.codedH * 4;
    picture.budget = c.budget;
    Ptr<IMFMediaBuffer> buffer;
    uint64_t bytes = 0;
    DWORD capacity = 0;
    CHECK(sampleBounds(sample.p, count, buffer, bytes, capacity));
    if (bytes < tight) return MF_E_INVALIDMEDIATYPE;
    if (count > 1) {
        // Only an exactly tight split image has a known contiguous representation.
        if (bytes != tight || c.pitch != 4 * c.codedW) return MF_E_INVALIDMEDIATYPE;
        if (!picture.reservation.reserve(c.budget, bytes)) return E_OUTOFMEMORY;
        CHECK(mf().buffer(DWORD(bytes), buffer.put()));
        CHECK(sample->CopyToBuffer(buffer.p));
        DWORD current = 0;
        CHECK(buffer->GetCurrentLength(&current));
        if (current != bytes) return MF_E_INVALIDMEDIATYPE;
        picture.cpuRowCopyBytes = current;
        picture.storage = SoftOutputStorage::OwnedContiguous;
        picture.slot.reset();
    } else {
        if (picture.slot && picture.slot->buffer.p != buffer.p) {
            Ptr<IUnknown> supplied, actual;
            CHECK(picture.slot->buffer->QueryInterface(IID_IUnknown, supplied.out()));
            CHECK(buffer->QueryInterface(IID_IUnknown, actual.out()));
            if (supplied.p != actual.p) picture.slot.reset();
        }
        if (!picture.slot && !picture.reservation.reserve(c.budget, capacity)) return E_OUTOFMEMORY;
        picture.storage = picture.slot ? SoftOutputStorage::CallerProvided : SoftOutputStorage::MftProvided;
        picture.sample = {std::exchange(sample.p, nullptr), [](IMFSample *p) { p->Release(); }};
    }
    picture.buffer = {std::exchange(buffer.p, nullptr), [](IMFMediaBuffer *p) { p->Release(); }};
    return S_OK;
}

static PumpStatus popPicture(LRCodec *c, SoftPicture &out, LRCodec::Consumer consumer) {
    if (!c || out.buffer || out.sample) return {PumpResult::Failed, E_INVALIDARG};
    if (!c->software444() || (c->consumer != LRCodec::Consumer::None && c->consumer != consumer))
        return {PumpResult::Failed, MF_E_INVALIDREQUEST};
    c->consumer = consumer;
    SoftPicture fresh;
    Ptr<IMFSample> sample;
    auto status = pumpOutput(*c, sample, fresh.slot);
    if (status.result != PumpResult::Picture) return status;
    status.hr = preparePicture(*c, sample, fresh);
    if (SUCCEEDED(status.hr)) out = std::move(fresh);
    else status.result = status.hr == MF_E_INVALIDMEDIATYPE ? PumpResult::UnsupportedOutput : PumpResult::Failed;
    return status;
}

PumpStatus decode::popSoftwarePicture(LRCodec *c, SoftPicture &out) {
    return popPicture(c, out, LRCodec::Consumer::Private);
}

static HRESULT lockedRead(const decode::AyuvLayout &layout, IMFMediaBuffer *buffer,
                          const std::shared_ptr<decode::PixelBudget> &budget, uint64_t &copied,
                          decode::AyuvReadFn read, void *opaque, const SoftPicture *picture) {
    if (!buffer || !read) return E_INVALIDARG;
    if (picture && picture->invalidated) return MF_E_INVALIDREQUEST;
    if (!decode::validAyuvLayout(layout)) return MF_E_INVALIDMEDIATYPE;
    const DWORD row = 4u * layout.codedW;
    const DWORD tight = row * layout.codedH;
    Ptr<IMF2DBuffer2> two;
    Ptr<IMF2DBuffer> one;
    HRESULT hr = buffer->QueryInterface(__uuidof(IMF2DBuffer2), two.out());
    if (hr == E_NOINTERFACE) hr = buffer->QueryInterface(__uuidof(IMF2DBuffer), one.out());
    if (hr != E_NOINTERFACE) CHECK(hr);

    BYTE *scan0 = nullptr, *start = nullptr;
    LONG pitch = 0;
    DWORD length = 0;
    decode::PixelReservation reservation;
    std::unique_ptr<BYTE[]> copy;
    if (two.p) {
        CHECK(two->Lock2DSize(MF2DBuffer_LockFlags_Read, &scan0, &pitch, &start, &length));
    } else if (one.p) {
        // IMF2DBuffer::Lock2D has no physical bounds. The canonical copy
        // normalizes both direction and padding without exposing native rows.
        CHECK(one->GetContiguousLength(&length));
        if (length != tight) return MF_E_INVALIDMEDIATYPE;
        if (!reservation.reserve(budget, length)) return E_OUTOFMEMORY;
        copy.reset(new (std::nothrow) BYTE[length]);
        if (!copy) return E_OUTOFMEMORY;
        CHECK(one->ContiguousCopyTo(copy.get(), length));
        copied += length;
        start = scan0 = copy.get();
        pitch = LONG(row);
    } else {
        DWORD capacity = 0;
        CHECK(buffer->Lock(&start, &capacity, &length));
        if (length > capacity || capacity > decode::kMaxAyuvBytes) length = 0;
        pitch = length == tight ? (layout.pitch < 0 ? -LONG(row) : LONG(row)) : layout.pitch;
        // A plain Lock returns the start of storage, not necessarily logical row zero.
        const uint64_t offset = pitch < 0 ? uint64_t(-int64_t(pitch)) * (layout.codedH - 1) : 0;
        if (start && offset < length && uintptr_t(start) <= UINTPTR_MAX - offset)
            scan0 = start + offset;
    }
    decode::AyuvReadView view;
    hr = decode::makeAyuvReadView(layout, scan0, pitch, start, length, view)
        ? read(opaque, view) : MF_E_INVALIDMEDIATYPE;
    const HRESULT unlock = two.p ? two->Unlock2D() : one.p ? S_OK : buffer->Unlock();
    if (FAILED(unlock)) {
        if (picture) {
            picture->invalidated = true;
            if (picture->slot) picture->slot->invalidated = true;
        }
        return unlock;
    }
    return hr;
}

int32_t decode::withLockedAyuv(const SoftPicture &picture, AyuvReadFn read, void *opaque) {
    return lockedRead(picture.layout, picture.buffer.get(), picture.budget, picture.cpuRowCopyBytes,
                      read, opaque, &picture);
}

landremote::decoder::AyuvUploader::~AyuvUploader() {
    for (auto *slot : pool)
        if (slot) slot->Release();
}

int32_t decode::AyuvUploader::upload(ID3D11DeviceContext *context, IMFMediaBuffer *buffer,
                                     const AyuvLayout &c, int64_t time, LRDecodedSurface *out,
                                     AyuvConvertFn convert, const SoftPicture *picture) {
    if (!context || !buffer || !out || out->texture || out->sample || out->upload) return E_INVALIDARG;
    if (!validAyuvLayout(c)) return MF_E_INVALIDMEDIATYPE;
    if (!budget) budget = picture ? picture->budget : std::make_shared<PixelBudget>();
    if (picture && picture->budget != budget) return MF_E_INVALIDREQUEST;
    const size_t bytes = size_t(4) * c.width * c.height;
    for (auto &slot : pool) {
        if (!slot) {
            slot = new (std::nothrow) LRUploadSlot;
            if (!slot) return E_OUTOFMEMORY;
        }
        if (slot->refs.load(std::memory_order_acquire) != 1) continue;
        D3D11_TEXTURE2D_DESC desc{};
        if (slot->texture.p) slot->texture->GetDesc(&desc);
        if (desc.Width != UINT(c.width) || desc.Height != UINT(c.height)) {
            slot->texture.reset();
            slot->reservation.reset();
            PixelReservation fresh;
            if (!fresh.reserve(budget, bytes)) return E_OUTOFMEMORY;
            desc.Width = c.width;
            desc.Height = c.height;
            desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
            desc.Usage = D3D11_USAGE_DEFAULT;
            desc.Format = DXGI_FORMAT_R8G8B8A8_UNORM;
            desc.BindFlags = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
            Ptr<ID3D11Device> device;
            context->GetDevice(device.put());
            CHECK(device->CreateTexture2D(&desc, nullptr, slot->texture.put()));
            slot->reservation = std::move(fresh);
        }
        if (bytes > capacity) {
            rgba.reset();
            capacity = 0;
            scratch.reset();
            PixelReservation fresh;
            if (!fresh.reserve(budget, bytes)) return E_OUTOFMEMORY;
            rgba.reset(new (std::nothrow) BYTE[bytes]);
            if (!rgba) return E_OUTOFMEMORY;
            scratch = std::move(fresh);
            capacity = bytes;
        }
        using Clock = std::chrono::steady_clock;
        struct Convert {
            AyuvConvertFn run;
            uint8_t *pixels;
            uint64_t us = 0;
        } job{convert ? convert : convertAyuvScalar, rgba.get()};
        auto read = [](void *opaque, const AyuvReadView &view) -> int32_t {
            auto &job = *static_cast<Convert *>(opaque);
            const auto start = Clock::now();
            job.run(view, job.pixels);
            job.us = std::chrono::duration_cast<std::chrono::microseconds>(Clock::now() - start).count();
            return S_OK;
        };
        uint64_t copied = 0;
        CHECK(lockedRead(c, buffer, budget, copied, read, &job, picture));
        const auto start = Clock::now();
        context->UpdateSubresource(slot->texture.p, 0, nullptr, rgba.get(), c.width * 4, 0);
        if (picture) {
            picture->uploadCpuUs = std::chrono::duration_cast<std::chrono::microseconds>(Clock::now() - start).count();
            picture->cpuRowCopyBytes += copied;
            picture->convertUs = job.us;
        }
        slot->refs.fetch_add(1, std::memory_order_relaxed);
        slot->texture->AddRef();
        *out = {nullptr, slot->texture.p, 0, 0, 0, c.width, c.height, time,
                LR_COLOR_MATRIX_RGB, LR_COLOR_RANGE_FULL, slot};
        return S_OK;
    }
    return DXGI_ERROR_WAS_STILL_DRAWING;
}

#ifdef LANDREMOTE_OWN_WINDOW_TEST
static thread_local int testOutstandingLeases = 0;
static thread_local bool testSystemSample = false;
extern "C" int lr_test_outstanding_leases() { return testOutstandingLeases; }
extern "C" void lr_test_next_system_sample() { testSystemSample = true; }
#endif
int32_t decode::uploadSoftwarePicture(LRCodec *c, const SoftPicture &picture, LRDecodedSurface *out,
                                      AyuvConvertFn convert) {
    if (!c || !c->software444() || picture.budget != c->budget) return MF_E_INVALIDREQUEST;
    CHECK(c->uploader.upload(c->context.p, picture.buffer.get(), picture.layout, picture.pts100ns,
                             out, convert, &picture));
    ++c->transfers.uploaded_frames;
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    ++testOutstandingLeases;
#endif
    return S_OK;
}

static HRESULT popSurface(LRCodec *c, LRDecodedSurface *out) {
    if (!c || !out || out->sample || out->texture || out->upload) return E_INVALIDARG;
    if (!c->surfaceMode || (!c->dxva && !c->software444())) return MF_E_INVALIDREQUEST;
    if (c->software444()) {
        SoftPicture picture;
        const auto s = popPicture(c, picture, LRCodec::Consumer::Ordinary);
        if (s.result != PumpResult::Picture) return s.hr;
        return decode::uploadSoftwarePicture(c, picture, out);
    }
    HRESULT hr = nextSample(c, c->decoded);
    if (hr != S_OK) return hr;
    Ptr<IMFSample> sample;
    std::swap(sample.p, c->decoded.p);
    if (c->p010) {
        if (!c->outputP010) return MF_E_INVALIDMEDIATYPE;
        if (!c->codedW) {
            Ptr<IMFMediaType> mt;
            CHECK(c->m->GetOutputCurrentType(c->out, mt.put()));
            CHECK(c->readDecodedLayout(mt.p, false, true));
        }
    }
    DWORD count;
    int64_t time;
    CHECK(surfaceMetadata(*c, sample.p, count, time));
    Ptr<IMFMediaBuffer> buffer;
    CHECK(sample->GetBufferByIndex(0, buffer.put()));
    Ptr<IMFDXGIBuffer> dxgi;
    Ptr<ID3D11Texture2D> texture;
    UINT slice;
    D3D11_TEXTURE2D_DESC desc{};
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    if (testSystemSample) {
        testSystemSample = false;
        CHECK(mf().buffer(16, buffer.put())); // exercise the real IMFDXGIBuffer QI failure
    }
#endif
    CHECK(buffer->QueryInterface(__uuidof(IMFDXGIBuffer), dxgi.out()));
    CHECK(decodedTexture(*c, dxgi.p, texture, slice, desc));
    *out = {sample.p, texture.p, slice, c->apX, c->apY, c->width, c->height, time, c->matrix, c->range, nullptr};
    sample.p = nullptr;
    texture.p = nullptr;
    ++c->transfers.leased_frames;
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    ++testOutstandingLeases;
#endif
    return S_OK;
}
extern "C" int32_t lr_pop_surface(LRCodec *c, LRDecodedSurface *out) {
    if (c && c->p010) return MF_E_INVALIDREQUEST;
    return popSurface(c, out);
}
extern "C" int32_t lr_pop_surface_v2(LRCodec *c, LRDecodedSurface *out, LRDecodedColorV1 *color) {
    if (!out || !color) return E_POINTER;
    if (out->sample || out->texture || out->upload) return E_INVALIDARG;
    *out = {};
    if (color->size < sizeof(*color) || color->version != 1) return E_INVALIDARG;
    *color = {sizeof(*color), 1};
    if (!c) return E_POINTER;
    if (!c->p010 || !c->dxva || !c->surfaceMode || c->enc) return MF_E_INVALIDREQUEST;
    const HRESULT hr = popSurface(c, out);
    if (hr == S_OK)
        *color = {sizeof(*color), 1, LR_PIX_P010, 10, 9, 16, 9, 1, c->outputGeneration};
    return hr;
}
extern "C" void lr_release_surface(LRDecodedSurface *lease) {
    if (!lease) return;
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    if (lease->texture) --testOutstandingLeases;
#endif
    if (lease->texture) lease->texture->Release();
    if (lease->sample) lease->sample->Release();
    if (lease->upload) lease->upload->Release();
    *lease = {};
}
extern "C" void lr_decode_transfers(const LRCodec *c, LRDecodeTransfers *out) {
    *out = c->transfers;
}
extern "C" int32_t lr_header(LRCodec *c, uint8_t *bytes, int cap, int *len) {
    Ptr<IMFMediaType> mt;
    CHECK(c->m->GetOutputCurrentType(c->out, mt.put()));
    UINT32 n = 0;
    HRESULT hr = mt->GetBlob(MF_MT_MPEG_SEQUENCE_HEADER, bytes, cap, &n);
    *len = n;
    return hr == MF_E_ATTRIBUTENOTFOUND ? S_FALSE : hr;
}

namespace {
// Only the tracked sample can return its surface. The callback owns no
// reference to the encoder and may safely run after codec teardown.
struct P010Input final : IMFAsyncCallback {
    LONG refs = 1;
    Ptr<ID3D11Texture2D> texture;
    std::atomic<bool> busy{false};
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid, void **out) override {
        if (!out) return E_POINTER;
        *out = nullptr;
        if (iid != IID_IUnknown && iid != __uuidof(IMFAsyncCallback)) return E_NOINTERFACE;
        *out = static_cast<IMFAsyncCallback *>(this);
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&refs); }
    ULONG STDMETHODCALLTYPE Release() override {
        auto n = InterlockedDecrement(&refs);
        if (!n) delete this;
        return n;
    }
    HRESULT STDMETHODCALLTYPE GetParameters(DWORD *, DWORD *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE Invoke(IMFAsyncResult *) override {
        busy.store(false, std::memory_order_release);
        return S_OK;
    }
};

struct P010Transform final : LRGPUEncoder {
    using LRGPUEncoder::LRGPUEncoder;
    std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec{nullptr, lr_free_codec};
    Ptr<P010Input> surfaces[3];
    Ptr<IMFSample> pending;

    HRESULT initialize(IMFActivate *activation, const LRRateSpecV1 &rate) {
        codec.reset(new(std::nothrow) LRCodec);
        if (!codec) return E_OUTOFMEMORY;
        codec->codec = spec.codec;
        codec->enc = codec->hardware = codec->p010 = true;
        codec->width = spec.width;
        codec->height = spec.height;
        codec->fps = spec.fps;
        CHECK(setup(codec.get(), activation, false, false, device.p,
                    rate.target_bps, rate.peak_bps, {}, &rate));
        D3D11_TEXTURE2D_DESC desc{};
        desc.Width = spec.width;
        desc.Height = spec.height;
        desc.ArraySize = desc.MipLevels = desc.SampleDesc.Count = 1;
        desc.Format = DXGI_FORMAT_P010;
        desc.Usage = D3D11_USAGE_DEFAULT;
        for (auto &surface : surfaces) {
            surface.p = new(std::nothrow) P010Input;
            if (!surface.p) return E_OUTOFMEMORY;
            CHECK(device->CreateTexture2D(&desc, nullptr, surface->texture.put()));
        }
        return S_OK;
    }

    P010Input *available() const {
        for (auto &surface : surfaces)
            if (!surface->busy.load(std::memory_order_acquire)) return surface.p;
        return nullptr;
    }
    bool credit() override { return codec && codec->needs && available(); }
    HRESULT push(ID3D11Texture2D *texture, int64_t ts, bool key) override {
        CHECK(codec->poll());
        P010Input *input = available();
        if (!input || !codec->needs) return S_FALSE;
        Ptr<LRTrackedSample> tracked;
        Ptr<IMFSample> sample;
        Ptr<IMFMediaBuffer> buffer;
        CHECK(mf().tracked(tracked.put()));
        CHECK(tracked->QueryInterface(IID_PPV_ARGS(sample.put())));
        CHECK(mf().surface(__uuidof(ID3D11Texture2D), input->texture.p, 0, FALSE, buffer.put()));
        CHECK(buffer->SetCurrentLength(spec.width * spec.height * 3));
        CHECK(sample->AddBuffer(buffer.p));
        CHECK(sample->SetSampleTime(ts));
        CHECK(sample->SetSampleDuration(10000000 / spec.fps));
        CHECK(tracked->SetAllocator(input, nullptr));
        input->busy.store(true, std::memory_order_release);
        codec->context->CopyResource(input->texture.p, texture);
        CHECK(device->GetDeviceRemovedReason());
        if (key && codec->inputAccepted) CHECK(codec->option(CODECAPI_AVEncVideoForceKeyFrame, 1));
        const HRESULT hr = codec->m->ProcessInput(codec->in, sample.p, 0);
        if (hr == MF_E_NOTACCEPTING) return S_FALSE;
        if (hr != S_OK) return FAILED(hr) ? hr : E_UNEXPECTED;
        --codec->needs;
        codec->inputAccepted = true;
        return S_OK;
    }

    HRESULT pop(uint8_t *dst, uint32_t cap, uint32_t *n, int64_t *ts) override {
        const HRESULT hr = nextSample(codec.get(), pending);
        if (hr != S_OK) return hr;
        DWORD length = 0, count = 0;
        CHECK(pending->GetTotalLength(&length));
        if (!length || length > maxAU) return MF_E_INVALIDMEDIATYPE;
        *n = length;
        if (length > cap) return MF_E_BUFFERTOOSMALL;
        CHECK(pending->GetSampleTime(ts));
        CHECK(pending->GetBufferCount(&count));
        Ptr<IMFMediaBuffer> bytes;
        CHECK(boundedContiguous(pending.p, count, bytes));
        BYTE *data = nullptr;
        DWORD actual = 0;
        CHECK(bytes->Lock(&data, nullptr, &actual));
        if (actual == length && data) memcpy(dst, data, length);
        CHECK(bytes->Unlock());
        pending.reset();
        return actual == length && data ? S_OK : E_UNEXPECTED;
    }
    HRESULT header(uint8_t *dst, uint32_t cap, uint32_t *n) override {
        if (spec.codec == LR_VIDEO_CODEC_AV1) return S_OK;
        int length = 0;
        const HRESULT hr = lr_header(codec.get(), dst, std::min(cap, maxAU), &length);
        if (hr == S_OK) *n = length;
        return hr;
    }
    HRESULT stop(uint32_t timeout) override {
        pending.reset();
        LRCodec *c = codec.release();
        if (!c) return S_OK;
        // A queue that cannot fence is quarantined by LRCodec::shutdown.
        if (!c->shutdown(timeout)) return HRESULT_FROM_WIN32(ERROR_TIMEOUT);
        delete c;
        return S_OK;
    }
};
} // namespace

extern "C" int32_t lr_mf_open_gpu_encoder_v1(void *device, const LRVideoSpecV1 *spec,
                                             const LRRateSpecV1 *rate, LRGPUEncoder **out) {
    CHECK(LRGPUEncoder::validate(device, spec, rate, out));
    auto d = static_cast<ID3D11Device *>(device);
    CHECK(checkSurfaceDevice(d));
    if (!mf().deviceManager || !mf().surface || !mf().tracked) return DXGI_ERROR_UNSUPPORTED;
    MFT_REGISTER_TYPE_INFO raw{MFMediaType_Video, MFVideoFormat_P010};
    MFT_REGISTER_TYPE_INFO coded{MFMediaType_Video, codedType(spec->codec)};
    IMFActivate **list = nullptr;
    UINT32 count = 0;
    CHECK(mf().enumerate(MFT_CATEGORY_VIDEO_ENCODER, MFT_ENUM_FLAG_HARDWARE,
                         &raw, &coded, &list, &count));
    HRESULT hr = MF_E_TOPO_CODEC_NOT_FOUND;
    for (UINT32 i = 0; i < count; ++i) {
        std::unique_ptr<P010Transform> encoder(new(std::nothrow) P010Transform(d, *spec));
        if (!encoder) { hr = E_OUTOFMEMORY; break; }
        hr = encoder->initialize(list[i], *rate);
        if (hr == S_OK) {
            *out = encoder.release();
            break;
        }
    }
    for (UINT32 i = 0; i < count; ++i) list[i]->Release();
    CoTaskMemFree(list);
    return hr;
}
