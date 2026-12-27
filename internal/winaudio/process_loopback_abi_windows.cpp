//go:build windows && cgo && !landremote_no_process_loopback

#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <audioclient.h>
#include <mmdeviceapi.h>
#include <algorithm>
#include <atomic>
#include <cmath>
#include <cstddef>
#include <cstring>
#include <new>
#include "process_loopback_abi_windows.h"

// The bundled MinGW SDKs declare the asynchronous COM interfaces, but not
// the process activation payload. Keep this wire layout private even on SDKs
// which do define the public structures.
#if __has_include(<audioclientactivationparams.h>) && defined(NTDDI_WIN10_FE) && NTDDI_VERSION >= NTDDI_WIN10_FE
#include <audioclientactivationparams.h>
#define LR_HAS_PROCESS_SDK
#endif
#ifndef VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK
#define VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK L"VAD\\Process_Loopback"
#endif

namespace lr_process_abi {
constexpr UINT32 process = 1, exclude_tree = 1;
struct AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS {
    DWORD pid;
    UINT32 mode;
};
struct AUDIOCLIENT_ACTIVATION_PARAMS {
    UINT32 type;
    AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS params;
};
using P = AUDIOCLIENT_ACTIVATION_PARAMS;
using Tree = AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS;
static_assert(sizeof(Tree) == 8 && alignof(Tree) == 4);
static_assert(sizeof(P) == 12 && alignof(P) == 4 && offsetof(P, type) == 0);
static_assert(offsetof(P, params) + offsetof(Tree, pid) == 4);
static_assert(offsetof(P, params) + offsetof(Tree, mode) == 8);
#ifdef LR_HAS_PROCESS_SDK
using SDK = ::AUDIOCLIENT_ACTIVATION_PARAMS;
using SDKTree = ::AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS;
static_assert(sizeof(P) == sizeof(SDK) && alignof(P) == alignof(SDK));
static_assert(sizeof(Tree) == sizeof(SDKTree) && alignof(Tree) == alignof(SDKTree));
static_assert(offsetof(SDK, ActivationType) == 0 && offsetof(SDK, ProcessLoopbackParams) == 4);
static_assert(offsetof(SDKTree, TargetProcessId) == 0 && offsetof(SDKTree, ProcessLoopbackMode) == 4);
static_assert(process == AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK);
static_assert(exclude_tree == PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE);
#endif
} // namespace lr_process_abi

#ifdef _WIN64
static_assert(sizeof(BLOB) == 16 && alignof(BLOB) == 8 && offsetof(BLOB, pBlobData) == 8);
static_assert(sizeof(PROPVARIANT) == 24 && alignof(PROPVARIANT) == 8 && offsetof(PROPVARIANT, blob) == 8);
#endif
static_assert(sizeof(lr_capture_error) == 12 && alignof(lr_capture_error) == 4);
static_assert(sizeof(lr_capture_packet) == 24 && alignof(lr_capture_packet) == 8);
static_assert(offsetof(lr_capture_packet, device_position) == 8 && offsetof(lr_capture_packet, qpc_100ns) == 16);
static_assert(uint32_t(AUDCLNT_E_UNSUPPORTED_FORMAT) == LR_PROCESS_UNSUPPORTED_FORMAT);

namespace {
// Even an invalid call must not leave stale packet data or a caller-owned
// handle in an otherwise valid output slot.
template<class T>
bool clear_outputs(T *out, lr_capture_error *error) {
    if (out)
        *out = {};
    if (error)
        *error = {};
    return out && error;
}

int fail(lr_capture_error *error, uint32_t stage, HRESULT hr, int code = LR_AUDIO_ERR) {
    *error = {stage, uint32_t(hr), 0};
    if (hr == E_ACCESSDENIED || hr == HRESULT_FROM_WIN32(ERROR_ACCESS_DISABLED_BY_POLICY))
        return LR_AUDIO_ACCESS_DENIED;
    if (hr == AUDCLNT_E_DEVICE_INVALIDATED || hr == AUDCLNT_E_RESOURCES_INVALIDATED ||
        hr == AUDCLNT_E_DEVICE_IN_USE || hr == AUDCLNT_E_SERVICE_NOT_RUNNING)
        return LR_AUDIO_DEVICE_INVALIDATED;
    if (stage == LR_PROCESS_INITIALIZE && hr == AUDCLNT_E_UNSUPPORTED_FORMAT)
        return LR_AUDIO_UNSUPPORTED;
    return code;
}

using ActivateFn = HRESULT (WINAPI *)(LPCWSTR, REFIID, PROPVARIANT *,
                                     IActivateAudioInterfaceCompletionHandler *,
                                     IActivateAudioInterfaceAsyncOperation **);

template<typename Fn>
Fn function_pointer(FARPROC address) {
    Fn fn;
    static_assert(sizeof(fn) == sizeof(address));
    std::memcpy(&fn, &address, sizeof(address));
    return fn;
}

#ifdef LR_AUDIO_MEDIATEST
thread_local lr_process_fixture fixture{};
thread_local bool installed = false;
bool media_test_enabled() {
    wchar_t value[2]{};
    return GetEnvironmentVariableW(L"LR_AUDIO_MEDIATEST", value, 2) == 1 && value[0] == L'1';
}
HRESULT WINAPI test_submit(LPCWSTR, REFIID, PROPVARIANT *, IActivateAudioInterfaceCompletionHandler *,
                           IActivateAudioInterfaceAsyncOperation **);
#endif

struct ProcessAPI {
    DWORD build = 0;
    ActivateFn activate = nullptr;
    HRESULT hr = S_OK;

    ProcessAPI() {
        using GetVersionFn = LONG (WINAPI *)(OSVERSIONINFOW *);
        HMODULE nt = GetModuleHandleW(L"ntdll.dll");
        auto version = nt ? function_pointer<GetVersionFn>(GetProcAddress(nt, "RtlGetVersion")) : nullptr;
        OSVERSIONINFOW info{};
        info.dwOSVersionInfoSize = sizeof(info);
        if (!version || version(&info) < 0 || info.dwBuildNumber < 20348) {
            hr = HRESULT_FROM_WIN32(ERROR_OLD_WIN_VERSION);
            return;
        }
        build = info.dwBuildNumber;
        // Keep a process-lifetime reference. An abandoned handler can be
        // released by Windows long after its originating epoch has gone.
        HMODULE mm = LoadLibraryExW(L"Mmdevapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
        if (mm)
            activate = function_pointer<ActivateFn>(GetProcAddress(mm, "ActivateAudioInterfaceAsync"));
        if (!activate)
            hr = HRESULT_FROM_WIN32(GetLastError());
    }
};

int resolve(ActivateFn &activate, lr_capture_error *error) {
    bool experimental = false;
#ifdef LR_AUDIO_MEDIATEST
    experimental = media_test_enabled();
    if (installed) {
        // A fixture must never fall through to a real activation.
        if (!experimental)
            return fail(error, LR_PROCESS_LOADER, E_ACCESSDENIED);
        if (fixture.fault_stage == LR_PROCESS_LOADER)
            return fail(error, LR_PROCESS_LOADER, HRESULT(fixture.fault_hr), LR_AUDIO_UNSUPPORTED);
        activate = test_submit;
        return LR_AUDIO_OK;
    }
#endif
    static const ProcessAPI api;
    if (!api.build || (api.build < 20438 && !experimental))
        return fail(error, LR_PROCESS_VERSION, HRESULT_FROM_WIN32(ERROR_OLD_WIN_VERSION), LR_AUDIO_UNSUPPORTED);
    if (!api.activate)
        return fail(error, LR_PROCESS_LOADER, api.hr, LR_AUDIO_UNSUPPORTED);
    activate = api.activate;
    return LR_AUDIO_OK;
}

std::atomic<unsigned> live_handlers{0};

// Windows owns a COM reference until completion and release of the operation.
// No operation, capture object or Go pointer is reachable from the callback.
class ActivationHandler final : public IActivateAudioInterfaceCompletionHandler {
    std::atomic<ULONG> refs{1};
    IUnknown *marshaler = nullptr;
    ~ActivationHandler() {
        if (marshaler)
            marshaler->Release();
        if (completed)
            CloseHandle(completed);
        CoTaskMemFree(variant.blob.pBlobData);
        --live_handlers;
    }
  public:
    HANDLE completed = nullptr;
    PROPVARIANT variant{};
    std::atomic<bool> notified{false}, abandoned{false};

    int prepare(lr_capture_error *error) {
#ifdef LR_AUDIO_MEDIATEST
        if (installed && (fixture.fault_stage == LR_PROCESS_HANDLER || fixture.fault_stage == LR_PROCESS_FTM))
            return fail(error, fixture.fault_stage, HRESULT(fixture.fault_hr));
#endif
        completed = CreateEventW(nullptr, TRUE, FALSE, nullptr);
        if (!completed)
            return fail(error, LR_PROCESS_HANDLER, HRESULT_FROM_WIN32(GetLastError()));
        HRESULT hr = CoCreateFreeThreadedMarshaler(this, &marshaler);
        if (FAILED(hr))
            return fail(error, LR_PROCESS_FTM, hr);

        using namespace lr_process_abi;
        auto *params = static_cast<P *>(CoTaskMemAlloc(sizeof(P)));
        if (!params)
            return fail(error, LR_PROCESS_HANDLER, E_OUTOFMEMORY);
        *params = {process, {GetCurrentProcessId(), exclude_tree}};
        variant.vt = VT_BLOB;
        variant.blob = {sizeof(P), reinterpret_cast<BYTE *>(params)};
        return LR_AUDIO_OK;
    }

    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        if (!out)
            return E_POINTER;
        *out = nullptr;
        if (id == IID_IMarshal && marshaler)
            return marshaler->QueryInterface(id, out);
        if (id != IID_IUnknown && id != IID_IActivateAudioInterfaceCompletionHandler)
            return E_NOINTERFACE;
        *out = static_cast<IActivateAudioInterfaceCompletionHandler *>(this);
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG n = --refs;
        if (!n)
            delete this;
        return n;
    }
    HRESULT STDMETHODCALLTYPE ActivateCompleted(IActivateAudioInterfaceAsyncOperation *) override {
        // The operation already owns the result. Publish completion before
        // waking the sole MTA reader, including for synchronous completion.
        notified.store(true, std::memory_order_release);
        if (!abandoned.load())
            SetEvent(completed);
        return S_OK;
    }
};
} // namespace

struct lr_process_activation {
    ActivationHandler *handler = nullptr;
    IActivateAudioInterfaceAsyncOperation *operation = nullptr;
    bool taken = false;

    ~lr_process_activation() {
        if (!taken)
            handler->abandoned.store(true);
        if (operation)
            operation->Release();
        handler->Release();
    }

    int submit(ActivateFn activate, lr_capture_error *error) {
        int status = handler->prepare(error);
        if (status != LR_AUDIO_OK)
            return status;
        HRESULT hr = activate(VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK, IID_IAudioClient,
                              &handler->variant, handler, &operation);
        if (FAILED(hr) || !operation)
            return fail(error, LR_PROCESS_SUBMIT, FAILED(hr) ? hr : E_POINTER);
        return LR_AUDIO_OK;
    }

    int take(IAudioClient **client, lr_capture_error *error) {
        taken = true;
        HRESULT result = E_FAIL;
        IUnknown *unknown = nullptr;
        HRESULT hr = operation->GetActivateResult(&result, &unknown);
        int status = LR_AUDIO_OK;
        if (FAILED(hr)) {
            status = fail(error, LR_PROCESS_RESULT, hr);
        } else if (FAILED(result) || !unknown) {
            status = fail(error, LR_PROCESS_ACTIVATE, FAILED(result) ? result : E_POINTER);
        } else {
            hr = unknown->QueryInterface(IID_IAudioClient, reinterpret_cast<void **>(client));
            if (FAILED(hr) || !*client)
                status = fail(error, LR_PROCESS_QUERY, FAILED(hr) ? hr : E_POINTER);
        }
        if (unknown)
            unknown->Release();
        return status;
    }
};

int lr_process_begin(lr_process_activation **out, lr_capture_error *error) {
    if (!clear_outputs(out, error))
        return LR_AUDIO_BAD_STATE;
    ActivateFn activate = nullptr;
    int status = resolve(activate, error);
    if (status != LR_AUDIO_OK)
        return status;
    unsigned count = live_handlers.load();
    do {
        if (count >= 2)
            return fail(error, LR_PROCESS_HANDLER, HRESULT_FROM_WIN32(ERROR_BUSY), LR_AUDIO_LIMIT);
    } while (!live_handlers.compare_exchange_weak(count, count + 1));
    auto *handler = new (std::nothrow) ActivationHandler;
    if (!handler) {
        --live_handlers;
        return fail(error, LR_PROCESS_HANDLER, E_OUTOFMEMORY);
    }
    auto *a = new (std::nothrow) lr_process_activation{handler};
    if (!a) {
        handler->Release();
        return fail(error, LR_PROCESS_HANDLER, E_OUTOFMEMORY);
    }
    status = a->submit(activate, error);
    if (status != LR_AUDIO_OK) {
        delete a;
        return status;
    }
    *out = a;
    return LR_AUDIO_OK;
}

int lr_process_poll(lr_process_activation *a, uint32_t timeout_ms, lr_capture_error *error) {
    if (!error)
        return LR_AUDIO_BAD_STATE;
    *error = {};
    if (!a || a->taken)
        return fail(error, LR_PROCESS_POLL, E_UNEXPECTED, LR_AUDIO_BAD_STATE);
    auto *handler = a->handler;
    if (handler->notified.load(std::memory_order_acquire))
        return LR_AUDIO_OK;
    DWORD wait = WaitForSingleObject(handler->completed, std::min(timeout_ms, 20u));
    if (wait == WAIT_FAILED)
        return fail(error, LR_PROCESS_POLL, HRESULT_FROM_WIN32(GetLastError()));
    return handler->notified.load(std::memory_order_acquire) ? LR_AUDIO_OK : LR_AUDIO_PENDING;
}

void lr_process_activation_close(lr_process_activation *a) { delete a; }

struct lr_process_capture {
    IAudioClient *client = nullptr;
    IAudioCaptureClient *service = nullptr;
    HANDLE ready = nullptr;
    lr_audio_format format{};
    bool floating = false, started = false;

    void close() {
        if (started)
            client->Stop();
        if (service)
            service->Release();
        if (client)
            client->Release();
        if (ready)
            CloseHandle(ready);
        started = false;
        service = nullptr;
        client = nullptr;
        ready = nullptr;
        format = {};
    }
    ~lr_process_capture() { close(); }

    int prepare(uint32_t kind, lr_capture_error *error) {
        floating = kind == LR_PROCESS_FLOAT32;
        WAVEFORMATEX wave{};
        wave.wFormatTag = floating ? WAVE_FORMAT_IEEE_FLOAT : WAVE_FORMAT_PCM;
        wave.nChannels = 2;
        wave.nSamplesPerSec = 48000;
        wave.wBitsPerSample = floating ? 32 : 16;
        wave.nBlockAlign = wave.nChannels * wave.wBitsPerSample / 8;
        wave.nAvgBytesPerSec = wave.nSamplesPerSec * wave.nBlockAlign;
        constexpr DWORD flags = AUDCLNT_STREAMFLAGS_LOOPBACK | AUDCLNT_STREAMFLAGS_EVENTCALLBACK |
                                AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM;
        HRESULT hr = client->Initialize(AUDCLNT_SHAREMODE_SHARED, flags, 0, 0, &wave, nullptr);
        if (FAILED(hr))
            return fail(error, LR_PROCESS_INITIALIZE, hr);
        UINT32 frames = 0;
        hr = client->GetBufferSize(&frames);
        if (FAILED(hr))
            return fail(error, LR_PROCESS_BUFFER_SIZE, hr);
        // The process format is always 48 kHz stereo. Bound the expanded
        // Float32 destination before handing the capacity to Go.
        if (!frames || frames > 2ull * wave.nSamplesPerSec ||
            uint64_t(frames) * wave.nChannels * sizeof(float) > 16ull * 1024 * 1024)
            return fail(error, LR_PROCESS_BUFFER_SIZE, E_INVALIDARG);
        hr = client->GetService(IID_IAudioCaptureClient, reinterpret_cast<void **>(&service));
        if (FAILED(hr) || !service)
            return fail(error, LR_PROCESS_SERVICE, FAILED(hr) ? hr : E_POINTER);
#ifdef LR_AUDIO_MEDIATEST
        if (installed && fixture.fault_stage == LR_PROCESS_EVENT)
            return fail(error, LR_PROCESS_EVENT, HRESULT(fixture.fault_hr));
#endif
        ready = CreateEventW(nullptr, FALSE, FALSE, nullptr);
        if (!ready)
            return fail(error, LR_PROCESS_EVENT, HRESULT_FROM_WIN32(GetLastError()));
        hr = client->SetEventHandle(ready);
        if (FAILED(hr))
            return fail(error, LR_PROCESS_SET_EVENT, hr);
        format = {wave.nSamplesPerSec, wave.nChannels, frames};
        return LR_AUDIO_OK;
    }
};

int lr_process_finish(lr_process_activation *a, uint32_t kind,
                      lr_process_capture **out, lr_capture_error *error) {
    if (!clear_outputs(out, error))
        return LR_AUDIO_BAD_STATE;
    if (!a || a->taken || (kind != LR_PROCESS_PCM16 && kind != LR_PROCESS_FLOAT32))
        return fail(error, LR_PROCESS_RESULT, E_INVALIDARG, LR_AUDIO_BAD_STATE);
    if (!a->handler->notified.load(std::memory_order_acquire))
        return LR_AUDIO_PENDING;
    auto *h = new (std::nothrow) lr_process_capture;
    if (!h)
        return fail(error, LR_PROCESS_RESULT, E_OUTOFMEMORY);
    int status = a->take(&h->client, error);
    if (status == LR_AUDIO_OK)
        status = h->prepare(kind, error);
    if (status != LR_AUDIO_OK) {
        delete h;
        return status;
    }
    *out = h;
    return LR_AUDIO_OK;
}

int lr_process_start(lr_process_capture *h, lr_capture_error *error) {
    if (!error)
        return LR_AUDIO_BAD_STATE;
    *error = {};
    if (!h || !h->client || h->started)
        return fail(error, LR_PROCESS_START, E_UNEXPECTED, LR_AUDIO_BAD_STATE);
    HRESULT hr = h->client->Start();
    if (FAILED(hr)) {
        h->close();
        return fail(error, LR_PROCESS_START, hr);
    }
    h->started = true;
    return LR_AUDIO_OK;
}

lr_audio_format lr_process_format(lr_process_capture *h) { return h ? h->format : lr_audio_format{}; }

int lr_process_wait(lr_process_capture *h, uint32_t timeout_ms, lr_capture_error *error) {
    if (!error)
        return LR_AUDIO_BAD_STATE;
    *error = {};
    if (!h || !h->started)
        return fail(error, LR_PROCESS_WAIT, E_UNEXPECTED, LR_AUDIO_BAD_STATE);
    DWORD wait = WaitForSingleObject(h->ready, std::min(timeout_ms, 20u));
    if (wait == WAIT_OBJECT_0)
        return LR_AUDIO_OK;
    if (wait == WAIT_TIMEOUT)
        return LR_AUDIO_TIMEOUT;
    return fail(error, LR_PROCESS_WAIT, HRESULT_FROM_WIN32(GetLastError()));
}

static void copy_stereo(float *dst, const BYTE *src, uint32_t frames, bool silent, bool floating) {
    size_t samples = size_t(frames) * 2;
    if (silent) {
        std::fill_n(dst, samples, 0.0f);
    } else if (floating) {
        for (size_t i = 0; i < samples; ++i) {
            float x;
            std::memcpy(&x, src + i * sizeof(x), sizeof(x));
            dst[i] = std::isfinite(x) ? std::clamp(x, -1.0f, 1.0f) : 0.0f;
        }
    } else {
        for (size_t i = 0; i < samples; ++i) {
            int16_t x;
            std::memcpy(&x, src + i * sizeof(x), sizeof(x));
            dst[i] = x / 32768.0f;
        }
    }
}

int lr_process_read(lr_process_capture *h, float *dst, uint32_t capacity,
                    lr_capture_packet *packet, lr_capture_error *error) {
    if (!clear_outputs(packet, error))
        return LR_AUDIO_BAD_STATE;
    if (!h || !h->started)
        return fail(error, LR_PROCESS_GET_BUFFER, E_UNEXPECTED, LR_AUDIO_BAD_STATE);
    UINT32 next = 0;
    HRESULT hr = h->service->GetNextPacketSize(&next);
    if (FAILED(hr))
        return fail(error, LR_PROCESS_NEXT_PACKET, hr);
    if (!next || hr == AUDCLNT_S_BUFFER_EMPTY)
        return LR_AUDIO_AGAIN;
    if (!dst || next > capacity || next > h->format.buffer_frames) {
        h->close();
        return fail(error, LR_PROCESS_NEXT_PACKET, E_INVALIDARG);
    }

    BYTE *data = nullptr;
    UINT32 frames = 0;
    DWORD flags = 0;
    UINT64 position = 0, qpc = 0;
    hr = h->service->GetBuffer(&data, &frames, &flags, &position, &qpc);
    if (FAILED(hr))
        return fail(error, LR_PROCESS_GET_BUFFER, hr);
    if (hr == AUDCLNT_S_BUFFER_EMPTY || !frames)
        return LR_AUDIO_AGAIN;
    // There is exactly one release path for a nonempty packet, and no
    // delivery until that release succeeds on this same thread.
    const bool silent = (flags & LR_CAPTURE_SILENT) != 0;
    const bool fits = frames <= capacity && frames <= h->format.buffer_frames;
    const bool valid = fits && (data || silent) && !(flags & ~DWORD(7));
    if (valid)
        copy_stereo(dst, data, frames, silent, h->floating);
    hr = h->service->ReleaseBuffer(fits ? frames : 0);
    if (FAILED(hr) || !valid) {
        if (valid)
            std::fill_n(dst, size_t(frames) * 2, 0.0f);
        h->close();
        if (FAILED(hr))
            return fail(error, LR_PROCESS_RELEASE_BUFFER, hr);
        return fail(error, LR_PROCESS_GET_BUFFER, E_INVALIDARG);
    }
    if (flags & LR_CAPTURE_TIMESTAMP_ERROR)
        position = qpc = 0;
    *packet = {frames, flags, position, qpc};
    return LR_AUDIO_OK;
}

void lr_process_close(lr_process_capture *h) { delete h; }

#ifdef LR_AUDIO_MEDIATEST
// COM doubles are scoped to the locked test thread. Exercise the real FTM,
// lifetime, preparation and packet paths without opening any audio device.
namespace {
thread_local IActivateAudioInterfaceAsyncOperation *late[2]{};

struct TestClient final : IAudioClient, IAudioCaptureClient {
    ULONG refs = 1;
    bool floating = false;
    TestClient() { ++fixture.clients; }
    ~TestClient() { --fixture.clients; }

    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override {
        const auto n = --refs;
        if (!n)
            delete this;
        return n;
    }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        *out = nullptr;
        if (id != IID_IAudioClient && id != IID_IUnknown)
            return E_NOINTERFACE;
        if (fixture.fault_stage == LR_PROCESS_QUERY)
            return HRESULT(fixture.fault_hr);
        *out = static_cast<IAudioClient *>(this);
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Initialize(AUDCLNT_SHAREMODE mode, DWORD flags, REFERENCE_TIME duration,
                                         REFERENCE_TIME period, const WAVEFORMATEX *wave, LPCGUID session) override {
        floating = wave->wFormatTag == WAVE_FORMAT_IEEE_FLOAT;
        if (mode != AUDCLNT_SHAREMODE_SHARED || duration || period || session ||
            flags != (AUDCLNT_STREAMFLAGS_LOOPBACK | AUDCLNT_STREAMFLAGS_EVENTCALLBACK |
                      AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM) ||
            (!floating && wave->wFormatTag != WAVE_FORMAT_PCM) || wave->nSamplesPerSec != 48000 ||
            wave->nChannels != 2 || wave->wBitsPerSample != (floating ? 32 : 16) ||
            wave->nBlockAlign != (floating ? 8 : 4) || wave->nAvgBytesPerSec != 48000u * wave->nBlockAlign)
            return E_INVALIDARG;
        fixture.formats = fixture.formats * 10 + (floating ? LR_PROCESS_FLOAT32 : LR_PROCESS_PCM16);
        return fixture.fault_stage == LR_PROCESS_INITIALIZE && !floating ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetBufferSize(UINT32 *frames) override {
        *frames = fixture.capacity;
        return fixture.fault_stage == LR_PROCESS_BUFFER_SIZE ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetService(REFIID id, void **out) override {
        if (id != IID_IAudioCaptureClient)
            return E_NOINTERFACE;
        if (fixture.fault_stage == LR_PROCESS_SERVICE)
            return HRESULT(fixture.fault_hr);
        *out = static_cast<IAudioCaptureClient *>(this);
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE SetEventHandle(HANDLE event) override {
        if (WaitForSingleObject(event, 0) != WAIT_TIMEOUT || !SetEvent(event) ||
            WaitForSingleObject(event, 0) != WAIT_OBJECT_0 || WaitForSingleObject(event, 0) != WAIT_TIMEOUT)
            return E_INVALIDARG;
        return fixture.fault_stage == LR_PROCESS_SET_EVENT ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE Start() override {
        ++fixture.starts;
        return fixture.fault_stage == LR_PROCESS_START ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE Stop() override {
        ++fixture.stops;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetNextPacketSize(UINT32 *frames) override {
        ++fixture.reads;
        *frames = fixture.next_frames;
        return fixture.fault_stage == LR_PROCESS_NEXT_PACKET ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetBuffer(BYTE **data, UINT32 *frames, DWORD *flags,
                                        UINT64 *position, UINT64 *qpc) override {
        static int16_t pcm[] = {-32768, 32767, -16384, 0};
        static float ieee[] = {NAN, INFINITY, -INFINITY, 0.25f};
        *data = fixture.null_data || fixture.frames > 2 ? nullptr :
                floating ? reinterpret_cast<BYTE *>(ieee) : reinterpret_cast<BYTE *>(pcm);
        *frames = fixture.frames;
        *flags = fixture.packet_flags;
        *position = 0x123456789ull;
        *qpc = 0x23456789aull;
        return fixture.fault_stage == LR_PROCESS_GET_BUFFER ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE ReleaseBuffer(UINT32 frames) override {
        ++fixture.releases;
        fixture.released_frames = frames;
        return fixture.fault_stage == LR_PROCESS_RELEASE_BUFFER ? HRESULT(fixture.fault_hr) : S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetStreamLatency(REFERENCE_TIME *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetCurrentPadding(UINT32 *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE IsFormatSupported(AUDCLNT_SHAREMODE, const WAVEFORMATEX *, WAVEFORMATEX **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetMixFormat(WAVEFORMATEX **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetDevicePeriod(REFERENCE_TIME *, REFERENCE_TIME *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE Reset() override { return E_NOTIMPL; }
};

struct TestOperation final : IActivateAudioInterfaceAsyncOperation {
    IActivateAudioInterfaceCompletionHandler *handler;
    ULONG refs = 1;
    explicit TestOperation(IActivateAudioInterfaceCompletionHandler *h) : handler(h) { h->AddRef(); }
    ~TestOperation() { handler->Release(); }

    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override {
        const auto n = --refs;
        if (!n)
            delete this;
        return n;
    }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        *out = nullptr;
        if (id != IID_IUnknown && id != IID_IActivateAudioInterfaceAsyncOperation)
            return E_NOINTERFACE;
        *out = this;
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetActivateResult(HRESULT *result, IUnknown **out) override {
        ++fixture.results;
        if (fixture.fault_stage == LR_PROCESS_RESULT)
            return HRESULT(fixture.fault_hr);
        *result = fixture.fault_stage == LR_PROCESS_ACTIVATE ? HRESULT(fixture.fault_hr) : S_OK;
        if (fixture.fault_stage != LR_PROCESS_ACTIVATE) {
            *out = static_cast<IAudioClient *>(new (std::nothrow) TestClient);
            if (!*out)
                return E_OUTOFMEMORY;
        }
        return S_OK;
    }
    void complete() { handler->ActivateCompleted(this); }
};

HRESULT WINAPI test_submit(LPCWSTR path, REFIID id, PROPVARIANT *p,
                           IActivateAudioInterfaceCompletionHandler *handler,
                           IActivateAudioInterfaceAsyncOperation **out) {
    ++fixture.submits;
    if (wcscmp(path, VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK) || id != IID_IAudioClient ||
        p->vt != VT_BLOB || p->blob.cbSize != 12 || !p->blob.pBlobData)
        return E_INVALIDARG;
    auto *params = reinterpret_cast<lr_process_abi::P *>(p->blob.pBlobData);
    if (params->type != 1 || params->params.pid != GetCurrentProcessId() || params->params.mode != 1)
        return E_INVALIDARG;
    IMarshal *ftm = nullptr;
    HRESULT hr = handler->QueryInterface(IID_IMarshal, reinterpret_cast<void **>(&ftm));
    if (FAILED(hr))
        return hr;
    IUnknown *identity = nullptr;
    hr = ftm->QueryInterface(IID_IUnknown, reinterpret_cast<void **>(&identity));
    ftm->Release();
    if (identity)
        identity->Release();
    if (FAILED(hr) || identity != handler)
        return E_NOINTERFACE;
    if (fixture.fault_stage == LR_PROCESS_SUBMIT)
        return HRESULT(fixture.fault_hr);
    auto *op = new (std::nothrow) TestOperation(handler);
    if (!op)
        return E_OUTOFMEMORY;
    *out = op;
    if (fixture.pending && fixture.submits >= fixture.pending) {
        for (auto &slot : late) {
            if (!slot) {
                op->AddRef(); // hold the async system reference after caller abandonment
                slot = op;
                return S_OK;
            }
        }
        return E_UNEXPECTED;
    }
    op->complete(); // synchronous completion before begin returns
    return S_OK;
}

} // namespace

lr_process_fixture *lr_process_test_install() {
    if (installed || !media_test_enabled() || FAILED(CoInitializeEx(nullptr, COINIT_MULTITHREADED)))
        return nullptr;
    installed = true;
    fixture = {};
    fixture.capacity = 960;
    fixture.next_frames = fixture.frames = 2;
    return &fixture;
}

uint32_t lr_process_test_complete() {
    for (auto &slot : late) {
        if (slot) {
            static_cast<TestOperation *>(slot)->complete();
            slot->Release();
            slot = nullptr;
        }
    }
    return live_handlers.load();
}

uint32_t lr_process_test_uninstall() {
    auto live = lr_process_test_complete();
    if (installed)
        CoUninitialize();
    installed = false;
    return live + fixture.clients;
}
#endif
